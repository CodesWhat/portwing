// SPDX-License-Identifier: MIT

package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// compareCounter counts every comparison it is asked to run.
type compareCounter struct {
	inner *rawTokenVerifier
	calls atomic.Int64
}

func newCompareCounter(secret string) *compareCounter {
	return &compareCounter{inner: newRawTokenVerifier(secret)}
}

func (c *compareCounter) Verify(token string) bool {
	c.calls.Add(1)
	return c.inner.Verify(token)
}

func bearerStatus(h http.Handler, ip, token string) int {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = ip + ":1"
	req.Header.Set(headerPortwingToken, token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

// Once a source is at the failure limit it gets as many further comparisons
// as the limit, and no more: later guesses are refused without being compared,
// sequentially.
func TestLockedOutSourceComparisonsAreBounded(t *testing.T) {
	t.Parallel()
	const ip = "203.0.113.80"
	v := newCompareCounter("correct")
	rl := NewRateLimiter()
	defer rl.Stop()
	h := rl.AuthMiddlewareWithEd25519(v, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))

	for i := 0; i < rl.maxFails; i++ {
		if got := bearerStatus(h, ip, "wrong"); got != http.StatusUnauthorized {
			t.Fatalf("failure %d: status %d, want 401", i+1, got)
		}
	}
	if got := v.calls.Load(); got != int64(rl.maxFails) {
		t.Fatalf("%d comparisons before lockout, want %d", got, rl.maxFails)
	}
	for i := 0; i < rl.maxFails; i++ {
		if got := bearerStatus(h, ip, "wrong"); got != http.StatusTooManyRequests {
			t.Fatalf("locked-out guess %d: status %d, want 429", i+1, got)
		}
	}
	spent := v.calls.Load()
	if spent != int64(2*rl.maxFails) {
		t.Fatalf("%d comparisons after the allowance, want %d", spent, 2*rl.maxFails)
	}
	for i := 0; i < 25; i++ {
		if got := bearerStatus(h, ip, "wrong"); got != http.StatusTooManyRequests {
			t.Fatalf("guess past the allowance: status %d, want 429", got)
		}
	}
	if got := v.calls.Load(); got != spent {
		t.Fatalf("a spent source still ran %d more comparisons", got-spent)
	}
}

// The same bound holds under concurrent traffic: the reservation is taken
// under the limiter mutex, so a burst can't overshoot the allowance.
func TestLockedOutSourceComparisonsAreBoundedConcurrently(t *testing.T) {
	t.Parallel()
	const ip = "203.0.113.81"
	v := newCompareCounter("correct")
	rl := NewRateLimiter()
	defer rl.Stop()
	h := rl.AuthMiddlewareWithEd25519(v, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
	lockOut(rl, ip)

	var wg sync.WaitGroup
	var ok atomic.Int64
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if bearerStatus(h, ip, "wrong") != http.StatusTooManyRequests {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := ok.Load(); n != 0 {
		t.Fatalf("%d wrong guesses from a locked-out source were not answered 429", n)
	}
	if got := v.calls.Load(); got != int64(rl.maxFails) {
		t.Fatalf("200 concurrent guesses ran %d comparisons, want exactly %d", got, rl.maxFails)
	}
}

// A correct bearer hands its reservation back, so it never spends the
// allowance that wrong guesses use.
func TestLockedOutSourceCorrectBearerDoesNotSpendAllowance(t *testing.T) {
	t.Parallel()
	const ip = "203.0.113.82"
	v := newCompareCounter("correct")
	rl := NewRateLimiter()
	defer rl.Stop()
	h := rl.AuthMiddlewareWithEd25519(v, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
	lockOut(rl, ip)

	for i := 0; i < 3*rl.maxFails; i++ {
		if got := bearerStatus(h, ip, "correct"); got != http.StatusOK {
			t.Fatalf("correct bearer %d from a locked-out source: status %d, want 200", i+1, got)
		}
	}
	for i := 0; i < rl.maxFails; i++ {
		if got := bearerStatus(h, ip, "wrong"); got != http.StatusTooManyRequests {
			t.Fatalf("guess %d: status %d, want 429", i+1, got)
		}
	}
	if got, want := v.calls.Load(), int64(3*rl.maxFails+rl.maxFails); got != want {
		t.Fatalf("%d comparisons, want %d: correct bearers must not have spent the allowance", got, want)
	}
}

// The decided behaviour for a correct bearer behind the same address once the
// allowance is spent: it is refused 429 without a comparison until the window
// ends, then verifies again, and the next window gets a fresh allowance.
func TestLockedOutSourceSpentAllowanceRefusesCorrectBearerUntilWindowEnds(t *testing.T) {
	t.Parallel()
	const ip = "203.0.113.83"
	v := newCompareCounter("correct")
	rl := NewRateLimiter()
	defer rl.Stop()
	h := rl.AuthMiddlewareWithEd25519(v, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
	lockOut(rl, ip)

	for i := 0; i < rl.maxFails; i++ {
		bearerStatus(h, ip, "wrong")
	}
	before := v.calls.Load()
	if got := bearerStatus(h, ip, "correct"); got != http.StatusTooManyRequests {
		t.Fatalf("correct bearer behind a spent source: status %d, want 429", got)
	}
	if v.calls.Load() != before {
		t.Fatal("a spent source's bearer was compared")
	}

	// Expiry: the window ends and the source starts clean.
	rl.mu.Lock()
	rl.attempts[ip].firstFail = time.Now().Add(-2 * rl.window)
	rl.mu.Unlock()
	if got := bearerStatus(h, ip, "correct"); got != http.StatusOK {
		t.Fatalf("correct bearer after the window ended: status %d, want 200", got)
	}

	// The next lockout carries a fresh allowance, not the spent one.
	for i := 0; i < rl.maxFails; i++ {
		if got := bearerStatus(h, ip, "wrong"); got != http.StatusUnauthorized {
			t.Fatalf("failure %d in the new window: status %d, want 401", i+1, got)
		}
	}
	before = v.calls.Load()
	for i := 0; i < rl.maxFails; i++ {
		if got := bearerStatus(h, ip, "wrong"); got != http.StatusTooManyRequests {
			t.Fatalf("guess %d in the new window: status %d, want 429", i+1, got)
		}
	}
	if got := v.calls.Load() - before; got != int64(rl.maxFails) {
		t.Fatalf("new window ran %d post-lockout comparisons, want a fresh %d", got, rl.maxFails)
	}
}

// A signature has no guessable secret, so a spent bearer allowance doesn't
// touch the independently authenticated Ed25519 path.
func TestLockedOutSourceSpentAllowanceLeavesSignatureAvailable(t *testing.T) {
	t.Parallel()
	const ip = "203.0.113.84"
	ed, priv := setupEd25519(t)
	v := newCompareCounter("correct")
	rl := NewRateLimiter()
	defer rl.Stop()
	h := rl.AuthMiddlewareWithEd25519(v, ed, noAudit(t), nil, http.HandlerFunc(okHandler))
	lockOut(rl, ip)
	for i := 0; i < rl.maxFails; i++ {
		bearerStatus(h, ip, "wrong")
	}
	if got := bearerStatus(h, ip, "correct"); got != http.StatusTooManyRequests {
		t.Fatalf("setup: spent source's bearer: status %d, want 429", got)
	}

	req := httptest.NewRequest(http.MethodGet, "/_portwing/info", nil)
	req.RemoteAddr = ip + ":1"
	signEd25519Request(t, req, nil, priv, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid signature from a source with a spent bearer allowance: status %d, want 200", rec.Code)
	}
}

// Releasing a reservation from an earlier window must not touch the new one.
func TestReleaseLockedComparisonIgnoresStaleWindow(t *testing.T) {
	t.Parallel()
	const ip = "203.0.113.85"
	rl := NewRateLimiter()
	defer rl.Stop()
	lockOut(rl, ip)
	stale, ok := rl.reserveLockedComparison(ip)
	if !ok || !stale.held {
		t.Fatal("setup: no reservation")
	}
	rl.mu.Lock()
	rl.attempts[ip].firstFail = time.Now().Add(-2 * rl.window)
	rl.mu.Unlock()
	rl.recordAuthFailure(ip) // starts a new window
	lockOut(rl, ip)
	current, ok := rl.reserveLockedComparison(ip)
	if !ok || !current.held {
		t.Fatal("setup: no reservation in the new window")
	}
	rl.releaseLockedComparison(stale)
	rl.mu.Lock()
	got := rl.attempts[ip].lockedCompares
	rl.mu.Unlock()
	if got != 1 {
		t.Fatalf("lockedCompares = %d after releasing a stale reservation, want 1", got)
	}
}

// When the failure table is full every source it can't track is treated as
// locked out, and all of them share one allowance of further comparisons per
// window: a flood of fresh addresses can't test guesses without limit.
func TestUntrackedSourcesShareOneOverflowComparisonAllowance(t *testing.T) {
	t.Parallel()
	v := newCompareCounter("correct")
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.maxIPs = 2
	rl.recordAuthFailure("198.51.100.1")
	rl.recordAuthFailure("198.51.100.2")
	h := rl.AuthMiddlewareWithEd25519(v, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))

	for i := 0; i < 3*rl.maxFails; i++ {
		ip := fmt.Sprintf("203.0.113.%d", i+1)
		if got := bearerStatus(h, ip, "wrong"); got != http.StatusTooManyRequests {
			t.Fatalf("untracked guess %d: status %d, want 429", i+1, got)
		}
	}
	if got := v.calls.Load(); got != int64(rl.maxFails) {
		t.Fatalf("untracked sources ran %d comparisons, want the shared allowance of %d", got, rl.maxFails)
	}

	// The spent allowance refuses even the right credential without comparing.
	if got := bearerStatus(h, "203.0.113.200", "correct"); got != http.StatusTooManyRequests {
		t.Fatalf("untracked source past the allowance: status %d, want 429", got)
	}
	if got := v.calls.Load(); got != int64(rl.maxFails) {
		t.Fatalf("a spent allowance still compared: %d comparisons", got)
	}

	// The allowance renews with its window.
	rl.mu.Lock()
	rl.overflowStart = time.Now().Add(-2 * rl.window)
	rl.mu.Unlock()
	if got := bearerStatus(h, "203.0.113.201", "correct"); got != http.StatusOK {
		t.Fatalf("untracked source in a fresh window with the right credential: status %d, want 200", got)
	}
	rl.mu.Lock()
	left := rl.overflowCompares
	rl.mu.Unlock()
	if left != 0 {
		t.Fatalf("a correct credential left %d comparisons charged, want it refunded", left)
	}
}
