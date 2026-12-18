// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
)

type daemonSeen struct {
	contentLength    int64
	transferEncoding []string
	body             []byte
}

// newSignedProxyServer runs the real handler chain with Ed25519 auth in front
// of a fake daemon that records how each proxied request arrived.
func newSignedProxyServer(t *testing.T) (*httptest.Server, ed25519.PrivateKey, func() daemonSeen) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen daemonSeen
	path, cleanup := shortSocketPath(t)
	listener := newUnixListener(t, path)
	daemon := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			_, _ = io.WriteString(w, `{"Version":"26.0.0","ApiVersion":"1.44"}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = daemonSeen{contentLength: r.ContentLength, transferEncoding: r.TransferEncoding, body: b}
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})}
	done := make(chan struct{})
	go func() { defer close(done); _ = daemon.Serve(listener) }()
	t.Cleanup(func() { _ = daemon.Close(); <-done; cleanup() })
	client, err := docker.NewClient(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	cfg := minimalConfig()
	cfg.AuthorizedKeysFile = writeAuthorizedKeys(t, pub)
	cfg.AllowUnauthenticated = false
	cfg.AgentID = v3TestAgentID
	cfg.StateDir = t.TempDir()
	s, err := NewServer(cfg, client, &stubServerAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.httpServer.Handler)
	t.Cleanup(func() {
		ts.Close()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	return ts, priv, func() daemonSeen {
		mu.Lock()
		defer mu.Unlock()
		return seen
	}
}

func TestSignedProxyBodyFraming(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		version string
		path    string
		body    string
	}{
		{"v2 bodyless", "2", "/v1.44/containers/abc/start", ""},
		{"v3 bodyless", "3", "/v1.44/containers/abc/start", ""},
		{"v2 with body", "2", "/v1.44/containers/create", `{"Image":"alpine"}`},
		{"v3 with body", "3", "/v1.44/containers/create", `{"Image":"alpine"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts, priv, seen := newSignedProxyServer(t)
			var rd io.Reader
			if tc.body != "" {
				rd = bytes.NewReader([]byte(tc.body))
			}
			req, err := http.NewRequest(http.MethodPost, ts.URL+tc.path, rd)
			if err != nil {
				t.Fatal(err)
			}
			if tc.version == "3" {
				signV3(t, req, []byte(tc.body), priv, v3TestAgentID)
			} else {
				signEd25519Request(t, req, []byte(tc.body), priv, time.Now().Unix(), freshNonce(t))
			}
			resp, err := newTestHTTPClient(t).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				b, _ := io.ReadAll(resp.Body)
				t.Fatalf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
			}
			got := seen()
			if string(got.body) != tc.body {
				t.Fatalf("daemon body %q, want %q", got.body, tc.body)
			}
			if tc.body == "" {
				if got.contentLength != 0 || len(got.transferEncoding) != 0 {
					t.Fatalf("bodyless request reached the daemon with ContentLength=%d TransferEncoding=%v, want 0 and none",
						got.contentLength, got.transferEncoding)
				}
			}
		})
	}
}
