// SPDX-License-Identifier: MIT

package server

import (
	"crypto/ed25519"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// idleSignedRequest is a request with a registered key ID, a body it declares
// at declared bytes, and a body that never delivers.
func idleSignedRequest(t *testing.T, h http.Handler, priv ed25519.PrivateKey, body *abortBody, addr string, declared int64, results chan<- int) {
	t.Helper()
	req := forgedSignedRequest(t, priv, body, addr)
	req.ContentLength = declared
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		results <- rec.Code
	}()
}

// The pool grant is taken after per-source admission, so connections that wait
// in the admission queue with a big declared body and nothing sent hold
// nothing. One source's holders are bounded by its pre-auth slots, not by how
// many connections it opens, and another source still gets its request
// through meanwhile.
// Not parallel: it shrinks authBodyReadDeadline.
func TestPreAuthBodyGrantWaitsForAdmission(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 500*time.Millisecond)
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	// An 8 MiB pool gives each source 2 MiB, so the 48 grants below (3 MiB)
	// would not all fit if every connection took one.
	rl.SetPreAuthBodyBudget(8 << 20)
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	const conns = 48
	results := make(chan int, conns)
	bodies := make([]*abortBody, conns)
	for i := range conns {
		bodies[i] = newAbortBody()
		idleSignedRequest(t, h, priv, bodies[i], fmt.Sprintf("203.0.113.9:%d", 1000+i), maxSignedBodyBytes, results)
	}
	t.Cleanup(func() {
		for _, b := range bodies {
			b.abort()
		}
	})

	holdCap := int64(defaultMaxPreAuth) * preAuthBodyGrant
	waitForBodyReserved(t, rl, holdCap)

	// A second source reserves and completes while the first one's queue waits.
	payload := []byte("hello")
	good := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(payload)))
	good.RemoteAddr = "203.0.113.50:1"
	signEd25519Request(t, good, payload, priv, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, good)
	if rec.Code != http.StatusOK {
		t.Fatalf("legitimate request from another source while idle connections wait: status %d, want 200", rec.Code)
	}

	// The queued connections time out in admission with 503. Until they do,
	// and after, the pool holds only what the slot holders took.
	queued := conns - defaultMaxPreAuth
	timedOut := 0
	deadline := time.After(5 * time.Second)
	for timedOut < queued {
		select {
		case code := <-results:
			if code != http.StatusServiceUnavailable {
				t.Fatalf("queued connection answered %d, want 503", code)
			}
			timedOut++
		case <-time.After(10 * time.Millisecond):
			if total, _ := bodyReserved(rl); total > holdCap {
				t.Fatalf("one source holds %d bytes of the pool, want at most %d", total, holdCap)
			}
		case <-deadline:
			t.Fatalf("%d of %d queued connections timed out", timedOut, queued)
		}
	}
	if total, _ := bodyReserved(rl); total != holdCap {
		t.Fatalf("pool holds %d bytes after the queue timed out, want %d", total, holdCap)
	}

	// The slot holders end, and the accounting returns to zero.
	for _, b := range bodies {
		b.abort()
	}
	for range defaultMaxPreAuth {
		select {
		case <-results:
		case <-time.After(5 * time.Second):
			t.Fatal("a slot holder never ended")
		}
	}
	requireBodyPoolEmpty(t, rl)
}

// A request that holds its slot but is refused its grant gives the slot back.
func TestPreAuthBodyGrantRefusalReleasesAdmissionSlot(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	// 1 MiB pool, 256 KiB per source: four grants.
	const grants = 4
	const declared = 200 << 10
	rl.SetPreAuthBodyBudget(grants * preAuthBodyGrant * preAuthBodyShareDivisor)
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	results := make(chan int, grants+1)
	bodies := make([]*abortBody, grants)
	for i := range grants {
		bodies[i] = newAbortBody()
		idleSignedRequest(t, h, priv, bodies[i], fmt.Sprintf("203.0.113.9:%d", 1000+i), declared, results)
	}
	t.Cleanup(func() {
		for _, b := range bodies {
			b.abort()
		}
	})
	waitForBodyReserved(t, rl, grants*preAuthBodyGrant)

	// A finite body that is never meant to be read: a regression that admits
	// the request reaches it and fails the assertions instead of blocking.
	probe := &readProbe{}
	refused := forgedSignedRequest(t, priv, probe, "203.0.113.9:2000")
	refused.ContentLength = declared
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, refused)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("request past its source's share: status %d, want 429", rec.Code)
	}
	if probe.read.Load() {
		t.Fatal("the refused request's body was read")
	}

	rl.preAuthMu.Lock()
	refs := rl.preAuth[limiterKey("203.0.113.9")].refs
	rl.preAuthMu.Unlock()
	if refs != grants {
		t.Fatalf("source holds %d admission slots with %d readers, want the refused request's slot back", refs, grants)
	}
	if total, _ := bodyReserved(rl); total != grants*preAuthBodyGrant {
		t.Fatalf("pool holds %d bytes after the refusal, want %d", total, grants*preAuthBodyGrant)
	}
	for _, b := range bodies {
		b.abort()
	}
	for range grants {
		select {
		case <-results:
		case <-time.After(5 * time.Second):
			t.Fatal("a reader never ended")
		}
	}
	requireBodyPoolEmpty(t, rl)
}
