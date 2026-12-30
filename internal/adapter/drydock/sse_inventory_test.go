// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/codeswhat/portwing/internal/adapter"
)

type inventoryStreamWriter struct {
	ctx         context.Context
	header      http.Header
	writes      chan string
	failFlushOn string
	last        string
}

func (w *inventoryStreamWriter) Header() http.Header { return w.header }
func (w *inventoryStreamWriter) WriteHeader(int)     {}
func (w *inventoryStreamWriter) Flush()              {}

func (w *inventoryStreamWriter) Write(p []byte) (int, error) {
	w.last = string(p)
	select {
	case w.writes <- w.last:
		return len(p), nil
	case <-w.ctx.Done():
		return 0, w.ctx.Err()
	}
}

func (w *inventoryStreamWriter) FlushError() error {
	if w.failFlushOn != "" && strings.Contains(w.last, w.failFlushOn) {
		return errors.New("client disconnected during flush")
	}
	return nil
}

type inventorySSEEvent struct {
	Data struct {
		ID         string
		Name       string
		Status     string
		Containers []drydockContainer
	}
}

func (w *inventoryStreamWriter) next(t *testing.T, wantType string) inventorySSEEvent {
	t.Helper()
	select {
	case raw := <-w.writes:
		var event inventorySSEEvent
		var envelope struct {
			Type string
			Data json.RawMessage
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(raw, "data: ")), &envelope); err != nil {
			t.Fatalf("invalid SSE frame: %q: %v", raw, err)
		}
		if envelope.Type != wantType {
			t.Fatalf("frame type = %s, want %s", envelope.Type, wantType)
		}
		if wantType != "dd:ack" {
			if err := json.Unmarshal(envelope.Data, &event.Data); err != nil {
				t.Fatalf("invalid %s payload: %v", wantType, err)
			}
		}
		return event
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", wantType)
		return inventorySSEEvent{}
	}
}

func startInventoryStream(t *testing.T, b *SSEBroadcaster, failFlushOn string) (*inventoryStreamWriter, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	w := &inventoryStreamWriter{ctx: ctx, header: make(http.Header), writes: make(chan string), failFlushOn: failFlushOn}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil))
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	w.next(t, "dd:ack")
	w.next(t, "dd:watcher-snapshot")
	return w, done
}

type sseInventory struct {
	current atomic.Pointer[[]adapter.Container]
}

func (p *sseInventory) GetContainers() []adapter.Container {
	return *p.current.Load()
}

func inventoryFixtures(n int, status string) []adapter.Container {
	containers := make([]adapter.Container, n)
	for i := range containers {
		containers[i] = adapter.Container{ID: fmt.Sprintf("c%03d", i), Name: fmt.Sprintf("name-%03d", i), Status: status}
	}
	return containers
}

func TestSSEInventoryBurstRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before, after := inventoryFixtures(300, "exited"), inventoryFixtures(300, "running")
		inventory := &sseInventory{}
		inventory.current.Store(&before)
		b := NewSSEBroadcaster(inventory, "", AgentInfo{})
		slow, _ := startInventoryStream(t, b, "")
		fast, _ := startInventoryStream(t, b, "")

		inventory.current.Store(&after)
		for i, c := range after {
			b.BroadcastContainerUpdated(c)
			got := fast.next(t, "dd:container-updated")
			if got.Data.ID != c.ID || got.Data.Status != c.Status {
				t.Fatalf("healthy client update %d = %+v", i, got.Data)
			}
			if i == 0 {
				synctest.Wait() // the slow writer is now blocked on its first update
			}
		}
		b.BroadcastWatcherSnapshot()
		fast.next(t, "dd:watcher-snapshot")

		for _, want := range after[:65] { // one in flight, then the 64 buffered frames
			if got := slow.next(t, "dd:container-updated"); got.Data.ID != want.ID {
				t.Fatalf("queued update ID = %q, want %q", got.Data.ID, want.ID)
			}
		}
		snapshot := slow.next(t, "dd:watcher-snapshot").Data.Containers
		if len(snapshot) != len(after) {
			t.Fatalf("recovery snapshot has %d containers, want %d", len(snapshot), len(after))
		}
		for i, c := range snapshot {
			if c.ID != after[i].ID || c.Status != after[i].Status {
				t.Fatalf("recovery snapshot entry %d = %+v", i, c)
			}
		}
		b.BroadcastContainerAdded(adapter.Container{ID: "after-resync"})
		if got := slow.next(t, "dd:container-added"); got.Data.ID != "after-resync" {
			t.Fatalf("first frame after recovery = %+v", got.Data)
		}
	})
}

func TestSSEInventoryBurstEmptyAfterRemovals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := inventoryFixtures(300, "running")
		inventory := &sseInventory{}
		inventory.current.Store(&before)
		b := NewSSEBroadcaster(inventory, "", AgentInfo{})
		slow, _ := startInventoryStream(t, b, "")
		inventory.current.Store(new([]adapter.Container))
		for i, c := range before {
			b.BroadcastContainerRemoved(c.ID, c.Name)
			if i == 0 {
				synctest.Wait()
			}
		}
		b.BroadcastWatcherSnapshot()

		// Drydock ignores an empty snapshot, so it needs every explicit removal.
		for _, c := range before {
			got := slow.next(t, "dd:container-removed")
			if got.Data.ID != c.ID || got.Data.Name != c.Name {
				t.Fatalf("removal = %+v, want %s/%s", got.Data, c.ID, c.Name)
			}
		}
		snapshot := slow.next(t, "dd:watcher-snapshot").Data.Containers
		if snapshot == nil || len(snapshot) != 0 {
			t.Fatalf("recovery snapshot = %v, want []", snapshot)
		}
	})
}

type gatedSSEInventory struct {
	sseInventory
	calls   atomic.Int32
	reading chan struct{}
	resume  chan struct{}
}

func (p *gatedSSEInventory) GetContainers() []adapter.Container {
	containers := p.sseInventory.GetContainers()
	if p.calls.Add(1) == 3 {
		close(p.reading)
		<-p.resume
	}
	return containers
}

func fillStalledInventoryStream(t *testing.T, b *SSEBroadcaster) {
	t.Helper()
	b.BroadcastContainerAdded(adapter.Container{ID: "in-flight"})
	synctest.Wait()
	for range 64 {
		b.BroadcastContainerAdded(adapter.Container{ID: "queued"})
	}
}

func drainStalledInventoryStream(t *testing.T, slow *inventoryStreamWriter) {
	t.Helper()
	for range 65 {
		slow.next(t, "dd:container-added")
	}
}

func TestSSEInventoryResyncAfterQueueRefills(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inventory := &gatedSSEInventory{reading: make(chan struct{}), resume: make(chan struct{})}
		inventory.current.Store(new([]adapter.Container))
		b := NewSSEBroadcaster(inventory, "", AgentInfo{})
		slow, _ := startInventoryStream(t, b, "")
		resume := sync.OnceFunc(func() { close(inventory.resume) })
		t.Cleanup(resume)

		fillStalledInventoryStream(t, b)
		b.BroadcastContainerRemoved("returned", "app")
		b.BroadcastContainerRemoved("gone", "db")
		drainStalledInventoryStream(t, slow)
		select {
		case <-inventory.reading:
		case <-time.After(time.Second):
			t.Fatal("recovery did not start reading inventory")
		}
		returned := adapter.Container{ID: "returned", Status: "running"}
		inventory.current.Store(&[]adapter.Container{returned})
		b.BroadcastContainerUpdated(returned)
		resume()

		slow.next(t, "dd:container-updated")
		if got := slow.next(t, "dd:container-removed"); got.Data.ID != "gone" {
			t.Fatalf("recovery removed %q, want only gone", got.Data.ID)
		}
		snapshot := slow.next(t, "dd:watcher-snapshot").Data.Containers
		if len(snapshot) != 1 || snapshot[0].ID != returned.ID {
			t.Fatalf("recovery snapshot = %+v, want returned container", snapshot)
		}
	})
}

// Gate the warning after the broadcast has observed the full queue and before
// it records the drop. The reader can drain all 64 frames in that interval.
type dropGateHandler struct {
	slog.Handler
	dropped chan struct{}
	resume  chan struct{}
}

func (h dropGateHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "SSE client buffer full, will resync inventory" {
		close(h.dropped)
		<-h.resume
	}
	return h.Handler.Handle(ctx, r)
}

func TestSSEInventoryDropRacesWithDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		previous := slog.Default()
		gate := dropGateHandler{
			Handler: slog.NewTextHandler(io.Discard, nil),
			dropped: make(chan struct{}),
			resume:  make(chan struct{}),
		}
		slog.SetDefault(slog.New(gate))
		t.Cleanup(func() { slog.SetDefault(previous) })
		b := NewSSEBroadcaster(fakeContainerProvider{}, "", AgentInfo{})
		slow, _ := startInventoryStream(t, b, "")
		fillStalledInventoryStream(t, b)

		done := make(chan struct{})
		go func() {
			defer close(done)
			b.BroadcastContainerUpdated(adapter.Container{ID: "dropped"})
		}()
		defer func() {
			close(gate.resume)
			<-done
		}()
		select {
		case <-gate.dropped:
		case <-time.After(time.Second):
			t.Fatal("broadcast did not reach the full queue")
		}
		drainStalledInventoryStream(t, slow)
		gate.resume <- struct{}{}
		slow.next(t, "dd:watcher-snapshot")
	})
}

func TestSSEInventoryRemovalLimitClosesSlowClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewSSEBroadcaster(fakeContainerProvider{}, "", AgentInfo{})
		slow, done := startInventoryStream(t, b, "")
		fillStalledInventoryStream(t, b)
		for i := range 511 {
			b.BroadcastContainerRemoved(fmt.Sprintf("c%d", i), "")
		}
		b.mu.RLock()
		connected := len(b.clients)
		b.mu.RUnlock()
		if connected != 1 {
			t.Fatalf("client closed before reaching missed removal limit")
		}
		b.BroadcastContainerRemoved("last", "")
		drainStalledInventoryStream(t, slow)
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("client remained connected after 512 missed removals")
		}
	})
}

func TestSSEInventoryFullQueueStillEvictsForSequencedEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewSSEBroadcaster(fakeContainerProvider{}, "", AgentInfo{})
		slow, done := startInventoryStream(t, b, "")
		fillStalledInventoryStream(t, b)
		b.broadcastFrame([]byte(`{"type":"dd:container-event"}`), 1)
		drainStalledInventoryStream(t, slow)
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("client remained connected after dropping a sequenced event")
		}
	})
}

func TestSSEInventoryDisconnectDuringResync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewSSEBroadcaster(fakeContainerProvider{}, "", AgentInfo{})
		slow, done := startInventoryStream(t, b, "failed-removal")
		fillStalledInventoryStream(t, b)
		b.BroadcastContainerRemoved("failed-removal", "")
		drainStalledInventoryStream(t, slow)
		slow.next(t, "dd:container-removed")
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("handler kept writing after a resync flush failed")
		}
		b.mu.RLock()
		defer b.mu.RUnlock()
		if len(b.clients) != 0 {
			t.Fatal("client stayed registered after a resync flush failed")
		}
	})
}
