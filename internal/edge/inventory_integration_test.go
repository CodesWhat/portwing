// SPDX-License-Identifier: MIT

//go:build integration

package edge

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/adapter/drydock"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

func TestEdgeHealthInventoryAgainstDocker(t *testing.T) {
	socketPath := integrationDockerSocket(t)
	fixture := edgeInventoryFixture{t: t, socketPath: socketPath}
	id := fixture.createContainer(
		"--health-cmd", "test -f /tmp/ready",
		"--health-interval", "1s",
		"--health-retries", "1",
		"alpine:3.20", "sh", "-c", "touch /tmp/ready; exec sleep 300",
	)
	ctrl := startInventoryIntegrationEdge(t, socketPath, 300)

	// Start the container after initial sync. The new health state now
	// depends on a real Docker health event, since polling is five minutes away.
	waitForInventorySync(t, ctrl)
	fixture.docker("start", id)
	awaitInventoryChange(t, ctrl, id, "", "initial healthy state", func(c edgeInventoryContainer) bool {
		return c.Health == "healthy"
	})

	fixture.docker("exec", id, "rm", "/tmp/ready")
	awaitInventoryUpdate(t, ctrl, id, "unhealthy", func(c edgeInventoryContainer) bool {
		return c.Health == "unhealthy"
	})
	fixture.docker("exec", id, "touch", "/tmp/ready")
	awaitInventoryUpdate(t, ctrl, id, "healthy again", func(c edgeInventoryContainer) bool {
		return c.Health == "healthy"
	})
}

func TestEdgeNetworkInventoryAgainstDocker(t *testing.T) {
	socketPath := integrationDockerSocket(t)
	fixture := edgeInventoryFixture{t: t, socketPath: socketPath}
	primary := fixture.createNetwork()
	secondary := fixture.createNetwork()
	parent := fixture.createContainer("--network", primary, "alpine:3.20", "sleep", "300")
	fixture.docker("start", parent)
	child := fixture.createContainer("--network", "container:"+parent, "alpine:3.20", "sleep", "300")
	fixture.docker("start", child)

	ctrl := startInventoryIntegrationEdge(t, socketPath, 1)
	inventory := waitForInventorySync(t, ctrl)
	if details := inventory[parent].Details; !slices.Equal(details.Networks, []string{primary}) || details.NetworkParent != "" {
		t.Fatalf("parent initial network details = %+v, want [%s] and no network parent", details, primary)
	}
	if details := inventory[child].Details; details.Networks == nil || len(details.Networks) != 0 || details.NetworkParent != parent {
		t.Fatalf("child initial network details = %+v, want an empty array and network parent %s", details, parent)
	}

	wantAttached := []string{primary, secondary}
	slices.Sort(wantAttached)
	fixture.docker("network", "connect", secondary, parent)
	awaitInventoryUpdate(t, ctrl, parent, "secondary network attached", func(c edgeInventoryContainer) bool {
		return slices.Equal(c.Details.Networks, wantAttached)
	})
	fixture.docker("network", "disconnect", secondary, parent)
	awaitInventoryUpdate(t, ctrl, parent, "secondary network detached", func(c edgeInventoryContainer) bool {
		return slices.Equal(c.Details.Networks, []string{primary})
	})
}

type edgeInventoryFixture struct {
	t          *testing.T
	socketPath string
}

func (f edgeInventoryFixture) execute(timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", append([]string{"--host", "unix://" + f.socketPath}, args...)...).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return strings.TrimSpace(string(exit.Stderr)), err
	}
	return strings.TrimSpace(string(out)), err
}

func (f edgeInventoryFixture) docker(args ...string) string {
	f.t.Helper()
	return f.dockerWithin(30*time.Second, args...)
}

func (f edgeInventoryFixture) dockerWithin(timeout time.Duration, args ...string) string {
	f.t.Helper()
	out, err := f.execute(timeout, args...)
	if err != nil {
		f.t.Fatalf("docker %v: %v\n%s", args, err, out)
	}
	return out
}

func (f edgeInventoryFixture) cleanup(args ...string) {
	f.t.Cleanup(func() {
		if out, err := f.execute(30*time.Second, args...); err != nil {
			f.t.Errorf("docker %v: %v\n%s", args, err, out)
		}
	})
}

func (f edgeInventoryFixture) createContainer(args ...string) string {
	f.t.Helper()
	// CI pre-pulls this image. Leave time to pull it on a fresh test engine.
	id := f.dockerWithin(2*time.Minute, append([]string{
		"create", "--label", "dev.codeswhat.portwing.test=edge-inventory",
	}, args...)...)
	if id == "" {
		f.t.Fatal("docker create returned an empty container ID")
	}
	f.cleanup("rm", "-f", id)
	return id
}

func (f edgeInventoryFixture) createNetwork() string {
	f.t.Helper()
	name := "portwing-edge-integration-" + uuid.NewString()
	f.docker("network", "create", name)
	f.cleanup("network", "rm", name)
	return name
}

func startInventoryIntegrationEdge(t *testing.T, socketPath string, pollSeconds int) *websocket.Conn {
	t.Helper()

	dockerClient, err := docker.NewClient(socketPath, 10)
	if err != nil {
		t.Fatalf("create Docker client: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	sessions := make(chan *websocket.Conn, 1)
	url := newControllerServer(t, func(ctrl *websocket.Conn) {
		readAndAckHello(t, ctrl)
		sendWelcomeMsg(t, ctrl, protocol.WelcomeMessage{})
		select {
		case sessions <- ctrl:
		case <-ctx.Done():
		}
		<-ctx.Done()
	})
	cfg := &config.Config{
		DockerSocket:      socketPath,
		DrydockURL:        url,
		DDPollInterval:    pollSeconds,
		HeartbeatInterval: 30,
		WelcomeTimeout:    5,
		ReconnectDelay:    30,
		MaxReconnectDelay: 30,
		SkipDFCollection:  true,
		BindAddress:       "127.0.0.1",
		Port:              "0",
	}
	a := drydock.NewAdapter(dockerClient, "inventory-integration", drydock.AgentInfo{})
	agent := NewClient(cfg, dockerClient, a, nil)
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("stop Edge agent: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Edge agent did not exit after cancellation")
		}
	})

	select {
	case ctrl := <-sessions:
		return ctrl
	case <-time.After(10 * time.Second):
		t.Fatal("Edge agent did not establish a controller session")
		return nil
	}
}

type edgeInventoryContainer struct {
	ID      string `json:"id"`
	Health  string `json:"health"`
	Details struct {
		Networks      []string `json:"networks"`
		NetworkParent string   `json:"networkParent"`
	} `json:"details"`
}

func waitForInventorySync(t *testing.T, ctrl *websocket.Conn) map[string]edgeInventoryContainer {
	t.Helper()
	if err := ctrl.SetReadDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatalf("set controller read deadline: %v", err)
	}
	for {
		var env protocol.Envelope
		if err := ctrl.ReadJSON(&env); err != nil {
			t.Fatalf("read controller frame waiting for initial inventory: %v", err)
		}
		if env.Type != protocol.TypeDDContainerSync {
			continue
		}
		var sync struct {
			Containers []edgeInventoryContainer `json:"containers"`
		}
		decodeData(t, env.Data, &sync)
		byID := make(map[string]edgeInventoryContainer, len(sync.Containers))
		for _, c := range sync.Containers {
			byID[c.ID] = c
		}
		return byID
	}
}

func awaitInventoryUpdate(t *testing.T, ctrl *websocket.Conn, id, change string, match func(edgeInventoryContainer) bool) {
	t.Helper()
	awaitInventoryChange(t, ctrl, id, protocol.TypeDDContainerUpdated, change, match)
}

func awaitInventoryChange(t *testing.T, ctrl *websocket.Conn, id, wantFrame, change string, match func(edgeInventoryContainer) bool) {
	t.Helper()
	if err := ctrl.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("set controller read deadline: %v", err)
	}
	var last edgeInventoryContainer
	for {
		var env protocol.Envelope
		if err := ctrl.ReadJSON(&env); err != nil {
			t.Fatalf("wait for %s on %s, last inventory entry %+v: %v", change, id, last, err)
		}
		if env.Type != protocol.TypeDDContainerAdded && env.Type != protocol.TypeDDContainerUpdated {
			continue
		}
		var update struct {
			Container edgeInventoryContainer `json:"container"`
		}
		decodeData(t, env.Data, &update)
		if update.Container.ID == id {
			last = update.Container
			if match(last) {
				if wantFrame != "" && env.Type != wantFrame {
					t.Fatalf("frame for %s on %s = %s, want %s", change, id, env.Type, wantFrame)
				}
				return
			}
		}
	}
}
