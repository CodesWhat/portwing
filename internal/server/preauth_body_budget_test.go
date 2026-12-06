// SPDX-License-Identifier: MIT

package server

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func bodyReserved(rl *RateLimiter) (total int64, sources int) {
	rl.bodyBudgetMu.Lock()
	defer rl.bodyBudgetMu.Unlock()
	return rl.bodyReserved, len(rl.bodyBySource)
}

// reservePreAuthBody charges the whole of want at once: the per-source share
// check first, then the full amount against the source and the pool. It is the
// behavior before charges grew with the body, kept as a helper for tests of the
// pool's limits.
func (rl *RateLimiter) reservePreAuthBody(ip string, want int64) (func(), bool) {
	c, ok := rl.beginPreAuthBody(ip, want)
	if !ok {
		return nil, false
	}
	if !c.grow(max(want, 1)) {
		c.release()
		return nil, false
	}
	return c.release, true
}

func requireBodyPoolEmpty(t *testing.T, rl *RateLimiter) {
	t.Helper()
	if total, sources := bodyReserved(rl); total != 0 || sources != 0 {
		t.Fatalf("pre-auth body pool still holds %d bytes across %d sources, want none", total, sources)
	}
}

func waitForBodyReserved(t *testing.T, rl *RateLimiter, want int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if total, _ := bodyReserved(rl); total == want {
			return
		}
		if time.Now().After(deadline) {
			total, _ := bodyReserved(rl)
			t.Fatalf("pre-auth body pool holds %d bytes, want %d", total, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// One source can hold only its share of the pool, another source still gets
// in, and a release hands the share back.
func TestPreAuthBodyPoolOneSourceCannotExhaustIt(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	const share = 1 << 20
	rl.SetPreAuthBodyBudget(share * preAuthBodyShareDivisor)

	release, ok := rl.reservePreAuthBody("203.0.113.1", share)
	if !ok {
		t.Fatal("a source must be able to take its whole share")
	}
	if _, ok := rl.reservePreAuthBody("203.0.113.1", 1); ok {
		t.Fatal("a source past its share must be refused")
	}
	other, ok := rl.reservePreAuthBody("203.0.113.2", share)
	if !ok {
		t.Fatal("a second source must still get in while the first holds its share")
	}
	release()
	again, ok := rl.reservePreAuthBody("203.0.113.1", share)
	if !ok {
		t.Fatal("a released share must be available again")
	}
	other()
	again()
	requireBodyPoolEmpty(t, rl)
}

// Sources are keyed like the failure limits: every address in one IPv6 /64
// shares one share.
func TestPreAuthBodyPoolKeysIPv6ByPrefix(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.SetPreAuthBodyBudget(8 << 20)

	release, ok := rl.reservePreAuthBody("2001:db8:1:2::1", 2<<20)
	if !ok {
		t.Fatal("first reservation refused")
	}
	defer release()
	if _, ok := rl.reservePreAuthBody("2001:db8:1:2:ffff::9", 1); ok {
		t.Fatal("another address in the same /64 must share the source's share")
	}
	other, ok := rl.reservePreAuthBody("2001:db8:1:3::1", 1)
	if !ok {
		t.Fatal("a different /64 is a different source")
	}
	other()
}

// Enough distinct sources can spend the whole pool, and the pool then refuses
// the next source until something is released.
func TestPreAuthBodyPoolRefusesPastTotal(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	const share = 1 << 20
	rl.SetPreAuthBodyBudget(share * preAuthBodyShareDivisor)

	var releases []func()
	for i := 0; i < preAuthBodyShareDivisor; i++ {
		release, ok := rl.reservePreAuthBody("198.51.100."+string(rune('1'+i)), share)
		if !ok {
			t.Fatalf("source %d refused before the pool was spent", i)
		}
		releases = append(releases, release)
	}
	if _, ok := rl.reservePreAuthBody("198.51.100.99", 1); ok {
		t.Fatal("a spent pool must refuse a new source")
	}
	releases[0]()
	release, ok := rl.reservePreAuthBody("198.51.100.99", share)
	if !ok {
		t.Fatal("a released share must let a new source in")
	}
	release()
	for _, r := range releases[1:] {
		r()
	}
	requireBodyPoolEmpty(t, rl)
}

// A request bigger than the per-source share is refused outright, not clamped
// to the share: the pool must record what the body can actually buffer.
func TestPreAuthBodyPoolRefusesOversizeRequest(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.SetPreAuthBodyBudget(8 << 20)

	if _, ok := rl.reservePreAuthBody("203.0.113.5", maxSignedComposeBodyBytes); ok {
		t.Fatal("a request bigger than the share must be refused")
	}
	requireBodyPoolEmpty(t, rl)
	release, ok := rl.reservePreAuthBody("203.0.113.5", 2<<20)
	if !ok {
		t.Fatal("a request of exactly the share must be admitted")
	}
	release()
	requireBodyPoolEmpty(t, rl)
}

// With the defaults a full 32 MiB compose upload fits in a source's share, four
// of them from four sources are charged their full 128 MiB, and a fifth source
// is refused until one is released.
func TestPreAuthBodyPoolChargesFullComposeUploads(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()

	var releases []func()
	for i := 0; i < 4; i++ {
		release, ok := rl.reservePreAuthBody("198.51.100."+string(rune('1'+i)), maxSignedComposeBodyBytes)
		if !ok {
			t.Fatalf("32 MiB upload from source %d refused while the pool had room", i)
		}
		releases = append(releases, release)
	}
	if total, sources := bodyReserved(rl); total != 4*maxSignedComposeBodyBytes || sources != 4 {
		t.Fatalf("pool holds %d bytes across %d sources, want %d across 4", total, sources, 4*maxSignedComposeBodyBytes)
	}
	if total, _ := bodyReserved(rl); total != defaultPreAuthBodyBudget {
		t.Fatalf("four 32 MiB uploads hold %d bytes, want the whole %d pool", total, defaultPreAuthBodyBudget)
	}
	if _, ok := rl.reservePreAuthBody("198.51.100.5", maxSignedComposeBodyBytes); ok {
		t.Fatal("a fifth 32 MiB upload must be refused by the spent pool")
	}
	if _, ok := rl.reservePreAuthBody("198.51.100.5", 1); ok {
		t.Fatal("a spent pool must refuse even one byte")
	}
	releases[0]()
	release, ok := rl.reservePreAuthBody("198.51.100.5", maxSignedComposeBodyBytes)
	if !ok {
		t.Fatal("a released upload must make room for the fifth source")
	}
	release()
	for _, r := range releases[1:] {
		r()
	}
	requireBodyPoolEmpty(t, rl)
}

func TestPreAuthBodyPoolReleaseIsIdempotent(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.SetPreAuthBodyBudget(8 << 20)

	release, _ := rl.reservePreAuthBody("203.0.113.6", 100)
	held, _ := rl.reservePreAuthBody("203.0.113.7", 100)
	release()
	release()
	if total, _ := bodyReserved(rl); total != 100 {
		t.Fatalf("a second release changed the pool: %d bytes held, want 100", total)
	}
	held()
	requireBodyPoolEmpty(t, rl)
}

func TestPreAuthBodyPoolDefaultAndDisabled(t *testing.T) {
	t.Parallel()
	def := NewRateLimiter()
	defer def.Stop()
	if _, ok := def.reservePreAuthBody("203.0.113.8", defaultPreAuthBodyBudget/preAuthBodyShareDivisor); !ok {
		t.Fatal("default pool must give a source 1/4 of 128 MiB")
	}
	if _, ok := def.reservePreAuthBody("203.0.113.8", 1); ok {
		t.Fatal("default pool must stop a source at 1/4 of 128 MiB")
	}

	off := NewRateLimiter()
	defer off.Stop()
	off.SetPreAuthBodyBudget(-1)
	for i := 0; i < 100; i++ {
		if _, ok := off.reservePreAuthBody("203.0.113.9", maxSignedComposeBodyBytes); !ok {
			t.Fatal("a disabled pool must never refuse")
		}
	}
	requireBodyPoolEmpty(t, off)
}

func TestPreAuthBodyWant(t *testing.T) {
	t.Parallel()
	small := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader("12345"))
	if got := preAuthBodyWant(small); got != 5 {
		t.Errorf("declared 5 bytes: want %d", got)
	}
	unknown := httptest.NewRequest(http.MethodPost, "/x", io.NopCloser(strings.NewReader("12345")))
	unknown.ContentLength = -1
	if got := preAuthBodyWant(unknown); got != maxSignedBodyBytes {
		t.Errorf("chunked body: want the %d cap, got %d", maxSignedBodyBytes, got)
	}
	lying := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader("12345"))
	lying.ContentLength = 100 << 20
	if got := preAuthBodyWant(lying); got != maxSignedBodyBytes {
		t.Errorf("oversize declared length: want the %d cap, got %d", maxSignedBodyBytes, got)
	}
	compose := httptest.NewRequest(http.MethodPost, composePath, strings.NewReader("12345"))
	compose.ContentLength = -1
	if got := preAuthBodyWant(compose); got != maxSignedComposeBodyBytes {
		t.Errorf("chunked compose: want the %d cap, got %d", maxSignedComposeBodyBytes, got)
	}
}

type readProbe struct{ read atomic.Bool }

func (f *readProbe) Read([]byte) (int, error) {
	f.read.Store(true)
	return 0, io.EOF
}

// Through the middleware: a source holding its whole share mid-read gets its
// next signed request refused with 429 before that body is read, another
// source is unaffected, and the share comes back when the held request ends.
func TestAuthMiddlewarePreAuthBodyPoolIsolatesSources(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	const share = 1 << 20
	rl.SetPreAuthBodyBudget(share * preAuthBodyShareDivisor)
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	pr, pw := io.Pipe()
	held := httptest.NewRequest(http.MethodPost, "/", pr)
	held.ContentLength = share
	held.RemoteAddr = "203.0.113.20:1"
	signEd25519Request(t, held, nil, priv, time.Now().Unix(), freshNonce(t))
	heldDone := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, held)
		heldDone <- rec.Code
	}()
	// The held request has declared the share, but only what has arrived is
	// charged, so send all of it.
	go func() { _, _ = pw.Write(make([]byte, share)) }()
	waitForBodyReserved(t, rl, share)

	probe := &readProbe{}
	second := httptest.NewRequest(http.MethodPost, "/", io.NopCloser(probe))
	second.ContentLength = 10
	second.RemoteAddr = "203.0.113.20:2"
	signEd25519Request(t, second, []byte("0123456789"), priv, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, second)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("source over its share: status %d, want 429", rec.Code)
	}
	if probe.read.Load() {
		t.Fatal("a refused request's body was read")
	}

	body := []byte("hello")
	third := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body)))
	third.RemoteAddr = "203.0.113.21:1"
	signEd25519Request(t, third, body, priv, time.Now().Unix(), freshNonce(t))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, third)
	if rec.Code != http.StatusOK {
		t.Fatalf("a different source: status %d, want 200", rec.Code)
	}

	_ = pw.CloseWithError(errors.New("client went away"))
	select {
	case <-heldDone:
	case <-time.After(2 * time.Second):
		t.Fatal("held request never ended")
	}
	requireBodyPoolEmpty(t, rl)
}

// The reservation is returned when the body read times out.
// Not parallel: it shrinks authBodyReadDeadline.
func TestPreAuthBodyReservationReleasedOnReadTimeout(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 300*time.Millisecond)
	ts, rl, priv, _ := newOverBudgetServer(t)

	c := dialSigned(t, ts, priv, []byte("hello"), false)
	waitForBodyReserved(t, rl, 5)
	if code := readStatus(t, c, 3*time.Second); code != http.StatusRequestTimeout {
		t.Fatalf("stalled body: status %d, want 408", code)
	}
	waitForBodyReserved(t, rl, 0)
	requireBodyPoolEmpty(t, rl)
}

// The reservation is returned when verification fails and when the body is
// refused as too large.
func TestPreAuthBodyReservationReleasedOnErrorPaths(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	bad := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("tampered"))
	bad.RemoteAddr = "203.0.113.30:1"
	signEd25519Request(t, bad, []byte("original"), priv, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, bad)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered body: status %d, want 401", rec.Code)
	}
	requireBodyPoolEmpty(t, rl)

	big := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", maxSignedBodyBytes+1)))
	big.RemoteAddr = "203.0.113.30:2"
	signEd25519Request(t, big, nil, priv, time.Now().Unix(), freshNonce(t))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, big)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize body: status %d, want 413", rec.Code)
	}
	requireBodyPoolEmpty(t, rl)
}

// A large compose body reserves from the pool too, and a refusal there frees
// the large slot it had taken.
// Not parallel: it uses the package-level largeSignedBodySlots.
func TestPreAuthBodyPoolCoversLargeComposeBody(t *testing.T) {
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.SetPreAuthBodyBudget(8 << 20)
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))
	t.Cleanup(func() {
		for len(largeSignedBodySlots) > 0 {
			<-largeSignedBodySlots
		}
	})

	const addr = "203.0.113.60:1"
	hold, ok := rl.reservePreAuthBody("203.0.113.60", 1)
	if !ok {
		t.Fatal("setup: reservation refused")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, signedComposeRequestFrom(t, priv, 2<<20, addr))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("large body from a source at its share: status %d, want 429", rec.Code)
	}
	if len(largeSignedBodySlots) != 0 {
		t.Fatal("a refused large body kept its large slot")
	}
	hold()

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, signedComposeRequestFrom(t, priv, 2<<20, addr))
	if rec.Code != http.StatusOK {
		t.Fatalf("large body from a source with room: status %d, want 200", rec.Code)
	}
	if got.Load() != 2<<20 {
		t.Fatalf("handler saw %d bytes, want %d", got.Load(), 2<<20)
	}
	requireBodyPoolEmpty(t, rl)
}

func TestNewServerAppliesPreAuthBodyBudget(t *testing.T) {
	t.Parallel()
	client, cleanup := newStubDockerClient(t)
	defer cleanup()

	cfg := minimalConfig()
	cfg.PreAuthBodyBudget = 8 << 20
	s, err := NewServer(cfg, client, &stubServerAdapter{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if _, ok := s.rateLimiter.reservePreAuthBody("203.0.113.70", 2<<20); !ok {
		t.Fatal("setup: first reservation refused")
	}
	if _, ok := s.rateLimiter.reservePreAuthBody("203.0.113.70", 1); ok {
		t.Fatal("the configured 8 MiB pool must hold a source to 2 MiB")
	}

	cfg = minimalConfig()
	cfg.PreAuthBodyBudget = -1
	s, err = NewServer(cfg, client, &stubServerAdapter{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	for i := 0; i < 20; i++ {
		if _, ok := s.rateLimiter.reservePreAuthBody("203.0.113.71", maxSignedComposeBodyBytes); !ok {
			t.Fatal("a disabled pool must never refuse")
		}
	}
}
