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
}

// beforeStartFloor reports whether a signed timestamp is one the previous
// process could have accepted. The nonce cache is per process, so it cannot
// catch a replay of a request accepted just before a restart. The previous
// process accepted any timestamp up to maxSkew in the future, so a request
// signed by a controller whose clock runs ahead stays valid for maxSkew past
// the restart. The floor is therefore start+maxSkew: every timestamp at or
// below it was admissible before the cache started and is refused. A timestamp
// is admissible when it is at most maxSkew past the clock, and the clock was at
// most start before the restart, so nothing above the floor was.
//
// maxSkew is the verifier's own parameter, so it is applied here rather than
// stored. The cost is that a fresh signature is refused for one skew window
// after startup.
func (l *NonceLRU) beforeStartFloor(ts time.Time, maxSkew time.Duration) bool {
	if l.started.IsZero() {
		return false
	}
	// Signed timestamps are whole Unix seconds, and the previous process
	// admitted a whole-second timestamp when it was at or below the clock plus
	// maxSkew. The largest such second is the floor of start+maxSkew, so refuse
	// up to and including it.
	return ts.Unix() <= l.started.Add(maxSkew).Unix()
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
		l.evictExpiredLocked(l.clock())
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
