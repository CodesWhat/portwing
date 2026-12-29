// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/protocol"
)

func TestContainerLogsRouteSelectsStreams(t *testing.T) {
	t.Parallel()

	client, calls, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	mux := http.NewServeMux()
	noAuth := func(h http.HandlerFunc) http.Handler { return h }
	NewAdapter(client, "test-agent", AgentInfo{}).RegisterRoutes(mux, noAuth, nil)

	get := func(query string) int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/containers/container-1/logs?"+query, nil))
		return rec.Code
	}

	if code := get("stdout=false&stderr=false"); code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", code, http.StatusBadRequest)
	}
	if query := calls.lastLogsRawQuery.Load(); query != nil {
		t.Fatalf("daemon was called with %q for a request with no streams", query)
	}
	if code := get("stdout=false"); code != http.StatusOK {
		t.Fatalf("status = %d, want %d", code, http.StatusOK)
	}
	if query := lastLogsQuery(t, calls); query.Has("stdout") || query.Get("stderr") != "1" {
		t.Fatalf("daemon query = %q, want stderr only", query.Encode())
	}
}

// The payloads are raw JSON so the tests pin the wire names a controller sends.
func TestContainerLogRequestSelectsStreams(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name       string
		fields     string
		wantStdout bool
		wantStderr bool
	}{
		{name: "nil keeps both", wantStdout: true, wantStderr: true},
		{name: "null keeps both", fields: `,"stdout":null,"stderr":null`, wantStdout: true, wantStderr: true},
		{name: "true keeps both", fields: `,"stdout":true,"stderr":true`, wantStdout: true, wantStderr: true},
		{name: "stdout false", fields: `,"stdout":false`, wantStderr: true},
		{name: "stderr false", fields: `,"stderr":false`, wantStdout: true},
		{name: "both false", fields: `,"stdout":false,"stderr":false`},
	} {
		for _, stream := range []bool{false, true} {
			name := "one-shot/" + tt.name
			if stream {
				name = "stream/" + tt.name
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				client, calls, shutdown := newRouteTestDockerClient(t)
				defer shutdown()

				a := NewAdapter(client, "test-agent", AgentInfo{})
				rec := &auditRecorder{}
				a.SetAuditHook(rec.hook)
				sender := newLogStreamTestSender()

				payload := `{"requestId":"r1","containerId":"container-1"` + tt.fields
				wantType := protocol.TypeDDContainerLogResponse
				if stream {
					payload += `,"stream":true`
					wantType = protocol.TypeDDContainerLogEnd
				}
				payload += `}`
				refused := !tt.wantStdout && !tt.wantStderr
				if refused && stream {
					wantType = protocol.TypeDDContainerLogError
				}

				if !a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerLogRequest, json.RawMessage(payload)) {
					t.Fatal("log request not handled")
				}
				event := waitForLogStreamEvent(t, sender)
				for event.msgType == protocol.TypeDDContainerLogChunk {
					event = waitForLogStreamEvent(t, sender)
				}
				if event.msgType != wantType {
					t.Fatalf("reply = %q %s, want %q", event.msgType, event.data, wantType)
				}

				if refused {
					if !strings.Contains(string(event.data), "stdout and stderr cannot both be false") {
						t.Fatalf("reply = %s, want the stream selection error", event.data)
					}
					if query := calls.lastLogsRawQuery.Load(); query != nil {
						t.Fatalf("daemon was called with %q for a request with no streams", query)
					}
					rec.wantOne(t, auditCall{protocol.TypeDDContainerLogRequest, "container-1", "error"})
					return
				}
				query := lastLogsQuery(t, calls)
				if got := query.Get("stdout") == "1"; got != tt.wantStdout {
					t.Errorf("daemon query %q: stdout sent = %v, want %v", query.Encode(), got, tt.wantStdout)
				}
				if got := query.Get("stderr") == "1"; got != tt.wantStderr {
					t.Errorf("daemon query %q: stderr sent = %v, want %v", query.Encode(), got, tt.wantStderr)
				}
			})
		}
	}
}
