// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

// TestNetworkDetailsOnEveryTransport runs inspect JSON through the inventory and
// checks details on /api/containers, the SSE events and the edge messages.
func TestNetworkDetailsOnEveryTransport(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		inspect      string
		wantNetworks string // empty means the key is omitted
		wantParent   string // empty means the key is omitted
	}{
		{
			name: "several",
			inspect: `"HostConfig":{"NetworkMode":"front"},"NetworkSettings":{"Networks":{` +
				`"front":{"IPAddress":"10.1.0.2","Gateway":"10.1.0.1"},"back":{"IPAddress":"10.2.0.2"}}}`,
			wantNetworks: `["back","front"]`,
		},
		{name: "none", inspect: `"NetworkSettings":{"Networks":{}}`, wantNetworks: `[]`},
		{name: "unknown", inspect: `"NetworkSettings":{}`},
		{
			name:         "shared namespace",
			inspect:      `"HostConfig":{"NetworkMode":"container:abc"},"NetworkSettings":{"Networks":{}}`,
			wantNetworks: `[]`,
			wantParent:   `"abc"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			a := NewAdapter(newInspectOnlyClient(t, `{"Id":"c1","Name":"/web",`+tt.inspect+`}`), "test-agent", AgentInfo{})
			containers, err := a.containers.BuildInventory(context.Background())
			if err != nil || len(containers) != 1 {
				t.Fatalf("inventory = %v, %v", containers, err)
			}

			check := func(transport string, raw []byte) {
				t.Helper()
				var container struct {
					Details map[string]json.RawMessage `json:"details"`
				}
				if err := json.Unmarshal(raw, &container); err != nil {
					t.Fatalf("%s: %v in %s", transport, err, raw)
				}
				for key, want := range map[string]string{"networks": tt.wantNetworks, "networkParent": tt.wantParent} {
					got, present := container.Details[key]
					if present != (want != "") || string(got) != want {
						t.Fatalf("%s: details.%s = %s (present %v), want %q", transport, key, got, present, want)
					}
				}
				for key := range container.Details {
					switch key {
					case "ports", "volumes", "env", "startedAt", "networks", "networkParent":
					default:
						t.Fatalf("%s: unexpected details key %q", transport, key)
					}
				}
			}

			rec := httptest.NewRecorder()
			a.handleContainers(rec, httptest.NewRequest(http.MethodGet, "/api/containers", nil))
			var list []json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) != 1 {
				t.Fatalf("/api/containers = %s, %v", rec.Body, err)
			}
			check("/api/containers", list[0])

			for transport, value := range map[string]any{
				"sse snapshot and edge sync": toDrydockContainers(containers)[0],
				"sse added and updated":      toDrydockContainer(containers[0]),
			} {
				raw, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				check(transport, raw)
			}

			sender := &captureSender{}
			if err := a.sendContainerSync(t.Context(), sender, containers); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(sender.data)
			if err != nil {
				t.Fatal(err)
			}
			var sync struct {
				Containers []json.RawMessage `json:"containers"`
			}
			if err := json.Unmarshal(raw, &sync); err != nil || len(sync.Containers) != 1 {
				t.Fatalf("edge sync = %s, %v", raw, err)
			}
			check("edge sync", sync.Containers[0])

			for _, msgType := range []string{protocol.TypeDDContainerAdded, protocol.TypeDDContainerUpdated} {
				a.sendContainerEvent(sender, msgType, containers[0])
				raw, err := json.Marshal(sender.data)
				if err != nil {
					t.Fatal(err)
				}
				var event struct {
					Container json.RawMessage `json:"container"`
				}
				if err := json.Unmarshal(raw, &event); err != nil {
					t.Fatal(err)
				}
				check(msgType, event.Container)
			}
		})
	}
}

// newInspectOnlyClient serves a one-container daemon whose inspect body is fixed.
func newInspectOnlyClient(t *testing.T, inspect string) *docker.Client {
	t.Helper()

	socketPath := shortSocketPath(t)
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ApiVersion":"1.44"}`))
	})
	mux.HandleFunc("/v1.44/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"Id":"c1"}]`))
	})
	mux.HandleFunc("/v1.44/containers/c1/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(inspect))
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	client, err := docker.NewClient(socketPath, 2)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return client
}
