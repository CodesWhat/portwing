// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
)

// serveRealHTTPServer serves the Server's own *http.Server (not just its
// Handler) on a loopback listener, so tests see its real settings, including
// DisableGeneralOptionsHandler. It returns the base URL.
func serveRealHTTPServer(t *testing.T, s *Server) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.httpServer.Serve(ln) }()
	t.Cleanup(func() { _ = ln.Close() })
	return "http://" + ln.Addr().String()
}

// shrinkAuthBodyReadDeadline shortens the pre-auth deadline for one test. The
// variable is package-level, so callers must not run in parallel.
func shrinkAuthBodyReadDeadline(t *testing.T, d time.Duration) {
	t.Helper()
	orig := authBodyReadDeadline
	authBodyReadDeadline = d
	t.Cleanup(func() { authBodyReadDeadline = orig })
}

// TestMuxRedirectWithUnsentBodyIsBounded checks that a request ServeMux answers
// itself (a path-cleaning redirect), with a body it declared and never sent,
// still gets its reply and its connection back.
func TestMuxRedirectWithUnsentBodyIsBounded(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 200*time.Millisecond)
	s, _ := newRouteTestServer(t, routeTestServerOpts{token: "expected-secret"})
	base := serveRealHTTPServer(t, s)

	c, err := net.DialTimeout("tcp", strings.TrimPrefix(base, "http://"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprint(c, "POST //x HTTP/1.1\r\nHost: localhost\r\nContent-Length: 100\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(c)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("redirect blocked on unsent body: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want 307", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	if _, err := reader.ReadByte(); err != io.EOF {
		t.Fatalf("connection not released: %v", err)
	}
}

// TestRealServerRejectsUnreadBodiesNetHTTPAnswersItself covers the replies
// net/http or ServeMux produce before any Portwing handler runs, served through
// the real *http.Server configuration.
func TestRealServerRejectsUnreadBodiesNetHTTPAnswersItself(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 200*time.Millisecond)
	s, _ := newRouteTestServer(t, routeTestServerOpts{token: "expected-secret"})
	base := serveRealHTTPServer(t, s)

	t.Run("OPTIONS asterisk", func(t *testing.T) {
		assertUnreadBodyRejected(t, base, http.MethodOptions, "*", "Content-Length: 4096\r\n", "", http.StatusBadRequest)
	})
	t.Run("OPTIONS asterisk chunked", func(t *testing.T) {
		assertUnreadBodyRejected(t, base, http.MethodOptions, "*", "Transfer-Encoding: chunked\r\n", "", http.StatusBadRequest)
	})
	t.Run("path-clean redirect", func(t *testing.T) {
		assertUnreadBodyRejected(t, base, http.MethodPost, "//x", "Content-Length: 1\r\n", "", http.StatusTemporaryRedirect)
	})
	// net/http answers an unsupported Expect with 417 before the handler (and
	// so boundPreAuthBody) runs, then drains the declared body. Only the
	// server-level ReadTimeout bounds that drain.
	t.Run("unsupported Expect", func(t *testing.T) {
		assertUnreadBodyRejected(t, base, http.MethodPost, "/x", "Expect: nope\r\nContent-Length: 4096\r\n", "", http.StatusExpectationFailed)
	})
}

// newBodyRecordingDaemon starts a fake Docker daemon on a Unix socket that
// answers the version probe and reports every POST /v1.44/images/load body it
// receives on the returned channel.
func newBodyRecordingDaemon(t *testing.T) (*docker.Client, <-chan string) {
	t.Helper()
	sockPath, cleanupSocket := shortSocketPath(t)
	listener := newUnixListener(t, sockPath)
	bodies := make(chan string, 4)
	daemon := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/load") {
			b, _ := io.ReadAll(r.Body)
			bodies <- string(b)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"Version":"26.0.0","ApiVersion":"1.44"}`)
	})}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _ = daemon.Serve(listener) }()
	t.Cleanup(func() {
		_ = daemon.Close()
		wg.Wait()
		cleanupSocket()
	})
	client, err := docker.NewClient(sockPath, 5)
	if err != nil {
		t.Fatalf("docker.NewClient: %v", err)
	}
	return client, bodies
}

// TestAuthenticatedSlowUploadOutlivesPreAuthDeadline checks that the deadline
// armed before routing is lifted once a request authenticates: a body that
// starts arriving after it would have expired still reaches the daemon intact.
func TestAuthenticatedSlowUploadOutlivesPreAuthDeadline(t *testing.T) {
	shrinkAuthBodyReadDeadline(t, 150*time.Millisecond)
	client, bodies := newBodyRecordingDaemon(t)
	s, _ := newRouteTestServer(t, routeTestServerOpts{token: "expected-secret", dockerClient: client})
	base := serveRealHTTPServer(t, s)

	c, err := net.DialTimeout("tcp", strings.TrimPrefix(base, "http://"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprint(c, "POST /v1.44/images/load HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer expected-secret\r\nContent-Length: 10\r\n\r\n01234"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * authBodyReadDeadline)
	if _, err := fmt.Fprint(c, "56789"); err != nil {
		t.Fatal(err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("reading response: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	select {
	case got := <-bodies:
		if got != "0123456789" {
			t.Fatalf("daemon received %q, want the whole body", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upload never reached the daemon")
	}
}
