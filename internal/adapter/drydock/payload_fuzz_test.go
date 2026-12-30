// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

// payloadFuzzSender records what the adapter sends back so the fuzz body can
// check the replies are well-formed JSON.
type payloadFuzzSender struct {
	sent []payloadFuzzFrame
}

type payloadFuzzFrame struct {
	msgType string
	data    any
}

func (s *payloadFuzzSender) SendTypedMessage(msgType string, data any) error {
	s.sent = append(s.sent, payloadFuzzFrame{msgType: msgType, data: data})
	return nil
}

// FuzzDrydockPayloads feeds the three untrusted inputs the Drydock adapter
// parses to the real handlers: the dd:* frames a controller sends, the raw
// Docker events it turns into dd:container_event, and the {type}/{name} path
// values of the watcher routes. None may panic, every reply must marshal, and
// a watcher response must keep its results a JSON array, never null, because
// Drydock iterates it.
//
// The handlers that reach the Docker client (buffered logs, streamed logs with
// ids) are skipped; they have no parsing of their own beyond the
// json.Unmarshal this target already covers for the other frame types. A log
// request with both streams off never reaches it, so those are driven.
// Container delete answers from its own goroutine, so its handler is called
// directly, with no Docker client for it to reach for.
func FuzzDrydockPayloads(f *testing.F) {
	f.Add(protocol.TypeDDWatchRequest, []byte(`{"watcherType":"docker","watcherName":"local"}`), "/api/watchers/docker/local")
	f.Add(protocol.TypeDDWatchRequest, []byte(`{"watcherType":null,"watcherName":7}`), "/api/watchers/%00/%2e%2e")
	f.Add(protocol.TypeDDWatchContainerRequest, []byte(`{"watcherType":"docker","watcherName":"local","containerId":"c1"}`), "/api/watchers/Docker/LOCAL")
	f.Add(protocol.TypeDDTriggerRequest, []byte(`{"triggerType":"restart","triggerName":"web"}`), "/api/triggers")
	f.Add(protocol.TypeDDContainerLogRequest, []byte(`{"stream":true,"requestId":"","containerId":"c1"}`), "/api/log/entries")
	f.Add(protocol.TypeDDContainerLogRequest, []byte(`{"requestId":"r1","containerId":"c1","stdout":false,"stderr":false}`), "/")
	f.Add(protocol.TypeDDContainerLogRequest, []byte(`{"stream":true,"requestId":"r1","containerId":"c1","stdout":false,"stderr":false}`), "/")
	f.Add(protocol.TypeDDContainerLogRequest, []byte(`{"stream":true,"requestId":"","containerId":"c1","stdout":true,"stderr":null}`), "/")
	f.Add(protocol.TypeDDContainerLogCancel, []byte(`{"requestId":"r1","containerId":"c1"}`), "/api/watchers")
	f.Add(protocol.TypeDDCancel, []byte(`{"requestId":"r1","reason":"timeout"}`), "/api/watchers/docker")
	f.Add(protocol.TypeDDCancel, []byte(`{"requestId":123}`), "/api/watchers/a/b/c")
	f.Add("dd:unknown", []byte(`{}`), "/")
	f.Add(protocol.TypeDDContainerDeleteRequest, []byte(`{"requestId":"r1","containerId":"../c1"}`), "/")
	f.Add("", []byte(``), "")
	f.Add("ping", []byte(`not json`), "/api/containers/x")
	// Docker events, in the shape the daemon sends them.
	f.Add("event", []byte(`{"Type":"container","Action":"die","Actor":{"ID":"abc","Attributes":{"name":"/web","exitCode":"137"}},"time":1700000000,"timeNano":1700000000123456789}`), "")
	f.Add("event", []byte(`{"status":"oom","id":"abc","Actor":{"Attributes":{"name":"web"}},"time":1700000000}`), "")
	f.Add("event", []byte(`{"Type":"network","Action":"connect"}`), "")
	f.Add("event", []byte(`{"Type":"container","Action":"die","Actor":{"Attributes":{"exitCode":"x"}},"timeNano":-1}`), "")

	f.Fuzz(func(t *testing.T, msgType string, data []byte, routePath string) {
		a := NewAdapter(nil, "fuzz", AgentInfo{})
		sender := &payloadFuzzSender{}
		ctx := context.Background()

		if msgType == protocol.TypeDDContainerDeleteRequest {
			var req protocol.DDContainerDeleteRequestMessage
			if json.Unmarshal(data, &req) == nil {
				replies := &payloadFuzzSender{}
				a.handleContainerDeleteRequest(ctx, replies, req)
				if len(replies.sent) != 1 || replies.sent[0].msgType != protocol.TypeDDContainerDeleteResponse {
					t.Fatalf("a delete request got %d replies, want one %s", len(replies.sent), protocol.TypeDDContainerDeleteResponse)
				}
				resp, ok := replies.sent[0].data.(protocol.DDContainerDeleteResponseMessage)
				if !ok || resp.RequestID != req.RequestID || resp.ContainerID != req.ContainerID || resp.Success != (resp.Error == "") {
					t.Fatalf("delete response = %+v for request %+v", replies.sent[0].data, req)
				}
			}
			msgType = "dd:unknown"
		}
		if msgType == protocol.TypeDDContainerLogRequest {
			var req protocol.DDContainerLogRequestMessage
			if json.Unmarshal(data, &req) == nil {
				// With both streams off, each path answers with an error before
				// it reaches the Docker client.
				refused := req.Stdout != nil && !*req.Stdout && req.Stderr != nil && !*req.Stderr
				if refused && !req.Stream {
					replies := &payloadFuzzSender{}
					a.handleContainerLogRequest(ctx, replies, req)
					if len(replies.sent) != 1 || replies.sent[0].msgType != protocol.TypeDDContainerLogResponse {
						t.Fatalf("a log request with no streams got %d replies, want one %s", len(replies.sent), protocol.TypeDDContainerLogResponse)
					}
				}
				if !req.Stream || (!refused && req.RequestID != "" && req.ContainerID != "") {
					msgType = "dd:unknown"
				}
			}
		}

		known := map[string]bool{
			protocol.TypeDDWatchRequest:          true,
			protocol.TypeDDWatchContainerRequest: true,
			protocol.TypeDDTriggerRequest:        true,
			protocol.TypeDDContainerLogRequest:   true,
			protocol.TypeDDContainerLogCancel:    true,
			protocol.TypeDDCancel:                true,
		}
		handled := a.HandleMessage(ctx, sender, msgType, json.RawMessage(data))
		if handled != known[msgType] {
			t.Fatalf("HandleMessage(%q) = %v, want %v", msgType, handled, known[msgType])
		}
		for _, frame := range sender.sent {
			if _, err := json.Marshal(frame.data); err != nil {
				t.Fatalf("reply %q does not marshal: %v", frame.msgType, err)
			}
		}
		if msgType == protocol.TypeDDWatchRequest {
			var req protocol.DDWatchRequestMessage
			if json.Unmarshal(data, &req) == nil {
				if len(sender.sent) != 1 || sender.sent[0].msgType != protocol.TypeDDWatchResponse {
					t.Fatalf("a valid watch request got %d replies, want one %s", len(sender.sent), protocol.TypeDDWatchResponse)
				}
				raw, err := json.Marshal(sender.sent[0].data)
				if err != nil {
					t.Fatalf("watch response does not marshal: %v", err)
				}
				var resp struct {
					Results []json.RawMessage `json:"results"`
				}
				if err := json.Unmarshal(raw, &resp); err != nil || resp.Results == nil || len(resp.Results) != 0 {
					t.Fatalf("watch response %s must carry results as an empty array", raw)
				}
			}
		}

		var event docker.DockerEvent
		if json.Unmarshal(data, &event) == nil {
			msg, ok := ContainerEventFromDocker(event)
			if ok {
				if !forwardedContainerActions[msg.Action] {
					t.Fatalf("forwarded %q, which is not a forwarded container action", msg.Action)
				}
				if event.Type != "" && event.Type != "container" {
					t.Fatalf("forwarded a %q event", event.Type)
				}
				if want := eventTimeMillis(event); msg.Time != want {
					t.Fatalf("event time = %d, want %d", msg.Time, want)
				}
				if _, err := json.Marshal(msg); err != nil {
					t.Fatalf("container event does not marshal: %v", err)
				}
			}
			eventSender := &payloadFuzzSender{}
			a.OnDockerEvent(ctx, eventSender, event)
			if (len(eventSender.sent) == 1) != ok || len(eventSender.sent) > 1 {
				t.Fatalf("OnDockerEvent sent %d frames, forwardable = %v", len(eventSender.sent), ok)
			}
		}

		if !strings.HasPrefix(routePath, "/") {
			return
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://portwing.test"+routePath, nil)
		if err != nil {
			return
		}
		mux := http.NewServeMux()
		pass := func(h http.HandlerFunc) http.Handler { return h }
		a.RegisterRoutes(mux, pass, adapter.StreamAdmitter(nil))
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			req.Method = method
			// The Docker-backed routes and the SSE stream are not driven here.
			if strings.HasPrefix(req.URL.Path, "/api/containers") || req.URL.Path == "/api/events" {
				continue
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			// httptest.NewRecorder starts at 200, so "wrote a status" proves
			// nothing: check the status and payload the route's pattern owes.
			switch rec.Code {
			case http.StatusMovedPermanently, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
				// ServeMux cleaned the path and redirected; Handler reports the
				// cleaned path's pattern, not the redirect.
				continue
			}
			_, pattern := mux.Handler(req)
			switch pattern {
			case "GET /api/watchers", "GET /api/triggers", "GET /api/log/entries":
				if rec.Code != http.StatusOK || !json.Valid(rec.Body.Bytes()) {
					t.Fatalf("%s %s = %d %q, want 200 and JSON", method, routePath, rec.Code, rec.Body.Bytes())
				}
			case "GET /api/watchers/{type}/{name}":
				var want *protocol.ComponentDescriptor
				for _, watcher := range GetWatcherComponents() {
					if strings.EqualFold(watcher.Type, req.PathValue("type")) && strings.EqualFold(watcher.Name, req.PathValue("name")) {
						want = &watcher
						break
					}
				}
				if want == nil {
					if rec.Code != http.StatusNotFound {
						t.Fatalf("%s %s = %d, want 404 for an unknown watcher", method, routePath, rec.Code)
					}
					break
				}
				var got protocol.ComponentDescriptor
				if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Type != want.Type || got.Name != want.Name {
					t.Fatalf("%s %s = %d %q, want 200 with watcher %s/%s", method, routePath, rec.Code, rec.Body.Bytes(), want.Type, want.Name)
				}
			case "POST /api/watchers/{type}/{name}", "POST /api/watchers/{type}/{name}/container/{id}",
				"POST /api/triggers/{type}/{name}", "POST /api/triggers/{type}/{name}/batch":
				if rec.Code != http.StatusNotImplemented || !json.Valid(rec.Body.Bytes()) {
					t.Fatalf("%s %s = %d %q, want 501 and a JSON error", method, routePath, rec.Code, rec.Body.Bytes())
				}
			case "":
				// Answered by ServeMux itself: not found or wrong method.
				switch rec.Code {
				case http.StatusNotFound, http.StatusMethodNotAllowed:
				default:
					t.Fatalf("%s %s unrouted but answered %d", method, routePath, rec.Code)
				}
			}
		}
	})
}
