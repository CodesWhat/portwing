// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/adapter/drydock"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/generic"
	"github.com/codeswhat/portwing/internal/metrics"
	"github.com/codeswhat/portwing/internal/protocol"
)

type capabilityListAdapter struct {
	stubServerAdapter
	capabilities []string
}

func (a *capabilityListAdapter) Capabilities() []string { return a.capabilities }

func TestInfoCapabilitiesPreserveFirstOccurrence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		adapter, want []string
	}{
		{"nil adapter", nil, []string{"compose", "exec", "metrics", "events", "dd:request-timeout"}},
		{"overlap", []string{"events", "future", "exec", "future", "Events"}, []string{"compose", "exec", "metrics", "events", "dd:request-timeout", "future", "Events"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, stop := newStubDockerClient(t)
			defer stop()
			s, err := NewServer(minimalConfig(), client, &capabilityListAdapter{capabilities: tc.adapter})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := s.Shutdown(context.Background()); err != nil {
					t.Error(err)
				}
			}()
			response := httptest.NewRecorder()
			s.httpServer.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://localhost/_portwing/info", nil))
			if response.Code != http.StatusOK {
				t.Fatalf("HTTP%d: %s", response.Code, response.Body)
			}
			var body struct {
				Capabilities []string `json:"capabilities"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(body.Capabilities, tc.want) {
				t.Fatalf("capabilities=%v, want%v", body.Capabilities, tc.want)
			}
		})
	}
}

// The Drydock dd:ack list is StandardCapabilities merged with the adapter's own
// capabilities; /_portwing/info must be built from exactly the same inputs.
func TestInfoCapabilitiesMatchDrydockAckComposition(t *testing.T) {
	t.Parallel()
	client, stop := newStubDockerClient(t)
	defer stop()
	dd := drydock.NewAdapter(client, "test-agent", drydock.AgentInfo{})
	s, err := NewServer(minimalConfig(), client, dd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	response := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://localhost/_portwing/info", nil))
	var body struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	want := protocol.MergeCapabilities(protocol.StandardCapabilities(), dd.Capabilities())
	if !slices.Equal(body.Capabilities, want) {
		t.Fatalf("info capabilities=%v, want %v", body.Capabilities, want)
	}
	if !slices.Contains(body.Capabilities, protocol.CapEventReplay) {
		t.Fatalf("info capabilities=%v missing %q", body.Capabilities, protocol.CapEventReplay)
	}
}

type eventForwardingAdapter struct {
	stubServerAdapter
	mu      sync.Mutex
	events  []docker.DockerEvent
	senders []adapter.MessageSender
	got     chan struct{}
}

func (a *eventForwardingAdapter) OnDockerEvent(_ context.Context, sender adapter.MessageSender, ev docker.DockerEvent) {
	a.mu.Lock()
	a.events = append(a.events, ev)
	a.senders = append(a.senders, sender)
	a.mu.Unlock()
	a.got <- struct{}{}
}

func TestForwardContainerEventsStandardMode(t *testing.T) {
	t.Parallel()

	fw := &eventForwardingAdapter{got: make(chan struct{}, 4)}
	ch := make(chan docker.DockerEvent, 4)
	var subscribes atomic.Int32
	s := &Server{adapter: fw, eventSubscribe: func(context.Context) (<-chan docker.DockerEvent, error) {
		subscribes.Add(1)
		return ch, nil
	}}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.forwardContainerEvents(ctx)
	}()

	ch <- docker.DockerEvent{Action: "die"}
	ch <- docker.DockerEvent{Action: "stop"}
	for range 2 {
		select {
		case <-fw.got:
		case <-time.After(time.Second):
			t.Fatal("event not forwarded to adapter")
		}
	}
	fw.mu.Lock()
	if len(fw.events) != 2 || fw.events[0].Action != "die" || fw.events[1].Action != "stop" {
		t.Errorf("events = %+v, want die then stop", fw.events)
	}
	for _, sender := range fw.senders {
		if sender != nil {
			t.Errorf("standard mode passed sender %v, want nil", sender)
		}
	}
	fw.mu.Unlock()

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("forwardContainerEvents did not stop on cancel")
	}
	if subscribes.Load() != 1 {
		t.Fatalf("subscribed %d times, want 1", subscribes.Load())
	}
}

// A generic-style adapter doesn't forward events, but the counter still moves
// from agent start with no SSE client connected. Not parallel: the counters are
// process-wide.
func TestForwardContainerEventsCountsWithoutForwardingAdapter(t *testing.T) {
	before := serverEventCount(t, "die")
	ch := make(chan docker.DockerEvent, 2)
	s := &Server{adapter: &stubServerAdapter{}, eventSubscribe: func(context.Context) (<-chan docker.DockerEvent, error) {
		return ch, nil
	}}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.forwardContainerEvents(ctx)
	}()

	ch <- docker.DockerEvent{Action: "die"}
	deadline := time.After(2 * time.Second)
	for serverEventCount(t, "die") == before {
		select {
		case <-deadline:
			t.Fatal("die counter did not move without a forwarding adapter")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("forwardContainerEvents did not stop on cancel")
	}
	if got := serverEventCount(t, "die") - before; got != 1 {
		t.Fatalf("die counter moved by %d, want exactly 1", got)
	}
}

// The generic adapter's SSE fan-out rides the one process-wide subscription:
// one Docker subscribe, one counter increment, and the connected client still
// sees the event. Not parallel: the counters are process-wide.
func TestForwardContainerEventsFeedsGenericSSEFromSingleSubscription(t *testing.T) {
	before := serverEventCount(t, "die")
	ga := generic.New(nil, "test-agent")
	mux := http.NewServeMux()
	ga.RegisterRoutes(mux, func(h http.HandlerFunc) http.Handler { return h }, nil)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	ch := make(chan docker.DockerEvent, 1)
	var subscribes atomic.Int32
	s := &Server{adapter: ga, eventSubscribe: func(context.Context) (<-chan docker.DockerEvent, error) {
		subscribes.Add(1)
		return ch, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.forwardContainerEvents(ctx)
	}()

	// Publish drops events while no client is registered, and the response
	// headers arrive before registration, so retry until a frame shows up.
	lines := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "data: ") {
				lines <- sc.Text()
				return
			}
		}
	}()
	var line string
	sent := 0
	for deadline := time.Now().Add(3 * time.Second); line == "" && time.Now().Before(deadline); {
		select {
		case ch <- docker.DockerEvent{Type: "container", Action: "die", Actor: docker.Actor{ID: "abc", Attributes: map[string]string{"name": "web"}}}:
			sent++
		default:
		}
		select {
		case line = <-lines:
		case <-time.After(20 * time.Millisecond):
		}
	}
	if line == "" {
		t.Fatal("SSE client never received the forwarded event")
	}
	if !strings.Contains(line, `"containerId":"abc"`) {
		t.Fatalf("SSE frame = %s, want containerId abc", line)
	}

	cancel()
	<-done
	if got := subscribes.Load(); got != 1 {
		t.Fatalf("Docker subscribed %d times, want 1", got)
	}
	// Each event is counted once, by the shared stream, not again by the
	// SSE fan-out.
	if got := int(serverEventCount(t, "die") - before); got < 1 || got > sent {
		t.Fatalf("die counter moved by %d for %d event(s) sent, want each counted once", got, sent)
	}
}

func TestForwardContainerEventsWithoutDockerClientReturns(t *testing.T) {
	t.Parallel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&Server{adapter: &stubServerAdapter{}}).forwardContainerEvents(context.Background())
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("forwardContainerEvents blocked with no Docker client and no subscriber")
	}
}

func serverEventCount(t *testing.T, event string) uint64 {
	t.Helper()
	var b strings.Builder
	metrics.NewRegistry().WritePrometheus(&b, metrics.EscapeLabelValue)
	prefix := `portwing_container_events_total{event="` + event + `"} `
	for _, line := range strings.Split(b.String(), "\n") {
		if rest, ok := strings.CutPrefix(line, prefix); ok {
			n, err := strconv.ParseUint(rest, 10, 64)
			if err != nil {
				t.Fatalf("parse %q: %v", line, err)
			}
			return n
		}
	}
	t.Fatalf("no %s series in metrics output", event)
	return 0
}

func TestForwardContainerEventsDefaultsToDockerEventStream(t *testing.T) {
	t.Parallel()

	fw := &eventForwardingAdapter{got: make(chan struct{}, 4)}
	s := &Server{
		adapter:      fw,
		dockerClient: fakeEventDaemon(t, `{"Type":"container","Action":"die","Actor":{"ID":"abc","Attributes":{"name":"web"}}}`),
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.forwardContainerEvents(ctx)
	}()

	select {
	case <-fw.got:
	case <-time.After(2 * time.Second):
		t.Fatal("event from the default Docker event stream not forwarded")
	}
	fw.mu.Lock()
	if len(fw.events) != 1 || fw.events[0].Action != "die" || fw.events[0].Actor.ID != "abc" {
		t.Errorf("events = %+v, want one die for abc", fw.events)
	}
	fw.mu.Unlock()

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("forwardContainerEvents did not stop on cancel")
	}
}

// fakeEventDaemon serves one Docker event on /events over a unix socket, then
// holds the stream open until the test ends.
func fakeEventDaemon(t *testing.T, eventJSON string) *docker.Client {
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
	release := make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, eventJSON+"\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		close(release)
		_ = srv.Close()
	})
	client, err := docker.NewClient(sock, 5)
	if err != nil {
		t.Fatal(err)
	}
	return client
}
