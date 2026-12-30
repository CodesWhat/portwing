// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/adapter/drydock"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
)

// A health change reaches an SSE client long before the 300-second poll.
func TestStandardModeSendsHealthChangesBeforeThePoll(t *testing.T) {
	t.Parallel()

	sockPath, cleanupSocket := shortSocketPath(t)
	defer cleanupSocket()
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen on Docker socket: %v", err)
	}
	var health atomic.Value
	health.Store("healthy")
	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(docker.VersionResponse{Version: "26.0.0", APIVersion: "1.44"})
	})
	mux.HandleFunc("/v1.44/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]docker.ContainerJSON{{
			ID: "c1", Names: []string{"/web"}, State: "running", Status: "Up 1 second",
		}})
	})
	mux.HandleFunc("/v1.44/containers/c1/json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(docker.ContainerInspect{
			ID:   "c1",
			Name: "/web",
			State: docker.ContainerState{
				Status: "running", Running: true,
				Health: &docker.HealthState{Status: health.Load().(string)},
			},
		})
	})
	dockerServer := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	go func() { _ = dockerServer.Serve(listener) }()
	defer func() { _ = dockerServer.Close() }()

	dockerClient, err := docker.NewClient(sockPath, 5)
	if err != nil {
		t.Fatalf("docker.NewClient: %v", err)
	}
	drydockAdapter := drydock.NewAdapter(dockerClient, "health-agent", drydock.AgentInfo{})
	eventsMux := http.NewServeMux()
	drydockAdapter.RegisterRoutes(eventsMux, func(h http.HandlerFunc) http.Handler { return h }, nil)
	eventsServer := httptest.NewServer(eventsMux)
	defer eventsServer.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, eventsServer.URL+"/api/events", nil)
	if err != nil {
		t.Fatalf("new SSE request: %v", err)
	}
	//nolint:bodyclose // closed by the deferred close below.
	resp, err := newTestHTTPClient(t).Do(req)
	if err != nil {
		t.Fatalf("connect SSE client: %v", err)
	}
	defer resp.Body.Close()
	lines := make(chan string, 64)
	go func() {
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			if data, ok := strings.CutPrefix(scanner.Text(), "data: "); ok {
				select {
				case lines <- data:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	next := func(kind string) string {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case line := <-lines:
				var envelope struct {
					Type string `json:"type"`
					Data struct {
						Health string `json:"health"`
					} `json:"data"`
				}
				if err := json.Unmarshal([]byte(line), &envelope); err != nil {
					t.Fatalf("decode SSE event %q: %v", line, err)
				}
				if envelope.Type == kind {
					return envelope.Data.Health
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s", kind)
			}
		}
	}

	// The handler flushes headers before registering the subscriber. The
	// ack confirms registration before the poller's one startup broadcast.
	next("dd:ack")

	events := make(chan docker.DockerEvent)
	s := &Server{
		cfg:            &config.Config{DDPollInterval: 300},
		adapter:        drydockAdapter,
		eventSubscribe: func(context.Context) (<-chan docker.DockerEvent, error) { return events, nil },
	}
	pollDone, eventsDone := make(chan struct{}), make(chan struct{})
	go func() { defer close(pollDone); s.pollContainers(ctx) }()
	go func() { defer close(eventsDone); s.forwardContainerEvents(ctx) }()

	next("dd:container-added")
	for _, want := range []string{"unhealthy", "healthy"} {
		health.Store(want)
		events <- docker.DockerEvent{Action: "health_status: " + want, Actor: docker.Actor{ID: "c1"}}
		if got := next("dd:container-updated"); got != want {
			t.Fatalf("health = %q, want %q", got, want)
		}
	}

	cancel()
	for _, done := range []chan struct{}{pollDone, eventsDone} {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("goroutine did not stop after cancellation")
		}
	}
}
