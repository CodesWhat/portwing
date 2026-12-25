// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
)

// newInspectFakeDaemon serves /version and container inspect from state. An id
// missing from state answers 404, like a container that --rm already removed.
func newInspectFakeDaemon(t *testing.T, state map[string]docker.ContainerState) (*docker.Client, *atomic.Int32) {
	t.Helper()

	listener, err := net.Listen("unix", shortSocketPath(t))
	if err != nil {
		t.Fatalf("listen on unix socket: %v", err)
	}
	inspects := &atomic.Int32{}

	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(docker.VersionResponse{Version: "26.0.0", APIVersion: "1.44"})
	})
	mux.HandleFunc("/v1.44/containers/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/json") {
			http.NotFound(w, r)
			return
		}
		inspects.Add(1)
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1.44/containers/"), "/json")
		st, ok := state[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such container"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(docker.ContainerInspect{ID: id, Name: "/" + id, State: st})
	})

	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		_ = listener.Close()
	})

	client, err := docker.NewClient(listener.Addr().String(), 2)
	if err != nil {
		t.Fatalf("new docker client: %v", err)
	}
	return client, inspects
}

func recordedExitCode(t *testing.T, a *Adapter, ev docker.DockerEvent) *int {
	t.Helper()
	a.RecordDockerEvent(ev)
	waitEventsIdle(t, a)
	entries := a.eventRing().after(0)
	if len(entries) != 1 {
		t.Fatalf("ring holds %d entries, want 1", len(entries))
	}
	return entries[0].msg.ExitCode
}

func TestDieExitCodeFromInspect(t *testing.T) {
	t.Parallel()

	exited := docker.ContainerState{Status: "exited", ExitCode: 137}
	for _, tt := range []struct {
		name      string
		state     map[string]docker.ContainerState
		attrs     map[string]string
		wantCode  int
		wantCalls int32
	}{
		{
			name:      "docker label overwrites the exitCode attribute",
			state:     map[string]docker.ContainerState{"abc": exited},
			attrs:     map[string]string{"name": "web", "image": "nginx", "exitCode": "0"},
			wantCode:  137,
			wantCalls: 1,
		},
		{
			name:      "podman compat shape",
			state:     map[string]docker.ContainerState{"abc": exited},
			attrs:     map[string]string{"exitCode": "137", "containerExitCode": "137"},
			wantCode:  137,
			wantCalls: 1,
		},
		{
			name:      "inspect fails, attribute is the fallback",
			state:     nil,
			attrs:     map[string]string{"name": "web", "exitCode": "42"},
			wantCode:  42,
			wantCalls: 1,
		},
		{
			name:      "inspect wins over containerExitCode",
			state:     map[string]docker.ContainerState{"abc": exited},
			attrs:     map[string]string{"containerExitCode": "0"},
			wantCode:  137,
			wantCalls: 1,
		},
		{
			name:      "inspect fails, containerExitCode is the fallback",
			state:     nil,
			attrs:     map[string]string{"name": "web", "containerExitCode": "42"},
			wantCode:  42,
			wantCalls: 1,
		},
		{
			name:      "container already running again, attribute is the fallback",
			state:     map[string]docker.ContainerState{"abc": {Status: "running", Running: true, ExitCode: 0}},
			attrs:     map[string]string{"exitCode": "137"},
			wantCode:  137,
			wantCalls: 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client, inspects := newInspectFakeDaemon(t, tt.state)
			a := NewAdapter(client, "test-agent", AgentInfo{})

			got := recordedExitCode(t, a, containerEvent("die", "abc", tt.attrs))
			if got == nil || *got != tt.wantCode {
				t.Fatalf("exit code = %v, want %d", got, tt.wantCode)
			}
			if n := inspects.Load(); n != tt.wantCalls {
				t.Fatalf("inspect calls = %d, want %d", n, tt.wantCalls)
			}
		})
	}
}

func TestReplayedDieKeepsAttributeExitCode(t *testing.T) {
	t.Parallel()
	client, inspects := newInspectFakeDaemon(t, map[string]docker.ContainerState{"abc": {Status: "exited", ExitCode: 9}})
	a := NewAdapter(client, "test-agent", AgentInfo{})

	ev := containerEvent("die", "abc", map[string]string{"exitCode": "137"})
	ev.Replayed = true
	got := recordedExitCode(t, a, ev)
	if got == nil || *got != 137 {
		t.Fatalf("exit code = %v, want 137", got)
	}
	if n := inspects.Load(); n != 0 {
		t.Fatalf("inspect calls = %d, want 0 for a replayed event", n)
	}
}

func TestDieExitCodeInspectMatchesEventRun(t *testing.T) {
	t.Parallel()
	diedAt := time.Unix(1700000000, 123456789)
	for _, tt := range []struct {
		name      string
		startedAt time.Time
		seconds   bool
		wantCode  int
	}{
		{name: "start before event", startedAt: diedAt.Add(-time.Second), wantCode: 9},
		{name: "start at event", startedAt: diedAt, wantCode: 9},
		{name: "later run already exited", startedAt: diedAt.Add(time.Nanosecond), wantCode: 137},
		{name: "same second with seconds-only event", startedAt: diedAt, seconds: true, wantCode: 9},
		{name: "later second with seconds-only event", startedAt: diedAt.Add(time.Second), seconds: true, wantCode: 137},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client, _ := newInspectFakeDaemon(t, map[string]docker.ContainerState{
				"abc": {Status: "exited", ExitCode: 9, StartedAt: tt.startedAt.UTC().Format(time.RFC3339Nano)},
			})
			ev := containerEvent("die", "abc", map[string]string{"exitCode": "137"})
			ev.Time = diedAt.Unix()
			ev.TimeNano = diedAt.UnixNano()
			if tt.seconds {
				ev.TimeNano = 0
			}
			for _, inline := range []bool{false, true} {
				a := NewAdapter(client, "test-agent", AgentInfo{})
				a.pipe.inline = inline
				got := recordedExitCode(t, a, ev)
				if got == nil {
					t.Fatalf("inline=%t: no exit code, want %d", inline, tt.wantCode)
				}
				if *got != tt.wantCode {
					t.Errorf("inline=%t: exit code = %d, want %d", inline, *got, tt.wantCode)
				}
			}
		})
	}
}

func TestNonDieEventsNeverInspect(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"start", "stop", "restart", "oom"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			client, inspects := newInspectFakeDaemon(t, map[string]docker.ContainerState{"abc": {Status: "exited", ExitCode: 137}})
			a := NewAdapter(client, "test-agent", AgentInfo{})

			got := recordedExitCode(t, a, containerEvent(action, "abc", map[string]string{"name": "web"}))
			if got != nil {
				t.Fatalf("exit code = %d, want none", *got)
			}
			if n := inspects.Load(); n != 0 {
				t.Fatalf("inspect calls = %d, want 0", n)
			}
		})
	}
}
