// SPDX-License-Identifier: MIT

package server

import (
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

func stallCount(rl *RateLimiter, ip string) int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if a, ok := rl.stalls[limiterKey(ip)]; ok {
		return a.count
	}
	return 0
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

// A body the client abandons spends the stall budget, so a source can't
// re-open it forever. The eleventh abort, once the budget is spent, is
// answered 429.
// Not parallel: it shrinks authBodyReadDeadline.
func TestAbortedPreAuthBodyReadSpendsStallBudget(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 10*time.Second)
	ts, rl, priv, _ := newOverBudgetServer(t)

	for i := 0; i < rl.maxFails; i++ {
		if rl.stallBudgetSpent(overBudgetIP) {
			t.Fatalf("stall budget spent after only %d aborts", i)
		}
		c := dialSigned(t, ts, priv, []byte("hello"), false)
		waitForBodyReserved(t, rl, 5)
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

	// Half-close so the client can still read the answer to the abort.
	c := dialSigned(t, ts, priv, []byte("hello"), false)
	waitForBodyReserved(t, rl, 5)
	if err := c.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if code := readStatus(t, c, 3*time.Second); code != http.StatusTooManyRequests {
		t.Fatalf("abort past the stall budget: status %d, want 429", code)
	}
	waitForBodyReserved(t, rl, 0)
	if n := stallCount(rl, overBudgetIP); n != rl.maxFails {
		t.Fatalf("stall count %d after the extra abort, want it held at %d", n, rl.maxFails)
	}
}

// A client that goes away at once still spends the stall budget. Without that,
// aborting just under any time threshold would make re-opening a reserved read
// free.
// Not parallel: it shrinks authBodyReadDeadline.
func TestQuickAbortedPreAuthBodyReadRecordsStall(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 30*time.Second)
	ts, rl, priv, _ := newOverBudgetServer(t)

	c := dialSigned(t, ts, priv, []byte("hello"), false)
	waitForBodyReserved(t, rl, 5)
	_ = c.Close()
	waitForBodyReserved(t, rl, 0)
	deadline := time.Now().Add(2 * time.Second)
	for stallCount(rl, overBudgetIP) != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("a quick abort left %d stalls, want 1", stallCount(rl, overBudgetIP))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// abortBody blocks its read until abort, then fails it the way a reset
// connection does.
type abortBody struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	stop    sync.Once
}

func newAbortBody() *abortBody {
	return &abortBody{started: make(chan struct{}), release: make(chan struct{})}
}

func (b *abortBody) Read([]byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	return 0, io.ErrUnexpectedEOF
}

func (b *abortBody) abort() { b.stop.Do(func() { close(b.release) }) }

// forgedSignedRequest carries a registered key ID, which isn't secret, and a
// well-formed signature that was never made with its key, over a chunked body.
func forgedSignedRequest(t *testing.T, priv ed25519.PrivateKey, body io.Reader, remoteAddr string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/", io.NopCloser(body))
	r.ContentLength = -1
	r.RemoteAddr = remoteAddr
	signEd25519Request(t, r, []byte("x"), priv, time.Now().Unix(), freshNonce(t))
	r.Header.Set(auth.HeaderSignature, strings.Repeat("A", 86))
	return r
}

// startForgedRead begins a forged-signature request that stalls in its body
// read and waits until it is there.
func startForgedRead(t *testing.T, h http.Handler, priv ed25519.PrivateKey, ip string) (*abortBody, <-chan int) {
	t.Helper()
	body := newAbortBody()
	t.Cleanup(body.abort)
	req := forgedSignedRequest(t, priv, body, ip)
	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		done <- rec.Code
	}()
	select {
	case <-body.started:
	case code := <-done:
		t.Fatalf("forged request from %s answered %d without reaching its body read", ip, code)
	case <-time.After(2 * time.Second):
		t.Fatalf("forged request from %s never reached its body read", ip)
	}
	return body, done
}

// Sources that hold a registered key ID but not its private key can reach the
// body read with a forged signature. Once their aborted reads have spent the
// stall budget they are held to one read each, so they can't keep the pool
// full and a correctly signed upload from another source still gets through.
func TestForgedSignatureAbortsCannotHoldPoolOnceStallBudgetSpent(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	const share = 2 << 20
	rl.SetPreAuthBodyBudget(share * preAuthBodyShareDivisor)
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	attackers := []string{"203.0.113.21", "203.0.113.22", "203.0.113.23", "203.0.113.24"}
	for _, ip := range attackers {
		for i := 0; i < rl.maxFails; i++ {
			body, done := startForgedRead(t, h, priv, ip+":1")
			body.abort()
			select {
			case code := <-done:
				if code != http.StatusBadRequest {
					t.Fatalf("%s abort %d: status %d, want 400", ip, i+1, code)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s abort %d: no answer", ip, i+1)
			}
		}
		if !rl.stallBudgetSpent(ip) {
			t.Fatalf("%s: stall budget not spent after %d aborts", ip, rl.maxFails)
		}
	}
	requireBodyPoolEmpty(t, rl)

	// Each source now gets one read at a time. Its second is refused at once.
	var held []*abortBody
	for _, ip := range attackers {
		body, _ := startForgedRead(t, h, priv, ip+":1")
		held = append(held, body)
		second := forgedSignedRequest(t, priv, newAbortBody(), ip+":1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, second)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("%s second concurrent read: status %d, want 429", ip, rec.Code)
		}
	}
	reserved, _ := bodyReserved(rl)
	if want := int64(len(attackers)) * maxSignedBodyBytes; reserved != want {
		t.Fatalf("pool holds %d bytes with every attacker reading, want %d", reserved, want)
	}

	payload := []byte("hello")
	good := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(payload)))
	good.RemoteAddr = "203.0.113.50:1"
	signEd25519Request(t, good, payload, priv, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, good)
	if rec.Code != http.StatusOK {
		t.Fatalf("signed upload while the spent sources hold their reads: status %d, want 200", rec.Code)
	}
	for _, b := range held {
		b.abort()
	}
}
