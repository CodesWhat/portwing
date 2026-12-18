// SPDX-License-Identifier: MIT

package edge

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/adapter/drydock"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

// emptyDockerDaemon answers every request with an empty JSON array, enough for
// the Drydock adapter's inventory sync to find no containers.
func emptyDockerDaemon(t *testing.T) *docker.Client {
	t.Helper()
	dir, err := os.MkdirTemp("", "pw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "[]")
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	client, err := docker.NewClient(sock, 5)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// replayController is a fake Drydock controller that records, per tunnel
// session, the hello it got and the dd:container_event frames it read.
type replayController struct {
	mu       sync.Mutex
	sessions int
	hellos   []protocol.HelloMessage
	events   map[int][]protocol.DDContainerEventMessage
	// dropFirst ends the first session when closed.
	dropFirst chan struct{}
	done      chan struct{}
}

func (rc *replayController) handle(t *testing.T, ctrl *websocket.Conn) {
	rc.mu.Lock()
	rc.sessions++
	session := rc.sessions
	rc.mu.Unlock()

	_ = ctrl.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, raw, err := ctrl.ReadMessage()
	if err != nil {
		return
	}
	var env protocol.Envelope
	var hello protocol.HelloMessage
	if json.Unmarshal(raw, &env) == nil {
		_ = json.Unmarshal(env.Data, &hello)
	}
	rc.mu.Lock()
	rc.hellos = append(rc.hellos, hello)
	rc.mu.Unlock()
	sendWelcomeMsg(t, ctrl, protocol.WelcomeMessage{})

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			_ = ctrl.SetReadDeadline(time.Now().Add(time.Minute))
			_, raw, err := ctrl.ReadMessage()
			if err != nil {
				return
			}
			var env protocol.Envelope
			if json.Unmarshal(raw, &env) != nil || env.Type != protocol.TypeDDContainerEvent {
				continue
			}
			var msg protocol.DDContainerEventMessage
			if json.Unmarshal(env.Data, &msg) != nil {
				continue
			}
			rc.mu.Lock()
			rc.events[session] = append(rc.events[session], msg)
			rc.mu.Unlock()
		}
	}()

	if session == 1 {
		select {
		case <-rc.dropFirst:
		case <-rc.done:
		}
	} else {
		<-rc.done
	}
	_ = ctrl.Close()
	<-readerDone
}

func (rc *replayController) sessionEvents(session int) []protocol.DDContainerEventMessage {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return slices.Clone(rc.events[session])
}

func (rc *replayController) helloFor(i int) (protocol.HelloMessage, bool) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if i >= len(rc.hellos) {
		return protocol.HelloMessage{}, false
	}
	return rc.hellos[i], true
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// A 20 s tunnel drop with two container deaths during the gap: after the
// reconnect each death reaches the controller exactly once, flagged replayed,
// with Docker's timeNano as a string and the dedupeKey. The event the first
// session already took is not sent again. Not parallel: it swaps reconnectWait.
func TestTunnelDropReplaysMissedContainerEventsOnce(t *testing.T) {
	rc := &replayController{
		events:    map[int][]protocol.DDContainerEventMessage{},
		dropFirst: make(chan struct{}),
		done:      make(chan struct{}),
	}
	srv := newControllerServer(t, func(ctrl *websocket.Conn) { rc.handle(t, ctrl) })

	ctx, cancel := context.WithCancel(context.Background())
	tunnelDown := make(chan struct{})
	releaseReconnect := make(chan struct{})
	var downOnce sync.Once
	oldWait := reconnectWait
	reconnectWait = func(time.Duration) <-chan time.Time {
		downOnce.Do(func() { close(tunnelDown) })
		out := make(chan time.Time, 1)
		go func() {
			select {
			case <-releaseReconnect:
				out <- time.Now()
			case <-ctx.Done():
			}
		}()
		return out
	}
	t.Cleanup(func() { reconnectWait = oldWait })

	addr := freeAddr(t)
	c := newWireClient(t, &config.Config{
		DrydockURL:        srv,
		HeartbeatInterval: 30,
		WelcomeTimeout:    5,
		ReconnectDelay:    1,
		MaxReconnectDelay: 4,
		DDPollInterval:    300,
		BindAddress:       "127.0.0.1",
		Port:              portFrom(addr),
		SkipDFCollection:  true,
	})
	c.adapter = drydock.NewAdapter(emptyDockerDaemon(t), "agent", drydock.AgentInfo{})
	events := make(chan docker.DockerEvent)
	c.eventSubscribe = func(context.Context) (<-chan docker.DockerEvent, error) { return events, nil }

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = c.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		close(rc.done)
		<-runDone
	})

	const t0 int64 = 1_700_000_000_000_000_000
	die := func(id string, nano int64) docker.DockerEvent {
		return docker.DockerEvent{
			Type: "container", Action: "die", Time: nano / 1e9, TimeNano: nano,
			Actor: docker.Actor{ID: id, Attributes: map[string]string{"name": id, "exitCode": "137"}},
		}
	}

	waitUntil(t, "the first session's hello", func() bool { _, ok := rc.helloFor(0); return ok })
	hello, _ := rc.helloFor(0)
	if !slices.Contains(hello.Capabilities, protocol.CapEventReplay) {
		t.Fatalf("hello capabilities %v missing %q", hello.Capabilities, protocol.CapEventReplay)
	}

	// One event on the first session, delivered before the drop.
	events <- die("before", t0)
	waitUntil(t, "the pre-drop event on session 1", func() bool { return len(rc.sessionEvents(1)) == 1 })
	time.Sleep(100 * time.Millisecond) // let the send pump confirm the write

	close(rc.dropFirst)
	<-tunnelDown

	// Two deaths during the gap, 5 s and 20 s after the last delivery.
	events <- die("web", t0+5_000_000_000)
	events <- die("db", t0+20_000_000_001)
	// A non-forwarded event after them: once it is consumed the deaths were handled.
	events <- docker.DockerEvent{Type: "container", Action: "kill", Actor: docker.Actor{ID: "web"}, TimeNano: t0 + 21_000_000_000}

	close(releaseReconnect)
	waitUntil(t, "both gap events on session 2", func() bool { return len(rc.sessionEvents(2)) >= 2 })
	time.Sleep(300 * time.Millisecond) // a duplicate would arrive by now
	got := rc.sessionEvents(2)
	if len(got) != 2 {
		t.Fatalf("session 2 saw %d events, want 2: %+v", len(got), got)
	}
	want := []struct{ id, nano string }{{"web", "1700000005000000000"}, {"db", "1700000020000000001"}}
	for i, w := range want {
		m := got[i]
		if m.ContainerID != w.id || m.Action != "die" || m.TimeNano != w.nano || m.DedupeKey != w.id+":"+w.nano+":die" || !m.Replayed {
			t.Errorf("event %d = %+v, want replayed die for %s at %s", i, m, w.id, w.nano)
		}
	}
	hello2, _ := rc.helloFor(1)
	if !slices.Contains(hello2.Capabilities, protocol.CapEventReplay) {
		t.Errorf("second hello capabilities %v missing %q", hello2.Capabilities, protocol.CapEventReplay)
	}

	// Once caught up the session is live: the next event is sent once, unflagged.
	events <- die("later", t0+30_000_000_000)
	waitUntil(t, "the live event on session 2", func() bool { return len(rc.sessionEvents(2)) == 3 })
	if m := rc.sessionEvents(2)[2]; m.ContainerID != "later" || m.Replayed {
		t.Fatalf("live event after catch-up = %+v", m)
	}
	if n := len(rc.sessionEvents(1)); n != 1 {
		t.Fatalf("session 1 saw %d events, want 1", n)
	}
}
