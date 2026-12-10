// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"errors"
	"io"
	"math/bits"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestArgon2idVerifyRejectsOversizedHash(t *testing.T) {
	t.Parallel()
	if bits.UintSize < 64 {
		t.Skip("a hash past uint32 max cannot exist on a 32-bit platform")
	}
	// The slice is never touched, so the untouched pages are never committed.
	p := &Argon2idParams{Hash: make([]byte, 1<<32+1)}
	if p.Verify("anything") {
		t.Fatal("a hash longer than uint32 max must never verify")
	}
}

// The second cache check in VerifyWithCapacity covers a request that passed the
// first one before another request primed the cache. Whichever way the race
// lands, a right token verifies and a wrong one never does.
func TestArgon2VerifierConcurrentPrimingStaysCorrect(t *testing.T) {
	t.Parallel()
	const goroutines = 8
	for range 200 {
		v := newArgon2Verifier(&Argon2idParams{})
		v.slowVerify = func(tok string) bool { return tok == "right" }
		var wg sync.WaitGroup
		start := make(chan struct{})
		var wrong atomic.Int32
		for i := range goroutines {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if i%2 == 0 {
					if valid, attempted := v.VerifyWithCapacity("right"); attempted && !valid {
						wrong.Add(1)
					}
					return
				}
				if valid, _ := v.VerifyWithCapacity("wrong"); valid {
					wrong.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if wrong.Load() != 0 {
			t.Fatalf("%d verifications returned the wrong answer", wrong.Load())
		}
	}
}

func TestRateLimiterCleanupSweepsOnTicker(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rl := NewRateLimiter()
		defer rl.Stop()
		rl.mu.Lock()
		rl.attempts["203.0.113.1"] = &ipAttempts{count: 1, firstFail: time.Now()}
		rl.mu.Unlock()

		// The window is a minute and the sweep runs every five.
		time.Sleep(5*time.Minute + time.Second)
		synctest.Wait()

		rl.mu.Lock()
		_, still := rl.attempts["203.0.113.1"]
		rl.mu.Unlock()
		if still {
			t.Fatal("the ticker sweep left an expired entry behind")
		}
	})
}

func TestIsRateLimitedIgnoresEntryWithoutFailure(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.mu.Lock()
	rl.attempts[limiterKey("203.0.113.2")] = &ipAttempts{count: 99, inFlight: 1}
	rl.mu.Unlock()
	if rl.IsRateLimited("203.0.113.2") {
		t.Fatal("an entry with no recorded failure must not limit the source")
	}
}

func TestPreAuthBodyFitsWhenPoolDisabled(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.SetPreAuthBodyBudget(-1)
	if !rl.preAuthBodyFits(maxSignedComposeBodyBytes) {
		t.Fatal("a disabled pool must fit any body")
	}
}

func TestPreAuthBodyChargeGrowRefusedAfterRelease(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	c, ok := rl.beginPreAuthBody("203.0.113.3", 1<<20)
	if !ok {
		t.Fatal("setup: charge refused")
	}
	c.release()
	if c.grow(1 << 10) {
		t.Fatal("a released charge must not grow")
	}
	requireBodyPoolEmpty(t, rl)
}

// A signed body larger than the source's share is refused before admission,
// without reading it.
func TestAuthMiddlewareRefusesBodyOverSourceShareUpFront(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.SetPreAuthBodyBudget(4) // a share of one byte
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	probe := &readProbe{}
	body := []byte("0123456789")
	req := httptest.NewRequest(http.MethodPost, "/", io.NopCloser(probe))
	req.ContentLength = int64(len(body))
	req.RemoteAddr = "203.0.113.4:1"
	signEd25519Request(t, req, body, priv, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if probe.read.Load() {
		t.Fatal("the body was read before the share check refused it")
	}
	if got.Load() != 0 {
		t.Fatal("the downstream handler ran")
	}
	requireBodyPoolEmpty(t, rl)
}

// A large compose body that wins its slot but not its pool charge is refused
// and gives the slot back.
func TestAuthMiddlewareLargeComposeOverShareReleasesSlot(t *testing.T) {
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.SetPreAuthBodyBudget(4 << 20) // a 1 MiB share
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))
	t.Cleanup(func() {
		for len(largeSignedBodySlots) > 0 {
			<-largeSignedBodySlots
		}
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, signedComposeRequestFrom(t, priv, 2<<20, "203.0.113.5:1"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if len(largeSignedBodySlots) != 0 {
		t.Fatal("a refused large body kept its large slot")
	}
	if got.Load() != 0 {
		t.Fatal("the downstream handler ran")
	}
	requireBodyPoolEmpty(t, rl)
}

// A request whose method net/http cannot build an outbound request from is
// answered with a 500, not forwarded.
func TestHandleDockerProxyRejectsUnbuildableRequest(t *testing.T) {
	t.Parallel()
	s := &Server{}
	req := &http.Request{
		Method: "BAD METHOD",
		URL:    &url.URL{Path: "/containers/json"},
		Header: make(http.Header),
	}
	rec := httptest.NewRecorder()
	s.handleDockerProxy(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
}

func newHijackFixture(t *testing.T) (hrw *hijackableResponseWriter, peer net.Conn) {
	t.Helper()
	clientSide, serverSide := net.Pipe()
	t.Cleanup(func() {
		_ = clientSide.Close()
		_ = serverSide.Close()
	})
	return &hijackableResponseWriter{
		conn: serverSide,
		buf:  bufio.NewReadWriter(bufio.NewReader(serverSide), bufio.NewWriter(serverSide)),
		hdr:  make(http.Header),
	}, clientSide
}

func TestHandleDockerHijackRejectsUnbuildableRequest(t *testing.T) {
	t.Parallel()
	client, stopDocker := newStubDockerClient(t)
	defer stopDocker()
	s := newExecStartServer(t, client, 1, 0)
	dockerConn, dockerPeer := net.Pipe()
	defer dockerPeer.Close()
	s.dockerDialer = func(string, string) (net.Conn, error) { return dockerConn, nil }

	hrw, peer := newHijackFixture(t)
	response := captureHijackedResponse(peer)
	req := &http.Request{
		Method: "BAD METHOD",
		URL:    &url.URL{Path: "/exec/abc123/start"},
		Header: make(http.Header),
	}
	s.handleDockerHijack(hrw, req)
	requireBadGatewayResponse(t, response)
}

// When shutdown starts while the daemon is being dialled, the fresh daemon
// connection is closed instead of being tracked, and nothing is relayed.
func TestHandleDockerHijackClosesDaemonConnectionWhenShuttingDown(t *testing.T) {
	t.Parallel()
	client, stopDocker := newStubDockerClient(t)
	defer stopDocker()
	s := newExecStartServer(t, client, 1, 0)
	dockerConn, dockerPeer := net.Pipe()
	defer dockerPeer.Close()
	s.dockerDialer = func(string, string) (net.Conn, error) {
		s.hijackMu.Lock()
		s.shuttingDown = true
		s.hijackMu.Unlock()
		return dockerConn, nil
	}

	hrw, _ := newHijackFixture(t)
	s.handleDockerHijack(hrw, httptest.NewRequest(http.MethodPost, "/exec/abc123/start", strings.NewReader(`{}`)))

	// The handler has returned, so a closed daemon side reads EOF at once.
	if n, err := dockerPeer.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("daemon connection read = (%d, %v), want (0, EOF)", n, err)
	}
}

// Two readers growing one charge to the same size race for the pool lock; the
// loser finds the grant already taken. Either order must leave both satisfied
// and the pool charged once.
func TestPreAuthBodyChargeConcurrentGrowChargesOnce(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	const readers = 8
	for range 500 {
		c, ok := rl.beginPreAuthBody("203.0.113.6", 1<<20)
		if !ok {
			t.Fatal("setup: charge refused")
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var refused atomic.Int32
		for range readers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if !c.grow(preAuthBodyGrant + 1) {
					refused.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if refused.Load() != 0 {
			t.Fatalf("%d concurrent grows were refused", refused.Load())
		}
		if got := c.held.Load(); got < preAuthBodyGrant+1 {
			t.Fatalf("charge holds %d bytes, want at least %d", got, preAuthBodyGrant+1)
		}
		c.release()
	}
	requireBodyPoolEmpty(t, rl)
}
