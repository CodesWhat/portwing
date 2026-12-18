// SPDX-License-Identifier: MIT

package mcp

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/metrics"
)

// stubInspectDocker serves one container's inspect document and nothing else
// the tools need. It returns a client wired to a unix socket.
func stubInspectDocker(t *testing.T, inspect docker.ContainerInspect) *docker.Client {
	t.Helper()
	socketPath := shortSocketPath(t)
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(docker.VersionResponse{Version: "26.0.0", APIVersion: "1.44"})
	})
	mux.HandleFunc("/v1.44/containers/abc123/json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(inspect)
	})
	srv := &http.Server{Handler: mux}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(listener)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = listener.Close()
		<-done
	})
	client, err := docker.NewClient(socketPath, 2)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return client
}

func toolPayload(t *testing.T, result map[string]any) (text string, isError bool) {
	t.Helper()
	content, _ := result["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content = %v, want one block", result["content"])
	}
	block, _ := content[0].(map[string]any)
	text, _ = block["text"].(string)
	isError, _ = result["isError"].(bool)
	return text, isError
}

func inspectOutput(t *testing.T, inspect docker.ContainerInspect) map[string]any {
	t.Helper()
	h := NewHandler(stubInspectDocker(t, inspect), nil)
	text, isError := toolPayload(t, h.toolInspectContainer(context.Background(), json.RawMessage(`{"id":"abc123"}`)))
	if isError {
		t.Fatalf("inspect_container returned an error: %s", text)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("decode %q: %v", text, err)
	}
	return out
}

// A container with network settings and a host config reports its networks and
// restart policy.
func TestInspectContainerReportsNetworksAndRestartPolicy(t *testing.T) {
	t.Parallel()
	out := inspectOutput(t, docker.ContainerInspect{
		ID:         "abc123",
		HostConfig: &docker.HostConfig{RestartPolicy: docker.RestartPolicy{Name: "on-failure"}},
		NetworkSettings: &docker.NetworkSettings{Networks: map[string]docker.NetworkEndpoint{
			"bridge": {IPAddress: "172.17.0.2"},
		}},
	})
	networks, _ := out["networks"].([]any)
	if len(networks) != 1 || networks[0] != "bridge" {
		t.Fatalf("networks = %v, want [bridge]", out["networks"])
	}
	if out["restartPolicy"] != "on-failure" {
		t.Fatalf("restartPolicy = %v, want on-failure", out["restartPolicy"])
	}
}

// A container the daemon reports without those sections still inspects cleanly,
// with no networks and an empty restart policy.
func TestInspectContainerWithoutNetworkOrHostConfig(t *testing.T) {
	t.Parallel()
	out := inspectOutput(t, docker.ContainerInspect{ID: "abc123"})
	// A container with no network settings has no list to report, which the
	// tool encodes as null. A value of any other type is a contract break.
	if networks, present := out["networks"]; !present || networks != nil {
		t.Fatalf("networks = %#v (present %v), want null", networks, present)
	}
	if out["restartPolicy"] != "" {
		t.Fatalf("restartPolicy = %v, want empty", out["restartPolicy"])
	}
}

// host_metrics returns the snapshot where the host has procfs, and a
// collect-metrics error where it does not.
func TestHostMetricsToolMatchesPlatform(t *testing.T) {
	t.Parallel()
	h := NewHandler(nil, metrics.NewCollector(t.TempDir(), true))
	text, isError := toolPayload(t, h.toolHostMetrics())
	if runtime.GOOS == "linux" {
		if isError {
			t.Fatalf("host_metrics errored on linux: %s", text)
		}
		if !strings.Contains(text, `"memoryTotal"`) {
			t.Fatalf("host_metrics text %q has no memoryTotal", text)
		}
		return
	}
	if !isError || !strings.HasPrefix(text, "collect metrics: ") {
		t.Fatalf("host_metrics = (%q, isError=%v), want a collect metrics error off linux", text, isError)
	}
}

// A top-level null decodes without error to a nil map, and a top-level array
// fails to decode. Both are refused as not an object, with that message: the
// later "jsonrpc must be 2.0" refusal carries the same code but says the wrong
// thing about the request.
func TestMCPNonObjectBodyIsRefusedAsNotAnObject(t *testing.T) {
	h := NewHandler(nil, nil)
	for _, body := range []string{`null`, `[]`, `7`} {
		resp := decodeResponse(t, postMCPRaw(h, body))
		if resp.Error == nil || resp.Error.Code != errInvalidRequest {
			t.Fatalf("body %s: error = %+v, want code %d", body, resp.Error, errInvalidRequest)
		}
		if resp.Error.Message != "request must be an object" {
			t.Errorf("body %s: message = %q, want %q", body, resp.Error.Message, "request must be an object")
		}
	}
}
