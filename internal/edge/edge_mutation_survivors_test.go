// SPDX-License-Identifier: MIT

package edge

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/auth"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

// Tests that pin the survivors from the 2026-12-02 Gremlins run on the edge
// package. Each test names the decision it pins so a future edit that moves
// one of these boundaries fails here and not only in a monthly sweep.

// ---------------------------------------------------------------------------
// dd:cancel field bounds
// ---------------------------------------------------------------------------

func cancelEnvelope(t *testing.T, requestID, reason string) protocol.Envelope {
	t.Helper()
	data, err := json.Marshal(protocol.DDCancelMessage{RequestID: requestID, Reason: reason})
	if err != nil {
		t.Fatal(err)
	}
	return protocol.Envelope{Type: protocol.TypeDDCancel, Data: data}
}

// The longest request id the cancel frame allows still cancels; one byte more
// is ignored without touching the request registered under it.
func TestHandleCancelFrameRequestIDLengthBoundary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		length    int
		cancelled bool
	}{
		{"at the limit", protocol.MaxCancelRequestIDLen, true},
		{"one past the limit", protocol.MaxCancelRequestIDLen + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, _ := newTestClient(t)
			id := strings.Repeat("i", tc.length)
			rctx, _, untrack := c.trackRequest(context.Background(), id)
			defer untrack()

			c.handleCancelFrame(context.Background(), c.currentMessageSender(), cancelEnvelope(t, id, "why"))

			if got := rctx.Err() != nil; got != tc.cancelled {
				t.Fatalf("request cancelled = %v, want %v", got, tc.cancelled)
			}
		})
	}
}

// The reason is cut to MaxCancelReasonLen: a reason of exactly that length is
// kept whole and a longer one loses only the excess.
func TestHandleCancelFrameReasonLengthBoundary(t *testing.T) {
	t.Parallel()
	full := strings.Repeat("r", protocol.MaxCancelReasonLen)
	for _, tc := range []struct{ name, reason, want string }{
		{"short", "timeout", "timeout"},
		{"at the limit", full, full},
		{"one past the limit", full + "X", full},
		{"far past the limit", strings.Repeat("r", 500), full},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, _ := newTestClient(t)
			rctx, _, untrack := c.trackRequest(context.Background(), "req")
			defer untrack()

			c.handleCancelFrame(context.Background(), c.currentMessageSender(), cancelEnvelope(t, "req", tc.reason))

			got, ok := controllerCancelReason(rctx)
			if !ok || got != tc.want {
				t.Fatalf("reason = %q (ok=%v), want %q", got, ok, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Streamed request body sizing
// ---------------------------------------------------------------------------

func TestDeclaredBodySizeSurvivors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    int64
	}{
		{"none", nil, 0},
		{"unrelated header", map[string]string{"X-Length": "9"}, 0},
		{"exact name", map[string]string{"Content-Length": "42"}, 42},
		{"any case", map[string]string{"content-LENGTH": "42"}, 42},
		{"padded", map[string]string{"Content-Length": "  42 "}, 42},
		{"zero", map[string]string{"Content-Length": "0"}, 0},
		{"negative reads as none", map[string]string{"Content-Length": "-5"}, 0},
		{"not a number", map[string]string{"Content-Length": "lots"}, 0},
		{"beyond int64 reads as none", map[string]string{"Content-Length": "99999999999999999999"}, 0},
		{"skips unrelated keys", map[string]string{"X-Other": "1", "Content-Length": "7"}, 7},
	} {
		if got := declaredBodySize(tc.headers); got != tc.want {
			t.Errorf("%s: declaredBodySize = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestNextBodyCapPolicy(t *testing.T) {
	t.Parallel()
	limit := maxRequestBodyStream
	for _, tc := range []struct {
		name     string
		oldCap   int
		need     int
		declared int64
		want     int
	}{
		{"declared size sizes the first allocation", 0, 10, 5000, 5000},
		{"declared smaller than the need yields the need", 0, 10000, 5000, 10000},
		{"declared exactly at the stream limit is honoured", 0, 10, limit, int(limit)},
		{"declared past the stream limit is ignored", 0, 10, limit + 1, 4096},
		{"no declared size", 0, 10, 0, 4096},
		{"negative declared size", 0, 10, -1, 4096},
		{"declared is for the first allocation only", 4096, 5000, 100000, 8192},
		{"small buffers double", 8192, 8193, 0, 16384},
		{"doubling never undershoots the need", 8192, 100000, 0, 100000},
		{"just under the doubling ceiling still doubles", 1<<20 - 1, 1<<20 + 1, 0, 2 * (1<<20 - 1)},
		{"at the ceiling a quarter is added", 1 << 20, 1<<20 + 1, 0, 1<<20 + 1<<18},
		{"a quarter growth never undershoots the need", 1 << 20, 4 << 20, 0, 4 << 20},
	} {
		if got := nextBodyCap(tc.oldCap, tc.need, tc.declared); got != tc.want {
			t.Errorf("%s: nextBodyCap(%d, %d, %d) = %d, want %d", tc.name, tc.oldCap, tc.need, tc.declared, got, tc.want)
		}
	}
}

// The aggregate in-memory budget decides how much headroom a growing upload
// gets. Not parallel: it swaps the package-level aggregate limit.
func TestGrowPendingBodyBudgetBoundaries(t *testing.T) {
	old := maxStreamedRequestBodyBytes
	t.Cleanup(func() { maxStreamedRequestBodyBytes = old })

	for _, tc := range []struct {
		name    string
		budget  int64
		extra   int
		wantCap int
		wantErr string
	}{
		{"preferred headroom fits exactly", 4096, 1000, 4096, ""},
		{"preferred headroom does not fit, exact fit taken", 4000, 1000, 1000, ""},
		{"headroom fits with room to spare", 10000, 1000, 4096, ""},
		{"budget equal to the need is enough", 1000, 1000, 1000, ""},
		{"budget below the need is refused", 999, 1000, 0, "aggregate in-memory limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			maxStreamedRequestBodyBytes = tc.budget
			c, _ := newTestClient(t)
			pb := &pendingRequestBody{}

			c.pendingBodiesMu.Lock()
			msg := c.growPendingBodyLocked(pb, tc.extra)
			c.pendingBodiesMu.Unlock()

			if tc.wantErr != "" {
				if !strings.Contains(msg, tc.wantErr) {
					t.Fatalf("message = %q, want it to mention %q", msg, tc.wantErr)
				}
				if cap(pb.buf) != 0 {
					t.Fatalf("a refused growth allocated %d bytes", cap(pb.buf))
				}
				return
			}
			if msg != "" {
				t.Fatalf("unexpected rejection: %s", msg)
			}
			if cap(pb.buf) != tc.wantCap {
				t.Fatalf("cap = %d, want %d", cap(pb.buf), tc.wantCap)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Controller dialer
// ---------------------------------------------------------------------------

func TestNewControllerDialerBoundsTheHandshake(t *testing.T) {
	t.Parallel()
	d := newControllerDialer(nil)
	if d.HandshakeTimeout != 10*time.Second {
		t.Fatalf("HandshakeTimeout = %v, want 10s", d.HandshakeTimeout)
	}
}

func TestApplyControllerProxy(t *testing.T) {
	t.Parallel()
	c, _ := newTestClient(t)

	t.Run("no proxy dials direct", func(t *testing.T) {
		t.Parallel()
		var d websocket.Dialer
		c.applyControllerProxy(&d, nil)
		if d.NetDialContext != nil || d.Proxy != nil {
			t.Fatalf("a nil proxy configured the dialer: %+v", d)
		}
	})
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme+" proxy uses our CONNECT dial", func(t *testing.T) {
			t.Parallel()
			var d websocket.Dialer
			c.applyControllerProxy(&d, &url.URL{Scheme: scheme, Host: "proxy.test:3128"})
			if d.NetDialContext == nil {
				t.Fatal("an http proxy must be reached through the CONNECT dial")
			}
			if d.Proxy != nil {
				t.Fatal("gorilla's own proxy handling must stay off for an http proxy")
			}
		})
	}
	t.Run("other schemes are left to gorilla", func(t *testing.T) {
		t.Parallel()
		var d websocket.Dialer
		want := &url.URL{Scheme: "socks5", Host: "proxy.test:1080"}
		c.applyControllerProxy(&d, want)
		if d.NetDialContext != nil {
			t.Fatal("a socks proxy must not take the CONNECT dial")
		}
		if d.Proxy == nil {
			t.Fatal("a socks proxy must be handed to the dialer")
		}
		got, err := d.Proxy(&http.Request{})
		if err != nil || got != want {
			t.Fatalf("Proxy() = %v, %v, want %v", got, err, want)
		}
	})
}

// ---------------------------------------------------------------------------
// Reconnect timing
// ---------------------------------------------------------------------------

func TestReadDeadlineSurvivors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		heartbeat int
		want      time.Duration
	}{
		{0, 60 * time.Second},
		{29, 60 * time.Second},
		{30, 60 * time.Second},
		{31, 62 * time.Second},
		{60, 120 * time.Second},
	} {
		if got := readDeadline(tc.heartbeat); got != tc.want {
			t.Errorf("readDeadline(%d) = %v, want %v", tc.heartbeat, got, tc.want)
		}
	}
}

// scriptedRand answers crypto/rand reads. A two-byte read (the draw for a value
// below 501) gets the scripted bytes; anything else (the optional extra byte
// newer Go versions may pull) gets zeros so the script cannot drift.
type scriptedRand struct {
	draw  [2]byte
	err   error
	reads *int
}

func (r scriptedRand) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	// A draw the caller keeps rejecting would loop forever on a constant
	// script, so the reader gives up instead of hanging the test.
	if *r.reads++; *r.reads > 64 {
		return 0, errors.New("scripted entropy exhausted")
	}
	clear(p)
	if len(p) == 2 {
		copy(p, r.draw[:])
	}
	return len(p), nil
}

// jitteredDuration scales by 750..1250 per mille. Not parallel: it swaps
// crypto/rand's package-level reader.
func TestJitteredDurationRange(t *testing.T) {
	old := crand.Reader
	t.Cleanup(func() { crand.Reader = old })
	base := time.Second

	for _, tc := range []struct {
		name string
		draw [2]byte
		want time.Duration
	}{
		{"lowest draw", [2]byte{0x00, 0x00}, 750 * time.Millisecond},
		{"middle draw", [2]byte{0x00, 0xFA}, time.Second},
		{"highest draw", [2]byte{0x01, 0xF4}, 1250 * time.Millisecond},
	} {
		crand.Reader = scriptedRand{draw: tc.draw, reads: new(int)}
		if got := jitteredDuration(base); got != tc.want {
			t.Errorf("%s: jitteredDuration = %v, want %v", tc.name, got, tc.want)
		}
	}

	crand.Reader = scriptedRand{err: errors.New("entropy exhausted")}
	if got := jitteredDuration(base); got != base {
		t.Errorf("failed entropy: jitteredDuration = %v, want the unjittered %v", got, base)
	}
}

// ---------------------------------------------------------------------------
// Outbound queue accounting
// ---------------------------------------------------------------------------

func envelopeOfSize(t *testing.T, size int64) protocol.Envelope {
	t.Helper()
	env := protocol.Envelope{Type: "t", Data: make(json.RawMessage, size-1)}
	if got := outboundEnvelopeBytes(env); got != size {
		t.Fatalf("built an envelope of %d bytes, want %d", got, size)
	}
	return env
}

// A frame that exactly fills what is left under the bulk byte limit is
// admitted; one byte more is not.
func TestEnqueueBelowBulkMarkByteBoundary(t *testing.T) {
	t.Parallel()
	env := envelopeOfSize(t, 100)

	for _, tc := range []struct {
		name  string
		bytes int64
		want  outboundEnqueueResult
	}{
		{"exact fit", bulkQueuedBytesLimit - 100, outboundEnqueued},
		{"one byte over", bulkQueuedBytesLimit - 99, outboundByteLimitExceeded},
	} {
		ch := make(chan protocol.Envelope, 8)
		s := &outboundQueueState{bytes: tc.bytes}
		if got := s.enqueueBelowBulkMark(ch, env); got != tc.want {
			t.Errorf("%s: result = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A single frame the size of the whole bulk byte limit can still be queued
// into an empty queue; one byte over can never fit.
func TestEnqueueWaitFrameSizeBoundary(t *testing.T) {
	t.Parallel()
	exact := envelopeOfSize(t, bulkQueuedBytesLimit)

	ch := make(chan protocol.Envelope, 8)
	s := &outboundQueueState{}
	if got := s.enqueueWait(context.Background(), ch, exact, time.Second); got != outboundEnqueued {
		t.Fatalf("a frame of exactly the limit: result = %v, want enqueued", got)
	}
	if s.bytes != bulkQueuedBytesLimit || len(ch) != 1 {
		t.Fatalf("accounting after enqueue: bytes=%d queued=%d", s.bytes, len(ch))
	}

	over := exact
	over.Type = "tt"
	if got := (&outboundQueueState{}).enqueueWait(context.Background(), make(chan protocol.Envelope, 8), over, time.Second); got != outboundByteLimitExceeded {
		t.Fatalf("a frame one byte over the limit: result = %v, want byte-limit", got)
	}
}

// release and closeAndDiscard never let the byte count go below zero when an
// envelope the queue never reserved goes through them (the handshake injects
// those), and release wakes bulk waiters exactly once.
func TestOutboundQueueReleaseFloorsAtZero(t *testing.T) {
	t.Parallel()
	env := envelopeOfSize(t, 64)

	s := &outboundQueueState{}
	s.release(env)
	if s.bytes != 0 {
		t.Fatalf("release of an unreserved envelope left bytes = %d", s.bytes)
	}
	if s.progress != 1 {
		t.Fatalf("progress = %d after one release, want 1", s.progress)
	}

	reserved := &outboundQueueState{bytes: 100}
	reserved.release(env)
	if reserved.bytes != 36 {
		t.Fatalf("release of a reserved envelope: bytes = %d, want 36", reserved.bytes)
	}

	ch := make(chan protocol.Envelope, 2)
	ch <- env
	ch <- env
	d := &outboundQueueState{bytes: 100}
	d.closeAndDiscard(ch)
	if d.bytes != 0 {
		t.Fatalf("closeAndDiscard of 128 queued bytes against 100 reserved left bytes = %d, want 0", d.bytes)
	}
	if !d.closed || d.progress != 1 || len(ch) != 0 {
		t.Fatalf("closeAndDiscard state: closed=%v progress=%d queued=%d", d.closed, d.progress, len(ch))
	}

	exact := &outboundQueueState{bytes: 64}
	one := make(chan protocol.Envelope, 1)
	one <- env
	exact.closeAndDiscard(one)
	if exact.bytes != 0 {
		t.Fatalf("closeAndDiscard of exactly the reserved bytes left bytes = %d", exact.bytes)
	}
}

// A bulk send made through a sender that pins its own target uses that target,
// and a sender with none follows the client's current one.
func TestSendBulkTypedMessageTargetSelection(t *testing.T) {
	t.Parallel()
	ping := protocol.PingMessage{Timestamp: 7}

	t.Run("pinned target wins", func(t *testing.T) {
		t.Parallel()
		c, _ := newHandshakeTestClient(t) // no current queue: a direct write would hit the conn
		pinned := outboundTarget{ch: make(chan protocol.Envelope, 4), state: &outboundQueueState{}}
		s := &edgeMessageSender{client: c, target: &pinned}

		if err := s.SendBulkTypedMessage(context.Background(), protocol.TypePing, ping); err != nil {
			t.Fatal(err)
		}
		if len(pinned.ch) != 1 {
			t.Fatalf("pinned queue holds %d frames, want 1", len(pinned.ch))
		}
	})

	t.Run("no pin follows the current queue", func(t *testing.T) {
		t.Parallel()
		c, ctrl := newTestClient(t)
		s := &edgeMessageSender{client: c}

		if err := s.SendBulkTypedMessage(context.Background(), protocol.TypePing, ping); err != nil {
			t.Fatal(err)
		}
		expectType(t, ctrl, protocol.TypePing)
	})
}

// ---------------------------------------------------------------------------
// Exec session teardown after a failed output send
// ---------------------------------------------------------------------------

func TestEndAfterFailedSendQueueStates(t *testing.T) {
	t.Parallel()

	t.Run("no queue yet writes the exec_end directly", func(t *testing.T) {
		t.Parallel()
		c, ctrl := newHandshakeTestClient(t)
		s := &ExecSession{execID: "x", client: c, target: outboundTarget{conn: c.conn}}

		s.endAfterFailedSend(context.Canceled)

		expectType(t, ctrl, protocol.TypeExecEnd)
	})

	t.Run("an open queue carries the exec_end", func(t *testing.T) {
		t.Parallel()
		c, _ := newHandshakeTestClient(t)
		target := outboundTarget{conn: c.conn, ch: make(chan protocol.Envelope, 4), state: &outboundQueueState{}}
		s := &ExecSession{execID: "x", client: c, target: target}

		s.endAfterFailedSend(context.Canceled)

		if len(target.ch) != 1 {
			t.Fatalf("queue holds %d frames, want the exec_end", len(target.ch))
		}
	})

	t.Run("a closed queue is left alone and the conn survives", func(t *testing.T) {
		t.Parallel()
		c, _ := newHandshakeTestClient(t)
		target := outboundTarget{conn: c.conn, ch: make(chan protocol.Envelope, 4), state: &outboundQueueState{closed: true}}
		s := &ExecSession{execID: "x", client: c, target: target}

		s.endAfterFailedSend(context.Canceled)

		if len(target.ch) != 0 {
			t.Fatalf("a frame was queued on a closed queue")
		}
		if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
			t.Fatalf("the connection was evicted for a closed queue: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// Write deadline chunking
// ---------------------------------------------------------------------------

func TestRenewWriteDeadlineChunkBoundary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		size int
		want []string
	}{
		{"one byte under a chunk", opsWriteChunk - 1, []string{"arm", "arm", "write:16383"}},
		{"exactly one chunk", opsWriteChunk, []string{"arm", "arm", "write:16384"}},
		{"one byte over a chunk", opsWriteChunk + 1, []string{"arm", "arm", "write:16384", "arm", "write:1"}},
	} {
		rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		body := bytes.Repeat([]byte("x"), tc.size)
		h := renewWriteDeadline(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if n, err := w.Write(body); err != nil || n != tc.size {
				t.Errorf("%s: Write = %d, %v", tc.name, n, err)
			}
		}), func() time.Duration { return time.Second })
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

		if strings.Join(rec.ops, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%s: ops = %v, want %v", tc.name, rec.ops, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Log-asserting tests. Each swaps the process-wide slog default, so none are
// parallel.
// ---------------------------------------------------------------------------

func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// The deferred health-server shutdown gets a real grace period: a request that
// is still in flight when Run returns is allowed to finish, and a clean
// shutdown is not logged as an error.
func TestRunShutdownWaitsForAnActiveHealthConnection(t *testing.T) {
	logs := captureLogs(t)

	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(controller.Close)

	c := newWireClient(t, &config.Config{
		DrydockURL:        controller.URL,
		HeartbeatInterval: 30,
		WelcomeTimeout:    5,
		ReconnectDelay:    1,
		MaxReconnectDelay: 4,
		DDPollInterval:    300,
		BindAddress:       "127.0.0.1",
		Port:              "0",
		SkipDFCollection:  true,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- c.Run(ctx) }()
	waitForHealthServer(t, c, "/health")
	addr := c.HealthAddr().String()

	// Start a request and leave its header block unfinished. net/http treats
	// that connection as in use, so Shutdown has to wait for it instead of
	// giving up the instant its own deadline is checked.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "GET /health HTTP/1.1\r\nHost: "+addr+"\r\n"); err != nil {
		t.Fatal(err)
	}
	// The listener hands connections out in order, so once a second request
	// has been served the first connection is certainly tracked. Without this
	// a loaded machine can cancel while it still sits in the accept backlog,
	// where Shutdown never sees it.
	resp, err := http.Get("http://" + addr + "/health")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	cancel()
	// Shutdown closes the listener first, so a refused dial shows Run has
	// entered shutdown. Only then does an empty runDone mean it is waiting on
	// the held connection and not that it hasn't been scheduled yet.
	deadline := time.Now().Add(5 * time.Second)
	for {
		probe, dialErr := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if dialErr != nil {
			break
		}
		_ = probe.Close()
		if time.Now().After(deadline) {
			t.Fatal("the health listener was still accepting 5s after cancel; Run never started shutting down")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Shutdown is under way, and a Shutdown that waits leaves the held
	// connection open. A read that times out shows the server neither closed it
	// nor answered it, which an abrupt Close would have. The read doubles as the
	// bounded window in which an early return would show up in runDone.
	_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	var netErr net.Error
	if n, err := conn.Read(make([]byte, 1)); !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("held connection read = (%d, %v), want a timeout while Shutdown waits on it", n, err)
	}
	select {
	case err := <-runDone:
		t.Fatalf("Run returned (%v) while a health connection was still in use", err)
	default:
	}

	// Finish the request. The server was already shutting down and drops it,
	// which releases the connection and lets Shutdown return cleanly.
	if _, err := io.WriteString(conn, "\r\n"); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.Copy(io.Discard, conn)

	select {
	case err := <-runDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}
	if strings.Contains(logs.String(), "health server shutdown error") {
		t.Fatalf("a clean shutdown was logged as an error:\n%s", logs.String())
	}
}

// A health server that is shut down on purpose is not an error; one that
// cannot bind is.
func TestHealthServerErrorLogging(t *testing.T) {
	logs := captureLogs(t)

	clean := newWireClient(t, &config.Config{BindAddress: "127.0.0.1", Port: "0", SkipDFCollection: true})
	clean.startHealthServer()
	waitForHealthServer(t, clean, "/health")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := clean.healthServer.Shutdown(shutdownCtx); err != nil {
		t.Fatal(err)
	}
	<-clean.healthServerDone
	if strings.Contains(logs.String(), "health server error") {
		t.Fatalf("an intentional shutdown was logged as an error:\n%s", logs.String())
	}

	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	blocked := newWireClient(t, &config.Config{BindAddress: "127.0.0.1", Port: portFrom(taken.Addr().String()), SkipDFCollection: true})
	blocked.startHealthServer()
	<-blocked.healthServerDone
	if !strings.Contains(logs.String(), "health server error") {
		t.Fatalf("a health server that could not bind logged nothing:\n%s", logs.String())
	}
}

// Dropping streamed bodies on a lost connection is silent when there are none
// and says how many it dropped when there were.
func TestFailAllPendingBodiesLogging(t *testing.T) {
	logs := captureLogs(t)
	c, _ := newTestClient(t)

	c.failAllPendingBodies()
	if strings.Contains(logs.String(), "controller connection lost") {
		t.Fatalf("an empty table was reported as dropped bodies:\n%s", logs.String())
	}

	c.pendingBodiesMu.Lock()
	c.pendingBodies = map[string]*pendingRequestBody{
		"a": {timer: time.NewTimer(time.Hour)},
		"b": {timer: time.NewTimer(time.Hour)},
	}
	c.pendingBodiesMu.Unlock()
	c.failAllPendingBodies()

	out := logs.String()
	if !strings.Contains(out, "controller connection lost with streamed request bodies in flight") || !strings.Contains(out, "count=2") {
		t.Fatalf("dropped bodies were not reported with their count:\n%s", out)
	}
	if got := strings.Count(out, "dropping streamed request body"); got != 2 {
		t.Fatalf("per-body debug lines = %d, want 2:\n%s", got, out)
	}
}

// A poll tick that finds the adapter's refresh failing says so; one that
// succeeds does not. Not parallel for the log swap, and the two clients share
// one tick so the test waits for one poll interval.
func TestPollRefreshFailureIsLoggedOnlyWhenItFails(t *testing.T) {
	logs := captureLogs(t)

	start := func(a *slotRefreshAdapter) (cancel context.CancelFunc, done chan struct{}) {
		c, _ := newTestClient(t)
		wc := newWireClient(t, &config.Config{SkipDFCollection: true})
		c.collector = wc.collector
		c.cfg.HeartbeatInterval = 999
		c.cfg.DDPollInterval = 999
		c.welcomePollInterval = 1
		c.adapter = a
		ctx, cancel := context.WithCancel(context.Background())
		done = make(chan struct{})
		go func() { defer close(done); c.writePump(ctx) }()
		// Cleanups run last-in first-out, so the pump is stopped and joined
		// before captureLogs restores the logger, even if a poll below fails.
		t.Cleanup(func() { cancel(); <-done })
		return cancel, done
	}

	failing := &slotRefreshAdapter{fakeAdapter: fakeAdapter{pollInterval: 999}, err: errors.New("refresh failed")}
	working := &slotRefreshAdapter{fakeAdapter: fakeAdapter{pollInterval: 999}}
	cancelFailing, doneFailing := start(failing)
	cancelWorking, doneWorking := start(working)

	waitUntilLogged := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(logs.String(), want) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %q in:\n%s", want, logs.String())
	}
	waitUntilLogged("container refresh failed")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !working.notifiedInSlot.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	if !working.notifiedInSlot.Load() {
		t.Fatal("the working adapter was never polled")
	}
	time.Sleep(50 * time.Millisecond) // room for a wrongly logged failure to appear
	cancelFailing()
	cancelWorking()
	<-doneFailing
	<-doneWorking

	out := logs.String()
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, "container refresh failed") && !strings.Contains(line, `error="refresh failed"`) {
			t.Fatalf("a refresh failure was logged without the adapter's error (the working adapter must log nothing):\n%s", line)
		}
	}
}

// ---------------------------------------------------------------------------
// Reconnect backoff reset
// ---------------------------------------------------------------------------

// A connection that stayed up for exactly the stability window counts as
// stable. The clock is read at the welcome and again when the connection ends,
// so the scripted readings put the drop exactly minStableConnection later.
// Not parallel: runWelcomeThenDropReconnectsClock swaps package-level vars.
func TestBackoffResetsAtExactlyTheStabilityWindow(t *testing.T) {
	var calls atomic.Int64
	base := time.Now()
	clock := func() time.Time {
		if calls.Add(1)%2 == 1 {
			return base
		}
		return base.Add(minStableConnection)
	}
	delays := runWelcomeThenDropReconnectsClock(t, 4, minStableConnection, clock)

	for i, d := range delays {
		if d < 750*time.Millisecond || d > 1250*time.Millisecond {
			t.Fatalf("delay[%d] = %v, want about 1s: a connection up for exactly the window is stable", i, d)
		}
	}
}

// A stable connection resets to the configured ReconnectDelay itself, not to
// something near zero or beyond it.
func TestBackoffResetLandsOnTheConfiguredDelay(t *testing.T) {
	delays := runWelcomeThenDropReconnects(t, 4, 0)

	for i, d := range delays {
		if d < 750*time.Millisecond || d > 1250*time.Millisecond {
			t.Fatalf("delay[%d] = %v, want within jitter of the 1s ReconnectDelay", i, d)
		}
	}
}

// ---------------------------------------------------------------------------
// Compose requests cancelled by the controller
// ---------------------------------------------------------------------------

type scriptedCompose struct {
	resp *docker.ComposeResponse
	err  error
}

func (s scriptedCompose) Execute(context.Context, docker.ComposeRequest) (*docker.ComposeResponse, error) {
	return s.resp, s.err
}

func TestComposeResultAfterControllerCancel(t *testing.T) {
	t.Parallel()
	body, err := json.Marshal(docker.ComposeRequest{Operation: "up", StackName: "web"})
	if err != nil {
		t.Fatal(err)
	}
	execErr := errors.New("compose blew up")

	for _, tc := range []struct {
		name         string
		compose      scriptedCompose
		controller   bool
		wantOutcome  string
		wantReason   string
		wantResponse bool
		wantError    bool
	}{
		{"finished before the cancel landed", scriptedCompose{resp: &docker.ComposeResponse{Success: true}}, true, audit.OutcomeAllowed, "", true, false},
		{"cancelled flag", scriptedCompose{resp: &docker.ComposeResponse{Success: true, Cancelled: true}}, true, audit.OutcomeCancelled, "timeout", false, false},
		{"unsuccessful result", scriptedCompose{resp: &docker.ComposeResponse{}}, true, audit.OutcomeCancelled, "timeout", false, false},
		{"execute error", scriptedCompose{err: execErr}, true, audit.OutcomeCancelled, "timeout", false, false},
		{"error alongside a result", scriptedCompose{resp: &docker.ComposeResponse{Success: true}, err: execErr}, true, audit.OutcomeCancelled, "timeout", false, false},
		{"no result at all", scriptedCompose{}, true, audit.OutcomeCancelled, "timeout", false, false},
		{"failure without a controller cancel", scriptedCompose{resp: &docker.ComposeResponse{}}, false, audit.OutcomeError, "", true, false},
		{"error without a controller cancel", scriptedCompose{err: execErr}, false, audit.OutcomeError, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, ctrl := newTestClient(t)
			ring, closeAudit, err := audit.New("", 8)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(closeAudit)
			c.auditor = ring
			c.compose = tc.compose

			ctx := context.Background()
			if tc.controller {
				var cancel context.CancelCauseFunc
				ctx, cancel = context.WithCancelCause(ctx)
				cancel(&controllerCancel{reason: "timeout"})
			}
			c.handleComposeRequestTo(ctx, protocol.RequestMessage{RequestID: "cp", Method: "POST", Path: composeRequestPrefix, Body: body}, c.currentOutboundTarget())

			rec := lastAudit(t, c)
			if rec.Event != audit.EventComposeOp || rec.Outcome != tc.wantOutcome || rec.Reason != tc.wantReason {
				t.Fatalf("audit = %+v, want compose_op %s %q", rec, tc.wantOutcome, tc.wantReason)
			}
			switch {
			case tc.wantResponse:
				expectType(t, ctrl, protocol.TypeResponse)
			case tc.wantError:
				expectType(t, ctrl, protocol.TypeError)
			default:
				// The cancel owes its own terminal frame later; this handler
				// must have sent none, so the next frame is our marker.
				if err := c.sendTypedMessage(protocol.TypePong, protocol.PongMessage{Timestamp: 1}); err != nil {
					t.Fatal(err)
				}
				expectType(t, ctrl, protocol.TypePong)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Docker response bodies
// ---------------------------------------------------------------------------

type erroringBody struct{ err error }

func (b erroringBody) Read([]byte) (int, error) { return 0, b.err }
func (erroringBody) Close() error               { return nil }

// A body of exactly maxResponseBody is delivered whole; the cap only rejects
// what is larger.
func TestResponseBodyAtTheCapIsDelivered(t *testing.T) {
	t.Parallel()
	c, ctrl := newTestClient(t)
	body := `"` + strings.Repeat("a", maxResponseBody-2) + `"`
	if len(body) != maxResponseBody {
		t.Fatalf("built a %d byte body, want %d", len(body), maxResponseBody)
	}
	//nolint:bodyclose // closed by handleRequest, the code under test.
	c.dockerClient = &fakeDocker{doResp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}}

	c.handleRequest(context.Background(), protocol.RequestMessage{RequestID: "exact", Method: "GET", Path: "/images/json"})

	// A 16 MiB frame under -race on a busy machine outlasts the shared 5s read
	// deadline, so this reads with its own.
	if err := ctrl.SetReadDeadline(time.Now().Add(60 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, raw, err := ctrl.ReadMessage()
	if err != nil {
		t.Fatalf("read from agent: %v", err)
	}
	var env protocol.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if env.Type != protocol.TypeResponse {
		t.Fatalf("envelope type = %q, want %q", env.Type, protocol.TypeResponse)
	}
	var resp protocol.ResponseMessage
	decodeData(t, env.Data, &resp)
	if resp.RequestID != "exact" || len(resp.Body) != maxResponseBody {
		t.Fatalf("response for %q carried %d body bytes, want %d", resp.RequestID, len(resp.Body), maxResponseBody)
	}
}

// A body that fails mid-read is reported with what failed, except for a
// deadline overrun, which keeps its stable code and message.
func TestResponseBodyReadFailureMessages(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		err      error
		wantCode string
		wantMsg  string
	}{
		{"plain failure", errors.New("connection reset"), "", "reading Docker response: connection reset"},
		{"deadline overrun", &docker.TimeoutError{After: 5 * time.Second, Err: errors.New("slow")}, protocol.ErrorCodeRequestTimeout, "docker request exceeded 5s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, ctrl := newTestClient(t)
			//nolint:bodyclose // closed by handleRequest, the code under test.
			c.dockerClient = &fakeDocker{doResp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       erroringBody{err: tc.err},
			}}

			c.handleRequest(context.Background(), protocol.RequestMessage{RequestID: "bad", Method: "GET", Path: "/images/json"})

			var em protocol.ErrorMessage
			decodeData(t, expectType(t, ctrl, protocol.TypeError), &em)
			if em.RequestID != "bad" || em.Code != tc.wantCode || em.Message != tc.wantMsg {
				t.Fatalf("error = %+v, want code %q message %q", em, tc.wantCode, tc.wantMsg)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Enrollment and key-rotation outcomes at the welcome
// ---------------------------------------------------------------------------

// A welcome that does not acknowledge a pending enrollment is called out; one
// that does, and a client with no enrollment pending, say nothing.
func TestWelcomeEnrollmentAckLogging(t *testing.T) {
	ackConfig := map[string]string{"enrolled": "true"}
	for _, tc := range []struct {
		name     string
		enrolled bool
		welcome  protocol.WelcomeMessage
		wantWarn bool
	}{
		{"pending enrollment, no acknowledgement", true, protocol.WelcomeMessage{PollInterval: 30}, true},
		{"pending enrollment, acknowledged", true, protocol.WelcomeMessage{PollInterval: 30, Config: ackConfig, Capabilities: []string{protocol.CapEnroll}}, false},
		{"no enrollment pending", false, protocol.WelcomeMessage{PollInterval: 30}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			srv := newControllerServer(t, func(ctrl *websocket.Conn) {
				readHello(t, ctrl)
				sendWelcomeMsg(t, ctrl, tc.welcome)
			})
			var c *Client
			if tc.enrolled {
				c = newWireClient(t, enrollConfig(t, srv, testEnrollCode))
			} else {
				c = newWireClient(t, newHelloRejectConfig(srv))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, _ = c.connect(ctx)

			// The acknowledgement check runs just before this line, so a
			// connect that failed earlier would pass the silent cases for the
			// wrong reason.
			if !strings.Contains(logs.String(), "connected to controller") {
				t.Fatalf("connect never processed the welcome:\n%s", logs.String())
			}
			got := strings.Contains(logs.String(), "welcome did not acknowledge enrollment")
			if got != tc.wantWarn {
				t.Fatalf("unacknowledged-enrollment warning logged = %v, want %v:\n%s", got, tc.wantWarn, logs.String())
			}
		})
	}
}

type rotationTrial struct {
	c           *Client
	established bool
	err         error
	logs        string
	pending     string
}

// runRotationTrial drives one replacement-key trial against a controller that
// welcomes or rejects it. breakStorage makes the managed key directory
// unwritable once the controller has seen the hello, so the follow-up
// confirmation or rollback cannot be saved.
func runRotationTrial(t *testing.T, reject, breakStorage bool) rotationTrial {
	t.Helper()
	logs := captureLogs(t)

	pem, _, err := auth.GenerateKeyPair("bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "bootstrap.pem")
	if err := os.WriteFile(file, pem, 0o400); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "managed")
	cfg := newHelloRejectConfig("")
	cfg.PrivateKeyFile, cfg.KeyRotationDir, cfg.WelcomeTimeout = file, dir, 3
	c := newWireClient(t, cfg)
	ring, closeAudit, err := audit.New("", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeAudit)
	c.auditor = ring
	if err := c.initKeyRotation(); err != nil {
		t.Fatal(err)
	}
	pending, err := c.keyRotation.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.keyRotation.Activate(pending.PendingKeyID); err != nil {
		t.Fatal(err)
	}
	cfg.DrydockURL = newControllerServer(t, func(ctrl *websocket.Conn) {
		readHello(t, ctrl)
		if breakStorage {
			if err := os.Rename(dir, dir+"-offline"); err != nil {
				t.Error(err)
				return
			}
		}
		if reject {
			if err := ctrl.WriteJSON(protocol.Envelope{Type: protocol.TypeError, Data: json.RawMessage(`{"code":"unknown-key","message":"replacement rejected"}`)}); err != nil {
				t.Error(err)
			}
			return
		}
		sendWelcomeMsg(t, ctrl, protocol.WelcomeMessage{})
		_ = ctrl.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, _, _ = ctrl.ReadMessage()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	established, err := c.connect(ctx)
	return rotationTrial{c: c, established: established, err: err, logs: logs.String(), pending: pending.PendingKeyID}
}

func keyRotationRecords(c *Client) []audit.Record {
	var out []audit.Record
	for _, r := range c.auditor.Records(0) {
		if r.Event == audit.EventKeyRotation {
			out = append(out, r)
		}
	}
	return out
}

func TestRotationTrialRejectionErrors(t *testing.T) {
	t.Run("rolled back cleanly", func(t *testing.T) {
		tr := runRotationTrial(t, true, false)
		if tr.err == nil || !strings.Contains(tr.err.Error(), "controller rejected hello") || strings.Contains(tr.err.Error(), "rolling back") {
			t.Fatalf("err = %v, want the controller's rejection", tr.err)
		}
	})
	t.Run("rollback cannot be saved", func(t *testing.T) {
		tr := runRotationTrial(t, true, true)
		if tr.err == nil || !strings.Contains(tr.err.Error(), "rolling back rejected key trial") {
			t.Fatalf("err = %v, want the rollback failure", tr.err)
		}
		if errors.Is(tr.err, errFatal) {
			t.Fatalf("a storage failure must stay retryable: %v", tr.err)
		}
	})
}

func TestRotationTrialConfirmationOutcomes(t *testing.T) {
	t.Run("confirmed and audited", func(t *testing.T) {
		tr := runRotationTrial(t, false, false)
		if !tr.established {
			t.Fatalf("welcome did not establish the connection: %v", tr.err)
		}
		if strings.Contains(tr.logs, "local confirmation is pending") {
			t.Fatalf("a saved confirmation was reported as pending:\n%s", tr.logs)
		}
		recs := keyRotationRecords(tr.c)
		if len(recs) != 1 || recs[0].Operation != "confirm" || recs[0].Outcome != audit.OutcomeAllowed || recs[0].KeyID != tr.pending {
			t.Fatalf("key rotation audit = %+v, want one allowed confirm for %s", recs, tr.pending)
		}
	})
	t.Run("confirmation cannot be saved", func(t *testing.T) {
		tr := runRotationTrial(t, false, true)
		if !tr.established {
			t.Fatalf("an unsaved confirmation must not undo the welcome: %v", tr.err)
		}
		if !strings.Contains(tr.logs, "controller accepted replacement but local confirmation is pending") {
			t.Fatalf("a pending confirmation was not reported:\n%s", tr.logs)
		}
		if recs := keyRotationRecords(tr.c); len(recs) != 0 {
			t.Fatalf("an unsaved confirmation was audited as done: %+v", recs)
		}
	})
}
