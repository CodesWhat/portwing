// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/auth"
)

// topDaemon answers a plain top with JSON and holds a streaming one open after
// its first line until release is closed.
func topDaemon(release <-chan struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("stream") == "" {
			_, _ = io.WriteString(w, `{"Processes":[]}`)
			return
		}
		_, _ = io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
			_, _ = io.WriteString(w, "last\n")
		case <-r.Context().Done():
		}
	}
}

// A streaming top takes a stream slot and is not cut off by REQUEST_TIMEOUT;
// a plain top takes no slot.
func TestStreamingTopTakesAStreamSlot(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	_, ts := newStreamRouteServer(t, topDaemon(release), 1, 1)
	t.Cleanup(releaseOnce)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	held := streamRouteRequest(t, ctx, ts, http.MethodGet, "/v1.44/containers/abc/top?stream=true")
	defer held.Body.Close()
	first := make([]byte, len("first\n"))
	if _, err := io.ReadFull(held.Body, first); err != nil || string(first) != "first\n" {
		t.Fatalf("first line = %q, %v", first, err)
	}

	second := streamRouteRequest(t, ctx, ts, http.MethodGet, "/containers/abc/top?Stream=1")
	defer second.Body.Close()
	if second.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("second streaming top = %d, want %d", second.StatusCode, http.StatusServiceUnavailable)
	}

	plain := streamRouteRequest(t, ctx, ts, http.MethodGet, "/containers/abc/top")
	defer plain.Body.Close()
	if plain.StatusCode != http.StatusOK {
		t.Fatalf("plain top with the stream slot held = %d, want %d", plain.StatusCode, http.StatusOK)
	}

	// Outlast the one second request timeout before the daemon ends the stream.
	time.Sleep(1200 * time.Millisecond)
	releaseOnce()
	rest, err := io.ReadAll(held.Body)
	if err != nil || string(rest) != "last\n" {
		t.Fatalf("rest of the stream = %q, %v; want the line sent after the request timeout", rest, err)
	}
}

// A readonly key's streaming top counts against the readonly stream share.
func TestStreamingTopCountsAgainstReadonlyShare(t *testing.T) {
	t.Parallel()
	s, _ := newStreamRouteServer(t, topDaemon(make(chan struct{})), 5, 4)
	for range readonlyStreamShare(4) {
		if !s.readonlyStreamSem.acquire() {
			t.Fatal("could not fill the readonly share")
		}
	}
	get := func(target string) int {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req = req.WithContext(context.WithValue(req.Context(), verifiedRoleContextKey{}, auth.RoleReadonly))
		rec := httptest.NewRecorder()
		s.handleDockerProxy(rec, req)
		return rec.Code
	}
	if got := get("/containers/abc/top?stream=true"); got != http.StatusServiceUnavailable {
		t.Errorf("readonly streaming top past its share = %d, want %d", got, http.StatusServiceUnavailable)
	}
	if got := get("/containers/abc/top"); got != http.StatusOK {
		t.Errorf("readonly plain top = %d, want %d", got, http.StatusOK)
	}
}
