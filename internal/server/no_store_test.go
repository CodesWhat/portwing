// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/docker"
)

// adapterRouteServerAdapter registers one authenticated adapter route, the way
// the Drydock and generic adapters register theirs.
type adapterRouteServerAdapter struct {
	stubServerAdapter
}

func (adapterRouteServerAdapter) RegisterRoutes(mux *http.ServeMux, auth func(http.HandlerFunc) http.Handler, _ adapter.StreamAdmitter) {
	mux.Handle("GET /api/containers", auth(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "[]")
	}))
}

func assertNoStore(t *testing.T, label string, h http.Header) {
	t.Helper()
	if got := h.Values("Cache-Control"); len(got) != 1 || got[0] != "no-store" {
		t.Errorf("%s: Cache-Control = %q, want exactly [no-store]", label, got)
	}
}

func newNoStoreServer(t *testing.T, upstream http.HandlerFunc, ed25519Key ed25519.PublicKey) *httptest.Server {
	t.Helper()
	path, cleanup := shortSocketPath(t)
	listener := newUnixListener(t, path)
	daemon := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			_, _ = io.WriteString(w, `{"Version":"26.0.0","ApiVersion":"1.44"}`)
			return
		}
		upstream(w, r)
	})}
	done := make(chan struct{})
	go func() { defer close(done); _ = daemon.Serve(listener) }()
	t.Cleanup(func() { _ = daemon.Close(); <-done; cleanup() })
	client, err := docker.NewClient(path, 5)
	if err != nil {
		t.Fatal(err)
	}
	cfg := minimalConfig()
	cfg.Token = "proxy-secret"
	cfg.AllowUnauthenticated = false
	if ed25519Key != nil {
		cfg.AuthorizedKeysFile = writeAuthorizedKeys(t, ed25519Key)
	}
	s, err := NewServer(cfg, client, &adapterRouteServerAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.httpServer.Handler)
	t.Cleanup(ts.Close)
	return ts
}

func TestProtectedResponsesAreNoStore(t *testing.T) {
	t.Parallel()
	ts := newNoStoreServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "public, s-maxage=600")
		w.Header().Add("Cache-Control", "max-age=600")
		_, _ = io.WriteString(w, "[]")
	}, nil)

	do := func(method, path string, hdr map[string]string) (int, http.Header) {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := newTestHTTPClient(t).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header
	}

	secrets := map[string]map[string]string{
		"portwing token header": {headerPortwingToken: "proxy-secret"},
		"agent secret header":   {headerDrydockAgentSecret: "proxy-secret"},
	}
	for credName, hdr := range secrets {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			for _, path := range []string{"/_portwing/info", "/api/containers", "/v1.44/containers/json"} {
				label := fmt.Sprintf("%s %s with %s", method, path, credName)
				code, header := do(method, path, hdr)
				if code != http.StatusOK {
					t.Fatalf("%s: status %d, want 200", label, code)
				}
				assertNoStore(t, label, header)
			}
		}
	}

	for _, path := range []string{"/_portwing/info", "/api/containers", "/v1.44/containers/json"} {
		code, header := do(http.MethodGet, path, nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("GET %s without credentials: status %d, want 401", path, code)
		}
		assertNoStore(t, "denied GET "+path, header)
	}
}

func TestSignedProtectedResponsesAreNoStore(t *testing.T) {
	t.Parallel()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ts := newNoStoreServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "public, s-maxage=600")
		_, _ = io.WriteString(w, "[]")
	}, pub)

	for _, path := range []string{"/_portwing/info", "/api/containers", "/v1.44/containers/json"} {
		req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		signEd25519Request(t, req, nil, priv, time.Now().Unix(), freshNonce(t))
		resp, err := newTestHTTPClient(t).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("signed GET %s: status %d, want 200", path, resp.StatusCode)
		}
		assertNoStore(t, "signed GET "+path, resp.Header)
	}
}

func TestHijackedHTTPResponseIsNoStore(t *testing.T) {
	t.Parallel()

	sockPath, cleanupSocket := shortSocketPath(t)
	defer cleanupSocket()
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen on Docker socket: %v", err)
	}
	defer listener.Close()

	go func() {
		versionConn, err := listener.Accept()
		if err != nil {
			return
		}
		versionReq, err := http.ReadRequest(bufio.NewReader(versionConn))
		if err == nil {
			_ = versionReq.Body.Close()
			body := `{"Version":"26.0.0","ApiVersion":"1.44"}`
			_, _ = fmt.Fprintf(versionConn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
		}
		_ = versionConn.Close()

		attachConn, err := listener.Accept()
		if err != nil {
			return
		}
		defer attachConn.Close()
		attachReq, err := http.ReadRequest(bufio.NewReader(attachConn))
		if err != nil {
			return
		}
		_, _ = io.ReadAll(attachReq.Body)
		_ = attachReq.Body.Close()
		_, _ = io.WriteString(attachConn, "HTTP/1.1 404 Not Found\r\nCache-Control: public, max-age=600\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
	}()

	dockerClient, err := docker.NewClient(sockPath, 5)
	if err != nil {
		t.Fatalf("docker.NewClient: %v", err)
	}
	s := &Server{dockerClient: dockerClient}

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	writer := &hijackableResponseWriter{
		conn: serverConn,
		buf:  bufio.NewReadWriter(bufio.NewReader(serverConn), bufio.NewWriter(serverConn)),
		hdr:  make(http.Header),
	}
	req := httptest.NewRequest(http.MethodPost, "/v1.44/containers/abc123/attach", strings.NewReader(`{}`))
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")

	handlerDone := make(chan struct{})
	go func() {
		defer close(handlerDone)
		s.handleDockerHijack(writer, req)
	}()

	if err := clientConn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(clientConn), nil)
	if err != nil {
		t.Fatalf("read hijacked response: %v", err)
	}
	_ = resp.Body.Close()
	assertNoStore(t, "hijacked HTTP response", resp.Header)

	_ = clientConn.Close()
	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("handleDockerHijack did not return")
	}
}
