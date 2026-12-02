// SPDX-License-Identifier: MIT

package auth

import (
	"container/list"
	"sync"
	"time"
)

// NonceLRU is an in-memory nonce cache that provides replay protection within
// the timestamp window. It is modelled on RateLimiter in
// internal/server/middleware.go: a Mutex-protected map with a background
// cleanup goroutine.
//
// Capacity is bounded to maxSize entries. At the cap the cache first evicts
// every nonce whose TTL has expired; if that frees nothing it rejects rather
// than admitting a nonce it cannot record. Accepting an unrecorded nonce made
// that one request replayable for the rest of the timestamp window, which is
// the whole thing this cache exists to prevent.
type NonceLRU struct {
	mu      sync.Mutex
	seen    map[string]time.Time // nonce → time first seen
	maxSize int
	order   list.List // oldest insertion first; all entries have the same TTL
	// ttl is how long a nonce must be retained before it is safe to evict.
	// Invariant: ttl must be >= the widest span a signed timestamp can stay
	// valid for, measured from when the nonce was first recorded, or an
	// evicted nonce lets a still-valid signature replay. See NewNonceLRU.
	ttl  time.Duration
	done chan struct{}
	// now is the clock for recording and evicting. It keeps the monotonic
	// reading, so expiry can be judged on both the wall and monotonic clocks.
	// Tests replace it.
	now func() time.Time
	// elapsed reports how long ago seen was recorded, as of now. nil means
	// now.Sub(seen), which is monotonic when both readings carry one. Tests
	// replace it to simulate a wall-clock step with little monotonic elapsed.
	elapsed func(seen, now time.Time) time.Duration
	// started is when this cache, and so this process's replay memory, began.
	// The cache holds nothing from before it, so a signed request that was
	// admissible before started can be replayed once after a restart. A zero
	// value disables the startup floor. See beforeStartFloor.
	started time.Time
	// marks is the persisted per-key high-water mark of accepted timestamps, nil
	// when off. See EnableReplayMarks.
	marks *replayMarks
}

// beforeStartFloor reports whether a signed timestamp predates this process.
// The nonce cache is per process, so it cannot catch a replay of a request the
// previous process accepted just before a restart. Such a request was signed
// before the restart, so refusing every timestamp older than the start closes
// that replay without a startup refusal window: a request signed after the
// process came up is accepted at once. The comparison is in whole Unix seconds,
// the resolution of a signed timestamp, with one second of grace so a request
// signed in the same second as the start, or just before it by a controller
// whose clock is a hair behind, still verifies.
//
// A request signed with a timestamp ahead of the clock can stay admissible past
// a restart, because it is not older than the start. The replay marks cover
// that: they refuse any timestamp at or below what the previous process
// accepted from the same key. See EnableReplayMarks.
func (l *NonceLRU) beforeStartFloor(ts time.Time) bool {
	if l.started.IsZero() {
		return false
	}
	return ts.Unix() < l.started.Unix()-1
}

// NewNonceLRU returns a NonceLRU with the given capacity. windowSeconds is
// the caller's clock-skew window (verify.go's maxSkewSeconds). The TTL is
// set to 2×windowSeconds, not windowSeconds itself: a request's timestamp
// stays signature-valid as long as it is within windowSeconds of "now" in
// EITHER direction, so a timestamp signed windowSeconds in the future is
// still accepted right up until 2×windowSeconds after the nonce was first
// recorded. A nonce must outlive that entire span, or a captured
// byte-identical replay can pass the timestamp check again after its nonce
// has already been evicted. A background goroutine starts immediately.
func NewNonceLRU(maxSize int, windowSeconds int) *NonceLRU {
	return NewNonceLRUStartedAt(maxSize, windowSeconds, time.Now())
}

// NewNonceLRUStartedAt is NewNonceLRU with an explicit start time for the
// startup floor. A zero started disables the floor. It exists so tests that
// sign requests near the present can run against a cache whose floor has
// passed or been turned off; production code uses NewNonceLRU.
func NewNonceLRUStartedAt(maxSize int, windowSeconds int, started time.Time) *NonceLRU {
	if maxSize <= 0 {
		maxSize = 10000
	}
	if windowSeconds <= 0 {
		windowSeconds = 60
	}
	lru := &NonceLRU{
		seen:    make(map[string]time.Time),
		maxSize: maxSize,
		ttl:     2 * time.Duration(windowSeconds) * time.Second,
		done:    make(chan struct{}),
		now:     time.Now,
		started: started,
	}
	go lru.cleanup()
	return lru
}

// Close stops the background cleanup goroutine. It is idempotent.
func (l *NonceLRU) Close() {
	select {
	case <-l.done:
	default:
		close(l.done)
	}
}

// Add atomically records a fresh nonce, or returns ErrNonceReplay or
// ErrNonceCapacity. Only expired entries may be evicted to make room.
func (l *NonceLRU) Add(nonce string) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if _, exists := l.seen[nonce]; exists {
		return ErrNonceReplay
	}

	if len(l.seen) >= l.maxSize {
		now := l.clock()
		if l.frontUnexpiredMonotonic(now) {
			return ErrNonceCapacity
		}
		l.evictExpiredLocked(now)
	}
	if len(l.seen) >= l.maxSize {
		return ErrNonceCapacity
	}

	l.seen[nonce] = l.clock()
	l.order.PushBack(nonce)
	return nil
}

// clock returns the cache's current time, monotonic reading included.
// Hand-built caches in tests may leave now unset.
func (l *NonceLRU) clock() time.Time {
	if l.now == nil {
		return time.Now()
	}
	return l.now()
}

// frontUnexpiredMonotonic reports whether the oldest-inserted nonce is still
// within the TTL on the monotonic clock, in which case no entry can have
// expired and a full scan would free nothing. Insertion order is monotonic
// order because the monotonic clock never goes back, so every later entry has
// seen at most as much elapsed time as the front. A nonce is not expired at
// exactly ttl, matching expired. Only the monotonic reading is used: after a
// backward wall step an entry behind the front can be wall-expired, so the
// wall clock cannot rule the scan out. The caller must hold l.mu.
func (l *NonceLRU) frontUnexpiredMonotonic(now time.Time) bool {
	front := l.order.Front()
	if front == nil {
		return false
	}
	seen := l.seen[front.Value.(string)]
	if l.elapsed != nil {
		return l.elapsed(seen, now) <= l.ttl
	}
	return now.Sub(seen) <= l.ttl
}

// expired reports whether a nonce recorded at seen may be evicted at now. It
// must have expired on BOTH clocks: wall time past seen+ttl, and monotonic
// elapsed past ttl. Either clock alone can lie. A forward wall step past the
// TTL would evict a nonce whose signed timestamp is still valid once the
// clock steps back; a monotonic-only rule would ignore the wall window the
// verifier checks timestamps against.
func (l *NonceLRU) expired(seen, now time.Time) bool {
	if !now.Round(0).After(seen.Round(0).Add(l.ttl)) {
		return false
	}
	if l.elapsed != nil {
		return l.elapsed(seen, now) > l.ttl
	}
	return now.Sub(seen) > l.ttl
}

// Seen reports whether the nonce has been recorded in the cache.
func (l *NonceLRU) Seen(nonce string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, exists := l.seen[nonce]
	return exists
}

// Len returns the current number of tracked nonces.
func (l *NonceLRU) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.seen)
}

// cleanup runs every window/2 and removes nonces whose TTL has expired.
func (l *NonceLRU) cleanup() {
	// Cleanup interval: half the TTL, or at least 10 s.
	interval := l.ttl / 2
	if interval < 10*time.Second {
		interval = 10 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-l.done:
			return
		case <-ticker.C:
			l.evictExpired()
		}
	}
}

// evictExpired removes every nonce whose recorded time is older than the
// TTL. Factored out of cleanup so tests can force an eviction pass
// deterministically instead of waiting on the ticker.
func (l *NonceLRU) evictExpired() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.evictExpiredLocked(l.clock())
}

// evictExpiredLocked drops every nonce that has expired on both clocks. The
// caller must hold l.mu. Add calls it to reclaim space at capacity rather than
// waiting for the cleanup ticker.
func (l *NonceLRU) evictExpiredLocked(now time.Time) {
	// Scan the whole list: after a backward wall-clock step, insertion order no
	// longer matches expiry order, so an unexpired entry can sit in front of
	// expired ones.
	for entry := l.order.Front(); entry != nil; {
		next := entry.Next()
		nonce := entry.Value.(string)
		if l.expired(l.seen[nonce], now) {
			delete(l.seen, nonce)
			l.order.Remove(entry)
		}
		entry = next
	}
}
