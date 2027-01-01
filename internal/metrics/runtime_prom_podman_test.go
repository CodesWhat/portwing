// SPDX-License-Identifier: MIT

package metrics_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/metrics"
)

func TestContainerPrometheusReadsPodmanHealth(t *testing.T) {
	t.Parallel()

	for _, engine := range []struct {
		name, component string
		podman          bool
	}{
		{name: "Docker", component: "Engine"},
		{name: "Podman", component: "Podman Engine", podman: true},
	} {
		t.Run(engine.name, func(t *testing.T) {
			t.Parallel()

			cases := []struct {
				id, state, status, inspectStatus, wantHealth string
				inspect                                      bool
			}{
				{id: "good", state: "running", inspectStatus: "healthy", wantHealth: "healthy", inspect: true},
				{id: "bad", state: "running", inspectStatus: "unhealthy", wantHealth: "unhealthy", inspect: true},
				{id: "new", state: "running", inspectStatus: "starting", wantHealth: "starting", inspect: true},
				{id: "paused", state: "paused", inspectStatus: "healthy", wantHealth: "healthy", inspect: true},
				{id: "plain", state: "running", wantHealth: "none", inspect: true},
				{id: "unknown", state: "running", inspectStatus: "unexpected", wantHealth: "none", inspect: true},
				{id: "failed", state: "running", inspectStatus: "error", inspect: true},
				{id: "stopped", state: "exited", status: "Exited (0) 3 seconds ago", wantHealth: "none"},
				{id: "listed", state: "running", status: "Up 3 seconds (healthy)", wantHealth: "healthy"},
			}
			containers := make([]docker.ContainerJSON, 0, len(cases))
			inspectStatuses := make(map[string]string, len(cases))
			for _, tc := range cases {
				status := tc.status
				if status == "" {
					status = "Up 3 seconds"
				}
				containers = append(containers, docker.ContainerJSON{ID: tc.id, State: tc.state, Status: status})
				inspectStatuses[tc.id] = tc.inspectStatus
			}

			var versionCalls, listCalls atomic.Int64
			var mu sync.Mutex
			inspections := make(map[string]int)
			client := newMetricsDaemon(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/version":
					versionCalls.Add(1)
					fmt.Fprintf(w, `{"ApiVersion":"1.44","Components":[{"Name":"runtime"},{"Name":%q}]}`, engine.component)
				case "/v1.44/containers/json":
					listCalls.Add(1)
					if r.URL.Query().Get("all") != "1" {
						t.Error("scrape list omitted stopped containers")
					}
					if err := json.NewEncoder(w).Encode(containers); err != nil {
						t.Errorf("write container list: %v", err)
					}
				default:
					path := strings.Split(r.URL.Path, "/")
					if len(path) != 5 || path[2] != "containers" {
						t.Errorf("unexpected daemon path %s", r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
						return
					}
					id := path[3]
					switch path[4] {
					case "stats":
						fmt.Fprint(w, `{}`)
					case "json":
						mu.Lock()
						inspections[id]++
						mu.Unlock()
						switch status := inspectStatuses[id]; status {
						case "":
							fmt.Fprint(w, `{"State":{}}`)
						case "error":
							w.WriteHeader(http.StatusNotFound)
						default:
							fmt.Fprintf(w, `{"State":{"Health":{"Status":%q}}}`, status)
						}
					default:
						t.Errorf("unexpected daemon path %s", r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
				}
			}))
			var b strings.Builder
			metrics.WriteContainerPrometheus(t.Context(), &b, metrics.NewContainerCollector(client), metrics.EscapeLabelValue)
			got := b.String()

			if versionCalls.Load() != 1 || listCalls.Load() != 1 {
				t.Fatalf("daemon calls: version=%d, list=%d, want one each", versionCalls.Load(), listCalls.Load())
			}
			mu.Lock()
			defer mu.Unlock()
			for _, tc := range cases {
				wantHealth := tc.wantHealth
				if tc.inspect && !engine.podman {
					wantHealth = "none"
				}
				wantInspect := 0
				if tc.inspect && engine.podman {
					wantInspect = 1
				}
				if n := inspections[tc.id]; n != wantInspect {
					t.Errorf("inspections for %s: got %d, want %d", tc.id, n, wantInspect)
				}
				labels := fmt.Sprintf(`id=%q,name=%q,image=""`, tc.id, tc.id)
				if want := fmt.Sprintf("portwing_container_state{%s,state=%q} 1\n", labels, tc.state); !strings.Contains(got, want) {
					t.Errorf("missing state line %q", want)
				}
				for _, status := range []string{"healthy", "unhealthy", "starting", "none"} {
					prefix := fmt.Sprintf("portwing_container_health_status{%s,status=%q}", labels, status)
					if wantHealth == "" {
						if strings.Contains(got, prefix) {
							t.Errorf("reported health despite failed inspect: %s", prefix)
						}
						continue
					}
					value := 0
					if status == wantHealth {
						value = 1
					}
					if want := fmt.Sprintf("%s %d\n", prefix, value); !strings.Contains(got, want) {
						t.Errorf("missing health line %q", want)
					}
				}
				statsPresent := strings.Contains(got, "container_memory_usage_bytes{"+labels+"}")
				if statsPresent != (tc.state == "running") {
					t.Errorf("resource metrics for %s: present=%v, state=%s", tc.id, statsPresent, tc.state)
				}
			}
		})
	}
}

func newMetricsDaemon(t *testing.T, handler http.Handler) *docker.Client {
	t.Helper()
	dir, err := os.MkdirTemp("", "lk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(dir); err != nil {
			t.Error(err)
		}
	})
	socket := filepath.Join(dir, "engine.sock")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve daemon: %v", err)
		}
	}()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
		<-done
	})
	client, err := docker.NewClient(socket, 2)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

type stalledPodmanMetrics struct {
	containers []docker.ContainerJSON
	entered    atomic.Int64
}

func (p *stalledPodmanMetrics) IsPodman() bool { return true }

func (p *stalledPodmanMetrics) ListContainers(context.Context, bool) ([]docker.ContainerJSON, error) {
	return p.containers, nil
}

func (p *stalledPodmanMetrics) ContainerStats(context.Context, string) (*docker.ContainerStatsResponse, error) {
	return &docker.ContainerStatsResponse{}, nil
}

func (p *stalledPodmanMetrics) InspectContainer(ctx context.Context, _ string) (*docker.ContainerInspect, error) {
	p.entered.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestPodmanHealthInspectionSharesWorkerLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &stalledPodmanMetrics{}
		for i := range 9 {
			client.containers = append(client.containers, docker.ContainerJSON{ID: fmt.Sprintf("c%d", i), State: "running"})
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		started := time.Now()
		done := make(chan struct{})
		go func() {
			defer close(done)
			var b strings.Builder
			metrics.WriteContainerPrometheus(ctx, &b, metrics.NewContainerCollector(client), metrics.EscapeLabelValue)
			if !strings.Contains(b.String(), `portwing_container_state{id="c8"`) {
				t.Error("missing state after inspection timeout")
			}
		}()
		synctest.Wait()
		if got := client.entered.Load(); got != 8 {
			t.Errorf("initial concurrent inspections = %d, want 8", got)
		}
		<-done
		if got := time.Since(started); got != 20*time.Second {
			t.Errorf("elapsed = %v, want two ten-second batches", got)
		}
		if got := client.entered.Load(); got != 9 {
			t.Errorf("total inspections = %d, want 9", got)
		}
	})
}
