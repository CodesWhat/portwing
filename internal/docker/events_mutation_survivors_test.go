// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// The dedupe set holds seenEventKeys keys. One more evicts the oldest, and not
// before: a set that evicts at the limit holds one key fewer than it promises,
// so the oldest event at the boundary is delivered twice.
func TestRememberKeyHoldsExactlySeenEventKeys(t *testing.T) {
	t.Parallel()

	es := &EventStream{}
	for i := 0; i < seenEventKeys; i++ {
		if es.rememberKey(fmt.Sprintf("k%d", i)) {
			t.Fatalf("key %d reported as seen on first sight", i)
		}
	}
	if !es.rememberKey("k0") {
		t.Fatalf("oldest key forgotten with the set at its limit of %d", seenEventKeys)
	}
	if es.rememberKey(fmt.Sprintf("k%d", seenEventKeys)) {
		t.Fatal("a new key reported as seen")
	}
	if es.rememberKey("k0") {
		t.Fatal("oldest key still held one past the limit")
	}
}

// An event stamped at the instant the reconnect was requested is not older than
// the request, so it is live, not replayed.
func TestEventStreamEventAtRequestInstantIsNotReplayed(t *testing.T) {
	t.Parallel()

	t0 := time.Unix(1_700_000_000, 123_456_789)
	reconnectAt := t0.Add(10 * time.Second)
	a := DockerEvent{Type: "container", Action: "die", Actor: Actor{ID: "web"}, Time: t0.Unix(), TimeNano: t0.UnixNano()}
	edge := DockerEvent{Type: "container", Action: "die", Actor: Actor{ID: "db"}, Time: reconnectAt.Unix(), TimeNano: reconnectAt.UnixNano()}

	d := &sinceDaemon{first: []DockerEvent{a}, later: []DockerEvent{edge}}
	srv := httptest.NewServer(http.HandlerFunc(d.handler))
	defer srv.Close()

	var mu sync.Mutex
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
			mu.Lock()
			defer mu.Unlock()
			calls++
			if calls == 1 {
				return t0.Add(-time.Second)
			}
			return reconnectAt
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ch, err := es.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := receive(t, ch); got.Actor.ID != "web" {
		t.Fatalf("first event = %+v, want web", got)
	}
	got := receive(t, ch)
	if got.Actor.ID != "db" || got.Replayed {
		t.Fatalf("event at the request instant = %+v, want db and not replayed", got)
	}
}

// A rooted directory path still creates its components: the empty component
// before the leading separator is skipped, not the end of the walk.
func TestMkdirRootedNoSymlinksSkipsEmptyLeadingComponent(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	if err := mkdirRootedNoSymlinks(root, string(filepath.Separator)+filepath.Join("a", "b")); err != nil {
		t.Fatalf("mkdirRootedNoSymlinks: %v", err)
	}
	if info, err := os.Stat(filepath.Join(dir, "a", "b")); err != nil || !info.IsDir() {
		t.Fatalf("a/b not created below the root: %v", err)
	}
}
