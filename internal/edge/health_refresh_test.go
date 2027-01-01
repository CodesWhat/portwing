// SPDX-License-Identifier: MIT

package edge

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/adapter/drydock"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

type healthDaemon struct {
	health       atomic.Value
	failNextList atomic.Bool
	emptyList    atomic.Bool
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
		if d.failNextList.Swap(false) {
			http.Error(w, "inventory list failed", http.StatusInternalServerError)
			return
		}
		if d.emptyList.Load() {
			_, _ = w.Write([]byte("[]"))
			return
		}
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

// nextInventoryFrame returns the next component sync, container sync,
// container addition or update, skipping metrics, pings and the rest.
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
		case protocol.TypeDDContainerAdded, protocol.TypeDDContainerUpdated:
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

	// The next session's sync sees the change made while disconnected.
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

func TestEdgeReconnectRetriesFullInventoryBeforeReplay(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		want int
	}{
		{name: "unchanged", want: 1},
		{name: "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			daemon, dockerClient := newHealthDaemon(t)
			daemon.emptyList.Store(tc.want == 0)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			sessions := make(chan *websocket.Conn, 1)
			url := newControllerServer(t, func(ctrl *websocket.Conn) {
				readAndAckHello(t, ctrl)
				sendWelcomeMsg(t, ctrl, protocol.WelcomeMessage{})
				sessions <- ctrl
				<-ctx.Done()
			})
			c := newWireClient(t, syncTestConfig(url))
			a := drydock.NewAdapter(dockerClient, "agent", drydock.AgentInfo{})
			c.adapter = a

			connect := func() (*websocket.Conn, <-chan error) {
				t.Helper()
				done := make(chan error, 1)
				go func() {
					_, err := c.connect(ctx)
					done <- err
				}()
				select {
				case ctrl := <-sessions:
					return ctrl, done
				case <-ctx.Done():
					t.Fatal("agent did not connect")
					return nil, nil
				}
			}
			waitDisconnect := func(done <-chan error) {
				t.Helper()
				select {
				case err := <-done:
					if err == nil {
						t.Fatal("connection ended without a read error")
					}
				case <-time.After(5 * time.Second):
					t.Fatal("failed connection did not unwind")
				}
			}

			ctrl, done := connect()
			expectFrame(t, ctrl, protocol.TypeDDComponentSync, "")
			expectFrame(t, ctrl, protocol.TypeDDContainerSync, "")
			_ = ctrl.Close()
			waitDisconnect(done)

			now := time.Now()
			a.RecordDockerEvent(docker.DockerEvent{
				Action: "die", Actor: docker.Actor{ID: "c1"},
				Time: now.Unix(), TimeNano: now.UnixNano(),
			})
			c.healthHints.Signal()
			daemon.failNextList.Store(true)
			ctrl, done = connect()
			if err := ctrl.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			for {
				var env protocol.Envelope
				if err := ctrl.ReadJSON(&env); err != nil {
					var netErr net.Error
					if errors.As(err, &netErr) && netErr.Timeout() {
						t.Fatal("agent kept the session open after initial list failed")
					}
					break
				}
				switch env.Type {
				case protocol.TypeDDContainerSync, protocol.TypeDDContainerAdded, protocol.TypeDDContainerUpdated,
					protocol.TypeDDContainerRemoved, protocol.TypeDDContainerEvent:
					t.Fatalf("failed session sent %s without an authoritative inventory", env.Type)
				}
			}
			waitDisconnect(done)

			ctrl, done = connect()
			if err := ctrl.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{protocol.TypeDDComponentSync, protocol.TypeDDContainerSync, protocol.TypeDDContainerEvent} {
				var env protocol.Envelope
				for {
					if err := ctrl.ReadJSON(&env); err != nil {
						t.Fatalf("waiting for %s: %v", want, err)
					}
					if env.Type != protocol.TypeMetrics && env.Type != protocol.TypeError {
						break
					}
				}
				if env.Type != want {
					t.Fatalf("frame = %s, want %s", env.Type, want)
				}
				if want == protocol.TypeDDContainerSync {
					var msg struct {
						Containers []json.RawMessage `json:"containers"`
					}
					if err := json.Unmarshal(env.Data, &msg); err != nil || msg.Containers == nil || len(msg.Containers) != tc.want {
						t.Fatalf("full inventory = %s, want %d containers (decode: %v)", env.Data, tc.want, err)
					}
				}
			}
			cancel()
			waitDisconnect(done)
		})
	}
}

type initialHealthSyncAdapter struct {
	fakeAdapter
	finishSync <-chan struct{}
	refreshes  int
}

func (a *initialHealthSyncAdapter) OnConnect(ctx context.Context, sender adapter.MessageSender) error {
	select {
	case <-a.finishSync:
		return a.fakeAdapter.OnConnect(ctx, sender)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *initialHealthSyncAdapter) RefreshContainers(context.Context) (added, updated, removed []adapter.Container, err error) {
	a.refreshes++
	return nil, nil, nil, nil
}

func TestInitialHealthSyncRefresh(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		pendingHint   bool
		wantRefreshes int
	}{
		{name: "pending hint", pendingHint: true, wantRefreshes: 1},
		{name: "no pending hint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				finishSync := make(chan struct{})
				a := &initialHealthSyncAdapter{
					finishSync: finishSync,
				}
				cfg := syncTestConfig("")
				cfg.HeartbeatInterval = cfg.DDPollInterval + 1
				c := &Client{cfg: cfg, adapter: a}
				if tc.pendingHint {
					c.healthHints.Signal()
				}
				ready := make(chan struct{})
				c.initialSync = ready
				syncDone := c.startInitialInventory(ctx, ready)
				go c.writePump(ctx)

				synctest.Wait()
				if a.refreshes != 0 {
					t.Errorf("refreshes before initial sync finished = %d, want 0", a.refreshes)
				}
				close(finishSync)
				<-syncDone
				time.Sleep(time.Duration(cfg.DDPollInterval)*time.Second - time.Nanosecond)
				synctest.Wait()
				if a.refreshes != tc.wantRefreshes {
					t.Errorf("refreshes after initial sync and before first poll = %d, want %d", a.refreshes, tc.wantRefreshes)
				}
			})
		})
	}
}
