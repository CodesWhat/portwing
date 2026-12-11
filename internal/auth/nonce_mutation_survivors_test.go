// SPDX-License-Identifier: MIT

package auth

import (
	"bytes"
	"container/list"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"
)

// captureSlog routes the default logger into a buffer for the test and returns
// the buffer's contents on demand. Tests that call it must not be parallel.
func captureSlog(t *testing.T) func() string {
	t.Helper()
	var mu sync.Mutex
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{mu: &mu, buf: &buf}, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// With no elapsed hook the front entry's age is now.Sub(seen). A front entry at
// exactly the TTL is still unexpired, so a full cache refuses without scanning,
// even when an entry behind it (after a backward wall step) is expired. One
// nanosecond past the TTL the front is expired and the scan reclaims space.
func TestNonceLRU_FrontUnexpiredBoundaryWithoutElapsedHook(t *testing.T) {
	t.Parallel()
	const ttl = 120 * time.Second
	for _, tc := range []struct {
		name      string
		offset    time.Duration // now - front.seen
		wantAdmit bool
	}{
		{"one ns before ttl", ttl - time.Nanosecond, false},
		{"exactly ttl", ttl, false},
		{"one ns past ttl", ttl + time.Nanosecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lru := NewNonceLRU(2, 60)
			t.Cleanup(lru.Close)
			base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
			cur := base
			lru.now = func() time.Time { return cur }
			if err := lru.Add("k", "front"); err != nil {
				t.Fatal(err)
			}
			// A backward wall step: "behind" was recorded earlier on the wall
			// clock than "front", so it expires first.
			cur = base.Add(-time.Hour)
			if err := lru.Add("k", "behind"); err != nil {
				t.Fatal(err)
			}
			cur = base.Add(tc.offset)
			err := lru.Add("k", "new")
			if tc.wantAdmit {
				if err != nil || !lru.Seen("new") {
					t.Fatalf("Add past ttl = %v, want admitted", err)
				}
				return
			}
			if !errors.Is(err, ErrNonceCapacity) {
				t.Fatalf("Add = %v, want ErrNonceCapacity", err)
			}
			if !lru.Seen("behind") {
				t.Fatal("scan ran although the front entry was still within the ttl")
			}
		})
	}
}

// Without an elapsed hook an entry is expired only when now.Sub(seen) is above
// the TTL on a clock that carries a monotonic reading, as time.Now() does. An
// entry exactly at the TTL stays; one nanosecond past leaves.
func TestNonceLRU_ExpiryBoundaryMonotonicReadings(t *testing.T) {
	t.Parallel()
	const ttl = 120 * time.Second
	for _, tc := range []struct {
		name        string
		age         time.Duration
		wantExpired bool
	}{
		{"one ns before ttl", ttl - time.Nanosecond, false},
		{"exactly ttl", ttl, false},
		{"one ns past ttl", ttl + time.Nanosecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lru := NewNonceLRU(1, 60)
			t.Cleanup(lru.Close)
			seen := time.Now()
			if got := lru.expired(seen, seen.Add(tc.age)); got != tc.wantExpired {
				t.Fatalf("expired at age %v = %v, want %v", tc.age, got, tc.wantExpired)
			}
		})
	}
}

// The cleanup ticker for a short TTL is floored at 10 seconds. A 2 s TTL would
// tick every second if it were not, so an entry that is expired on both clocks
// must still be there after 2.5 s of real time.
func TestNonceLRU_CleanupIntervalFlooredAtTenSeconds(t *testing.T) {
	t.Parallel()
	lru := &NonceLRU{
		seen:    map[string]time.Time{},
		maxSize: 10,
		ttl:     2 * time.Second,
		done:    make(chan struct{}),
		now:     func() time.Time { return time.Now().Add(time.Hour) },
	}
	lru.seen["old"] = time.Now().Add(-time.Hour)
	lru.perKey = map[string]*list.List{"k": list.New()}
	lru.perKey["k"].PushBack("old")
	go lru.cleanup()
	t.Cleanup(lru.Close)
	time.Sleep(2500 * time.Millisecond)
	if !lru.Seen("old") {
		t.Fatal("cleanup ticked faster than the 10 s floor")
	}
}

// With an elapsed hook the front entry is unexpired up to and including the
// TTL. Another entry behind it that is expired on both clocks must not be
// reclaimed while the front is within the TTL, because the scan is skipped.
func TestNonceLRU_FrontUnexpiredBoundaryWithElapsedHook(t *testing.T) {
	t.Parallel()
	const ttl = 120 * time.Second
	for _, tc := range []struct {
		name         string
		frontElapsed time.Duration
		wantAdmit    bool
	}{
		{"one ns before ttl", ttl - time.Nanosecond, false},
		{"exactly ttl", ttl, false},
		{"one ns past ttl", ttl + time.Nanosecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lru := NewNonceLRU(2, 60)
			t.Cleanup(lru.Close)
			base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
			cur := base
			lru.now = func() time.Time { return cur }
			if err := lru.Add("k", "front"); err != nil {
				t.Fatal(err)
			}
			cur = base.Add(time.Second)
			if err := lru.Add("k", "behind"); err != nil {
				t.Fatal(err)
			}
			frontSeen := base
			lru.elapsed = func(seen, _ time.Time) time.Duration {
				if seen.Equal(frontSeen) {
					return tc.frontElapsed
				}
				return ttl + time.Hour
			}
			// Wall time is past the TTL for both entries.
			cur = base.Add(ttl + time.Hour)
			err := lru.Add("k", "new")
			if tc.wantAdmit {
				if err != nil || !lru.Seen("new") {
					t.Fatalf("Add past ttl = %v, want admitted", err)
				}
				return
			}
			if !errors.Is(err, ErrNonceCapacity) {
				t.Fatalf("Add = %v, want ErrNonceCapacity", err)
			}
			if !lru.Seen("behind") {
				t.Fatal("scan ran although the front entry was still within the ttl")
			}
		})
	}
}
