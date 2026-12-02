// SPDX-License-Identifier: MIT

package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/auth"
)

// blockingBody is a request body that never delivers a byte: Read blocks until
// the test ends, and records that it was called.
type blockingBody struct {
	read    atomic.Bool
	release chan struct{}
}

func newBlockingBody(t *testing.T) *blockingBody {
	t.Helper()
	b := &blockingBody{release: make(chan struct{})}
	t.Cleanup(func() { close(b.release) })
	return b
}

func (b *blockingBody) Read([]byte) (int, error) {
	b.read.Store(true)
	<-b.release
	return 0, io.EOF
}

func junkSignedRequest(body io.Reader, remoteAddr string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/", io.NopCloser(body))
	r.ContentLength = -1
	r.RemoteAddr = remoteAddr
	r.Header.Set(auth.HeaderSignature, "x")
	return r
}

func stallEntries(rl *RateLimiter) int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return len(rl.stalls)
}

func stallCount(rl *RateLimiter, ip string) int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if a, ok := rl.stalls[limiterKey(ip)]; ok {
		return a.count
	}
	return 0
}

// shrinkOverBudgetReadBounds pins overBudgetReadDeadline to d for one test.
// The bounds are package-level, so callers must not run in parallel.
func shrinkOverBudgetReadBounds(t *testing.T, d time.Duration) {
	t.Helper()
	floor, ceil := overBudgetReadFloor, overBudgetReadCeil
	overBudgetReadFloor, overBudgetReadCeil = d, d
	t.Cleanup(func() { overBudgetReadFloor, overBudgetReadCeil = floor, ceil })
}

// A request that carries junk signature metadata is refused before its body is
// reserved from the pool or read, so a few sources can't fill the pool with
// bodies that never arrive and lock every signed request out.
func TestPreAuthBodyPoolNotReservedForJunkSignature(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	const share = 1 << 20
	rl.SetPreAuthBodyBudget(share * preAuthBodyShareDivisor)
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	type result struct {
		code   int
		reason string
	}
	bodies := make([]*blockingBody, 4)
	results := make(chan result, len(bodies))
	for i := range bodies {
		bodies[i] = newBlockingBody(t)
		req := junkSignedRequest(bodies[i], fmt.Sprintf("203.0.113.%d:1", 10+i))
		go func() {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			results <- result{rec.Code, rec.Header().Get("X-Portwing-Reason")}
		}()
	}
	for range bodies {
		select {
		case res := <-results:
			if res.code != http.StatusUnauthorized {
				t.Fatalf("junk signature: status %d, want 401", res.code)
			}
			if res.reason == "" {
				t.Fatal("junk signature: X-Portwing-Reason not set")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("junk signature request is blocked in its body read")
		}
	}
	for i, b := range bodies {
		if b.read.Load() {
			t.Fatalf("body %d of a junk signature request was read", i)
		}
	}
	requireBodyPoolEmpty(t, rl)

	body := []byte("hello")
	good := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body)))
	good.RemoteAddr = "203.0.113.50:1"
	signEd25519Request(t, good, body, priv, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, good)
	if rec.Code != http.StatusOK {
		t.Fatalf("signed request after the junk ones: status %d, want 200", rec.Code)
	}
}

// Well-formed signature headers from a key the registry doesn't hold are
// refused the same way.
func TestPreAuthBodyPoolNotReservedForUnknownKey(t *testing.T) {
	t.Parallel()
	ed, _ := setupEd25519(t)
	_, stranger, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rl := NewRateLimiter()
	defer rl.Stop()
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	probe := &readProbe{}
	req := httptest.NewRequest(http.MethodPost, "/", io.NopCloser(probe))
	req.ContentLength = 5
	req.RemoteAddr = "203.0.113.60:1"
	signEd25519Request(t, req, []byte("hello"), stranger, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown key: status %d, want 401", rec.Code)
	}
	if rec.Header().Get("X-Portwing-Reason") == "" {
		t.Fatal("unknown key: X-Portwing-Reason not set")
	}
	if probe.read.Load() {
		t.Fatal("the body of an unknown-key request was read")
	}
	requireBodyPoolEmpty(t, rl)
}

// Refusing junk signature metadata before the body still counts it as a failed
// attempt, so one source can't send it indefinitely.
func TestJunkSignedBodyCountsTowardLockout(t *testing.T) {
	t.Parallel()
	ed, _ := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	for i := 1; i <= rl.maxFails+1; i++ {
		probe := &readProbe{}
		req := junkSignedRequest(probe, "203.0.113.70:1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		want := http.StatusUnauthorized
		if i > rl.maxFails {
			want = http.StatusTooManyRequests
		}
		if rec.Code != want {
			t.Fatalf("junk request %d: status %d, want %d", i, rec.Code, want)
		}
		if probe.read.Load() {
			t.Fatalf("junk request %d: body was read", i)
		}
		requireBodyPoolEmpty(t, rl)
	}
}

// A body that is held past the reduced read allowance and then abandoned by
// the client spends the stall budget, so a source can't re-open it forever.
// Not parallel: it shrinks authBodyReadDeadline and the over-budget bounds.
func TestAbortedPreAuthBodyReadSpendsStallBudget(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 10*time.Second)
	shrinkOverBudgetReadBounds(t, 50*time.Millisecond)
	ts, rl, priv, _ := newOverBudgetServer(t)

	for i := 0; i < rl.maxFails; i++ {
		if rl.stallBudgetSpent(overBudgetIP) {
			t.Fatalf("stall budget spent after only %d aborts", i)
		}
		c := dialSigned(t, ts, priv, []byte("hello"), false)
		waitForBodyReserved(t, rl, 5)
		time.Sleep(2 * overBudgetReadDeadline())
		_ = c.Close()
		waitForBodyReserved(t, rl, 0)
		want := i + 1
		deadline := time.Now().Add(2 * time.Second)
		for stallCount(rl, overBudgetIP) != want {
			if time.Now().After(deadline) {
				t.Fatalf("after %d aborts the source has %d stalls, want %d", want, stallCount(rl, overBudgetIP), want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if !rl.stallBudgetSpent(overBudgetIP) {
		t.Fatal("stall budget not spent after the aborted reads")
	}
}

// A client that goes away at once, well inside the read allowance, isn't
// penalised.
// Not parallel: it shrinks authBodyReadDeadline and the over-budget bounds.
func TestQuickAbortedPreAuthBodyReadRecordsNoStall(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 30*time.Second)
	shrinkOverBudgetReadBounds(t, 5*time.Second)
	ts, rl, priv, _ := newOverBudgetServer(t)

	c := dialSigned(t, ts, priv, []byte("hello"), false)
	waitForBodyReserved(t, rl, 5)
	_ = c.Close()
	waitForBodyReserved(t, rl, 0)
	time.Sleep(50 * time.Millisecond)
	if n := stallEntries(rl); n != 0 {
		t.Fatalf("a quick abort recorded %d stall entries, want none", n)
	}
}
