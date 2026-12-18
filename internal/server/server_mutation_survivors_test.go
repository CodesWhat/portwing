// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/auth"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/metrics"
)

// ---- middleware.go: pure boundaries ----

func composeRequest(contentLength int64) *http.Request {
	return &http.Request{
		Method:        http.MethodPost,
		URL:           &url.URL{Path: composePath},
		ContentLength: contentLength,
	}
}

func TestWantsLargeSignedBodyBoundaries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		n    int64
		want bool
	}{
		{"unknown length is chunked", -1, true},
		{"empty body is not large", 0, false},
		{"one byte", 1, false},
		{"exactly the default cap", maxSignedBodyBytes, false},
		{"one past the default cap", maxSignedBodyBytes + 1, true},
	} {
		if got := wantsLargeSignedBody(composeRequest(tc.n)); got != tc.want {
			t.Errorf("%s: wantsLargeSignedBody(%d) = %v, want %v", tc.name, tc.n, got, tc.want)
		}
	}
}

func TestPreAuthBodyWantUsesDeclaredLengthOnlyWhenKnown(t *testing.T) {
	t.Parallel()
	plain := func(n int64) *http.Request {
		return &http.Request{Method: http.MethodGet, URL: &url.URL{Path: "/x"}, ContentLength: n}
	}
	for _, tc := range []struct {
		name string
		r    *http.Request
		want int64
	}{
		{"no declared length takes the cap", plain(0), maxSignedBodyBytes},
		{"unknown length takes the cap", plain(-1), maxSignedBodyBytes},
		{"a one byte body wants one byte", plain(1), 1},
		{"a small body wants its length", plain(4096), 4096},
		{"a body over the cap wants the cap", plain(maxSignedBodyBytes + 1), maxSignedBodyBytes},
		{"a chunked compose upload takes the compose cap", composeRequest(-1), maxSignedComposeBodyBytes},
		{"a compose upload with no length takes the default cap", composeRequest(0), maxSignedBodyBytes},
	} {
		if got := preAuthBodyWant(tc.r); got != tc.want {
			t.Errorf("%s: preAuthBodyWant = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// Handing back a reservation never takes the count below zero, which would
// grant the source a free comparison later.
func TestReleaseLockedComparisonStopsAtZero(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	window := time.Now()

	rl.overflowStart = window
	rl.overflowCompares = 0
	rl.releaseLockedComparison(lockedComparison{held: true, overflow: true, window: window})
	if rl.overflowCompares != 0 {
		t.Fatalf("overflowCompares = %d after releasing with none held, want 0", rl.overflowCompares)
	}
	rl.overflowCompares = 2
	rl.releaseLockedComparison(lockedComparison{held: true, overflow: true, window: window})
	if rl.overflowCompares != 1 {
		t.Fatalf("overflowCompares = %d after one release from 2, want 1", rl.overflowCompares)
	}

	rl.attempts["10.0.0.1"] = &ipAttempts{lockedWindow: window, lockedCompares: 0}
	rl.releaseLockedComparison(lockedComparison{held: true, key: "10.0.0.1", window: window})
	if got := rl.attempts["10.0.0.1"].lockedCompares; got != 0 {
		t.Fatalf("lockedCompares = %d after releasing with none held, want 0", got)
	}
	rl.attempts["10.0.0.1"].lockedCompares = 3
	rl.releaseLockedComparison(lockedComparison{held: true, key: "10.0.0.1", window: window})
	if got := rl.attempts["10.0.0.1"].lockedCompares; got != 2 {
		t.Fatalf("lockedCompares = %d after one release from 3, want 2", got)
	}
}

// A stall entry whose window ends exactly now is still inside it.
func TestSweepExpiredKeepsStallEntryAtItsWindowEdge(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	now := time.Now()

	rl.mu.Lock()
	rl.stalls = map[string]*ipAttempts{
		"edge": {count: 1, firstFail: now.Add(-rl.window)},
		"past": {count: 1, firstFail: now.Add(-rl.window - time.Nanosecond)},
	}
	rl.mu.Unlock()

	rl.sweepExpired(now)

	rl.mu.Lock()
	defer rl.mu.Unlock()
	if _, ok := rl.stalls["edge"]; !ok {
		t.Error("sweepExpired dropped a stall entry exactly at its window edge")
	}
	if _, ok := rl.stalls["past"]; ok {
		t.Error("sweepExpired kept a stall entry past its window")
	}
}

// ---- http.go: proxy body copy ----

type chunkStep struct {
	data string
	err  error
}

type scriptedReader struct {
	steps []chunkStep
	reads int
}

func (r *scriptedReader) Read(p []byte) (int, error) {
	if r.reads >= len(r.steps) {
		return 0, io.EOF
	}
	step := r.steps[r.reads]
	r.reads++
	return copy(p, step.data), step.err
}

type recordingWriter struct {
	writes []string
	failAt int // 1-based write that fails; 0 never
}

func (w *recordingWriter) Write(p []byte) (int, error) {
	w.writes = append(w.writes, string(p))
	if w.failAt > 0 && len(w.writes) == w.failAt {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func TestCopyProxyBodyWritesOnlyRealBytes(t *testing.T) {
	t.Parallel()

	w := &recordingWriter{}
	body := &scriptedReader{steps: []chunkStep{{"", nil}, {"abc", nil}, {"def", io.EOF}}}
	if !copyProxyBody(w, body, nil, make([]byte, 32)) {
		t.Fatal("copyProxyBody = false, want true")
	}
	if got := strings.Join(w.writes, "|"); got != "abc|def" {
		t.Fatalf("writes = %q, want abc|def: no empty write for an empty first chunk or a zero-byte read", got)
	}

	w = &recordingWriter{}
	if !copyProxyBody(w, &scriptedReader{steps: []chunkStep{{"rest", io.EOF}}}, []byte("first"), make([]byte, 32)) {
		t.Fatal("copyProxyBody = false, want true")
	}
	if got := strings.Join(w.writes, "|"); got != "first|rest" {
		t.Fatalf("writes = %q, want first|rest", got)
	}
}

func TestCopyProxyBodyStopsAtFirstFailedWrite(t *testing.T) {
	t.Parallel()
	w := &recordingWriter{failAt: 1}
	body := &scriptedReader{steps: []chunkStep{{"abc", nil}, {"def", nil}, {"ghi", io.EOF}}}
	if !copyProxyBody(w, body, nil, make([]byte, 32)) {
		t.Fatal("a failed client write is a dropped connection, not a daemon failure")
	}
	if len(w.writes) != 1 || body.reads != 1 {
		t.Fatalf("writes = %v, reads = %d; want to stop after the first failed write", w.writes, body.reads)
	}
}

func TestCopyProxyBodyReportsDaemonReadFailure(t *testing.T) {
	t.Parallel()
	w := &recordingWriter{}
	body := &scriptedReader{steps: []chunkStep{{"abc", io.ErrUnexpectedEOF}}}
	if copyProxyBody(w, body, nil, make([]byte, 32)) {
		t.Fatal("copyProxyBody = true, want false for a daemon-side failure")
	}
	if got := strings.Join(w.writes, "|"); got != "abc" {
		t.Fatalf("writes = %q, want the bytes read before the failure", got)
	}
}

// ---- http.go: idleDrainReader ----

type deadlineRecordingConn struct {
	net.Conn
	deadlines []time.Time
}

func (c *deadlineRecordingConn) SetReadDeadline(t time.Time) error {
	c.deadlines = append(c.deadlines, t)
	return nil
}

func TestIdleDrainReaderRearmsOnlyOnDataWhileActive(t *testing.T) {
	t.Parallel()

	var active atomic.Bool
	active.Store(true)
	conn := &deadlineRecordingConn{}
	idle := time.Minute
	d := &idleDrainReader{
		r:      &scriptedReader{steps: []chunkStep{{"", nil}, {"ab", nil}}},
		conn:   conn,
		idle:   idle,
		active: &active,
	}
	buf := make([]byte, 8)

	if n, err := d.Read(buf); n != 0 || err != nil {
		t.Fatalf("Read = (%d, %v), want (0, nil)", n, err)
	}
	if len(conn.deadlines) != 0 {
		t.Fatalf("a zero-byte read set %d deadlines, want none", len(conn.deadlines))
	}

	before := time.Now()
	if n, err := d.Read(buf); n != 2 || err != nil {
		t.Fatalf("Read = (%d, %v), want (2, nil)", n, err)
	}
	if len(conn.deadlines) != 1 {
		t.Fatalf("a data read set %d deadlines, want 1", len(conn.deadlines))
	}
	if got := conn.deadlines[0]; got.Before(before.Add(idle)) || got.After(time.Now().Add(idle)) {
		t.Fatalf("deadline %v is not now+idle", got)
	}

	active.Store(false)
	d.r = &scriptedReader{steps: []chunkStep{{"cd", nil}}}
	if _, err := d.Read(buf); err != nil {
		t.Fatal(err)
	}
	if len(conn.deadlines) != 1 {
		t.Fatalf("a read before the half-close set a deadline (%d total)", len(conn.deadlines))
	}
}

// ---- http.go: a zero hijack idle falls back to the default window ----

// Docker output that arrives after the controller half-closes must still be
// relayed when no idle window was configured: zero means the default, not
// "expire immediately".
func TestHijackHalfCloseWithZeroIdleUsesDefaultWindow(t *testing.T) {
	t.Parallel()

	const path = "/v1.44/containers/abc123/attach"
	sockPath, cleanupSocket := shortSocketPath(t)
	defer cleanupSocket()
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen on Docker socket: %v", err)
	}
	defer listener.Close()

	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go func() {
				defer conn.Close()
				br := bufio.NewReader(conn)
				req, readErr := http.ReadRequest(br)
				if readErr != nil {
					return
				}
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
				if req.URL.Path != path {
					body := `{"Version":"26.0.0","ApiVersion":"1.44"}`
					_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
					return
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: tcp\r\nConnection: Upgrade\r\n\r\n")
				_, _ = io.Copy(io.Discard, br) // the controller's half-close arrives as EOF
				time.Sleep(60 * time.Millisecond)
				_, _ = io.WriteString(conn, "late-output")
			}()
		}
	}()

	dockerClient, err := docker.NewClient(sockPath, 5)
	if err != nil {
		t.Fatalf("docker.NewClient: %v", err)
	}
	cfg := minimalConfig()
	cfg.AllowUnauthenticated = false
	cfg.Token = "zero-idle-secret" //nolint:gosec // Test-only request credential.
	s, err := NewServer(cfg, dockerClient, &stubServerAdapter{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer s.rateLimiter.Stop()
	defer s.auditor.Close()
	s.hijackIdle = 0

	proxy := httptestServer(t, s.httpServer.Handler)
	clientConn, err := net.Dial("tcp", proxy)
	if err != nil {
		t.Fatalf("dial Portwing: %v", err)
	}
	defer clientConn.Close()

	rawRequest := "POST " + path + "?stream=1&stdin=1&stdout=1 HTTP/1.1\r\n" +
		"Host: " + proxy + "\r\n" +
		"Authorization: Bearer zero-idle-secret\r\n" +
		"Connection: Upgrade\r\nUpgrade: tcp\r\n" +
		"Content-Type: application/json\r\nContent-Length: 2\r\n\r\n{}"
	if _, err := io.WriteString(clientConn, rawRequest); err != nil {
		t.Fatalf("write request: %v", err)
	}
	if err := clientConn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	br := bufio.NewReader(clientConn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}

	if err := clientConn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("half-close controller side: %v", err)
	}
	got, _ := io.ReadAll(br)
	if string(got) != "late-output" {
		t.Fatalf("relayed %q after the half-close, want %q", got, "late-output")
	}
}

// httptestServer serves h on a loopback listener for the life of the test and
// returns its host:port.
func httptestServer(t *testing.T, h http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

// ---- http.go: origin denials are counted ----

func TestOriginDenialsAreCountedInMetrics(t *testing.T) {
	t.Parallel()
	f := newOriginFixture(t, nil)
	rec := f.do(http.MethodGet, "/v1.47/containers/json", "", withOrigin(nil, "https://evil.example"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	var out strings.Builder
	f.s.metrics.WritePrometheus(&out, metrics.EscapeLabelValue)
	want := fmt.Sprintf(`portwing_auth_failures_total{reason=%q} 1`, audit.DenialReasonOrigin)
	// Compare whole lines: a substring ending in 1 also matches 10.
	if !slices.Contains(strings.Split(out.String(), "\n"), want) {
		t.Fatalf("metrics missing line %q:\n%s", want, out.String())
	}
}

// ---- http.go: SIGHUP handling ----

type attrLogHandler struct {
	mu      sync.Mutex
	records []string
}

func (h *attrLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *attrLogHandler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Message)
	r.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&b, " %s=%v", a.Key, a.Value)
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, b.String())
	h.mu.Unlock()
	return nil
}
func (h *attrLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *attrLogHandler) WithGroup(string) slog.Handler      { return h }

func (h *attrLogHandler) find(parts ...string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
outer:
	for _, rec := range h.records {
		for _, p := range parts {
			if !strings.Contains(rec, p) {
				continue outer
			}
		}
		return true
	}
	return false
}

// hasMessage matches a record by its whole message, so "container refresh notify
// failed" does not match the "initial ..." variant.
func (h *attrLogHandler) hasMessage(msg string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, rec := range h.records {
		if rec == msg || strings.HasPrefix(rec, msg+" ") {
			return true
		}
	}
	return false
}

func installAttrLogCapture(t *testing.T) *attrLogHandler {
	t.Helper()
	h := &attrLogHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return h
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func writeSevenAuthorizedKeys(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for i := range 7 {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}
		fmt.Fprintf(&b, "ed25519 %s key%d\n", base64.StdEncoding.EncodeToString(pub), i)
	}
	path := filepath.Join(t.TempDir(), "authorized_keys")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("write authorized_keys: %v", err)
	}
	return path
}

// A SIGHUP reloads the key file and says so, and a reload that fails says that
// instead. Not parallel: it swaps the default logger and signals the process.
func TestSIGHUPLogsReloadOutcome(t *testing.T) {
	logs := installAttrLogCapture(t)
	keyPath := writeSevenAuthorizedKeys(t)

	client, stop := newStubDockerClient(t)
	defer stop()
	cfg := minimalConfig()
	cfg.AuthorizedKeysFile = keyPath
	s, err := NewServer(cfg, client, &stubServerAdapter{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	}()

	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("Kill SIGHUP: %v", err)
	}
	waitUntil(t, "the reload success record", func() bool {
		return logs.find("SIGHUP: authorized_keys reloaded", "keys=7")
	})
	if logs.find("reload failed", filepath.Dir(keyPath)) {
		t.Fatal("a reload of a valid file was logged as failed")
	}

	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("Kill SIGHUP: %v", err)
	}
	waitUntil(t, "the reload failure record", func() bool {
		return logs.find("SIGHUP: authorized_keys reload failed", filepath.Dir(keyPath))
	})
}

// After Shutdown the server no longer listens for SIGHUP. Not parallel: it
// signals the process, and a second listener keeps the default action (exit)
// from firing once this server's channel is unregistered.
func TestShutdownUnregistersSIGHUPChannel(t *testing.T) {
	keep := make(chan os.Signal, 4)
	signal.Notify(keep, syscall.SIGHUP)
	defer signal.Stop(keep)

	client, stop := newStubDockerClient(t)
	defer stop()
	cfg := minimalConfig()
	cfg.AuthorizedKeysFile = writeSevenAuthorizedKeys(t)
	s, err := NewServer(cfg, client, &stubServerAdapter{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("Kill SIGHUP: %v", err)
	}
	select {
	case <-keep:
	case <-time.After(5 * time.Second):
		t.Fatal("SIGHUP was never delivered to the test's own listener")
	}
	// Fan-out to the other registered channels happens in the same pass; give
	// it a moment, then check this server's channel stayed empty.
	time.Sleep(80 * time.Millisecond)
	if n := len(s.hupCh); n != 0 {
		t.Fatalf("hupCh received %d signals after Shutdown, want it unregistered", n)
	}
}

// ---- http.go: pollContainers logging ----

type scriptedPollAdapter struct {
	stubServerAdapter
	interval    int
	refreshErr  error
	notifyErr   error
	onRefresh   func()
	onNotify    func()
	notifyCalls atomic.Int32
}

func (a *scriptedPollAdapter) PollInterval() int { return a.interval }
func (a *scriptedPollAdapter) RefreshContainers(context.Context) ([]adapter.Container, []adapter.Container, []adapter.Container, error) {
	if a.onRefresh != nil {
		a.onRefresh()
	}
	return nil, nil, nil, a.refreshErr
}
func (a *scriptedPollAdapter) OnContainerRefresh(context.Context, adapter.MessageSender, []adapter.Container, []adapter.Container, []adapter.Container) error {
	a.notifyCalls.Add(1)
	if a.onNotify != nil {
		a.onNotify()
	}
	return a.notifyErr
}

// runPoll runs pollContainers until ready reports true, then cancels and waits
// for it to return.
func runPoll(t *testing.T, a *scriptedPollAdapter, ctx context.Context, cancel context.CancelFunc, ready func() bool) {
	t.Helper()
	s := &Server{cfg: &config.Config{DDPollInterval: 300}, adapter: a}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.pollContainers(ctx)
	}()
	waitUntil(t, "pollContainers to reach the state under test", ready)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("pollContainers did not stop after cancellation")
	}
}

// Not parallel: swaps the default logger.
func TestPollContainersLogsInitialFailuresOnlyWhileRunning(t *testing.T) {
	const (
		inventoryFailed = "initial container inventory failed"
		notifyFailed    = "initial container refresh notify failed"
	)
	boom := fmt.Errorf("boom")

	t.Run("inventory failure while running is logged", func(t *testing.T) {
		logs := installAttrLogCapture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		a := &scriptedPollAdapter{interval: 300, refreshErr: boom}
		runPoll(t, a, ctx, cancel, func() bool { return logs.find(inventoryFailed) })
	})

	t.Run("inventory failure after cancellation is not logged", func(t *testing.T) {
		logs := installAttrLogCapture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		a := &scriptedPollAdapter{interval: 300, refreshErr: boom, onRefresh: cancel}
		runPoll(t, a, ctx, cancel, func() bool { return ctx.Err() != nil })
		if logs.find(inventoryFailed) {
			t.Fatal("a refresh failure caused by shutdown was logged as an error")
		}
	})

	t.Run("notify failure while running is logged", func(t *testing.T) {
		logs := installAttrLogCapture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		a := &scriptedPollAdapter{interval: 300, notifyErr: boom}
		runPoll(t, a, ctx, cancel, func() bool { return logs.find(notifyFailed) })
	})

	t.Run("notify failure after cancellation is not logged", func(t *testing.T) {
		logs := installAttrLogCapture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		a := &scriptedPollAdapter{interval: 300, notifyErr: boom, onNotify: cancel}
		runPoll(t, a, ctx, cancel, func() bool { return ctx.Err() != nil })
		if logs.find(notifyFailed) {
			t.Fatal("a notify failure caused by shutdown was logged as an error")
		}
	})
}

// The tick is the adapter's one-second poll interval, so this waits on a real
// ticker once. Not parallel: swaps the default logger.
func TestPollContainersLogsTickNotifyFailure(t *testing.T) {
	logs := installAttrLogCapture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &scriptedPollAdapter{interval: 1, notifyErr: fmt.Errorf("boom")}
	runPoll(t, a, ctx, cancel, func() bool { return logs.hasMessage("container refresh notify failed") })
	if got := a.notifyCalls.Load(); got < 2 {
		t.Fatalf("notify ran %d times, want the initial pass and at least one tick", got)
	}
}

// The per-source share is a quarter of the pool, so a body one byte over it is
// refused and one exactly at it is admitted, on both the pre-admission check and
// the charge itself.
func TestPreAuthBodyShareIsAQuarterOfThePool(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	const share = 2 * preAuthBodyGrant
	rl.SetPreAuthBodyBudget(share * preAuthBodyShareDivisor)

	if !rl.preAuthBodyFits(share) {
		t.Fatal("a body of exactly the share must fit")
	}
	if rl.preAuthBodyFits(share + 1) {
		t.Fatal("a body one byte over the share must not fit")
	}
	if c, ok := rl.beginPreAuthBody("203.0.113.7", share+1); ok {
		c.release()
		t.Fatal("a charge one byte over the share must be refused")
	}
	c, ok := rl.beginPreAuthBody("203.0.113.7", share)
	if !ok {
		t.Fatal("a charge of exactly the share must be admitted")
	}
	c.release()
}

// A zero-byte read is already covered by what a released charge holds (nothing),
// so it passes the lock-free check on equality instead of reaching the locked
// path that refuses a released charge.
func TestPreAuthBodyReleasedChargeZeroReadPassesWithoutLock(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.SetPreAuthBodyBudget(400)

	c, ok := rl.beginPreAuthBody("203.0.113.8", 50)
	if !ok {
		t.Fatal("charge refused")
	}
	c.release()
	if !c.grow(0) {
		t.Fatal("a zero-byte read on a released charge must pass the lock-free check")
	}
}

// A zero-length read from the body doesn't ask the pool for anything, so it
// can't turn a clean EOF into a refusal on a released charge.
func TestPreAuthBodyReaderZeroByteReadSkipsTheCharge(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.SetPreAuthBodyBudget(400)

	c, ok := rl.beginPreAuthBody("203.0.113.9", 50)
	if !ok {
		t.Fatal("charge refused")
	}
	c.release()
	r := &preAuthBodyReader{rc: io.NopCloser(strings.NewReader("")), charge: c, read: 5}
	n, err := r.Read(make([]byte, 8))
	if n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("Read = (%d, %v), want (0, EOF)", n, err)
	}
}

// TestOverflowWindowOpenKeepsWindowAtExactBoundary pins the overflow window
// check in overflowWindowOpen. A window exactly rl.window old is still in
// force, so the shared allowance keeps its start and its spent comparisons.
// Only a strictly older window restarts.
func TestOverflowWindowOpenKeepsWindowAtExactBoundary(t *testing.T) {
	rl := NewRateLimiter()
	start := time.Unix(1_700_000_000, 0)
	rl.overflowStart = start
	rl.overflowCompares = 3

	if got := rl.overflowWindowOpen(start.Add(rl.window)); !got.Equal(start) || rl.overflowCompares != 3 {
		t.Fatalf("window at exactly rl.window old restarted: start=%v compares=%d", got, rl.overflowCompares)
	}

	next := start.Add(rl.window + time.Nanosecond)
	if got := rl.overflowWindowOpen(next); !got.Equal(next) || rl.overflowCompares != 0 {
		t.Fatalf("window past rl.window did not restart: start=%v compares=%d", got, rl.overflowCompares)
	}
}

// The one cold recovery comparison goes only to a tracked source that is at
// its failure limit and has not used it. A source that is unknown, still under
// the limit, or already holding the reservation gets nothing.
func TestReserveRecoveryRefusesUnlessLockedAndUnused(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()

	if _, ok := rl.reserveRecovery("203.0.113.1"); ok {
		t.Fatal("an untracked source got a recovery comparison")
	}

	rl.recordAuthFailure("203.0.113.2")
	if _, ok := rl.reserveRecovery("203.0.113.2"); ok {
		t.Fatal("a source under the failure limit got a recovery comparison")
	}

	lockOut(rl, "203.0.113.3")
	if _, ok := rl.reserveRecovery("203.0.113.3"); !ok {
		t.Fatal("a locked-out source was refused its recovery comparison")
	}
	if _, ok := rl.reserveRecovery("203.0.113.3"); ok {
		t.Fatal("a second recovery comparison was handed out in one window")
	}
}

// Handing a reservation back works only for the window it was taken in, and
// only for a source the limiter still tracks.
func TestReleaseRecoveryNeedsTheMatchingWindow(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()

	// An untracked source has nothing to release.
	rl.releaseRecovery("203.0.113.9", time.Now())

	const ip = "203.0.113.4"
	lockOut(rl, ip)
	window, ok := rl.reserveRecovery(ip)
	if !ok {
		t.Fatal("locked-out source was refused its recovery comparison")
	}
	rl.releaseRecovery(ip, window.Add(-time.Second))
	if _, ok := rl.reserveRecovery(ip); ok {
		t.Fatal("a reservation from another window released this window's")
	}
	rl.releaseRecovery(ip, window)
	if _, ok := rl.reserveRecovery(ip); !ok {
		t.Fatal("the matching window's release did not hand the reservation back")
	}
}

// A signed request without a body is not charged to the pre-auth body pool,
// however small the pool is. Only a request that carries a body is.
func TestAuthMiddlewareBodylessSignedRequestTakesNoBodyCharge(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.SetPreAuthBodyBudget(4 * preAuthBodyShareDivisor)
	var got atomic.Int64
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "203.0.113.30:1"
	signEd25519Request(t, req, nil, priv, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bodyless signed request: status %d, want 200", rec.Code)
	}
}

// A source takes the shared overflow allowance only when it is untracked and
// the table is full. An untracked source with room to be tracked, and a tracked
// source in a full table, are both handled on their own entry.
func TestReserveLockedComparisonOverflowNeedsUntrackedAndFullTable(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	rl.maxIPs = 2

	c, ok := rl.reserveLockedComparison("203.0.113.1")
	if !ok || c.held || c.overflow {
		t.Fatalf("untracked source with room in the table: got %+v ok=%v, want no reservation", c, ok)
	}

	lockOut(rl, "203.0.113.2")
	rl.recordAuthFailure("203.0.113.3")
	c, ok = rl.reserveLockedComparison("203.0.113.2")
	if !ok || !c.held || c.overflow || c.key == "" {
		t.Fatalf("tracked locked source in a full table: got %+v ok=%v, want its own reservation", c, ok)
	}
	if rl.overflowCompares != 0 {
		t.Fatalf("tracked source drew from the shared overflow allowance: %d", rl.overflowCompares)
	}
}

// A SIGHUP that removes a rotation root applies the new key set even when the
// pruned rotation state can't be written, and logs that distinctly from a
// failed reload. Not parallel: it swaps the default logger and signals the
// process.
func TestSIGHUPLogsRotationStatePersistFailure(t *testing.T) {
	logs := installAttrLogCapture(t)

	oldPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nextPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "authorized_keys")
	if err := os.WriteFile(keyPath, []byte(auth.AuthorizedKeyLine(oldPub, "controller")+"\n"+auth.AuthorizedKeyLine(otherPub, "independent")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rotDir := filepath.Join(t.TempDir(), "managed")
	seed := auth.NewKeyRegistry(keyPath)
	if err := seed.EnableRotation(rotDir); err != nil {
		t.Fatal(err)
	}
	if err := seed.Load(); err != nil {
		t.Fatal(err)
	}
	if _, err := seed.PrepareRotation(auth.KeyIDForPublicKey(oldPub), nextPub); err != nil {
		t.Fatal(err)
	}

	client, stop := newStubDockerClient(t)
	defer stop()
	cfg := minimalConfig()
	cfg.AuthorizedKeysFile = keyPath
	cfg.KeyRotationDir = rotDir
	s, err := NewServer(cfg, client, &stubServerAdapter{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	}()

	// Drop the root and take the rotation directory away so the prune can't save.
	if err := os.WriteFile(keyPath, []byte(auth.AuthorizedKeyLine(otherPub, "independent")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(rotDir, rotDir+"-offline"); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("Kill SIGHUP: %v", err)
	}
	waitUntil(t, "the rotation state persist failure record", func() bool {
		return logs.find("SIGHUP: authorized_keys reloaded but the rotation state was not saved", "keys=1")
	})
	if logs.find("SIGHUP: authorized_keys reload failed") {
		t.Fatal("a persist failure was logged as a failed reload")
	}
}

// ---- middleware.go: window comparisons at exact equality ----

// ancientFailure is a failure time so far back that Sub saturates at the
// maximum Duration. With a limiter window of that same maximum, the elapsed
// time equals the window exactly, which is the one way to land on the
// boundary without a clock hook. It is not the zero Time, so IsZero is false.
var ancientFailure = time.Time{}.Add(time.Nanosecond)

// boundaryLimiter returns a limiter whose window equals the saturated elapsed
// time of ancientFailure, with a failure limit of 3.
func boundaryLimiter(t *testing.T) *RateLimiter {
	t.Helper()
	rl := NewRateLimiter()
	t.Cleanup(rl.Stop)
	rl.mu.Lock()
	rl.window = time.Duration(math.MaxInt64)
	rl.maxFails = 3
	rl.mu.Unlock()
	return rl
}

// A stall entry whose elapsed time equals the window is still inside it, so
// the stall budget stays spent and the count is not reset.
func TestStallWindowBoundaryIsInclusive(t *testing.T) {
	t.Parallel()
	const ip = "203.0.113.50"
	t.Run("recordStall keeps the window open at exactly the window", func(t *testing.T) {
		t.Parallel()
		rl := boundaryLimiter(t)
		rl.mu.Lock()
		rl.stalls[limiterKey(ip)] = &ipAttempts{count: rl.maxFails, firstFail: ancientFailure}
		rl.mu.Unlock()
		if !rl.recordStall(ip) {
			t.Fatal("a source at its stall limit exactly at the window edge must still be over budget")
		}
	})
	t.Run("stallBudgetSpent counts the window edge as inside", func(t *testing.T) {
		t.Parallel()
		rl := boundaryLimiter(t)
		rl.mu.Lock()
		rl.stalls[limiterKey(ip)] = &ipAttempts{count: rl.maxFails, firstFail: ancientFailure}
		rl.mu.Unlock()
		if !rl.stallBudgetSpent(ip) {
			t.Fatal("stall budget must read as spent exactly at the window edge")
		}
	})
}

// A failure entry whose elapsed time equals the window is still inside it, so
// the source stays locked out and its count is not reset.
func TestAuthFailureWindowBoundaryIsInclusive(t *testing.T) {
	t.Parallel()
	const ip = "203.0.113.51"
	locked := func(t *testing.T) *RateLimiter {
		rl := boundaryLimiter(t)
		rl.mu.Lock()
		rl.attempts[limiterKey(ip)] = &ipAttempts{count: rl.maxFails, firstFail: ancientFailure}
		rl.mu.Unlock()
		return rl
	}
	t.Run("recordAuthFailure", func(t *testing.T) {
		t.Parallel()
		if !locked(t).recordAuthFailure(ip) {
			t.Fatal("a locked-out source exactly at the window edge must stay locked out")
		}
	})
	t.Run("lockedOut", func(t *testing.T) {
		t.Parallel()
		if !locked(t).lockedOut(ip) {
			t.Fatal("lockedOut must hold exactly at the window edge")
		}
	})
	t.Run("recoveryAvailable", func(t *testing.T) {
		t.Parallel()
		if !locked(t).recoveryAvailable(ip) {
			t.Fatal("an unspent recovery must be offered exactly at the window edge")
		}
	})
}

// ---- middleware.go: grow after a concurrent charge ----

// A grow that waited on the pool lock re-checks what the charge holds. If a
// concurrent grow already covered the read, it returns without charging more.
func TestPreAuthBodyChargeGrowRecheckAtExactHeld(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	c, ok := rl.beginPreAuthBody("203.0.113.52", 1<<20)
	if !ok {
		t.Fatal("setup: charge refused")
	}
	defer c.release()
	read := c.held.Load() + 1
	reservedBefore := func() int64 {
		rl.bodyBudgetMu.Lock()
		defer rl.bodyBudgetMu.Unlock()
		return rl.bodyReserved
	}

	rl.bodyBudgetMu.Lock()
	done := make(chan bool, 1)
	go func() { done <- c.grow(read) }()
	// Let grow pass its lock-free check and block on the pool lock.
	time.Sleep(100 * time.Millisecond)
	c.held.Store(read) // a concurrent grow covered exactly this read
	before := rl.bodyReserved
	rl.bodyBudgetMu.Unlock()

	if !<-done {
		t.Fatal("grow refused a read the charge already covers")
	}
	if got := c.held.Load(); got != read {
		t.Fatalf("held = %d, want %d: grow charged again for a read already covered", got, read)
	}
	if got := reservedBefore(); got != before {
		t.Fatalf("pool reserved = %d, want %d", got, before)
	}
}
