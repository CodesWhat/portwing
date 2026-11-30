// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/auth"
)

// TestAuthMiddlewareConcurrentValidSignedRequestsGetNo429 is the regression for
// the sporadic 429s on valid traffic: the per-IP in-flight slot (2) was taken
// before credentials were checked, so any third request from one address that
// overlapped two others was refused with "too many failed attempts" despite a
// good signature.
func TestAuthMiddlewareConcurrentValidSignedRequestsGetNo429(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	ed.Nonces = auth.NewNonceLRU(5000, 60)
	rl := NewRateLimiter()
	defer rl.Stop()
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, http.HandlerFunc(okHandler))

	const requests = 1000
	var wg sync.WaitGroup
	var tooMany, other atomic.Int64
	start := make(chan struct{})
	for i := 0; i < requests; i++ {
		req := httptest.NewRequest(http.MethodGet, "/_portwing/info", nil)
		req.RemoteAddr = "203.0.113.7:4000"
		signEd25519Request(t, req, nil, priv, time.Now().Unix(), freshNonce(t))
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			switch rec.Code {
			case http.StatusOK:
			case http.StatusTooManyRequests:
				tooMany.Add(1)
			default:
				other.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := tooMany.Load(); got != 0 {
		t.Fatalf("%d of %d valid signed requests from one IP got 429", got, requests)
	}
	if got := other.Load(); got != 0 {
		t.Fatalf("%d of %d valid signed requests were refused", got, requests)
	}
}

func TestAuthMiddlewareConcurrentValidTokenRequestsGetNo429(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	h := rl.AuthMiddlewareWithEd25519(newRawTokenVerifier("correct"), Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))

	const requests = 1000
	var wg sync.WaitGroup
	var refused atomic.Int64
	start := make(chan struct{})
	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "203.0.113.8:4000"
			req.Header.Set(headerPortwingToken, "correct")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				refused.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := refused.Load(); got != 0 {
		t.Fatalf("%d of %d valid token requests from one IP were refused", got, requests)
	}
}

func lockOut(rl *RateLimiter, ip string) {
	for i := 0; i < rl.maxFails; i++ {
		rl.RecordFailure(ip)
	}
}

// TestAuthMiddlewareLockedOutSourceStillGets429ForBadCredentials and
// TestAuthMiddlewareLockedOutSourceValidCredentialsSucceed pin the decided
// shared-IP behaviour: lockout answers bad credentials, never valid ones.
func TestAuthMiddlewareLockedOutSourceStillGets429ForBadCredentials(t *testing.T) {
	t.Parallel()
	ed, _ := setupEd25519(t)
	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	const ip = "203.0.113.9"

	cases := map[string]func(*testing.T, *RateLimiter) *httptest.ResponseRecorder{
		"bad token": func(t *testing.T, rl *RateLimiter) *httptest.ResponseRecorder {
			h := rl.AuthMiddlewareWithEd25519(newRawTokenVerifier("correct"), Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = ip + ":1"
			req.Header.Set(headerPortwingToken, "wrong")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec
		},
		"bad signature": func(t *testing.T, rl *RateLimiter) *httptest.ResponseRecorder {
			h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, http.HandlerFunc(okHandler))
			req := httptest.NewRequest(http.MethodGet, "/_portwing/info", nil)
			req.RemoteAddr = ip + ":1"
			signEd25519Request(t, req, nil, otherPriv, time.Now().Unix(), freshNonce(t))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec
		},
		"no credentials": func(t *testing.T, rl *RateLimiter) *httptest.ResponseRecorder {
			h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, http.HandlerFunc(okHandler))
			req := httptest.NewRequest(http.MethodGet, "/_portwing/info", nil)
			req.RemoteAddr = ip + ":1"
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec
		},
	}
	for name, send := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rl := NewRateLimiter()
			defer rl.Stop()
			lockOut(rl, ip)
			if rec := send(t, rl); rec.Code != http.StatusTooManyRequests {
				t.Fatalf("locked-out source with %s: status %d, want 429", name, rec.Code)
			}
		})
	}
}

func TestAuthMiddlewareLockedOutSourceValidCredentialsSucceed(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	const ip = "203.0.113.10"

	t.Run("signature", func(t *testing.T) {
		t.Parallel()
		rl := NewRateLimiter()
		defer rl.Stop()
		lockOut(rl, ip)
		h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, http.HandlerFunc(okHandler))
		req := httptest.NewRequest(http.MethodGet, "/_portwing/info", nil)
		req.RemoteAddr = ip + ":1"
		signEd25519Request(t, req, nil, priv, time.Now().Unix(), freshNonce(t))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("valid signature from a locked-out source: status %d, want 200", rec.Code)
		}
	})
	t.Run("token", func(t *testing.T) {
		t.Parallel()
		rl := NewRateLimiter()
		defer rl.Stop()
		lockOut(rl, ip)
		h := rl.AuthMiddlewareWithEd25519(newRawTokenVerifier("correct"), Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = ip + ":1"
		req.Header.Set(headerPortwingToken, "correct")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("valid token from a locked-out source: status %d, want 200", rec.Code)
		}
	})
}

func TestAuthMiddlewareBadCredentialsLockOutAfterBudget(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	h := rl.AuthMiddlewareWithEd25519(newRawTokenVerifier("correct"), Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
	send := func(token string) int {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "203.0.113.11:1"
		req.Header.Set(headerPortwingToken, token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := 0; i < rl.maxFails; i++ {
		if got := send("wrong"); got != http.StatusUnauthorized {
			t.Fatalf("failure %d: status %d, want 401", i+1, got)
		}
	}
	if got := send("wrong"); got != http.StatusTooManyRequests {
		t.Fatalf("failure past the budget: status %d, want 429", got)
	}
	if got := send("correct"); got != http.StatusOK {
		t.Fatalf("valid token after lockout: status %d, want 200", got)
	}
}

func TestRecordAuthFailureWindowAndCapacity(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.maxIPs = 1

	for i := 0; i < rl.maxFails; i++ {
		if rl.recordAuthFailure("198.51.100.1") {
			t.Fatalf("failure %d must not be locked out yet", i+1)
		}
	}
	if !rl.recordAuthFailure("198.51.100.1") {
		t.Fatal("a source at the failure limit must be reported locked out")
	}
	if got := rl.attempts["198.51.100.1"].count; got != rl.maxFails {
		t.Fatalf("a locked-out failure must not be counted again: count = %d", got)
	}
	if !rl.recordAuthFailure("198.51.100.2") {
		t.Fatal("an untracked source must be reported locked out at capacity")
	}

	rl.attempts["198.51.100.1"].firstFail = time.Now().Add(-2 * rl.window)
	if rl.recordAuthFailure("198.51.100.1") {
		t.Fatal("an expired window must start a fresh budget")
	}
	if got := rl.attempts["198.51.100.1"].count; got != 1 {
		t.Fatalf("count after window reset = %d, want 1", got)
	}
	rl.attempts["198.51.100.1"].count = 0
	rl.attempts["198.51.100.1"].firstFail = time.Time{}
	if rl.recordAuthFailure("198.51.100.1") {
		t.Fatal("a cleared entry must start a fresh budget")
	}
}

func signedComposeRequest(t *testing.T, priv ed25519.PrivateKey, size int) *http.Request {
	t.Helper()
	return signedComposeRequestFrom(t, priv, size, "203.0.113.20:1")
}

// signedComposeRequestFrom is signedComposeRequest from a chosen source, for
// tests that need several distinct sources.
func signedComposeRequestFrom(t *testing.T, priv ed25519.PrivateKey, size int, remoteAddr string) *http.Request {
	t.Helper()
	body := bytes.Repeat([]byte("a"), size)
	req := httptest.NewRequest(http.MethodPost, composePath, bytes.NewReader(body))
	req.RemoteAddr = remoteAddr
	signEd25519Request(t, req, body, priv, time.Now().Unix(), freshNonce(t))
	return req
}

func drainHandler(got *atomic.Int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		got.Store(n)
		w.WriteHeader(http.StatusOK)
	})
}

func TestEd25519ComposeBodyCap(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	t.Run("20 MiB compose body is accepted", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, signedComposeRequest(t, priv, 20<<20))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d, want 200", rec.Code)
		}
		if got.Load() != 20<<20 {
			t.Fatalf("handler saw %d bytes, want %d", got.Load(), 20<<20)
		}
	})
	t.Run("40 MiB compose body is rejected", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, signedComposeRequest(t, priv, 40<<20))
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status %d, want 413", rec.Code)
		}
	})
	t.Run("small compose body is unaffected", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, signedComposeRequest(t, priv, 1024))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d, want 200", rec.Code)
		}
	})
	t.Run("other routes keep the 1 MiB cap", func(t *testing.T) {
		body := bytes.Repeat([]byte("a"), 2<<20)
		req := httptest.NewRequest(http.MethodPost, "/_portwing/exec", bytes.NewReader(body))
		req.RemoteAddr = "203.0.113.21:1"
		signEd25519Request(t, req, body, priv, time.Now().Unix(), freshNonce(t))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status %d, want 413", rec.Code)
		}
	})
	t.Run("GET to the compose path keeps the 1 MiB cap", func(t *testing.T) {
		body := bytes.Repeat([]byte("a"), 2<<20)
		req := httptest.NewRequest(http.MethodGet, composePath, bytes.NewReader(body))
		req.RemoteAddr = "203.0.113.22:1"
		signEd25519Request(t, req, body, priv, time.Now().Unix(), freshNonce(t))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status %d, want 413", rec.Code)
		}
	})
}

// Not parallel: it fills the package-level largeSignedBodySlots.
func TestEd25519ComposeLargeBodiesAreBoundedAgentWide(t *testing.T) {
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	// One source can hold only one slot, so fill the pool from four distinct
	// sources.
	for i := 0; i < maxLargeSignedBodies; i++ {
		release, ok := rl.tryAcquireLargeSignedBody(fmt.Sprintf("198.51.100.%d", i+1))
		if !ok {
			t.Fatalf("source %d could not take a large slot from an empty pool", i+1)
		}
		t.Cleanup(release)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, signedComposeRequest(t, priv, 2<<20))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("large compose body with every slot taken: status %d, want 503", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("503 must carry Retry-After")
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, signedComposeRequest(t, priv, 1024))
	if rec.Code != http.StatusOK {
		t.Fatalf("small compose body must not need a large-body slot: status %d, want 200", rec.Code)
	}
}

// countingArgon2Verifier returns a cold verifier whose derivation is a counter
// plus a constant-time-irrelevant string compare, so tests don't pay for Argon2.
func countingArgon2Verifier(valid string) (*argon2Verifier, *atomic.Int64) {
	var derivations atomic.Int64
	v := newArgon2Verifier(&Argon2idParams{})
	v.slowVerify = func(token string) bool {
		derivations.Add(1)
		return token == valid
	}
	return v, &derivations
}

func tokenRequest(ip, token string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = ip + ":1"
	req.Header.Set(headerPortwingToken, token)
	return req
}

func TestAuthMiddlewareLockedOutSourceSkipsColdDerivation(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	v, derivations := countingArgon2Verifier("correct")
	h := rl.AuthMiddlewareWithEd25519(v, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
	const locked = "203.0.113.30"
	lockOut(rl, locked)

	// The window's one recovery comparison goes to the wrong token; with it
	// spent, even the correct token is refused without a derivation.
	for _, token := range []string{"wrong", "correct", "wrong"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, tokenRequest(locked, token))
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("locked-out source, cold hash, token %q: status %d, want 429", token, rec.Code)
		}
	}
	if got := derivations.Load(); got != 1 {
		t.Fatalf("locked-out source ran %d cold derivations, want 1 (the recovery)", got)
	}

	// A source that isn't locked out still gets verify-first behaviour and
	// primes the cache.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest("203.0.113.31", "correct"))
	if rec.Code != http.StatusOK {
		t.Fatalf("clean source with valid token: status %d, want 200", rec.Code)
	}
	if got := derivations.Load(); got != 2 {
		t.Fatalf("clean source ran %d derivations, want 2 (recovery + its own)", got)
	}

	// With the derivation cached the check is cheap, so the locked-out source
	// is verified: valid succeeds, invalid stays 429.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(locked, "correct"))
	if rec.Code != http.StatusOK {
		t.Fatalf("locked-out source with cached hash and valid token: status %d, want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(locked, "wrong"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("locked-out source with cached hash and bad token: status %d, want 429", rec.Code)
	}
	if got := derivations.Load(); got != 2 {
		t.Fatalf("derivations after cache primed = %d, want 2", got)
	}
}

func TestAuthMiddlewareColdRecoveryAdmitsCorrectCredentialOnce(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	v, derivations := countingArgon2Verifier("correct")
	h := rl.AuthMiddlewareWithEd25519(v, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
	const ip = "203.0.113.40"
	lockOut(rl, ip)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(ip, "correct"))
	if rec.Code != http.StatusOK {
		t.Fatalf("locked-out source, cold hash, first correct token: status %d, want 200", rec.Code)
	}
	if got := derivations.Load(); got != 1 {
		t.Fatalf("recovery ran %d derivations, want 1", got)
	}
	rl.mu.Lock()
	count := rl.attempts[ip].count
	rl.mu.Unlock()
	if count != rl.maxFails {
		t.Fatalf("recovery changed the failure count to %d, want %d", count, rl.maxFails)
	}
}

func TestAuthMiddlewareFailedColdRecoverySpendsOpportunityWithoutExtendingWindow(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	v, derivations := countingArgon2Verifier("correct")
	h := rl.AuthMiddlewareWithEd25519(v, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
	const ip = "203.0.113.41"
	lockOut(rl, ip)
	rl.mu.Lock()
	windowStart := rl.attempts[ip].firstFail
	rl.mu.Unlock()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(ip, "wrong"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("failed recovery: status %d, want 429", rec.Code)
	}
	rl.mu.Lock()
	a := rl.attempts[ip]
	gotStart, gotCount := a.firstFail, a.count
	rl.mu.Unlock()
	if !gotStart.Equal(windowStart) || gotCount != rl.maxFails {
		t.Fatalf("failed recovery moved the window: start %v (was %v), count %d", gotStart, windowStart, gotCount)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(ip, "correct"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("correct token after the opportunity was spent: status %d, want 429", rec.Code)
	}
	if got := derivations.Load(); got != 1 {
		t.Fatalf("derivations = %d, want 1", got)
	}
}

func TestAuthMiddlewareColdRecoveryRenewsWithNewWindow(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.window = 150 * time.Millisecond
	v, derivations := countingArgon2Verifier("correct")
	h := rl.AuthMiddlewareWithEd25519(v, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
	const ip = "203.0.113.42"
	lockOut(rl, ip)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(ip, "wrong"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("failed recovery: status %d, want 429", rec.Code)
	}
	time.Sleep(rl.window + 50*time.Millisecond)
	// The window has expired, so the source is no longer locked and a failure
	// starts a fresh window.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(ip, "wrong"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("first failure of a new window: status %d, want 401", rec.Code)
	}
	for i := 1; i < rl.maxFails; i++ {
		rl.RecordFailure(ip)
	}
	if !rl.recoveryAvailable(ip) {
		t.Fatal("a new locked window must offer a fresh recovery opportunity")
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(ip, "correct"))
	if rec.Code != http.StatusOK {
		t.Fatalf("recovery in the new window: status %d, want 200", rec.Code)
	}
	if got := derivations.Load(); got != 3 {
		t.Fatalf("derivations = %d, want 3", got)
	}
}

func TestAuthMiddlewareColdRecoveryOpportunityIsAtomic(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.maxInFlight = 32
	rl.maxPreAuth = 32
	v, derivations := countingArgon2Verifier("correct")
	h := rl.AuthMiddlewareWithEd25519(v, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
	const ip = "203.0.113.43"
	lockOut(rl, ip)

	const n = 12
	codes := make(chan int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, tokenRequest(ip, "wrong"))
			codes <- rec.Code
		}()
	}
	wg.Wait()
	close(codes)
	for code := range codes {
		if code != http.StatusTooManyRequests {
			t.Fatalf("status %d, want 429", code)
		}
	}
	if got := derivations.Load(); got != 1 {
		t.Fatalf("%d concurrent requests from one locked source ran %d derivations, want 1", n, got)
	}
}

func TestAuthMiddlewareColdRecoveryCapacityRejectionKeepsOpportunity(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	v, derivations := countingArgon2Verifier("correct")
	h := rl.AuthMiddlewareWithEd25519(v, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
	const ip = "203.0.113.44"
	lockOut(rl, ip)

	for i := 0; i < cap(v.slowSlots); i++ {
		v.slowSlots <- struct{}{}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(ip, "correct"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("recovery with every cold slot taken: status %d, want 429", rec.Code)
	}
	for i := 0; i < cap(v.slowSlots); i++ {
		<-v.slowSlots
	}
	if !rl.recoveryAvailable(ip) {
		t.Fatal("a capacity rejection must leave the opportunity available")
	}
	if got := derivations.Load(); got != 0 {
		t.Fatalf("capacity rejection ran %d derivations, want 0", got)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(ip, "correct"))
	if rec.Code != http.StatusOK {
		t.Fatalf("recovery once capacity frees: status %d, want 200", rec.Code)
	}
}

func TestAuthMiddlewareColdRecoveryTakesOneSlotOrdinaryTrafficKeepsOther(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	v := newArgon2Verifier(&Argon2idParams{})
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	v.slowVerify = func(token string) bool {
		started <- struct{}{}
		<-release
		return token == "correct"
	}
	h := rl.AuthMiddlewareWithEd25519(v, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
	lockedA, lockedB := "203.0.113.45", "203.0.113.46"
	lockOut(rl, lockedA)
	lockOut(rl, lockedB)

	var wg sync.WaitGroup
	serve := func(ip, token string, want int) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, tokenRequest(ip, token))
			if rec.Code != want {
				t.Errorf("%s %q: status %d, want %d", ip, token, rec.Code, want)
			}
		}()
	}
	serve(lockedA, "wrong", http.StatusTooManyRequests)
	<-started
	// A second locked source can't run a second recovery while one is in flight.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(lockedB, "wrong"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second concurrent recovery: status %d, want 429", rec.Code)
	}
	if !rl.recoveryAvailable(lockedB) {
		t.Fatal("a recovery refused for capacity must leave the opportunity available")
	}
	// Ordinary cold traffic still gets the other slot.
	serve("203.0.113.47", "wrong", http.StatusUnauthorized)
	<-started
	close(release)
	wg.Wait()
}

func TestAuthMiddlewareLockedOutSourceEd25519SucceedsWithColdTokenHash(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	v, derivations := countingArgon2Verifier("correct")
	h := rl.AuthMiddlewareWithEd25519(v, ed, noAudit(t), nil, http.HandlerFunc(okHandler))
	const ip = "203.0.113.32"
	lockOut(rl, ip)

	req := httptest.NewRequest(http.MethodGet, "/_portwing/info", nil)
	req.RemoteAddr = ip + ":1"
	signEd25519Request(t, req, nil, priv, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid signature from a locked-out source: status %d, want 200", rec.Code)
	}
	if got := derivations.Load(); got != 0 {
		t.Fatalf("signature path ran %d derivations, want 0", got)
	}
}

func TestRateLimiterLockedOut(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	if rl.lockedOut("198.51.100.1") {
		t.Fatal("unknown source must not be locked out")
	}
	lockOut(rl, "198.51.100.1")
	if !rl.lockedOut("198.51.100.1") {
		t.Fatal("source at the failure limit must be locked out")
	}
	rl.mu.Lock()
	rl.attempts[limiterKey("198.51.100.1")].firstFail = time.Now().Add(-2 * rl.window)
	rl.mu.Unlock()
	if rl.lockedOut("198.51.100.1") {
		t.Fatal("expired window must not be locked out")
	}
	rl.maxIPs = 1
	if !rl.lockedOut("198.51.100.2") {
		t.Fatal("untrackable source (table full) must count as locked out")
	}
}

// Not parallel: it uses the package-level largeSignedBodySlots.
func TestEd25519ComposeLargeSlotHeldUntilHandlerReturns(t *testing.T) {
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	t.Cleanup(func() {
		for len(largeSignedBodySlots) > 0 {
			<-largeSignedBodySlots
		}
	})

	entered := make(chan struct{}, maxLargeSignedBodies+1)
	release := make(chan struct{}, maxLargeSignedBodies+1)
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		entered <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	}))

	var wg sync.WaitGroup
	codes := make(chan int, maxLargeSignedBodies)
	for i := 0; i < maxLargeSignedBodies; i++ {
		// One source can hold only one large slot, so each request comes from
		// its own address.
		req := signedComposeRequestFrom(t, priv, 20<<20, fmt.Sprintf("203.0.113.%d:1", 30+i))
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			codes <- rec.Code
		}()
	}
	for i := 0; i < maxLargeSignedBodies; i++ {
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d handlers entered", i)
		}
	}

	// Every handler is past verification and still running, so the buffers
	// are still resident and a fifth large body must be turned away.
	blocked := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, signedComposeRequestFrom(t, priv, 20<<20, "203.0.113.40:1"))
		blocked <- rec.Code
	}()
	select {
	case code := <-blocked:
		if code != http.StatusServiceUnavailable {
			t.Fatalf("fifth large body while four handlers run: status %d, want 503", code)
		}
	case <-time.After(10 * time.Second):
		for i := 0; i <= maxLargeSignedBodies; i++ {
			release <- struct{}{}
		}
		t.Fatal("fifth large body was admitted while four handlers still held their buffers")
	}

	release <- struct{}{}
	deadline := time.After(10 * time.Second)
	for len(largeSignedBodySlots) == maxLargeSignedBodies {
		select {
		case <-deadline:
			t.Fatal("slot not freed after a handler returned")
		default:
			time.Sleep(time.Millisecond)
		}
	}

	fifth := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, signedComposeRequestFrom(t, priv, 20<<20, "203.0.113.40:1"))
		fifth <- rec.Code
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("fifth request did not proceed after a slot was released")
	}
	for i := 0; i < maxLargeSignedBodies; i++ {
		release <- struct{}{}
	}
	wg.Wait()
	if code := <-fifth; code != http.StatusOK {
		t.Fatalf("fifth request after release: status %d, want 200", code)
	}
}

// Requests queued behind the pre-auth slots were checked before the wait. If
// the source is locked out while they wait, they must be refused on admission
// instead of each running a cold derivation.
func TestAuthMiddlewareRechecksLockoutAfterPreAuthAdmission(t *testing.T) {
	rl := NewRateLimiter()
	defer rl.Stop()
	v, derivations := countingArgon2Verifier("correct")
	h := rl.AuthMiddlewareWithEd25519(v, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
	const ip = "203.0.113.40"

	var releases []func()
	for i := 0; i < defaultMaxPreAuth; i++ {
		release, err := rl.acquirePreAuth(context.Background(), ip)
		if err != nil {
			t.Fatalf("acquire slot %d: %v", i, err)
		}
		releases = append(releases, release)
	}

	const queued = 4
	codes := make(chan int, queued)
	for i := 0; i < queued; i++ {
		go func() {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, tokenRequest(ip, "wrong"))
			codes <- rec.Code
		}()
	}
	waitFor(t, func() bool { return preAuthRefs(rl, ip) == defaultMaxPreAuth+queued })

	lockOut(rl, ip)
	for _, release := range releases {
		release()
	}
	for i := 0; i < queued; i++ {
		select {
		case code := <-codes:
			if code != http.StatusTooManyRequests {
				t.Errorf("queued request after lockout: status %d, want 429", code)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("queued request never finished")
		}
	}
	if got := derivations.Load(); got != 1 {
		t.Fatalf("queued requests ran %d cold derivations after lockout, want 1 (the window's recovery)", got)
	}
	waitFor(t, func() bool { return preAuthRefs(rl, ip) == 0 })
}

// Not parallel: it uses the package-level largeSignedBodySlots.
func TestEd25519ComposeLargeBodyPerSourceCap(t *testing.T) {
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))
	t.Cleanup(func() {
		for len(largeSignedBodySlots) > 0 {
			<-largeSignedBodySlots
		}
	})

	// Source A opens a chunked compose upload and never finishes sending it.
	pr, pw := io.Pipe()
	stalled := httptest.NewRequest(http.MethodPost, composePath, pr)
	stalled.ContentLength = -1
	stalled.RemoteAddr = "203.0.113.50:1"
	signEd25519Request(t, stalled, nil, priv, time.Now().Unix(), freshNonce(t))
	stalledDone := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, stalled)
		stalledDone <- rec.Code
	}()
	deadline := time.After(5 * time.Second)
	for {
		rl.largeBodyMu.Lock()
		held := rl.largeBody[limiterKey("203.0.113.50")]
		rl.largeBodyMu.Unlock()
		if held == 1 {
			break
		}
		select {
		case <-deadline:
			_ = pw.Close()
			t.Fatal("stalled upload never took its large slot")
		default:
			time.Sleep(time.Millisecond)
		}
	}

	// A second large upload from A is turned away at once.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, signedComposeRequestFrom(t, priv, 2<<20, "203.0.113.50:2"))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("second large body from the same source: status %d, want 503", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("503 must carry Retry-After")
	}

	// A different source still gets in, reads its body and verifies.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, signedComposeRequestFrom(t, priv, 2<<20, "203.0.113.51:1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("large body from another source: status %d, want 200", rec.Code)
	}

	// Ending the stalled upload frees A's slot and the pool.
	_ = pw.Close()
	select {
	case <-stalledDone:
	case <-time.After(5 * time.Second):
		t.Fatal("stalled upload never returned")
	}
	rl.largeBodyMu.Lock()
	remaining := len(rl.largeBody)
	rl.largeBodyMu.Unlock()
	if remaining != 0 || len(largeSignedBodySlots) != 0 {
		t.Fatalf("slots leaked: %d source entries, %d pool slots", remaining, len(largeSignedBodySlots))
	}
}

// Not parallel: it uses the package-level largeSignedBodySlots.
func TestEd25519ComposeJunkSignatureMetadataTakesNoLargeSlot(t *testing.T) {
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))
	t.Cleanup(func() {
		for len(largeSignedBodySlots) > 0 {
			<-largeSignedBodySlots
		}
	})
	// Fill the pool so a request that reached the slot check would get 503.
	for i := 0; i < maxLargeSignedBodies; i++ {
		release, ok := rl.tryAcquireLargeSignedBody(fmt.Sprintf("198.51.100.%d", i+1))
		if !ok {
			t.Fatal("could not fill the pool")
		}
		t.Cleanup(release)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*http.Request)
		reason string
	}{
		{"unknown key", func(r *http.Request) { r.Header.Set(auth.HeaderKeyID, "0000000000000000") }, "unknown-key"},
		{"short nonce", func(r *http.Request) { r.Header.Set(auth.HeaderNonce, "abc") }, "invalid-signature"},
		{"missing timestamp", func(r *http.Request) { r.Header.Del(auth.HeaderTimestamp) }, "invalid-signature"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := signedComposeRequestFrom(t, priv, 2<<20, "203.0.113.60:1")
			tc.mutate(req)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401 (not 503: junk metadata must be refused before the slot check)", rec.Code)
			}
			if got := rec.Header().Get("X-Portwing-Reason"); got != tc.reason {
				t.Errorf("X-Portwing-Reason = %q, want %q", got, tc.reason)
			}
		})
	}
}

// Stalled signed bodies spend their own budget, not the credential-failure one.
// Not parallel: it shrinks authBodyReadDeadline.
func TestEd25519BodyReadTimeoutUsesStallBudgetNotFailureBudget(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 100*time.Millisecond)
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	var got atomic.Int64
	ts := httptest.NewServer(rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got)))
	defer ts.Close()

	send := func() (int, bool) {
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte("hello")))
		signEd25519Request(t, req, []byte("hello"), priv, time.Now().Unix(), freshNonce(t))
		c, err := net.DialTimeout("tcp", strings.TrimPrefix(ts.URL, "http://"), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		var raw strings.Builder
		raw.WriteString("POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 5\r\n")
		for name, values := range req.Header {
			for _, v := range values {
				raw.WriteString(name + ": " + v + "\r\n")
			}
		}
		raw.WriteString("\r\n")
		if _, err := c.Write([]byte(raw.String())); err != nil {
			t.Fatal(err)
		}
		reader := bufio.NewReader(c)
		resp, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatalf("response blocked: %v", err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		_, readErr := reader.ReadByte()
		return resp.StatusCode, readErr == io.EOF
	}

	for i := 0; i < rl.maxFails; i++ {
		code, closed := send()
		if code != http.StatusRequestTimeout || !closed {
			t.Fatalf("timeout %d: status %d closed=%v, want 408 and a released connection", i+1, code, closed)
		}
	}
	if rl.IsRateLimited("127.0.0.1") || rl.lockedOut("127.0.0.1") {
		t.Fatal("stalled bodies spent the credential-failure budget; a slow controller would lock itself out of enrollment and TOKEN_HASH")
	}
	if code, _ := send(); code != http.StatusTooManyRequests {
		t.Fatalf("timeout %d: status %d, want 429 once the stall budget is spent", rl.maxFails+1, code)
	}
}

// A source that has spent its stall budget is refused at body admission, before
// the next stalled upload can hold a pre-auth slot for a full read interval.
// The stalled body here never ends, so without the admission check the request
// would block in ReadAll instead of answering 429.
func TestEd25519SpentStallBudgetRefusedBeforeBodyRead(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	const ip = "203.0.113.70"
	for i := 0; i < rl.maxFails; i++ {
		rl.recordStall(ip)
	}

	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	req := httptest.NewRequest(http.MethodPost, "/", pr)
	req.ContentLength = -1
	req.RemoteAddr = ip + ":1"
	signEd25519Request(t, req, nil, priv, time.Now().Unix(), freshNonce(t))
	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		done <- rec.Code
	}()
	select {
	case code := <-done:
		if code != http.StatusTooManyRequests {
			t.Fatalf("status %d, want 429", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("over-budget source was admitted to read its body instead of refused")
	}
	if n := preAuthRefs(rl, ip); n != 0 {
		t.Fatalf("over-budget source holds %d pre-auth slots", n)
	}
}

// TestRecoveryOpportunityClearedWhenFailureWindowResets checks that every path
// that starts a new failure window also hands back the window's cold recovery
// comparison. Enrollment resets the window through tryBeginAuthLocked and
// finishAuthLocked, so a spent opportunity must not carry into the next
// lockout.
func TestRecoveryOpportunityClearedWhenFailureWindowResets(t *testing.T) {
	t.Parallel()
	const ip = "203.0.113.60"
	for _, tc := range []struct {
		name  string
		reset func(rl *RateLimiter)
	}{
		{"begin auth after expiry", func(rl *RateLimiter) {
			if !rl.tryBeginAuth(ip) {
				t.Fatal("expired window must admit")
			}
		}},
		{"failure recorded after expiry", func(rl *RateLimiter) { rl.finishAuth(ip, false) }},
		{"limiter check with a check in flight", func(rl *RateLimiter) {
			rl.mu.Lock()
			rl.attempts[limiterKey(ip)].inFlight = 1
			rl.mu.Unlock()
			if rl.IsRateLimited(ip) {
				t.Fatal("expired window must not be limited")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rl := NewRateLimiter()
			defer rl.Stop()
			rl.window = 100 * time.Millisecond
			lockOut(rl, ip)
			if _, ok := rl.reserveRecovery(ip); !ok {
				t.Fatal("locked source must have a recovery opportunity")
			}
			time.Sleep(rl.window + 50*time.Millisecond)
			tc.reset(rl)
			// Lock it out again inside the new window.
			rl.mu.Lock()
			rl.attempts[limiterKey(ip)].count = rl.maxFails
			rl.attempts[limiterKey(ip)].firstFail = time.Now()
			rl.mu.Unlock()
			if !rl.recoveryAvailable(ip) {
				t.Fatal("a spent recovery from the previous window carried into the new one")
			}
		})
	}
}
