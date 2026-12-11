// SPDX-License-Identifier: MIT

package generic

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	adapterpkg "github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

// shortSocketPath returns a temp socket path short enough for the unix socket
// path limit (104 bytes on darwin).
func shortSocketPath(t *testing.T) string {
	t.Helper()

	dir, err := os.MkdirTemp("", "lk")
	if err != nil {
		t.Fatalf("create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	return filepath.Join(dir, "d.sock")
}

type testDockerCalls struct {
	listCalls    atomic.Int64
	inspectCalls atomic.Int64
	logsCalls    atomic.Int64
	logsBody     atomic.Value // []byte
	queriesMu    sync.Mutex
	logsQueries  []url.Values
}

func (c *testDockerCalls) setLogsBody(body []byte) {
	c.logsBody.Store(append([]byte(nil), body...))
}

func (c *testDockerCalls) getLogsBody() []byte {
	if body := c.logsBody.Load(); body != nil {
		return append([]byte(nil), body.([]byte)...)
	}
	payload := []byte("log line\n")
	header := make([]byte, 8)
	header[0] = 1
	binary.BigEndian.PutUint32(header[4:8], uint32(len(payload)))
	return append(header, payload...)
}

func (c *testDockerCalls) recordLogsQuery(values url.Values) {
	c.queriesMu.Lock()
	defer c.queriesMu.Unlock()
	c.logsQueries = append(c.logsQueries, cloneQuery(values))
}

func (c *testDockerCalls) logsQueryClones() []url.Values {
	c.queriesMu.Lock()
	defer c.queriesMu.Unlock()

	queries := make([]url.Values, len(c.logsQueries))
	for i, values := range c.logsQueries {
		queries[i] = cloneQuery(values)
	}
	return queries
}

func cloneQuery(values url.Values) url.Values {
	clone := make(url.Values, len(values))
	for key, entries := range values {
		clone[key] = append([]string(nil), entries...)
	}
	return clone
}

// newTestDockerClient creates a minimal stub Docker server and returns a
// docker.Client pointed at it, along with a call counter and shutdown func.
func newTestDockerClient(t *testing.T) (*docker.Client, *testDockerCalls, func()) {
	t.Helper()

	socketPath := shortSocketPath(t)
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen on unix socket: %v", err)
	}

	calls := &testDockerCalls{}

	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(docker.VersionResponse{
			Version:    "26.0.0",
			APIVersion: "1.44",
		})
	})

	mux.HandleFunc("/v1.44/containers/json", func(w http.ResponseWriter, r *http.Request) {
		calls.listCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]docker.ContainerJSON{
			{
				ID:      "container-1",
				Image:   "nginx:latest",
				ImageID: "sha256:test",
				Labels:  map[string]string{},
			},
		})
	})

	mux.HandleFunc("/v1.44/containers/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/json"):
			calls.inspectCalls.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/v1.44/containers/")
			id = strings.TrimSuffix(id, "/json")
			if id == "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(docker.ContainerInspect{
				ID:      id,
				Name:    "/" + id,
				Created: "2026-01-01T00:00:00Z",
				State: docker.ContainerState{
					Status:    "running",
					Running:   true,
					StartedAt: "2026-01-01T00:00:00Z",
				},
				Config: docker.ContainerConfig{
					Image:  "nginx:latest",
					Labels: map[string]string{},
				},
				NetworkSettings: &docker.NetworkSettings{
					Networks: map[string]docker.NetworkEndpoint{},
				},
			})
		case strings.HasSuffix(r.URL.Path, "/logs"):
			calls.logsCalls.Add(1)
			calls.recordLogsQuery(r.URL.Query())
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(calls.getLogsBody())
		default:
			http.NotFound(w, r)
		}
	})

	server := &http.Server{Handler: mux}
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		_ = server.Serve(listener)
	}()

	client, err := docker.NewClient(socketPath, 2)
	if err != nil {
		t.Fatalf("new docker client: %v", err)
	}

	shutdown := func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		_ = listener.Close()
		<-serverDone
	}

	return client, calls, shutdown
}

func TestContainersRouteServesCachedInventory(t *testing.T) {
	t.Parallel()

	client, calls, shutdown := newTestDockerClient(t)
	defer shutdown()

	a := New(client, "test-agent")
	if _, err := a.containers.BuildInventory(context.Background()); err != nil {
		t.Fatalf("build inventory: %v", err)
	}

	baseList := calls.listCalls.Load()
	baseInspect := calls.inspectCalls.Load()
	if baseList == 0 || baseInspect == 0 {
		t.Fatalf("expected initial docker calls, got list=%d inspect=%d", baseList, baseInspect)
	}

	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/containers", nil)
		rec := httptest.NewRecorder()

		a.handleContainers(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("unexpected status: got %d want %d", rec.Code, http.StatusOK)
		}

		var containers []adapterpkg.Container
		if err := json.NewDecoder(rec.Body).Decode(&containers); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if len(containers) != 1 {
			t.Fatalf("unexpected container count: got %d want 1", len(containers))
		}
	}

	// No additional docker calls should have been made.
	if got := calls.listCalls.Load(); got != baseList {
		t.Fatalf("unexpected list calls after cache: got %d want %d", got, baseList)
	}
}

func TestTailValidationRejectsGarbage(t *testing.T) {
	t.Parallel()

	client, calls, shutdown := newTestDockerClient(t)
	defer shutdown()

	a := New(client, "test-agent")

	cases := []struct {
		name string
		tail string
	}{
		{"non-numeric", "abc"},
		{"zero", "0"},
		{"negative", "-1"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			before := calls.logsCalls.Load()

			req := httptest.NewRequest(http.MethodGet, "/api/v1/containers/c1/logs?tail="+tc.tail, nil)
			req.SetPathValue("id", "c1")
			rec := httptest.NewRecorder()

			a.handleContainerLogs(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("want 400, got %d", rec.Code)
			}
			if calls.logsCalls.Load() != before {
				t.Fatal("docker logs should not have been called for invalid tail")
			}
		})
	}
}

func TestVersionRoute(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newTestDockerClient(t)
	defer shutdown()

	a := New(client, "test-agent")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/version", nil)
	rec := httptest.NewRecorder()

	a.handleVersion(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}

	var resp versionResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode version response: %v", err)
	}
	if resp.AgentVersion != protocol.AgentVersion {
		t.Fatalf("agentVersion: got %q want %q", resp.AgentVersion, protocol.AgentVersion)
	}
	if resp.Adapter != "generic" {
		t.Fatalf("adapter: got %q want %q", resp.Adapter, "generic")
	}
	if resp.ProtocolName != protocol.ProtocolName {
		t.Fatalf("protocolName: got %q want %q", resp.ProtocolName, protocol.ProtocolName)
	}
}

// newTestDockerClientWithEvents creates a stub that additionally streams a
// single Docker event then closes the connection.
func newTestDockerClientWithEvents(t *testing.T) (*docker.Client, func()) {
	t.Helper()

	socketPath := shortSocketPath(t)
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen on unix socket: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(docker.VersionResponse{
			Version:    "26.0.0",
			APIVersion: "1.44",
		})
	})
	mux.HandleFunc("/v1.44/events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Write one container start event, then close.
		event := docker.DockerEvent{
			Type:   "container",
			Action: "start",
			Actor: docker.Actor{
				ID: "abc123",
				Attributes: map[string]string{
					"name":  "my-container",
					"image": "nginx:latest",
				},
			},
			Time: time.Now().Unix(),
		}
		_ = json.NewEncoder(w).Encode(event)
	})

	server := &http.Server{Handler: mux}
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		_ = server.Serve(listener)
	}()

	client, err := docker.NewClient(socketPath, 2)
	if err != nil {
		t.Fatalf("new docker client: %v", err)
	}

	shutdown := func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		_ = listener.Close()
		<-serverDone
	}

	return client, shutdown
}

// syncRecorder wraps httptest.ResponseRecorder so the test can read the body
// while ServeHTTP is still writing from another goroutine.
type syncRecorder struct {
	mu  sync.Mutex
	rec *httptest.ResponseRecorder
}

func (s *syncRecorder) Header() http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rec.Header()
}

func (s *syncRecorder) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rec.Write(p)
}

func (s *syncRecorder) WriteHeader(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rec.WriteHeader(code)
}

func (s *syncRecorder) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rec.Flush()
}

func (s *syncRecorder) BodyString() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rec.Body.String()
}

// ---------------------------------------------------------------------------
// Adapter accessor / lifecycle method tests
// ---------------------------------------------------------------------------

func TestCapabilities(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newTestDockerClient(t)
	defer shutdown()

	a := New(client, "test-agent")
	caps := a.Capabilities()

	want := []string{"containers", "logs", "events", "version"}
	if len(caps) != len(want) {
		t.Fatalf("capabilities length: got %d want %d", len(caps), len(want))
	}
	for i, v := range want {
		if caps[i] != v {
			t.Fatalf("capabilities[%d]: got %q want %q", i, caps[i], v)
		}
	}
}

func TestHelloExtensionIsNil(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newTestDockerClient(t)
	defer shutdown()

	a := New(client, "test-agent")
	if got := a.HelloExtension(); got != nil {
		t.Fatalf("HelloExtension: expected nil, got %+v", got)
	}
}

func TestPollIntervalIsZero(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newTestDockerClient(t)
	defer shutdown()

	a := New(client, "test-agent")
	if got := a.PollInterval(); got != 0 {
		t.Fatalf("PollInterval: got %d want 0", got)
	}
}

func TestOnConnectReturnsNil(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newTestDockerClient(t)
	defer shutdown()

	a := New(client, "test-agent")
	if err := a.OnConnect(context.Background(), nil); err != nil {
		t.Fatalf("OnConnect: unexpected error: %v", err)
	}
}

func TestOnContainerRefreshReturnsNil(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newTestDockerClient(t)
	defer shutdown()

	a := New(client, "test-agent")
	if err := a.OnContainerRefresh(context.Background(), nil, nil, nil, nil); err != nil {
		t.Fatalf("OnContainerRefresh: unexpected error: %v", err)
	}
}

func TestHandleMessageReturnsFalse(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newTestDockerClient(t)
	defer shutdown()

	a := New(client, "test-agent")
	handled := a.HandleMessage(context.Background(), nil, "some-message", json.RawMessage(`{}`))
	if handled {
		t.Fatal("HandleMessage: expected false, got true")
	}
}

func TestRefreshContainers(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newTestDockerClient(t)
	defer shutdown()

	a := New(client, "test-agent")
	added, updated, removed, err := a.RefreshContainers(context.Background())
	if err != nil {
		t.Fatalf("RefreshContainers: unexpected error: %v", err)
	}
	// First refresh: one container should appear as added.
	if len(added) == 0 {
		t.Fatalf("expected at least one added container, got 0")
	}
	if len(updated) != 0 {
		t.Fatalf("expected 0 updated containers, got %d", len(updated))
	}
	if len(removed) != 0 {
		t.Fatalf("expected 0 removed containers, got %d", len(removed))
	}
}

// ---------------------------------------------------------------------------
// RegisterRoutes — wires four routes and makes them reachable
// ---------------------------------------------------------------------------

func TestRegisterRoutes(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newTestDockerClient(t)
	defer shutdown()

	a := New(client, "test-agent")

	// Build initial inventory so the containers route has something to return.
	if _, err := a.containers.BuildInventory(context.Background()); err != nil {
		t.Fatalf("build inventory: %v", err)
	}

	mux := http.NewServeMux()
	// passthrough auth: just calls the handler directly.
	noAuth := func(h http.HandlerFunc) http.Handler { return h }
	a.RegisterRoutes(mux, noAuth, nil)

	srv := httptest.NewServer(mux)
	defer srv.Close()

	paths := []struct {
		path       string
		wantStatus int
	}{
		{"/api/v1/containers", http.StatusOK},
		{"/api/v1/version", http.StatusOK},
	}
	for _, tc := range paths {
		resp, err := http.Get(srv.URL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.wantStatus {
			t.Fatalf("GET %s: want %d got %d", tc.path, tc.wantStatus, resp.StatusCode)
		}
	}
}

// ---------------------------------------------------------------------------
// handleContainerLogs — success and no-tail paths
// ---------------------------------------------------------------------------

func TestHandleContainerLogsSuccess(t *testing.T) {
	t.Parallel()

	client, calls, shutdown := newTestDockerClient(t)
	defer shutdown()

	a := New(client, "test-agent")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/containers/container-1/logs?tail=10", nil)
	req.SetPathValue("id", "container-1")
	rec := httptest.NewRecorder()

	a.handleContainerLogs(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (body: %s)", rec.Code, rec.Body.String())
	}
	if calls.logsCalls.Load() == 0 {
		t.Fatal("expected docker logs to be called")
	}
	ct := rec.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("Content-Type: got %q, want text/plain prefix", ct)
	}
	if !strings.Contains(rec.Body.String(), "log line") {
		t.Fatalf("body missing expected log content, got: %q", rec.Body.String())
	}
}

func TestHandleContainerLogsNoTail(t *testing.T) {
	t.Parallel()

	client, calls, shutdown := newTestDockerClient(t)
	defer shutdown()

	a := New(client, "test-agent")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/containers/container-1/logs", nil)
	req.SetPathValue("id", "container-1")
	rec := httptest.NewRecorder()

	a.handleContainerLogs(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}
	if calls.logsCalls.Load() == 0 {
		t.Fatal("expected docker logs to be called")
	}
}

type logFlushRecorder struct {
	*httptest.ResponseRecorder
	flushes int
}

type failingLogWriter struct {
	header   http.Header
	attempts int
	flushes  int
}

func (w *failingLogWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *failingLogWriter) Write([]byte) (int, error) {
	w.attempts++
	return 0, io.ErrClosedPipe
}

func (w *failingLogWriter) WriteHeader(int) {}

func (w *failingLogWriter) Flush() {
	w.flushes++
}

func (r *logFlushRecorder) Flush() {
	r.flushes++
	r.ResponseRecorder.Flush()
}

func TestHandleContainerLogsDecodesRawAndMultiplexedStreams(t *testing.T) {
	t.Parallel()

	stdout := genericTestLogFrame(1, []byte("stdout line\n"))
	stderr := genericTestLogFrame(2, []byte("stderr line\n"))
	tests := []struct {
		name     string
		body     []byte
		want     string
		minFlush int
	}{
		{name: "short raw TTY", body: []byte("tty\n"), want: "tty\n", minFlush: 1},
		// Both frames fit in one 32 KiB batch, so the log writer flushes them together.
		{name: "multiplexed stdout and stderr", body: append(stdout, stderr...), want: "stdout line\nstderr line\n", minFlush: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, calls, shutdown := newTestDockerClient(t)
			defer shutdown()
			calls.setLogsBody(tt.body)

			a := New(client, "test-agent")
			req := httptest.NewRequest(http.MethodGet, "/api/v1/containers/container-1/logs?follow=true", nil)
			req.SetPathValue("id", "container-1")
			rec := &logFlushRecorder{ResponseRecorder: httptest.NewRecorder()}

			a.handleContainerLogs(rec, req)

			if got := rec.Body.String(); got != tt.want {
				t.Fatalf("logs body = %q, want %q", got, tt.want)
			}
			if rec.flushes < tt.minFlush {
				t.Fatalf("flushes = %d, want at least %d", rec.flushes, tt.minFlush)
			}
		})
	}
}

func TestHandleContainerLogsStopsAfterResponseWriteFailure(t *testing.T) {
	t.Parallel()

	client, calls, shutdown := newTestDockerClient(t)
	defer shutdown()
	calls.setLogsBody(append(
		genericTestLogFrame(1, []byte("first\n")),
		genericTestLogFrame(2, []byte("second\n"))...,
	))

	a := New(client, "test-agent")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/containers/container-1/logs?follow=true", nil)
	req.SetPathValue("id", "container-1")
	w := &failingLogWriter{}

	a.handleContainerLogs(w, req)

	if w.attempts != 1 {
		t.Fatalf("response write attempts = %d, want decoder to stop after first failure", w.attempts)
	}
	if w.flushes != 0 {
		t.Fatalf("flushes = %d, want 0 after failed write", w.flushes)
	}
}

func genericTestLogFrame(streamType byte, payload []byte) []byte {
	header := make([]byte, 8)
	header[0] = streamType
	binary.BigEndian.PutUint32(header[4:8], uint32(len(payload)))
	return append(header, payload...)
}

// ---------------------------------------------------------------------------
// filterLabels — full branch coverage
// ---------------------------------------------------------------------------

func TestFilterLabelsEmpty(t *testing.T) {
	t.Parallel()

	if got := filterLabels(nil); got != nil {
		t.Fatalf("filterLabels(nil): expected nil, got %v", got)
	}
	if got := filterLabels(map[string]string{}); got != nil {
		t.Fatalf("filterLabels({}): expected nil, got %v", got)
	}
}

func TestFilterLabelsAllSynthetic(t *testing.T) {
	t.Parallel()

	attrs := map[string]string{
		"name":  "my-container",
		"image": "nginx:latest",
	}
	if got := filterLabels(attrs); got != nil {
		t.Fatalf("filterLabels(all synthetic): expected nil, got %v", got)
	}
}

// The daemon's die-event restarting attribute is not a container label.
func TestFilterLabelsDropsRestartingAttribute(t *testing.T) {
	t.Parallel()

	got := filterLabels(map[string]string{
		"name":            "my-container",
		"exitCode":        "1",
		"restarting":      "true",
		"com.example.app": "backend",
	})
	if _, found := got["restarting"]; found {
		t.Fatalf("restarting leaked into labels: %v", got)
	}
	if got["com.example.app"] != "backend" || len(got) != 1 {
		t.Fatalf("labels = %v, want only com.example.app", got)
	}
	if got := filterLabels(map[string]string{"restarting": "false"}); got != nil {
		t.Fatalf("restarting alone: expected nil, got %v", got)
	}
}

func TestFilterLabelsMixed(t *testing.T) {
	t.Parallel()

	attrs := map[string]string{
		"name":             "my-container",
		"image":            "nginx:latest",
		"com.example.app":  "backend",
		"com.example.tier": "prod",
	}
	got := filterLabels(attrs)
	if got == nil {
		t.Fatal("filterLabels(mixed): expected non-nil map")
	}
	if got["com.example.app"] != "backend" {
		t.Fatalf("label com.example.app: got %q want %q", got["com.example.app"], "backend")
	}
	if got["com.example.tier"] != "prod" {
		t.Fatalf("label com.example.tier: got %q want %q", got["com.example.tier"], "prod")
	}
	if _, found := got["name"]; found {
		t.Fatal("synthetic key 'name' should have been stripped")
	}
	if _, found := got["image"]; found {
		t.Fatal("synthetic key 'image' should have been stripped")
	}
}

func TestFilterLabelsOCIKeys(t *testing.T) {
	t.Parallel()

	attrs := map[string]string{
		"org.opencontainers.image.version":  "1.0.0",
		"org.opencontainers.image.revision": "abc",
		"org.opencontainers.image.source":   "https://github.com/example",
		"org.opencontainers.image.title":    "My App",
		"org.opencontainers.image.url":      "https://example.com",
		"org.opencontainers.image.created":  "2026-01-01",
	}
	if got := filterLabels(attrs); got != nil {
		t.Fatalf("filterLabels(all OCI synthetic): expected nil, got %v", got)
	}
}

// The synthetic key set is pinned literally so removing a key (a daemon
// attribute would leak into labels) or adding a real label (it would vanish)
// fails here instead of passing through the production map.
func TestFilterLabelsSyntheticKeysLiteral(t *testing.T) {
	t.Parallel()

	synthetic := []string{
		"name",
		"image",
		"exitCode",
		"signal",
		"restarting",
		"execID",
		"maintainer",
		"org.opencontainers.image.created",
		"org.opencontainers.image.revision",
		"org.opencontainers.image.source",
		"org.opencontainers.image.title",
		"org.opencontainers.image.url",
		"org.opencontainers.image.version",
	}

	if len(syntheticKeys) != len(synthetic) {
		t.Fatalf("syntheticKeys has %d keys, literal list has %d", len(syntheticKeys), len(synthetic))
	}
	for _, k := range synthetic {
		if !syntheticKeys[k] {
			t.Errorf("syntheticKeys is missing %q", k)
		}
	}

	attrs := map[string]string{
		"com.example.x":                        "1",
		"com.docker.compose.project":           "app",
		"org.opencontainers.image.vendor":      "kept",
		"org.opencontainers.image.description": "kept",
	}
	for _, k := range synthetic {
		attrs[k] = "synthetic"
	}

	got := filterLabels(attrs)
	want := map[string]string{
		"com.example.x":                        "1",
		"com.docker.compose.project":           "app",
		"org.opencontainers.image.vendor":      "kept",
		"org.opencontainers.image.description": "kept",
	}
	if len(got) != len(want) {
		t.Fatalf("labels = %v, want exactly %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("label %q = %q, want %q", k, got[k], v)
		}
	}
}

// ---------------------------------------------------------------------------
// ServeHTTP — non-flusher path (exercises "streaming not supported" branch)
// ---------------------------------------------------------------------------

// strictNonFlusher is a ResponseWriter that intentionally does NOT implement
// http.Flusher, so we can reach the early-return error branch in ServeHTTP.
type strictNonFlusher struct {
	header http.Header
	code   int
	body   strings.Builder
}

func (r *strictNonFlusher) Header() http.Header {
	if r.header == nil {
		r.header = make(http.Header)
	}
	return r.header
}

func (r *strictNonFlusher) Write(b []byte) (int, error) {
	return r.body.Write(b)
}

func (r *strictNonFlusher) WriteHeader(code int) {
	r.code = code
}

func TestServeHTTPNonFlusher(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newTestDockerClient(t)
	defer shutdown()

	b := NewEventBroadcaster(client)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	w := &strictNonFlusher{}

	b.ServeHTTP(w, req)

	if w.code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d", w.code)
	}
	if !strings.Contains(w.body.String(), "streaming not supported") {
		t.Fatalf("unexpected body: %q", w.body.String())
	}
}

// A shared cache must not hold the authenticated event stream.
func TestEventSSESendsNoStoreCacheControl(t *testing.T) {
	t.Parallel()

	client, shutdown := newTestDockerClientWithEvents(t)
	defer shutdown()

	b := NewEventBroadcaster(client)
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil).WithContext(ctx)
	rec := &syncRecorder{rec: httptest.NewRecorder()}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.ServeHTTP(rec, req)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done

	cc := rec.rec.Header().Get("Cache-Control")
	if !strings.Contains(cc, "no-cache") || !strings.Contains(cc, "no-store") {
		t.Fatalf("Cache-Control = %q, want no-cache and no-store", cc)
	}
}

func TestEventSSEWritesWellFormedEvent(t *testing.T) {
	t.Parallel()

	client, shutdown := newTestDockerClientWithEvents(t)
	defer shutdown()

	b := NewEventBroadcaster(client)

	// Use a context that the test can cancel after receiving the event.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil).WithContext(ctx)
	rec := &syncRecorder{rec: httptest.NewRecorder()}

	// Run ServeHTTP in a goroutine; cancel once we've read at least one line.
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.ServeHTTP(rec, req)
	}()

	// Poll until the response body contains a "data:" line or the context expires.
	deadline := time.Now().Add(4 * time.Second)
	var dataLine string
	for time.Now().Before(deadline) {
		scanner := bufio.NewScanner(strings.NewReader(rec.BodyString()))
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "data:") {
				dataLine = line
				cancel() // stop ServeHTTP
				break
			}
		}
		if dataLine != "" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	<-done

	if dataLine == "" {
		t.Fatal("expected at least one SSE data line")
	}

	// Strip "data: " prefix and parse JSON.
	payload := strings.TrimPrefix(dataLine, "data: ")
	var ge genericEvent
	if err := json.Unmarshal([]byte(payload), &ge); err != nil {
		t.Fatalf("unmarshal generic event: %v", err)
	}

	if ge.Action != "start" {
		t.Fatalf("action: got %q want %q", ge.Action, "start")
	}
	if ge.ContainerID != "abc123" {
		t.Fatalf("containerId: got %q want %q", ge.ContainerID, "abc123")
	}
	if ge.Name != "my-container" {
		t.Fatalf("name: got %q want %q", ge.Name, "my-container")
	}
	if ge.TS == "" {
		t.Fatal("expected ts to be set")
	}
}

func TestRefreshContainersThenNotifiesWithTheDiff(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newTestDockerClient(t)
	defer shutdown()

	a := New(client, "test-agent")
	var gotAdded int
	err := a.RefreshContainersThen(context.Background(), func(added, _, _ []adapterpkg.Container) {
		gotAdded = len(added)
	})
	if err != nil {
		t.Fatalf("RefreshContainersThen: %v", err)
	}
	if gotAdded == 0 {
		t.Fatal("notify saw no added container on the first refresh")
	}
}
