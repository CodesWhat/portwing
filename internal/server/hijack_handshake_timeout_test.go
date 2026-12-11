// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
)

// A daemon that accepts the hijack connection and never answers must not pin
// the exec slot: the handshake deadline fires, the client gets a 502, and the
// next exec start is admitted. Not parallel: it shortens a package variable.
func TestDockerHijackHandshakeTimeoutReleasesExecSlot(t *testing.T) {
	prev := hijackHandshakeTimeout
	hijackHandshakeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { hijackHandshakeTimeout = prev })

	sockPath, cleanupSocket := shortSocketPath(t)
	defer cleanupSocket()
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen on Docker socket: %v", err)
	}
	defer listener.Close()
	quit := make(chan struct{})
	defer close(quit)
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go func() {
				defer conn.Close()
				req, readErr := http.ReadRequest(bufio.NewReader(conn))
				if readErr != nil {
					return
				}
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
				if !strings.HasSuffix(req.URL.Path, "/start") {
					body := `{"Version":"26.0.0","ApiVersion":"1.44"}`
					_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
					return
				}
				<-quit // read the exec start, never answer
			}()
		}
	}()

	dockerClient, err := docker.NewClient(sockPath, 5)
	if err != nil {
		t.Fatalf("docker.NewClient: %v", err)
	}
	cfg := minimalConfig()
	cfg.MaxExecSessions = 1
	s, err := NewServer(cfg, dockerClient, &stubServerAdapter{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer s.rateLimiter.Stop()
	defer s.auditor.Close()

	proxy := httptest.NewServer(s.httpServer.Handler)
	defer proxy.Close()

	execStart := func() int {
		t.Helper()
		conn, err := net.Dial("tcp", strings.TrimPrefix(proxy.URL, "http://"))
		if err != nil {
			t.Fatalf("dial Portwing: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		raw := "POST /v1.44/exec/abc123/start HTTP/1.1\r\nHost: portwing\r\n" +
			"Connection: Upgrade\r\nUpgrade: tcp\r\n" +
			"Content-Type: application/json\r\nContent-Length: 2\r\n\r\n{}"
		if _, err := io.WriteString(conn, raw); err != nil {
			t.Fatalf("write request: %v", err)
		}
		if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatalf("set read deadline: %v", err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("no response within 2s (handshake never timed out): %v", err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	for i := 1; i <= 2; i++ {
		if status := execStart(); status != http.StatusBadGateway {
			t.Fatalf("exec start %d status = %d, want 502 (a 503 means the slot was never released)", i, status)
		}
	}
}
