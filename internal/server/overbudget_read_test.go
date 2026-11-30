// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// overBudgetIP is what the limiter sees for connections to a loopback test
// server.
const overBudgetIP = "127.0.0.1"

func spendStallBudget(rl *RateLimiter, ip string) {
	for i := 0; i < rl.maxFails; i++ {
		rl.recordStall(ip)
	}
}

func overBudgetReadsHeld(rl *RateLimiter, ip string) int {
	rl.preAuthMu.Lock()
	defer rl.preAuthMu.Unlock()
	return rl.overBudgetReads[limiterKey(ip)]
}

// dialSigned opens a connection to the server and sends a signed POST. With
// sendBody false the declared body never arrives, so the request stalls in the
// pre-auth read.
func dialSigned(t *testing.T, ts *httptest.Server, priv ed25519.PrivateKey, body []byte, sendBody bool) net.Conn {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	signEd25519Request(t, req, body, priv, time.Now().Unix(), freshNonce(t))
	c, err := net.DialTimeout("tcp", strings.TrimPrefix(ts.URL, "http://"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	var raw strings.Builder
	raw.WriteString("POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n")
	for name, values := range req.Header {
		for _, v := range values {
			raw.WriteString(name + ": " + v + "\r\n")
		}
	}
	raw.WriteString("\r\n")
	if sendBody {
		raw.Write(body)
	}
	if _, err := c.Write([]byte(raw.String())); err != nil {
		t.Fatal(err)
	}
	return c
}

func readStatus(t *testing.T, c net.Conn, within time.Duration) int {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(within))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("no response within %v: %v", within, err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

func newOverBudgetServer(t *testing.T) (*httptest.Server, *RateLimiter, ed25519.PrivateKey, *atomic.Int64) {
	t.Helper()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	t.Cleanup(rl.Stop)
	var got atomic.Int64
	ts := httptest.NewServer(rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got)))
	t.Cleanup(ts.Close)
	return ts, rl, priv, &got
}

// A shared address whose stall budget is spent must not lock out a promptly
// delivered, correctly signed upload once the stalled connections are gone.
// Not parallel: it shrinks authBodyReadDeadline.
func TestOverBudgetSourceStillVerifiesPromptSignedUpload(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 2*time.Second)
	ts, rl, priv, got := newOverBudgetServer(t)
	spendStallBudget(rl, overBudgetIP)
	if !rl.stallBudgetSpent(overBudgetIP) {
		t.Fatal("setup: stall budget not spent")
	}

	c := dialSigned(t, ts, priv, []byte("hello"), true)
	if code := readStatus(t, c, 3*time.Second); code != http.StatusOK {
		t.Fatalf("status %d, want 200: a prompt signed upload from an over-budget source must verify", code)
	}
	if got.Load() != 5 {
		t.Fatalf("handler saw %d body bytes, want 5", got.Load())
	}
	if n := overBudgetReadsHeld(rl, overBudgetIP); n != 0 {
		t.Fatalf("over-budget read still held after the request: %d", n)
	}
}

// A second concurrent read from an over-budget source is refused with 429,
// while the first still gets its allowance.
// Not parallel: it shrinks authBodyReadDeadline.
func TestOverBudgetSourceSecondConcurrentReadRefused(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 10*time.Second)
	ts, rl, priv, _ := newOverBudgetServer(t)
	spendStallBudget(rl, overBudgetIP)

	stalled := dialSigned(t, ts, priv, []byte("hello"), false)
	deadline := time.Now().Add(2 * time.Second)
	for overBudgetReadsHeld(rl, overBudgetIP) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("stalled over-budget request never took its reduced read")
		}
		time.Sleep(5 * time.Millisecond)
	}

	second := dialSigned(t, ts, priv, []byte("hello"), true)
	start := time.Now()
	if code := readStatus(t, second, 3*time.Second); code != http.StatusTooManyRequests {
		t.Fatalf("second concurrent over-budget read: status %d, want 429", code)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("second read took %v to be refused; it should not wait on a read", time.Since(start))
	}
	_ = stalled.Close()
}

// An over-budget source's read gets the reduced deadline, not the full
// interval, and a stall under it is still counted against the budget (429).
// Not parallel: it shrinks authBodyReadDeadline.
func TestOverBudgetSourceReadUsesReducedDeadline(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 5*time.Second)
	ts, rl, priv, _ := newOverBudgetServer(t)
	spendStallBudget(rl, overBudgetIP)

	c := dialSigned(t, ts, priv, []byte("hello"), false)
	start := time.Now()
	code := readStatus(t, c, 3*time.Second)
	elapsed := time.Since(start)
	if code != http.StatusTooManyRequests {
		t.Fatalf("stalled over-budget read: status %d, want 429", code)
	}
	if elapsed < 300*time.Millisecond || elapsed > 2500*time.Millisecond {
		t.Fatalf("stalled read ended after %v, want about %v", elapsed, overBudgetReadDeadline())
	}
	if !rl.stallBudgetSpent(overBudgetIP) {
		t.Fatal("stall budget was cleared by an over-budget stall")
	}
	if n := preAuthRefs(rl, overBudgetIP); n != 0 {
		t.Fatalf("over-budget source holds %d pre-auth slots", n)
	}
}

// A request that checked the stall table while it had room, then waited behind
// the source's other request for admission, must be held to the reduced read
// if the budget filled while it waited, not get the full interval.
// Not parallel: it shrinks authBodyReadDeadline.
func TestOverBudgetRecheckedAfterAdmission(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 10*time.Second)
	ts, rl, priv, _ := newOverBudgetServer(t)
	rl.maxPreAuth = 1

	holder := dialSigned(t, ts, priv, []byte("hello"), false)
	waitForPreAuthRefs(t, rl, overBudgetIP, 1)
	waiter := dialSigned(t, ts, priv, []byte("hello"), false)
	waitForPreAuthRefs(t, rl, overBudgetIP, 2)
	if rl.stallBudgetSpent(overBudgetIP) {
		t.Fatal("setup: the budget must still have room when the waiter queued")
	}

	spendStallBudget(rl, overBudgetIP)
	_ = holder.Close()

	start := time.Now()
	if code := readStatus(t, waiter, 4*time.Second); code != http.StatusTooManyRequests {
		t.Fatalf("waiter admitted after the budget filled: status %d, want 429 after the reduced read", code)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("waiter's read took %v, want about the reduced %v", elapsed, overBudgetReadDeadline())
	}
	if n := overBudgetReadsHeld(rl, overBudgetIP); n != 0 {
		t.Fatalf("over-budget read still held after the request: %d", n)
	}
}

func waitForPreAuthRefs(t *testing.T, rl *RateLimiter, ip string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for preAuthRefs(rl, limiterKey(ip)) != want {
		if time.Now().After(deadline) {
			t.Fatalf("pre-auth refs for %s = %d, want %d", ip, preAuthRefs(rl, limiterKey(ip)), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Not parallel: it shrinks authBodyReadDeadline.
func TestOverBudgetReadDeadlineBounds(t *testing.T) {
	for _, tc := range []struct {
		interval, want time.Duration
	}{
		{10 * time.Second, time.Second},
		{60 * time.Second, 2 * time.Second},
		{2 * time.Second, 500 * time.Millisecond},
		{200 * time.Millisecond, 200 * time.Millisecond},
	} {
		shrinkAuthBodyReadDeadline(t, tc.interval)
		if got := overBudgetReadDeadline(); got != tc.want {
			t.Errorf("interval %v: deadline %v, want %v", tc.interval, got, tc.want)
		}
	}
}

func TestStallBudgetSpentTreatsUntrackableSourceAsSpent(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.maxIPs = 1

	if rl.stallBudgetSpent("198.51.100.2") {
		t.Fatal("an empty table has room: a new source must not be over budget")
	}
	rl.recordStall("198.51.100.1")
	if rl.stallBudgetSpent("198.51.100.1") {
		t.Fatal("a tracked source under its stall limit must not be over budget")
	}
	if !rl.stallBudgetSpent("198.51.100.2") {
		t.Fatal("a source the full table can't track must be treated as over budget")
	}
}

// With the stall table full, a new untracked source must get the reduced read
// allowance, not the full interval, and its stall is still refused with 429.
// Not parallel: it shrinks authBodyReadDeadline.
func TestFullStallTableNewSourceTakesReducedReadDeadline(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 5*time.Second)
	ts, rl, priv, _ := newOverBudgetServer(t)
	rl.maxIPs = 1
	rl.recordStall("198.51.100.9")
	if rl.stallBudgetSpent("198.51.100.9") {
		t.Fatal("setup: the filler source should be under its own stall limit")
	}

	c := dialSigned(t, ts, priv, []byte("hello"), false)
	start := time.Now()
	code := readStatus(t, c, 3*time.Second)
	elapsed := time.Since(start)
	if code != http.StatusTooManyRequests {
		t.Fatalf("stalled read from an untracked source: status %d, want 429", code)
	}
	if elapsed < 300*time.Millisecond || elapsed > 2500*time.Millisecond {
		t.Fatalf("stalled read ended after %v, want about %v", elapsed, overBudgetReadDeadline())
	}
	if n := overBudgetReadsHeld(rl, overBudgetIP); n != 0 {
		t.Fatalf("reduced read still held after the request: %d", n)
	}
}

// A second concurrent read from an untracked source while the table is full is
// refused at once, the same as for an over-budget tracked source.
// Not parallel: it shrinks authBodyReadDeadline.
func TestFullStallTableSecondConcurrentReadRefused(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 10*time.Second)
	ts, rl, priv, _ := newOverBudgetServer(t)
	rl.maxIPs = 1
	rl.recordStall("198.51.100.9")

	stalled := dialSigned(t, ts, priv, []byte("hello"), false)
	deadline := time.Now().Add(2 * time.Second)
	for overBudgetReadsHeld(rl, overBudgetIP) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("stalled untracked request never took its reduced read")
		}
		time.Sleep(5 * time.Millisecond)
	}
	second := dialSigned(t, ts, priv, []byte("hello"), true)
	start := time.Now()
	if code := readStatus(t, second, 3*time.Second); code != http.StatusTooManyRequests {
		t.Fatalf("second concurrent read: status %d, want 429", code)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("second read took %v to be refused", time.Since(start))
	}
	_ = stalled.Close()
}

// A request that checked the stall table while it had room and then waited for
// admission is refused outright, not read, when the budget filled meanwhile and
// the source's one reduced read went to another request in the meantime.
// Not parallel: it shrinks authBodyReadDeadline.
func TestOverBudgetRecheckRefusedWhenReducedReadTaken(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 10*time.Second)
	ts, rl, priv, _ := newOverBudgetServer(t)
	rl.maxPreAuth = 1

	holder := dialSigned(t, ts, priv, []byte("hello"), false)
	waitForPreAuthRefs(t, rl, overBudgetIP, 1)
	waiter := dialSigned(t, ts, priv, []byte("hello"), false)
	waitForPreAuthRefs(t, rl, overBudgetIP, 2)
	if rl.stallBudgetSpent(overBudgetIP) {
		t.Fatal("setup: the budget must still have room when the waiter queued")
	}

	spendStallBudget(rl, overBudgetIP)
	// Arrives once the budget is spent, so it takes the reduced read before it
	// queues for admission behind the holder.
	taker := dialSigned(t, ts, priv, []byte("hello"), false)
	deadline := time.Now().Add(2 * time.Second)
	for overBudgetReadsHeld(rl, overBudgetIP) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("setup: the third request never took the reduced read")
		}
		time.Sleep(5 * time.Millisecond)
	}

	_ = holder.Close()
	start := time.Now()
	if code := readStatus(t, waiter, 4*time.Second); code != http.StatusTooManyRequests {
		t.Fatalf("waiter status %d, want 429 once the reduced read was taken", code)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("waiter took %v to be refused; it should not wait on a read", elapsed)
	}
	_ = taker.Close()
}
