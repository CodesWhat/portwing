// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"
)

func TestFormatEventsSince(t *testing.T) {
	t.Parallel()
	tests := []struct {
		nano int64
		want string
	}{
		{1_700_000_000_123_456_789, "1700000000.123456789"},
		{1_700_000_000_000_000_001, "1700000000.000000001"},
		{5_000_000_000, "5.000000000"},
	}
	for _, tt := range tests {
		if got := FormatEventsSince(tt.nano); got != tt.want {
			t.Errorf("FormatEventsSince(%d) = %q, want %q", tt.nano, got, tt.want)
		}
	}
}

func TestDockerEventDedupeKey(t *testing.T) {
	t.Parallel()

	// 2^53+1 is the first integer a float64 cannot hold.
	const past53 = 9_007_199_254_740_993
	ev := DockerEvent{Action: "die", Actor: Actor{ID: "abc"}, TimeNano: past53}
	if got, want := ev.DedupeKey(), "abc:9007199254740993:die"; got != want {
		t.Fatalf("DedupeKey = %q, want %q", got, want)
	}

	// The key is exact after a JSON round trip: the decoder keeps int64s whole.
	var decoded DockerEvent
	if err := json.Unmarshal([]byte(`{"Action":"die","Actor":{"ID":"abc"},"timeNano":9007199254740993}`), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.TimeNano != past53 || decoded.DedupeKey() != "abc:9007199254740993:die" {
		t.Fatalf("decoded = %+v key %q", decoded, decoded.DedupeKey())
	}

	legacy := DockerEvent{Status: "die", ID: "old", Time: 5}
	if got, want := legacy.DedupeKey(), "old:5000000000:die"; got != want {
		t.Fatalf("legacy DedupeKey = %q, want %q", got, want)
	}
}

// sinceDaemon serves /events: the first request streams the events in first
// and ends (a socket drop); later requests record their query, stream the
// events in later, and stay open.
type sinceDaemon struct {
	mu      sync.Mutex
	queries []string
	first   []DockerEvent
	later   []DockerEvent
}

func (d *sinceDaemon) handler(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	d.queries = append(d.queries, r.URL.RawQuery)
	n := len(d.queries)
	d.mu.Unlock()

	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	events := d.first
	if n > 1 {
		events = d.later
	}
	for _, ev := range events {
		_ = enc.Encode(ev)
	}
	w.(http.Flusher).Flush()
	if n > 1 {
		<-r.Context().Done()
	}
}

func (d *sinceDaemon) requestQueries() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.queries...)
}

func receive(t *testing.T, ch <-chan DockerEvent) DockerEvent {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("event channel closed")
		}
		return ev
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for an event")
	}
	return DockerEvent{}
}

// A 10 s socket drop: the reconnect asks for events since the last one it
// processed, the daemon's re-send of that boundary event is dropped, the event
// from the outage arrives flagged replayed, and a live one after it does not.
func TestEventStreamBackfillsSinceAfterSocketDrop(t *testing.T) {
	t.Parallel()

	t0 := time.Unix(1_700_000_000, 123_456_789)
	a := DockerEvent{Type: "container", Action: "die", Actor: Actor{ID: "web"}, Time: t0.Unix(), TimeNano: t0.UnixNano()}
	b := DockerEvent{Type: "container", Action: "die", Actor: Actor{ID: "db"}, Time: t0.Add(4 * time.Second).Unix(), TimeNano: t0.Add(4 * time.Second).UnixNano()}
	live := DockerEvent{Type: "container", Action: "start", Actor: Actor{ID: "web"}, Time: t0.Add(11 * time.Second).Unix(), TimeNano: t0.Add(11 * time.Second).UnixNano()}

	d := &sinceDaemon{first: []DockerEvent{a}, later: []DockerEvent{a, b, live}}
	srv := httptest.NewServer(http.HandlerFunc(d.handler))
	defer srv.Close()

	// The clock reads t0+10s on the reconnect, so b (t0+4s) predates the request
	// and live (t0+11s) postdates it.
	var clockMu sync.Mutex
	calls := 0
	es := &EventStream{
		client:       newTestClient(srv),
		initialDelay: time.Millisecond,
		maxDelay:     time.Millisecond,
		after: func(time.Duration) <-chan time.Time {
			ch := make(chan time.Time, 1)
			ch <- time.Time{}
			return ch
		},
		now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			calls++
			if calls == 1 {
				return t0.Add(-time.Second)
			}
			return t0.Add(10 * time.Second)
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ch, err := es.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}

	got := receive(t, ch)
	if got.Actor.ID != "web" || got.Replayed {
		t.Fatalf("first event = %+v, want live die for web", got)
	}
	got = receive(t, ch)
	if got.Actor.ID != "db" || !got.Replayed {
		t.Fatalf("second event = %+v, want replayed die for db (a was re-sent and must be dropped)", got)
	}
	got = receive(t, ch)
	if got.Action != "start" || got.Replayed {
		t.Fatalf("third event = %+v, want live start", got)
	}

	queries := d.requestQueries()
	if len(queries) < 2 {
		t.Fatalf("queries = %v, want a reconnect", queries)
	}
	assertEventsQuery(t, queries[0], "")
	assertEventsQuery(t, queries[1], "1700000000.123456789")
}

// With no event seen yet, the reconnect still backfills from when the stream
// last connected, not from the epoch.
func TestEventStreamBackfillWithoutPriorEventUsesConnectTime(t *testing.T) {
	t.Parallel()

	t0 := time.Unix(1_700_000_000, 5)
	d := &sinceDaemon{}
	srv := httptest.NewServer(http.HandlerFunc(d.handler))
	defer srv.Close()

	es := &EventStream{
		client:       newTestClient(srv),
		initialDelay: time.Millisecond,
		maxDelay:     time.Millisecond,
		after: func(time.Duration) <-chan time.Time {
			ch := make(chan time.Time, 1)
			ch <- time.Time{}
			return ch
		},
		now: func() time.Time { return t0 },
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := es.Subscribe(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(d.requestQueries()) < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	queries := d.requestQueries()
	if len(queries) < 2 {
		t.Fatalf("queries = %v, want a reconnect", queries)
	}
	assertEventsQuery(t, queries[1], "1700000000.000000005")
}

func TestEventStreamRememberKeyBounds(t *testing.T) {
	t.Parallel()
	es := &EventStream{}
	if es.rememberKey("k0") {
		t.Fatal("first sighting reported as a duplicate")
	}
	if !es.rememberKey("k0") {
		t.Fatal("repeat not reported as a duplicate")
	}
	for i := 1; i <= seenEventKeys; i++ {
		es.rememberKey("k" + string(rune('a'+i%26)) + time.Duration(i).String())
	}
	if len(es.seen) > seenEventKeys {
		t.Fatalf("seen set holds %d keys, bound is %d", len(es.seen), seenEventKeys)
	}
	if es.rememberKey("k0") {
		t.Fatal("oldest key should have been evicted")
	}
}

// assertEventsQuery checks the /events query asks for container events through
// the filters parameter (the Engine API has no type parameter) and carries
// since only when one is expected.
func assertEventsQuery(t *testing.T, raw, wantSince string) {
	t.Helper()
	q, err := url.ParseQuery(raw)
	if err != nil {
		t.Fatalf("parse query %q: %v", raw, err)
	}
	if q.Has("type") {
		t.Errorf("query %q has a type parameter the Engine API ignores", raw)
	}
	var filters map[string][]string
	if err := json.Unmarshal([]byte(q.Get("filters")), &filters); err != nil {
		t.Fatalf("filters in %q: %v", raw, err)
	}
	if got := filters["type"]; len(got) != 1 || got[0] != "container" {
		t.Errorf("filters = %v, want type container", filters)
	}
	if got := q.Get("since"); got != wantSince {
		t.Errorf("since = %q, want %q", got, wantSince)
	}
}

// A daemon or proxy that ignores the type filter still streams network and
// volume events; only container events (and untyped ones from older daemons)
// reach a subscriber, though create and destroy are allowlisted actions.
func TestEventStreamDropsNonContainerEvents(t *testing.T) {
	t.Parallel()

	d := &sinceDaemon{first: []DockerEvent{
		{Type: "network", Action: "create", Actor: Actor{ID: "net1"}},
		{Type: "volume", Action: "destroy", Actor: Actor{ID: "vol1"}},
		{Type: "container", Action: "create", Actor: Actor{ID: "c1"}},
		{Action: "start", Actor: Actor{ID: "c2"}},
	}}
	srv := httptest.NewServer(http.HandlerFunc(d.handler))
	defer srv.Close()

	es := &EventStream{
		client:       newTestClient(srv),
		initialDelay: time.Hour,
		maxDelay:     time.Hour,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ch, err := es.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := receive(t, ch); got.Actor.ID != "c1" {
		t.Fatalf("first event = %+v, want c1", got)
	}
	if got := receive(t, ch); got.Actor.ID != "c2" {
		t.Fatalf("second event = %+v, want c2", got)
	}
}
