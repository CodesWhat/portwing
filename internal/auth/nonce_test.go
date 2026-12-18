// SPDX-License-Identifier: MIT

package auth

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNonceLRU_FreshNonceAccepted(t *testing.T) {
	t.Parallel()
	lru := NewNonceLRU(100, 60)
	if err := lru.Add("k", "abc123"); err != nil {
		t.Error("first Add should succeed")
	}
}

func TestNonceLRU_ReplayDetected(t *testing.T) {
	t.Parallel()
	lru := NewNonceLRU(100, 60)
	_ = lru.Add("k", "abc123")
	if err := lru.Add("k", "abc123"); err == nil {
		t.Error("second Add of same nonce should fail (replay)")
	}
}

func TestNonceLRU_Seen(t *testing.T) {
	t.Parallel()
	lru := NewNonceLRU(100, 60)
	if lru.Seen("xyz") {
		t.Error("Seen should return false for unknown nonce")
	}
	_ = lru.Add("k", "xyz")
	if !lru.Seen("xyz") {
		t.Error("Seen should return true after Add")
	}
}

func TestNonceLRU_DifferentNoncesAccepted(t *testing.T) {
	t.Parallel()
	lru := NewNonceLRU(100, 60)
	for i := 0; i < 10; i++ {
		n := fmt.Sprintf("nonce%04d", i)
		if err := lru.Add("k", n); err != nil {
			t.Errorf("Add(%q) failed on first use", n)
		}
	}
	if lru.Len() != 10 {
		t.Errorf("expected 10 entries, got %d", lru.Len())
	}
}

// fillNonceLRU adds n nonces and fails the test if any is refused.
func fillNonceLRU(t *testing.T, lru *NonceLRU, n int) []string {
	t.Helper()
	added := make([]string, n)
	for i := 0; i < n; i++ {
		added[i] = fmt.Sprintf("n%d", i)
		if err := lru.Add("k", added[i]); err != nil {
			t.Fatalf("Add(%q) refused while filling to %d", added[i], n)
		}
	}
	return added
}

// backdateNonces rewrites the recorded time of every tracked nonce so it is
// older than the TTL, without waiting one out.
func backdateNonces(t *testing.T, lru *NonceLRU) {
	t.Helper()
	lru.mu.Lock()
	defer lru.mu.Unlock()
	stale := time.Now().Add(-2 * lru.ttl)
	for nonce := range lru.seen {
		lru.seen[nonce] = stale
	}
}

// TestNonceLRU_AtCapacityEvictsExpiredThenRecords covers the normal way a
// full cache makes room: everything in it is past its TTL and can no longer
// be replayed, so it is dropped and the new nonce is recorded like any other.
// The point is that it IS recorded — the old code returned true here without
// storing anything, which left that request replayable.
func TestNonceLRU_AtCapacityEvictsExpiredThenRecords(t *testing.T) {
	t.Parallel()
	const capacity = 5
	lru := NewNonceLRU(capacity, 60)
	t.Cleanup(lru.Close)

	fillNonceLRU(t, lru, capacity)
	backdateNonces(t, lru)

	if err := lru.Add("k", "overflow"); err != nil {
		t.Fatal("Add at capacity refused a nonce with only expired entries to evict")
	}
	if !lru.Seen("overflow") {
		t.Fatal("Add succeeded without recording the nonce: the request stays replayable")
	}
	if err := lru.Add("k", "overflow"); err == nil {
		t.Fatal("replay of the nonce accepted at capacity was not refused")
	}
}

// TestNonceLRU_AtCapacityRejectsWhenNothingExpired covers the other branch:
// every tracked nonce is still inside its own replay window, so there is
// nothing safe to evict. Rejecting is the only answer that does not open a
// replay hole at one end or the other.
func TestNonceLRU_AtCapacityRejectsWhenNothingExpired(t *testing.T) {
	t.Parallel()
	const capacity = 5
	lru := NewNonceLRU(capacity, 60)
	t.Cleanup(lru.Close)

	fillNonceLRU(t, lru, capacity)

	if err := lru.Add("k", "overflow"); !errors.Is(err, ErrNonceCapacity) {
		t.Fatalf("Add at capacity = %v, want ErrNonceCapacity", err)
	}
	if lru.Seen("overflow") {
		t.Fatal("rejected nonce was recorded anyway")
	}
	if lru.Len() != capacity {
		t.Fatalf("len = %d after a rejected Add, want %d", lru.Len(), capacity)
	}
}

func TestNonceExpiryRetainsFreshRequests(t *testing.T) {
	t.Parallel()
	lru := NewNonceLRU(3, 60)
	t.Cleanup(lru.Close)
	nonces := fillNonceLRU(t, lru, 3)
	lru.mu.Lock()
	for _, nonce := range nonces[:2] {
		lru.seen[nonce] = time.Now().Add(-2 * lru.ttl)
	}
	lru.mu.Unlock()
	if err := lru.Add("k", "replacement"); err != nil {
		t.Fatalf("expired entries did not free capacity: %v", err)
	}
	if err := lru.Add("k", nonces[2]); !errors.Is(err, ErrNonceReplay) {
		t.Fatalf("fresh request replay = %v", err)
	}
	if lru.Seen(nonces[0]) || lru.Seen(nonces[1]) {
		t.Fatal("expired nonces were retained")
	}
	if err := lru.Add("k", "last-slot"); err != nil {
		t.Fatal(err)
	}
	if err := lru.Add("k", "overflow"); !errors.Is(err, ErrNonceCapacity) {
		t.Fatalf("full cache = %v", err)
	}
}

// TestNonceLRU_ConcurrentAccess exercises concurrent Add/Seen without races.
func TestNonceLRU_ConcurrentAccess(t *testing.T) {
	t.Parallel()
	lru := NewNonceLRU(10000, 60)
	const goroutines = 20
	const perGoroutine = 500

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		g := g
		go func() {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				n := fmt.Sprintf("g%d-n%d", g, i)
				_ = lru.Add("k", n)
				lru.Seen(n)
			}
		}()
	}
	wg.Wait()
}

// TestNonceLRU_ReplayConcurrent verifies replay detection under concurrency:
// exactly one of many concurrent goroutines trying to Add the same nonce wins.
func TestNonceLRU_ReplayConcurrent(t *testing.T) {
	t.Parallel()
	lru := NewNonceLRU(10000, 60)
	const goroutines = 50
	const nonce = "shared-nonce-xyz"

	var wg sync.WaitGroup
	wins := make([]bool, goroutines)
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		i := i
		go func() {
			defer wg.Done()
			wins[i] = lru.Add("k", nonce) == nil
		}()
	}
	wg.Wait()

	count := 0
	for _, w := range wins {
		if w {
			count++
		}
	}
	// Exactly one goroutine should win (first Add succeeds, all subsequent
	// see the nonce already and fail).
	if count != 1 {
		t.Errorf("expected exactly one goroutine to win the nonce Add race, got %d", count)
	}
}

func TestNonceLRU_EvictsOnWallClock(t *testing.T) {
	t.Parallel()
	lru := NewNonceLRU(10, 60)
	t.Cleanup(lru.Close)
	base := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	cur := base
	lru.now = func() time.Time { return cur }

	if err := lru.Add("k", "n1"); err != nil {
		t.Fatal(err)
	}
	// After a backward wall-clock step the signed timestamp can still be valid
	// for up to 2W, so the nonce must survive until then.
	cur = base.Add(-30 * time.Second)
	lru.evictExpired()
	if !lru.Seen("n1") {
		t.Fatal("nonce evicted after a backward wall-clock step")
	}
	cur = base.Add(2*time.Minute - time.Second)
	lru.evictExpired()
	if !lru.Seen("n1") {
		t.Fatal("nonce evicted before 2W elapsed")
	}
	cur = base.Add(2*time.Minute + time.Second)
	lru.evictExpired()
	if lru.Seen("n1") {
		t.Fatal("nonce kept past 2W")
	}
}

func TestNonceLRU_RecordsMonotonicReading(t *testing.T) {
	t.Parallel()
	lru := NewNonceLRU(10, 60)
	t.Cleanup(lru.Close)
	if err := lru.Add("k", "n1"); err != nil {
		t.Fatal(err)
	}
	lru.mu.Lock()
	got := lru.seen["n1"]
	lru.mu.Unlock()
	if !strings.Contains(got.String(), "m=") {
		t.Fatalf("recorded time %q lost its monotonic reading", got)
	}
	lru.now = nil
	if !strings.Contains(lru.clock().String(), "m=") {
		t.Fatal("fallback clock lacks a monotonic reading")
	}
}

// A forward wall step past the TTL must not evict while monotonic elapsed is
// still under it, or a step back would let a valid signature replay.
func TestNonceLRU_ForwardWallStepKeepsNonce(t *testing.T) {
	t.Parallel()
	lru := NewNonceLRU(10, 60)
	t.Cleanup(lru.Close)
	base := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	cur := base
	lru.now = func() time.Time { return cur }
	mono := time.Second
	lru.elapsed = func(_, _ time.Time) time.Duration { return mono }

	if err := lru.Add("k", "n1"); err != nil {
		t.Fatal(err)
	}
	cur = base.Add(time.Hour)
	lru.evictExpired()
	if !lru.Seen("n1") {
		t.Fatal("nonce evicted by a forward wall step with little monotonic elapsed")
	}
	cur = base
	if err := lru.Add("k", "n1"); !errors.Is(err, ErrNonceReplay) {
		t.Fatalf("replay after wall step back = %v", err)
	}
	// Monotonic past the TTL but wall time not: still kept.
	mono = 3 * time.Minute
	lru.evictExpired()
	if !lru.Seen("n1") {
		t.Fatal("nonce evicted on monotonic expiry alone")
	}
	// Both clocks past the TTL: evicted.
	cur = base.Add(time.Hour)
	lru.evictExpired()
	if lru.Seen("n1") {
		t.Fatal("nonce kept after both clocks passed the TTL")
	}
}

func TestNonceLRU_ExpiredOnBothClocksEvicts(t *testing.T) {
	t.Parallel()
	lru := NewNonceLRU(10, 60)
	t.Cleanup(lru.Close)
	if err := lru.Add("k", "n1"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(2*lru.ttl + time.Second)
	lru.mu.Lock()
	lru.evictExpiredLocked(now)
	lru.mu.Unlock()
	if lru.Seen("n1") {
		t.Fatal("nonce past TTL on both clocks was kept")
	}
}

func TestNonceLRU_ExpiryBoundary(t *testing.T) {
	t.Parallel()
	const ttl = 2 * time.Minute
	for _, tc := range []struct {
		name          string
		wall, elapsed time.Duration
		wantExpired   bool
	}{
		{"both at ttl", ttl, ttl, false},
		{"wall at ttl", ttl, ttl + time.Nanosecond, false},
		{"elapsed at ttl", ttl + time.Nanosecond, ttl, false},
		{"both past ttl", ttl + time.Nanosecond, ttl + time.Nanosecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lru := NewNonceLRU(1, 60)
			lru.Close()
			base := time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)
			cur := base
			lru.now = func() time.Time { return cur }
			lru.elapsed = func(_, _ time.Time) time.Duration { return tc.elapsed }
			if err := lru.Add("k", "recorded"); err != nil {
				t.Fatal(err)
			}
			cur = base.Add(tc.wall)
			lru.evictExpired()
			if got := lru.Seen("recorded"); got == tc.wantExpired {
				t.Fatalf("nonce retained = %v, want %v", got, !tc.wantExpired)
			}
			err := lru.Add("k", "replacement")
			if tc.wantExpired {
				if err != nil || !lru.Seen("replacement") {
					t.Fatalf("expired nonce did not free capacity: %v", err)
				}
			} else {
				if !errors.Is(err, ErrNonceCapacity) {
					t.Fatalf("capacity refusal = %v, want ErrNonceCapacity", err)
				}
				if err := lru.Add("k", "recorded"); !errors.Is(err, ErrNonceReplay) {
					t.Fatalf("nonce at expiry boundary became replayable: %v", err)
				}
			}
		})
	}
}

func BenchmarkNonceCapacityRefusal(b *testing.B) {
	for _, size := range []int{100, 10000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			lru := NewNonceLRU(size, 60)
			b.Cleanup(lru.Close)
			for i := range size {
				_ = lru.Add("k", fmt.Sprint(i))
			}
			b.ResetTimer()
			for range b.N {
				_ = lru.Add("k", "overflow")
			}
		})
	}
}

// After a backward wall step, a later nonce can expire before an earlier one.
// Eviction must reclaim it rather than stop at the first unexpired entry. The
// monotonic clock only moves forward: "first" is expired on it but not on the
// wall clock, "second" is expired on both.
func TestNonceLRU_EvictsExpiredBehindUnexpired(t *testing.T) {
	t.Parallel()
	lru := NewNonceLRU(2, 60)
	t.Cleanup(lru.Close)
	base := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	mono0 := time.Date(2026, 11, 3, 6, 0, 0, 0, time.UTC)
	cur, mono := base, mono0
	monoSeen := map[time.Time]time.Time{}
	lru.now = func() time.Time { return cur }
	lru.elapsed = func(seen, _ time.Time) time.Duration { return mono.Sub(monoSeen[seen]) }

	if err := lru.Add("k", "first"); err != nil {
		t.Fatal(err)
	}
	monoSeen[cur] = mono
	cur = base.Add(-10 * time.Minute) // wall clock steps back
	mono = mono0.Add(time.Second)
	if err := lru.Add("k", "second"); err != nil {
		t.Fatal(err)
	}
	monoSeen[cur] = mono
	// Past the TTL for "second" on both clocks, and for "first" on the
	// monotonic clock only; the wall clock has not reached first+ttl.
	cur = base.Add(-10*time.Minute + 3*time.Minute)
	mono = mono0.Add(lru.ttl + 2*time.Second)
	if err := lru.Add("k", "third"); err != nil {
		t.Fatalf("at capacity with an expired entry behind an unexpired one: %v", err)
	}
	if lru.Seen("second") {
		t.Fatal("expired nonce behind an unexpired one was not evicted")
	}
	if !lru.Seen("first") || !lru.Seen("third") {
		t.Fatal("unexpired nonces were evicted")
	}
}

// At capacity with the front entry inside the TTL on the monotonic clock, Add
// refuses after one elapsed call instead of scanning every entry.
func TestNonceLRU_CapacityRefusalSkipsScanWhenFrontUnexpired(t *testing.T) {
	t.Parallel()
	const n = 50
	lru := NewNonceLRU(n, 60)
	t.Cleanup(lru.Close)
	base := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	cur := base
	lru.now = func() time.Time { return cur }
	for i := range n {
		if err := lru.Add("k", fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	lru.elapsed = func(_, _ time.Time) time.Duration {
		calls++
		return time.Second
	}
	cur = base.Add(time.Second)
	if err := lru.Add("k", "overflow"); !errors.Is(err, ErrNonceCapacity) {
		t.Fatalf("Add at capacity = %v, want ErrNonceCapacity", err)
	}
	if calls != 1 {
		t.Fatalf("elapsed called %d times, want 1 (no scan)", calls)
	}
	if lru.Len() != n || lru.Seen("overflow") {
		t.Fatalf("cache changed on refusal: len=%d", lru.Len())
	}
}

// With the front entry expired on the monotonic clock the full scan runs and
// reclaims space; an entry at exactly the TTL is retained and refuses.
func TestNonceLRU_CapacityScanRunsWhenFrontExpiredMonotonic(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		elapsed     time.Duration
		wantScanned bool
	}{
		{"before ttl", 60*time.Second + 1, false},
		{"exactly ttl", 120 * time.Second, false},
		{"past ttl", 120*time.Second + 1, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lru := NewNonceLRU(2, 60)
			t.Cleanup(lru.Close)
			base := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
			cur := base
			lru.now = func() time.Time { return cur }
			for _, n := range []string{"a", "b"} {
				if err := lru.Add("k", n); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			lru.elapsed = func(_, _ time.Time) time.Duration {
				calls++
				return tc.elapsed
			}
			cur = base.Add(tc.elapsed)
			err := lru.Add("k", "c")
			if tc.wantScanned {
				if err != nil {
					t.Fatalf("expired front did not free capacity: %v", err)
				}
				if calls < 2 {
					t.Fatalf("elapsed called %d times, want a full scan", calls)
				}
				if lru.Seen("a") || lru.Seen("b") || !lru.Seen("c") {
					t.Fatal("scan did not reclaim the expired entries")
				}
				return
			}
			if !errors.Is(err, ErrNonceCapacity) {
				t.Fatalf("Add = %v, want ErrNonceCapacity", err)
			}
			if calls != 1 || !lru.Seen("a") || !lru.Seen("b") {
				t.Fatalf("calls=%d, entries retained=%v/%v", calls, lru.Seen("a"), lru.Seen("b"))
			}
		})
	}
}

// A hand-built cache with no capacity has no front entry to inspect. The
// precheck must not claim the front is unexpired, and Add still refuses
// without recording anything.
func TestNonceLRU_ZeroCapacityHasNoFrontAndRefuses(t *testing.T) {
	t.Parallel()
	lru := &NonceLRU{seen: map[string]time.Time{}, maxSize: 0, ttl: time.Minute}
	if lru.frontUnexpiredMonotonic(nil, time.Now()) {
		t.Fatal("frontUnexpiredMonotonic = true on an empty cache, want false")
	}
	if err := lru.Add("k", "n"); !errors.Is(err, ErrNonceCapacity) {
		t.Fatalf("Add = %v, want ErrNonceCapacity", err)
	}
	if len(lru.seen) != 0 || len(lru.perKey) != 0 {
		t.Fatalf("cache recorded a nonce it refused: seen=%d keys=%d", len(lru.seen), len(lru.perKey))
	}
}

// Capacity is counted per key ID, so one key filling its share is refused alone.
// Replay stays global: a nonce recorded under any key is a replay under every
// key, because key IDs can share a keypair and the ID is not in the signed
// message.
func TestNonceLRUCapacityIsPerKey(t *testing.T) {
	t.Parallel()
	lru := NewNonceLRU(3, 60)
	t.Cleanup(lru.Close)

	for i := 0; i < 3; i++ {
		if err := lru.Add("a", fmt.Sprintf("a%d", i)); err != nil {
			t.Fatalf("Add(a, a%d) = %v, want nil", i, err)
		}
	}
	if err := lru.Add("a", "a3"); !errors.Is(err, ErrNonceCapacity) {
		t.Fatalf("fourth Add for a full key = %v, want ErrNonceCapacity", err)
	}
	if lru.Seen("a3") {
		t.Fatal("refused nonce was recorded")
	}
	for i := 0; i < 3; i++ {
		if err := lru.Add("b", fmt.Sprintf("b%d", i)); err != nil {
			t.Fatalf("Add(b, b%d) = %v after key a filled its share, want nil", i, err)
		}
	}
	if err := lru.Add("b", "a0"); !errors.Is(err, ErrNonceReplay) {
		t.Fatalf("Add(b, nonce recorded under a) = %v, want ErrNonceReplay", err)
	}
	if err := lru.Add("a", "a0"); !errors.Is(err, ErrNonceReplay) {
		t.Fatalf("Add(a, a0) again = %v, want ErrNonceReplay", err)
	}
	// A replay is reported as a replay even when the key is also full.
	if err := lru.Add("a", "b0"); !errors.Is(err, ErrNonceReplay) {
		t.Fatalf("Add(a full, nonce recorded under b) = %v, want ErrNonceReplay", err)
	}
	if got := lru.Len(); got != 6 {
		t.Fatalf("Len = %d, want 6", got)
	}
}

// A key's share comes back once its nonces expire, and a key with nothing left
// is forgotten rather than leaking an empty list.
func TestNonceLRUKeyShareReleasedOnEviction(t *testing.T) {
	t.Parallel()
	lru := NewNonceLRU(2, 60)
	t.Cleanup(lru.Close)
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cur := base
	lru.now = func() time.Time { return cur }

	for _, n := range []string{"a1", "a2"} {
		if err := lru.Add("a", n); err != nil {
			t.Fatal(err)
		}
	}
	cur = base.Add(time.Minute)
	if err := lru.Add("b", "b1"); err != nil {
		t.Fatal(err)
	}
	if err := lru.Add("a", "a3"); !errors.Is(err, ErrNonceCapacity) {
		t.Fatalf("Add(a) inside the TTL = %v, want ErrNonceCapacity", err)
	}

	// Past a's TTL but not b's: Add evicts a's expired nonces on demand, b keeps its own.
	cur = base.Add(2*time.Minute + time.Second)
	if err := lru.Add("a", "a3"); err != nil {
		t.Fatalf("Add(a) after its nonces expired = %v, want nil", err)
	}
	if lru.Seen("a1") || lru.Seen("a2") {
		t.Fatal("expired nonces of a were kept")
	}
	if !lru.Seen("b1") {
		t.Fatal("unexpired nonce of b was evicted")
	}

	// Once everything has expired the sweep forgets the keys.
	cur = base.Add(10 * time.Minute)
	lru.evictExpired()
	lru.mu.Lock()
	keys := len(lru.perKey)
	lru.mu.Unlock()
	if keys != 0 || lru.Len() != 0 {
		t.Fatalf("after full expiry perKey=%d seen=%d, want 0 and 0", keys, lru.Len())
	}
}
