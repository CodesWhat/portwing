// SPDX-License-Identifier: MIT

package generic

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/docker"
)

// TestRemoveClientUnknownID exercises the `!ok` early-return in removeClient
// (events.go) — removing a client id that isn't registered (e.g. a duplicate
// disconnect race) must be a no-op rather than panic on close(nil-map-entry).
func TestRemoveClientUnknownID(t *testing.T) {
	t.Parallel()

	b := NewEventBroadcaster()

	// No client with this id was ever registered.
	b.removeClient("does-not-exist")

	b.mu.RLock()
	n := len(b.clients)
	b.mu.RUnlock()
	if n != 0 {
		t.Fatalf("clients map = %d entries, want 0", n)
	}
}

// TestRemoveClientDoubleRemoval exercises the same `!ok` branch via a more
// realistic path: removing the same client twice, as could happen if two
// goroutines race to clean up one disconnect.
func TestRemoveClientDoubleRemoval(t *testing.T) {
	t.Parallel()

	b := NewEventBroadcaster()
	client := &sseClient{id: "dup-client", events: make(chan []byte, 1)}

	b.mu.Lock()
	b.clients[client.id] = client
	b.mu.Unlock()

	b.removeClient(client.id)
	// Second removal must hit the `!ok` branch and return without trying to
	// close an already-closed channel again.
	b.removeClient(client.id)
}

// TestPublishMarshalError exercises the marshal-error branch in Publish: when
// marshalEvent fails, the event is dropped (logged and skipped) instead of
// being broadcast or panicking.
func TestPublishMarshalError(t *testing.T) {
	t.Parallel()

	b := NewEventBroadcaster()
	// marshalEvent is instance-scoped (not a package var), so overriding it
	// here can't race
	// with any other test's broadcaster.
	b.marshalEvent = func(v any) ([]byte, error) {
		return nil, errors.New("stub marshal failure")
	}
	client := &sseClient{id: "c1", events: make(chan []byte, 1)}
	b.mu.Lock()
	b.clients[client.id] = client
	b.mu.Unlock()

	b.Publish(docker.DockerEvent{
		Type:   "container",
		Action: "start",
		Actor:  docker.Actor{ID: "abc123", Attributes: map[string]string{"name": "c"}},
	})

	select {
	case data := <-client.events:
		t.Fatalf("client.events unexpectedly received data: %s", data)
	default:
	}
}

// TestPublishMarshalErrorKeepsPublishing: one event that fails to marshal is
// skipped, and the events behind it are still delivered.
func TestPublishMarshalErrorKeepsPublishing(t *testing.T) {
	t.Parallel()

	b := NewEventBroadcaster()
	calls := 0
	b.marshalEvent = func(v any) ([]byte, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("stub marshal failure")
		}
		return json.Marshal(v)
	}
	client := &sseClient{id: "c1", events: make(chan []byte, 2)}
	b.mu.Lock()
	b.clients[client.id] = client
	b.mu.Unlock()

	for _, id := range []string{"first", "second"} {
		b.Publish(docker.DockerEvent{
			Type:   "container",
			Action: "start",
			Actor:  docker.Actor{ID: id, Attributes: map[string]string{"name": id}},
		})
	}

	select {
	case data := <-client.events:
		if !strings.Contains(string(data), `"second"`) {
			t.Fatalf("delivered %s, want the second event", data)
		}
	default:
		t.Fatal("the event after a marshal failure was never delivered")
	}
}

// TestBroadcastDropsOnFullClientBuffer exercises the `default:` branch in
// broadcast: a client whose buffered channel is already full must have the
// event silently dropped for it rather than block the shared event stream,
// while other, non-full clients still receive the event.
func TestBroadcastDropsOnFullClientBuffer(t *testing.T) {
	t.Parallel()

	b := NewEventBroadcaster()

	full := &sseClient{id: "full", events: make(chan []byte, 1)}
	full.events <- []byte(`{"already":"queued"}`)

	ok := &sseClient{id: "ok", events: make(chan []byte, 1)}

	b.mu.Lock()
	b.clients[full.id] = full
	b.clients[ok.id] = ok
	b.mu.Unlock()

	data := []byte(`{"type":"container"}`)
	b.broadcast(data)

	// full's buffer stays exactly as it was — the new event was dropped, not
	// queued or overwritten.
	select {
	case got := <-full.events:
		if string(got) != `{"already":"queued"}` {
			t.Fatalf("full client buffer = %s, want the original queued event untouched", got)
		}
	default:
		t.Fatal("full client's original queued event is gone")
	}
	select {
	case <-full.events:
		t.Fatal("full client received a second event; broadcast should have dropped it")
	default:
	}

	// ok's buffer received the broadcast normally.
	select {
	case got := <-ok.events:
		if string(got) != string(data) {
			t.Fatalf("ok client got %s, want %s", got, data)
		}
	default:
		t.Fatal("ok client did not receive the broadcast event")
	}
}
