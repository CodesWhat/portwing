// SPDX-License-Identifier: MIT

package server

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/metrics"
)

// A signed request is charged for the bytes that have arrived, not the body it
// declares, so a caller that declares a lot and sends little holds only the
// initial grant.

// trickleRequest starts a signed request from addr declaring declared bytes
// and sending sent of them. It returns the pipe writer the body arrives on and
// a channel carrying the response code once the request ends.
func trickleRequest(t *testing.T, h http.Handler, priv ed25519.PrivateKey, addr string, declared int64, sent int) (*io.PipeWriter, <-chan int) {
	t.Helper()
	pw, done, _ := trickleRequestCounted(t, h, priv, addr, declared, sent)
	return pw, done
}

// countingReader counts the bytes the request body has delivered to the
// middleware.
type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n.Add(int64(n))
	return n, err
}

// trickleRequestCounted is trickleRequest that also reports how many body bytes
// the middleware has read. The pipe reader is closed once the request ends, so
// a writer still sending to a request that was refused early gets an error
// instead of blocking.
func trickleRequestCounted(t *testing.T, h http.Handler, priv ed25519.PrivateKey, addr string, declared int64, sent int) (*io.PipeWriter, <-chan int, *atomic.Int64) {
	t.Helper()
	pr, pw := io.Pipe()
	counted := &countingReader{r: pr}
	req := httptest.NewRequest(http.MethodPost, "/", io.NopCloser(counted))
	req.ContentLength = declared
	req.RemoteAddr = addr
	signEd25519Request(t, req, nil, priv, time.Now().Unix(), freshNonce(t))
	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		done <- rec.Code
		_ = pr.Close()
	}()
	if sent > 0 {
		go func() { _, _ = pw.Write(make([]byte, sent)) }()
	}
	return pw, done, &counted.n
}

func TestPreAuthBodyTricklersHoldOnlyTheInitialGrant(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	// An 8 MiB pool has 2 MiB per source. Charged up front, the 1 MiB each of
	// these callers declares would let eight of them fill it.
	rl.SetPreAuthBodyBudget(8 << 20)
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	const attackers = 24
	var writers []*io.PipeWriter
	var dones []<-chan int
	for i := range attackers {
		pw, done := trickleRequest(t, h, priv, fmt.Sprintf("203.0.113.%d:1", 100+i), maxSignedBodyBytes, 10)
		writers = append(writers, pw)
		dones = append(dones, done)
	}
	waitForBodyReserved(t, rl, attackers*preAuthBodyGrant)

	body := []byte("hello")
	good := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body)))
	good.RemoteAddr = "203.0.113.50:1"
	signEd25519Request(t, good, body, priv, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, good)
	if rec.Code != http.StatusOK {
		t.Fatalf("legitimate request with %d tricklers holding reads: status %d, want 200", attackers, rec.Code)
	}

	for _, pw := range writers {
		_ = pw.CloseWithError(errors.New("client went away"))
	}
	for i, done := range dones {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("trickler %d never ended", i)
		}
	}
	requireBodyPoolEmpty(t, rl)
}

// The same attack at the default pool: about 28 sources each declaring the
// largest compose body used to take 32 MiB apiece.
func TestPreAuthBodyChargeDefaultPoolSurvivesDeclaredMaxFromManySources(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()

	var held []*preAuthBodyCharge
	for i := range 40 {
		c, ok := rl.beginPreAuthBody(fmt.Sprintf("198.51.100.%d", i+1), maxSignedComposeBodyBytes)
		if !ok {
			t.Fatalf("source %d refused: a declared body with nothing sent must not exhaust the pool", i+1)
		}
		held = append(held, c)
	}
	if total, _ := bodyReserved(rl); total != 40*preAuthBodyGrant {
		t.Fatalf("pool holds %d bytes, want %d", total, 40*preAuthBodyGrant)
	}
	// A real upload from another source still fits.
	release, ok := rl.reservePreAuthBody("203.0.113.1", maxSignedComposeBodyBytes)
	if !ok {
		t.Fatal("a legitimate full-size body was refused while tricklers hold their grants")
	}
	release()
	for _, c := range held {
		c.release()
	}
	requireBodyPoolEmpty(t, rl)
}

// A body that is sent in full is charged up to its size while it is read, and
// the charge is returned afterward.
func TestPreAuthBodyChargeFollowsArrivedBytes(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	const size = 300 << 10
	pw, done := trickleRequest(t, h, priv, "203.0.113.10:1", size, 0)
	body := make([]byte, size)
	// Sent in steps; the signature is over nil, so verification fails at the
	// end, which the charge must survive the same way.
	steps := []struct {
		sent int64
		want int64
	}{
		{1, preAuthBodyGrant},
		{preAuthBodyGrant, preAuthBodyGrant},
		{preAuthBodyGrant + 1, 2 * preAuthBodyGrant},
		{size - 1, size},
	}
	prev := int64(0)
	for _, s := range steps {
		if _, err := pw.Write(body[prev:s.sent]); err != nil {
			select {
			case code := <-done:
				t.Fatalf("request ended with %d before the body was sent (write: %v)", code, err)
			default:
				t.Fatal(err)
			}
		}
		prev = s.sent
		waitForBodyReserved(t, rl, min(s.want, size))
	}
	if _, err := pw.Write(body[prev:]); err != nil {
		select {
		case code := <-done:
			t.Fatalf("request ended with %d before the body was sent (write: %v)", code, err)
		default:
			t.Fatal(err)
		}
	}
	_ = pw.Close()
	select {
	case code := <-done:
		if code != http.StatusUnauthorized {
			t.Fatalf("status %d, want 401 for the body the signature doesn't cover", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("request never ended")
	}
	requireBodyPoolEmpty(t, rl)
}

// A legitimate full-size signed body goes through with the pool tight.
func TestPreAuthBodyFullSizeBodySucceeds(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	// 4 MiB pool: a 1 MiB source share, exactly the largest ordinary body.
	rl.SetPreAuthBodyBudget(4 << 20)
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	body := []byte(strings.Repeat("a", maxSignedBodyBytes))
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body)))
	req.RemoteAddr = "203.0.113.11:1"
	signEd25519Request(t, req, body, priv, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("full-size body: status %d, want 200", rec.Code)
	}
	if got.Load() != maxSignedBodyBytes {
		t.Fatalf("handler saw %d bytes, want %d", got.Load(), maxSignedBodyBytes)
	}
	requireBodyPoolEmpty(t, rl)
}

// Growth that the source's share or the pool can't cover mid-read is refused
// like a refusal before the read: 429, a rate_limited audit record and the
// rate-limited metric. The charge comes back.
func TestPreAuthBodyGrowthRefusalMatchesUpFrontRefusal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		pool int64
		// squeeze is held by other sources before the request starts.
		squeeze int64
	}{
		// 1 MiB pool, 256 KiB per source: the body wants 200 KiB, but the
		// source's other request already holds 100 KiB of its share.
		{name: "source share", pool: 1 << 20, squeeze: 0},
		// 4 MiB pool, 1 MiB per source: other sources hold all but one grant.
		{name: "pool total", pool: 4 << 20, squeeze: 4<<20 - 2*preAuthBodyGrant},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ed, priv := setupEd25519(t)
			rl := NewRateLimiter()
			defer rl.Stop()
			rl.SetPreAuthBodyBudget(tc.pool)
			l, _, err := audit.New("", 16)
			if err != nil {
				t.Fatal(err)
			}
			reg := metrics.NewRegistry()
			var got atomic.Int64
			h := rl.AuthMiddlewareWithEd25519(nil, ed, l, reg, drainHandler(&got))

			var releases []func()
			if tc.name == "source share" {
				rel, ok := rl.reservePreAuthBody("203.0.113.30", 100<<10)
				if !ok {
					t.Fatal("setup refused")
				}
				releases = append(releases, rel)
			}
			for left, i := tc.squeeze, 0; left > 0; i++ {
				n := min(left, 1<<20)
				rel, ok := rl.reservePreAuthBody(fmt.Sprintf("198.51.100.%d", i+1), n)
				if !ok {
					t.Fatalf("setup refused %d bytes", n)
				}
				releases = append(releases, rel)
				left -= n
			}
			base, _ := bodyReserved(rl)

			const size = 200 << 10
			_, done, delivered := trickleRequestCounted(t, h, priv, "203.0.113.30:1", size, size)
			select {
			case code := <-done:
				if code != http.StatusTooManyRequests {
					t.Fatalf("growth refused: status %d, want 429", code)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("request never ended")
			}
			// An up-front refusal of the declared body would also answer 429
			// with the same audit record and metric. Only a refusal during
			// the read has delivered more than the initial grant by now.
			if got := delivered.Load(); got <= preAuthBodyGrant {
				t.Fatalf("body delivered %d bytes before the 429, want more than the %d initial grant", got, preAuthBodyGrant)
			}

			recs := l.Records(0)
			if len(recs) != 1 || recs[0].Event != audit.EventRateLimited || recs[0].Actor != "203.0.113.30" {
				t.Fatalf("audit records = %+v, want one rate_limited for 203.0.113.30", recs)
			}
			var out strings.Builder
			reg.WritePrometheus(&out, metrics.EscapeLabelValue)
			if !strings.Contains(out.String(), "portwing_rate_limited_total 1") {
				t.Fatalf("rate-limited metric not counted:\n%s", out.String())
			}
			if total, _ := bodyReserved(rl); total != base {
				t.Fatalf("pool holds %d bytes after the refusal, want the %d the setup holds", total, base)
			}
			for _, rel := range releases {
				rel()
			}
			requireBodyPoolEmpty(t, rl)
		})
	}
}

// Growth falls back to what the bytes need when a whole grant doesn't fit, so
// a body that fits the share isn't refused for the headroom beyond it.
func TestPreAuthBodyGrowFallsBackToWhatIsNeeded(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.SetPreAuthBodyBudget(1 << 20) // 256 KiB per source
	c, ok := rl.beginPreAuthBody("203.0.113.40", 200<<10)
	if !ok {
		t.Fatal("begin refused")
	}
	second, ok := rl.beginPreAuthBody("203.0.113.40", 150<<10)
	if !ok || !second.grow(150<<10) {
		t.Fatal("second charge refused")
	}
	// The source holds 64 + 150 KiB, 42 KiB under its share. A whole grant
	// (64 KiB more) doesn't fit, the 6 KiB the bytes need does.
	if !c.grow(70 << 10) {
		t.Fatal("grow refused although the bytes read fit the share")
	}
	if c.grow(120 << 10) {
		t.Fatal("grow past the source's share must be refused")
	}
	if total, _ := bodyReserved(rl); total != 220<<10 {
		t.Fatalf("pool holds %d bytes, want %d", total, 220<<10)
	}
	c.release()
	second.release()
	requireBodyPoolEmpty(t, rl)
}

// A source's body can't pass its declared length, and a disabled pool never
// refuses growth.
func TestPreAuthBodyGrowRespectsWantAndDisabledPool(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	c, ok := rl.beginPreAuthBody("203.0.113.41", 1000)
	if !ok {
		t.Fatal("begin refused")
	}
	if !c.grow(1000) {
		t.Fatal("growing to want must be allowed")
	}
	if c.grow(1001) {
		t.Fatal("growing past want must be refused")
	}
	if total, _ := bodyReserved(rl); total != 1000 {
		t.Fatalf("pool holds %d, want 1000: a charge never goes past want", total)
	}
	c.release()
	c.release()
	if c.grow(10) {
		t.Fatal("a released charge must not grow again")
	}
	requireBodyPoolEmpty(t, rl)

	off := NewRateLimiter()
	defer off.Stop()
	off.SetPreAuthBodyBudget(-1)
	d, ok := off.beginPreAuthBody("203.0.113.42", maxSignedComposeBodyBytes)
	if !ok || !d.grow(maxSignedComposeBodyBytes) {
		t.Fatal("a disabled pool must never refuse")
	}
	d.release()
	requireBodyPoolEmpty(t, off)
}

// Every exit path returns the charge: success, a failed verification, a read
// that ends early, a stalled read and a refused growth.
func TestPreAuthBodyAccountingReturnsToZero(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)

	type tc struct {
		name string
		pool int64
		run  func(t *testing.T, h http.Handler, rl *RateLimiter) int
		code int
	}
	signed := func(t *testing.T, addr string, body []byte, sign []byte) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body)))
		req.RemoteAddr = addr
		signEd25519Request(t, req, sign, priv, time.Now().Unix(), freshNonce(t))
		return req
	}
	serve := func(h http.Handler, req *http.Request) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	cases := []tc{
		{
			name: "success", code: http.StatusOK,
			run: func(t *testing.T, h http.Handler, _ *RateLimiter) int {
				body := []byte(strings.Repeat("s", 200<<10))
				return serve(h, signed(t, "203.0.113.80:1", body, body))
			},
		},
		{
			name: "verification failure", code: http.StatusUnauthorized,
			run: func(t *testing.T, h http.Handler, _ *RateLimiter) int {
				return serve(h, signed(t, "203.0.113.81:1", []byte(strings.Repeat("t", 200<<10)), []byte("other")))
			},
		},
		{
			name: "read ends early", code: http.StatusBadRequest,
			run: func(t *testing.T, h http.Handler, _ *RateLimiter) int {
				pw, done := trickleRequest(t, h, priv, "203.0.113.82:1", 500<<10, 100<<10)
				time.Sleep(50 * time.Millisecond)
				_ = pw.CloseWithError(errors.New("reset"))
				return <-done
			},
		},
		{
			name: "read deadline", code: http.StatusRequestTimeout,
			run: func(t *testing.T, h http.Handler, _ *RateLimiter) int {
				// The recorder has no connection to deadline, so the body
				// itself reports the deadline the way a net/http conn would.
				req := httptest.NewRequest(http.MethodPost, "/", &deadlineBody{sent: 100 << 10})
				req.ContentLength = 500 << 10
				req.RemoteAddr = "203.0.113.83:1"
				signEd25519Request(t, req, nil, priv, time.Now().Unix(), freshNonce(t))
				return serve(h, req)
			},
		},
		{
			name: "refused growth", pool: 2 << 20, code: http.StatusTooManyRequests,
			run: func(t *testing.T, h http.Handler, rl *RateLimiter) int {
				// 512 KiB per source, 300 KiB of it held elsewhere.
				release, ok := rl.reservePreAuthBody("203.0.113.84", 300<<10)
				if !ok {
					t.Fatal("setup refused")
				}
				defer release()
				body := []byte(strings.Repeat("r", 300<<10))
				return serve(h, signed(t, "203.0.113.84:1", body, body))
			},
		},
		{
			name: "oversize body", code: http.StatusRequestEntityTooLarge,
			run: func(t *testing.T, h http.Handler, _ *RateLimiter) int {
				req := signed(t, "203.0.113.85:1", []byte(strings.Repeat("x", maxSignedBodyBytes+1)), nil)
				req.ContentLength = -1
				return serve(h, req)
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rl := NewRateLimiter()
			defer rl.Stop()
			rl.SetPreAuthBodyBudget(c.pool)
			var got atomic.Int64
			h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))
			if code := c.run(t, h, rl); code != c.code {
				t.Fatalf("status %d, want %d", code, c.code)
			}
			requireBodyPoolEmpty(t, rl)
		})
	}
}

// deadlineBody sends sent bytes and then fails the way a read past its
// deadline does.
type deadlineBody struct {
	sent int
	read int
}

func (b *deadlineBody) Read(p []byte) (int, error) {
	if b.read >= b.sent {
		return 0, fmt.Errorf("read: %w", os.ErrDeadlineExceeded)
	}
	n := min(len(p), b.sent-b.read)
	b.read += n
	return n, nil
}

// A chunked or unknown-length body is charged as it arrives, not at the cap.
func TestPreAuthBodyChunkedBodyChargedAsItArrives(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	pw, done := trickleRequest(t, h, priv, "203.0.113.90:1", -1, 0)
	waitForBodyReserved(t, rl, preAuthBodyGrant)
	if _, err := pw.Write(make([]byte, 3*preAuthBodyGrant+1)); err != nil {
		t.Fatal(err)
	}
	waitForBodyReserved(t, rl, 4*preAuthBodyGrant)
	_ = pw.CloseWithError(errors.New("client went away"))
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("request never ended")
	}
	requireBodyPoolEmpty(t, rl)
}
