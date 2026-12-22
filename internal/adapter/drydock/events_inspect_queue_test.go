// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
)

// newGatedInspectDaemon serves container inspect. The container "c0" holds its
// answer until the returned release func is called; every other container
// answers at once. "cN" answers exited with exit code N. started counts every
// inspect request that reached the daemon.
func newGatedInspectDaemon(t *testing.T) (client *docker.Client, started *atomic.Int32, release func()) {
	t.Helper()

	listener, err := net.Listen("unix", shortSocketPath(t))
	if err != nil {
		t.Fatalf("listen on unix socket: %v", err)
	}
	started = new(atomic.Int32)
	gate := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }

	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(docker.VersionResponse{Version: "26.0.0", APIVersion: "1.44"})
	})
	mux.HandleFunc("/v1.44/containers/", func(w http.ResponseWriter, r *http.Request) {
		started.Add(1)
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1.44/containers/"), "/json")
		if id == "c0" {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		code, _ := strconv.Atoi(strings.TrimPrefix(id, "c"))
		_ = json.NewEncoder(w).Encode(docker.ContainerInspect{ID: id, Name: "/" + id, State: docker.ContainerState{Status: "exited", ExitCode: code}})
	})

	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		release()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		_ = listener.Close()
	})

	client, err = docker.NewClient(listener.Addr().String(), 5)
	if err != nil {
		t.Fatalf("new docker client: %v", err)
	}
	return client, started, release
}

// recorder collects the entries dispatchEvent hands to after, in call order.
type recorder struct {
	mu      sync.Mutex
	entries []replayEntry
}

func (r *recorder) after(e replayEntry) {
	r.mu.Lock()
	r.entries = append(r.entries, e)
	r.mu.Unlock()
}

func (r *recorder) snapshot() []replayEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]replayEntry(nil), r.entries...)
}

func (r *recorder) waitFor(t *testing.T, n int) []replayEntry {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if got := r.snapshot(); len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("recorded %d events after 15s, want %d", len(r.snapshot()), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (a *Adapter) queuedEvents() int {
	a.pipe.mu.Lock()
	defer a.pipe.mu.Unlock()
	return len(a.pipe.queue)
}

func exitStr(code *int) string {
	if code == nil {
		return "nil"
	}
	return strconv.Itoa(*code)
}

func dieAt(i int) docker.DockerEvent {
	ev := containerEvent("die", fmt.Sprintf("c%d", i), map[string]string{"exitCode": "255"})
	ev.TimeNano += int64(i)
	return ev
}

// A daemon that hangs inspects must back up into the sender, not into memory:
// the queue holds at most maxQueuedEvents, the caller waits for room, and once
// the inspects finish every event is recorded in arrival order.
func TestEventQueueBlocksSenderWhenFull(t *testing.T) {
	t.Parallel()

	client, _, release := newGatedInspectDaemon(t)
	a := NewAdapter(client, "test-agent", AgentInfo{})
	rec := &recorder{}
	total := 10 * maxQueuedEvents

	var maxQueued atomic.Int32
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		for {
			select {
			case <-stopWatch:
				return
			default:
			}
			if n := int32(a.queuedEvents()); n > maxQueued.Load() {
				maxQueued.Store(n)
			}
			time.Sleep(time.Millisecond)
		}
	}()

	sent := new(atomic.Int32)
	sendDone := make(chan struct{})
	go func() {
		defer close(sendDone)
		a.dispatchEvent(context.Background(), dieAt(0), rec.after)
		sent.Add(1)
		for i := 1; i < total; i++ {
			ev := containerEvent("stop", fmt.Sprintf("n%d", i), nil)
			ev.TimeNano += int64(i)
			a.dispatchEvent(context.Background(), ev, rec.after)
			sent.Add(1)
		}
	}()

	select {
	case <-sendDone:
		t.Fatalf("the sender sent all %d events behind a hung inspect without waiting", total)
	case <-time.After(400 * time.Millisecond):
	}
	if got := int(sent.Load()); got > maxQueuedEvents+1 {
		t.Fatalf("%d events accepted behind a hung inspect, want at most %d", got, maxQueuedEvents)
	}

	release()
	select {
	case <-sendDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the sender is still blocked after the inspects were released")
	}
	got := rec.waitFor(t, total)
	close(stopWatch)
	<-watchDone

	if got[0].msg.ContainerID != "c0" || got[0].msg.ExitCode == nil || *got[0].msg.ExitCode != 0 {
		t.Fatalf("first entry = %+v, want c0 with its inspected code 0", got[0].msg)
	}
	for i := 1; i < total; i++ {
		if want := fmt.Sprintf("n%d", i); got[i].msg.ContainerID != want {
			t.Fatalf("entry %d is %q, want %q (events reordered)", i, got[i].msg.ContainerID, want)
		}
	}
	if m := int(maxQueued.Load()); m > maxQueuedEvents {
		t.Fatalf("the queue reached %d events, want at most %d", m, maxQueuedEvents)
	}
}

// A blocked sender wakes when its ctx ends, and its event is kept.
func TestEventQueueBlockedSenderWakesOnContextDone(t *testing.T) {
	t.Parallel()

	client, _, release := newGatedInspectDaemon(t)
	a := NewAdapter(client, "test-agent", AgentInfo{})
	rec := &recorder{}

	a.dispatchEvent(context.Background(), dieAt(0), rec.after)
	for i := 1; i < maxQueuedEvents; i++ {
		ev := containerEvent("stop", fmt.Sprintf("n%d", i), nil)
		ev.TimeNano += int64(i)
		a.dispatchEvent(context.Background(), ev, rec.after)
	}
	if got := a.queuedEvents(); got != maxQueuedEvents {
		t.Fatalf("queue holds %d events, want %d", got, maxQueuedEvents)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ev := containerEvent("stop", "late", nil)
		ev.TimeNano += maxQueuedEvents
		a.dispatchEvent(ctx, ev, rec.after)
	}()
	select {
	case <-done:
		t.Fatal("dispatchEvent returned with the queue full and its ctx live")
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("dispatchEvent is still blocked after its ctx was cancelled")
	}

	release()
	got := rec.waitFor(t, maxQueuedEvents+1)
	if last := got[maxQueuedEvents]; last.msg.ContainerID != "late" {
		t.Fatalf("last entry is %q, want the event whose ctx was cancelled", last.msg.ContainerID)
	}
}

// No die falls back to the spoofable attribute because of how many are queued.
func TestDieBurstInspectsEveryDie(t *testing.T) {
	t.Parallel()

	const dies = 300
	client, _, release := newGatedInspectDaemon(t)
	a := NewAdapter(client, "test-agent", AgentInfo{})
	rec := &recorder{}

	for i := range dies {
		a.dispatchEvent(context.Background(), dieAt(i), rec.after)
	}
	release()

	got := rec.waitFor(t, dies)
	for i, e := range got {
		if want := fmt.Sprintf("c%d", i); e.msg.ContainerID != want {
			t.Fatalf("entry %d is %q, want %q", i, e.msg.ContainerID, want)
		}
		if e.msg.ExitCode == nil || *e.msg.ExitCode != i {
			t.Fatalf("entry %d (%s) exit code = %s, want %d from its inspect, not the attribute", i, e.msg.ContainerID, exitStr(e.msg.ExitCode), i)
		}
	}
}

// The ctx a die arrives with belongs to the tunnel. When the tunnel drops while
// dies are queued, their inspects still run.
func TestDieBurstInspectsSurviveEventContextCancel(t *testing.T) {
	t.Parallel()

	const dies = 40
	client, _, release := newGatedInspectDaemon(t)
	a := NewAdapter(client, "test-agent", AgentInfo{})
	rec := &recorder{}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for i := range dies {
		a.dispatchEvent(ctx, dieAt(i), rec.after)
		if i == dies/2 {
			cancel()
		}
	}
	release()

	got := rec.waitFor(t, dies)
	for i, e := range got {
		if e.msg.ExitCode == nil || *e.msg.ExitCode != i {
			t.Fatalf("entry %d (%s) exit code = %s, want %d from its inspect after the ctx was cancelled", i, e.msg.ContainerID, exitStr(e.msg.ExitCode), i)
		}
	}
}

// Only the dies inside the lookahead window have an inspect running. With the
// head held, the rest of a long queue waits for the head to advance.
func TestDieInspectLookaheadWindow(t *testing.T) {
	t.Parallel()

	const dies = 50
	client, started, release := newGatedInspectDaemon(t)
	a := NewAdapter(client, "test-agent", AgentInfo{})
	rec := &recorder{}

	for i := range dies {
		a.dispatchEvent(context.Background(), dieAt(i), rec.after)
	}
	// Give any inspect that should not have started time to reach the daemon.
	time.Sleep(300 * time.Millisecond)
	if got := int(started.Load()); got > dieInspectConcurrency {
		t.Fatalf("%d inspects started with the head held, want at most %d", got, dieInspectConcurrency)
	}
	if got := len(rec.snapshot()); got != 0 {
		t.Fatalf("%d events recorded with the head held, want 0", got)
	}

	release()
	got := rec.waitFor(t, dies)
	for i, e := range got {
		if e.msg.ExitCode == nil || *e.msg.ExitCode != i {
			t.Fatalf("entry %d exit code = %s, want %d", i, exitStr(e.msg.ExitCode), i)
		}
	}
	if got := int(started.Load()); got != dies {
		t.Fatalf("%d inspects started in all, want %d", got, dies)
	}
}

func TestDrainEventsStopsAdmissionAndWaitsForDispatch(t *testing.T) {
	t.Parallel()
	client, _, release := newGatedInspectDaemon(t)
	defer release()
	a := NewAdapter(client, "test-agent", AgentInfo{})
	rec := &recorder{}
	a.dispatchEvent(t.Context(), dieAt(0), rec.after)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := a.DrainEvents(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("blocked drain returned %v", err)
	}
	a.dispatchEvent(t.Context(), dieAt(1), rec.after)
	release()
	wait, finish := context.WithTimeout(t.Context(), 5*time.Second)
	defer finish()
	if err := a.DrainEvents(wait); err != nil {
		t.Fatal(err)
	}
	if got := rec.snapshot(); len(got) != 1 || got[0].msg.ContainerID != "c0" {
		t.Fatalf("dispatched %v", got)
	}
	if err := NewAdapter(client, "idle", AgentInfo{}).DrainEvents(wait); err != nil {
		t.Fatal(err)
	}
}

func TestDrainEventsWakesBlockedSender(t *testing.T) {
	t.Parallel()
	client, _, release := newGatedInspectDaemon(t)
	defer release()
	a := NewAdapter(client, "test-agent", AgentInfo{})
	rec := &recorder{}
	a.dispatchEvent(t.Context(), dieAt(0), rec.after)
	for i := 1; i < maxQueuedEvents; i++ {
		a.dispatchEvent(t.Context(), containerEvent("stop", fmt.Sprintf("n%d", i), nil), rec.after)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.dispatchEvent(t.Context(), dieAt(maxQueuedEvents), rec.after)
	}()
	waitFor(t, "sender blocked on full queue", func() bool {
		a.pipe.mu.Lock()
		defer a.pipe.mu.Unlock()
		return a.pipe.room != nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := a.DrainEvents(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("blocked drain returned %v", err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("sender still waiting after shutdown")
	}
	release()
	wait, finish := context.WithTimeout(t.Context(), 5*time.Second)
	defer finish()
	if err := a.DrainEvents(wait); err != nil {
		t.Fatal(err)
	}
	if got := len(rec.snapshot()); got != maxQueuedEvents {
		t.Fatalf("delivered %d events, want %d", got, maxQueuedEvents)
	}
}

func TestEventWithoutInspectClient(t *testing.T) {
	t.Parallel()
	a := NewAdapter(nil, "test-agent", AgentInfo{})
	if got := a.inspectedExitCode(t.Context(), dieAt(0)); got != nil {
		t.Fatalf("unexpected exit code %d", *got)
	}
	if _, ok := a.recordEvent(t.Context(), docker.DockerEvent{}); ok {
		t.Fatal("recorded empty event")
	}
}
