// SPDX-License-Identifier: MIT

package edge

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/adapter/drydock"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

type healthDaemon struct {
	health atomic.Value
	// onInspect, when set, runs after an inspect has read the health and
	// before it answers.
	onInspect atomic.Pointer[func()]
}

func newHealthDaemon(t *testing.T) (*healthDaemon, *docker.Client) {
	t.Helper()
	// Unix socket paths are limited to 104 bytes on darwin.
	dir, err := os.MkdirTemp("", "lk")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "d.sock")
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen on Docker socket: %v", err)
	}
	d := &healthDaemon{}
	d.health.Store("healthy")
	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(docker.VersionResponse{Version: "26.0.0", APIVersion: "1.44"})
	})
	mux.HandleFunc("/v1.44/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]docker.ContainerJSON{{
			ID: "c1", Names: []string{"/web"}, State: "running", Status: "Up 1 second",
		}})
	})
	mux.HandleFunc("/v1.44/containers/c1/json", func(w http.ResponseWriter, _ *http.Request) {
		health := d.health.Load().(string)
		if hook := d.onInspect.Load(); hook != nil {
			(*hook)()
		}
		_ = json.NewEncoder(w).Encode(docker.ContainerInspect{
			ID:   "c1",
			Name: "/web",
			State: docker.ContainerState{
				Status: "running", Running: true,
				Health: &docker.HealthState{Status: health},
			},
		})
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	client, err := docker.NewClient(sockPath, 5)
	if err != nil {
		t.Fatalf("docker.NewClient: %v", err)
	}
	return d, client
}

// nextInventoryFrame returns the next component sync, container sync or
// container update, skipping metrics, pings and the rest.
func nextInventoryFrame(t *testing.T, ctrl *websocket.Conn) (kind, health string) {
	t.Helper()
	if err := ctrl.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	for {
		var env protocol.Envelope
		if err := ctrl.ReadJSON(&env); err != nil {
			t.Fatalf("read from agent: %v", err)
		}
		switch env.Type {
		case protocol.TypeDDContainerSync, protocol.TypeDDComponentSync:
			return env.Type, ""
		case protocol.TypeDDContainerUpdated:
			var update struct {
				Container struct {
					Health string `json:"health"`
				} `json:"container"`
			}
			if err := json.Unmarshal(env.Data, &update); err != nil {
				t.Fatalf("decode update %s: %v", env.Data, err)
			}
			return env.Type, update.Container.Health
		}
	}
}

func expectFrame(t *testing.T, ctrl *websocket.Conn, wantKind, wantHealth string) {
	t.Helper()
	if kind, health := nextInventoryFrame(t, ctrl); kind != wantKind || health != wantHealth {
		t.Fatalf("frame = %s %q, want %s %q", kind, health, wantKind, wantHealth)
	}
}

func healthEvent(health string) docker.DockerEvent {
	return docker.DockerEvent{Action: "health_status: " + health, Actor: docker.Actor{ID: "c1"}}
}

// Health changes reach the controller before the 300-second poll, each new
// session sends its initial sync ahead of any hinted update, and a hint raised
// during that sync is not lost.
func TestEdgeModeSendsHealthChangesBeforeThePoll(t *testing.T) {
	t.Parallel()

	daemon, dockerClient := newHealthDaemon(t)

	sessions := make(chan *websocket.Conn)
	drop := make(chan struct{})
	var closeDrop sync.Once
	releaseSessions := func() { closeDrop.Do(func() { close(drop) }) }
	defer releaseSessions()
	url := newControllerServer(t, func(ctrl *websocket.Conn) {
		readAndAckHello(t, ctrl)
		sendWelcomeMsg(t, ctrl, protocol.WelcomeMessage{})
		sessions <- ctrl
		<-drop
	})

	c := newWireClient(t, &config.Config{
		DrydockURL:        url,
		HeartbeatInterval: 30,
		WelcomeTimeout:    5,
		DDPollInterval:    300,
		SkipDFCollection:  true,
	})
	c.adapter = drydock.NewAdapter(dockerClient, "agent", drydock.AgentInfo{})
	events := make(chan docker.DockerEvent)
	c.eventSubscribe = func(context.Context) (<-chan docker.DockerEvent, error) { return events, nil }

	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	// Deferred in this order so a failed assertion cancels before it waits.
	defer wg.Wait()
	defer cancel()
	wg.Add(1)
	go func() { defer wg.Done(); c.forwardContainerEvents(ctx) }()

	connect := func() (*websocket.Conn, chan struct{}) {
		done := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(done)
			_, _ = c.connect(ctx)
		}()
		select {
		case ctrl := <-sessions:
			return ctrl, done
		case <-time.After(5 * time.Second):
			t.Fatal("agent did not connect")
			return nil, nil
		}
	}
	// emit hands one event to the event loop. The channel is unbuffered, so
	// the second send returns only once the first has been handled.
	emit := func(health string) {
		events <- healthEvent(health)
		events <- docker.DockerEvent{Action: "create", ID: "other"}
	}

	// First session: the health changes while the initial sync is mid-inspect.
	inspecting, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	hook := func() {
		once.Do(func() {
			close(inspecting)
			<-release
		})
	}
	daemon.onInspect.Store(&hook)
	ctrl, done := connect()
	<-inspecting
	daemon.health.Store("unhealthy")
	emit("unhealthy")
	close(release)

	expectFrame(t, ctrl, protocol.TypeDDComponentSync, "")
	expectFrame(t, ctrl, protocol.TypeDDContainerSync, "")
	expectFrame(t, ctrl, protocol.TypeDDContainerUpdated, "unhealthy")
	daemon.health.Store("healthy")
	emit("healthy")
	expectFrame(t, ctrl, protocol.TypeDDContainerUpdated, "healthy")

	// Drop the session. connect returns only after its poll loop has stopped.
	drop <- struct{}{}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("connect did not return after the controller dropped")
	}

	// A change while disconnected is covered by the next session's sync.
	daemon.health.Store("unhealthy")
	emit("unhealthy")
	ctrl, done = connect()
	expectFrame(t, ctrl, protocol.TypeDDComponentSync, "")
	expectFrame(t, ctrl, protocol.TypeDDContainerSync, "")
	daemon.health.Store("healthy")
	emit("healthy")
	expectFrame(t, ctrl, protocol.TypeDDContainerUpdated, "healthy")

	cancel()
	releaseSessions()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("connect did not return after cancellation")
	}
}
