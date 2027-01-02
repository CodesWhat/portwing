// SPDX-License-Identifier: MIT

package drydock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

type captureSender struct {
	msgType string
	data    any
}

func (s *captureSender) SendTypedMessage(msgType string, data any) error {
	s.msgType = msgType
	s.data = data
	return nil
}

type failingSender struct {
	err error
}

func (s *failingSender) SendTypedMessage(string, any) error {
	return s.err
}

type blockingSender struct {
	started chan struct{}
	release <-chan struct{}
	calls   atomic.Int32
}

func (s *blockingSender) SendTypedMessage(string, any) error {
	s.calls.Add(1)
	select {
	case s.started <- struct{}{}:
	default:
	}
	<-s.release
	return nil
}

func TestSendContainerSync_DoesNotPreMarshalContainers(t *testing.T) {
	a := &Adapter{}
	sender := &captureSender{}
	containers := []adapter.Container{
		{
			ID:          "abc123",
			Name:        "web",
			DisplayName: "web",
			Status:      "running",
			Watcher:     "docker",
			Image: adapter.ContainerImage{
				ID:       "sha256:deadbeef",
				Registry: "docker.io",
				Name:     "nginx",
				Tag:      "latest",
			},
		},
	}

	if err := a.sendContainerSync(t.Context(), sender, containers); err != nil {
		t.Fatal(err)
	}

	if sender.msgType != protocol.TypeDDContainerSync {
		t.Fatalf("expected message type %q, got %q", protocol.TypeDDContainerSync, sender.msgType)
	}
	if sender.data == nil {
		t.Fatal("expected data to be sent")
	}
	if containsRawMessage(reflect.TypeOf(sender.data)) {
		t.Fatalf("expected sync payload without pre-marshaled json.RawMessage containers, got %T", sender.data)
	}

	payload, err := json.Marshal(sender.data)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	var got struct {
		Containers []drydockContainer `json:"containers"`
	}
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	want := toDrydockContainers(containers)
	if !reflect.DeepEqual(want, got.Containers) {
		t.Fatalf("unexpected containers payload: got %#v want %#v", got.Containers, want)
	}
}

func containsRawMessage(t reflect.Type) bool {
	if t == nil {
		return false
	}

	rawMessageType := reflect.TypeOf(json.RawMessage{})
	if t == rawMessageType {
		return true
	}

	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return containsRawMessage(t.Elem())
	case reflect.Map:
		return containsRawMessage(t.Key()) || containsRawMessage(t.Elem())
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if containsRawMessage(t.Field(i).Type) {
				return true
			}
		}
	}

	return false
}

func TestSendTypedMessage_LogsSenderError(t *testing.T) {
	logBuf := &bytes.Buffer{}
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logBuf, nil)))
	defer slog.SetDefault(oldLogger)

	a := &Adapter{}
	a.sendTypedMessage(&failingSender{err: errors.New("send failed")}, protocol.TypeDDContainerSync, map[string]string{"ok": "no"})

	logOutput := logBuf.String()
	if !strings.Contains(logOutput, "failed to send typed message") {
		t.Fatalf("expected send failure log, got: %s", logOutput)
	}
	if !strings.Contains(logOutput, protocol.TypeDDContainerSync) {
		t.Fatalf("expected log to include message type %q, got: %s", protocol.TypeDDContainerSync, logOutput)
	}
}

func TestSendTypedMessage_LogsNilSender(t *testing.T) {
	logBuf := &bytes.Buffer{}
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logBuf, nil)))
	defer slog.SetDefault(oldLogger)

	a := &Adapter{}
	a.sendTypedMessage(nil, protocol.TypeDDWatchResponse, struct{}{})

	logOutput := logBuf.String()
	if !strings.Contains(logOutput, "sender is nil") {
		t.Fatalf("expected nil-sender log, got: %s", logOutput)
	}
	if !strings.Contains(logOutput, protocol.TypeDDWatchResponse) {
		t.Fatalf("expected log to include message type %q, got: %s", protocol.TypeDDWatchResponse, logOutput)
	}
}

func TestMessageHandlerRejectsWhenConcurrencyLimitReached(t *testing.T) {
	a := &Adapter{}
	release := make(chan struct{})
	sender := &blockingSender{started: make(chan struct{}, defaultMessageHandlerConcurrency), release: release}
	var workers sync.WaitGroup
	defer func() { close(release); workers.Wait() }()
	for i := 0; i < defaultMessageHandlerConcurrency; i++ {
		workers.Add(1)
		if !a.spawnMessageHandler(context.Background(), "test", func() {
			defer workers.Done()
			_ = sender.SendTypedMessage("test", nil)
		}) {
			workers.Done()
			t.Fatal("handler rejected below limit")
		}
	}
	for i := 0; i < defaultMessageHandlerConcurrency; i++ {
		select {
		case <-sender.started:
		case <-time.After(time.Second):
			t.Fatal("admitted handler did not start")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan bool, 1)
	go func() {
		result <- a.spawnMessageHandler(ctx, "overload", func() { t.Error("overloaded handler started") })
	}()
	select {
	case admitted := <-result:
		if admitted {
			t.Fatal("handler admitted beyond limit")
		}
	case <-time.After(250 * time.Millisecond):
		cancel()
		<-result
		t.Fatal("full handler pool blocked admission")
	}
	if got := len(a.getMessageSemaphore()); got != defaultMessageHandlerConcurrency {
		t.Fatalf("occupied slots=%d", got)
	}
}

func TestHandleMessage_RespectsContextCancellationWhileWaitingForSemaphore(t *testing.T) {
	a := &Adapter{
		messageSem: make(chan struct{}, 1),
	}
	a.messageSem <- struct{}{}
	defer func() { <-a.messageSem }()

	sender := &captureSender{}
	payload := json.RawMessage(`{"watcherType":"docker","watcherName":"main"}`)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	resultCh := make(chan bool, 1)
	go func() {
		resultCh <- a.HandleMessage(ctx, sender, protocol.TypeDDWatchRequest, payload)
	}()

	select {
	case handled := <-resultCh:
		if !handled {
			t.Fatalf("expected message type to be recognized")
		}
	case <-time.After(time.Second):
		t.Fatalf("expected HandleMessage to return after context cancellation")
	}

	if sender.msgType != "" {
		t.Fatalf("expected no message to be sent when context is canceled, got %q", sender.msgType)
	}
}

// ---------------------------------------------------------------------------
// container delete
// ---------------------------------------------------------------------------

// recordingDaemon is a fake Docker daemon that remembers every request it gets
// once the client has been built. It accepts everything, so only what was
// recorded tells a delete that reached Docker from one that didn't.
type recordingDaemon struct {
	mu       sync.Mutex
	requests []string
}

func newRecordingDaemon(t *testing.T) (*docker.Client, *recordingDaemon) {
	t.Helper()

	socketPath := shortSocketPath(t)
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen on unix socket: %v", err)
	}

	d := &recordingDaemon{}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		d.requests = append(d.requests, r.Method+" "+r.URL.RequestURI())
		d.mu.Unlock()
		if r.URL.Path == "/version" {
			_ = json.NewEncoder(w).Encode(docker.VersionResponse{Version: "26.0.0", APIVersion: "1.44"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		_ = server.Serve(listener)
	}()
	t.Cleanup(func() {
		_ = server.Close()
		<-serverDone
	})

	client, err := docker.NewClient(socketPath, 2)
	if err != nil {
		t.Fatalf("new docker client: %v", err)
	}
	d.mu.Lock()
	d.requests = nil // the version negotiation
	d.mu.Unlock()

	return client, d
}

func (d *recordingDaemon) wantNoRequests(t *testing.T) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.requests) != 0 {
		t.Errorf("Docker requests = %q, want none", d.requests)
	}
}

func TestDeleteRouteNeverCallsDocker(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		ref  string // as it appears in the request path
		want int
	}{
		{"full id", strings.Repeat("a1", 32), http.StatusNoContent},
		{"name", "web_1.prod-a", http.StatusNoContent},
		{"encoded traversal", "..%2Fevil", http.StatusBadRequest},
		{"leading dash", "-web", http.StatusBadRequest},
		{"space", "web%20db", http.StatusBadRequest},
		{"smuggled query", "web%3Fforce=1", http.StatusBadRequest},
		{"too long", strings.Repeat("a", 129), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, daemon := newRecordingDaemon(t)
			mux := http.NewServeMux()
			pass := func(h http.HandlerFunc) http.Handler { return h }
			NewAdapter(client, "test-agent", AgentInfo{}).RegisterRoutes(mux, pass, adapter.StreamAdmitter(nil))

			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/containers/"+tc.ref, nil))

			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d (body: %s)", rec.Code, tc.want, rec.Body.String())
			}
			daemon.wantNoRequests(t)
		})
	}
}

func TestDeleteRequestNeverCallsDocker(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		requestID   string
		containerID string
		success     bool
	}{
		{"id", "req-1", strings.Repeat("a1", 32), true},
		{"name", "req-2", "web_1.prod-a", true},
		{"empty request id", "", "container-1", true},
		{"traversal", "req-3", "../evil", false},
		{"empty container id", "req-4", "", false},
		{"space", "", "web db", false},
		{"too long", "req-5", strings.Repeat("a", 129), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, daemon := newRecordingDaemon(t)
			a := NewAdapter(client, "test-agent", AgentInfo{})
			audited := &auditRecorder{}
			a.SetAuditHook(audited.hook)
			sender := newSyncCaptureSender()

			a.handleContainerDeleteRequest(context.Background(), sender, protocol.DDContainerDeleteRequestMessage{RequestID: tc.requestID, ContainerID: tc.containerID})

			if sender.MsgType() != protocol.TypeDDContainerDeleteResponse {
				t.Fatalf("message type = %q, want %q", sender.MsgType(), protocol.TypeDDContainerDeleteResponse)
			}
			resp, ok := sender.Data().(protocol.DDContainerDeleteResponseMessage)
			if !ok {
				t.Fatalf("payload type = %T", sender.Data())
			}
			if resp.RequestID != tc.requestID || resp.ContainerID != tc.containerID {
				t.Errorf("echo = %q/%q, want %q/%q", resp.RequestID, resp.ContainerID, tc.requestID, tc.containerID)
			}
			outcome := auditAllowed
			if !tc.success {
				outcome = auditError
				if !strings.Contains(resp.Error, "invalid container id/name") {
					t.Errorf("Error = %q, want an invalid container ref error", resp.Error)
				}
			} else if resp.Error != "" {
				t.Errorf("Error = %q, want empty", resp.Error)
			}
			if resp.Success != tc.success {
				t.Errorf("Success = %v, want %v", resp.Success, tc.success)
			}
			audited.wantOne(t, auditCall{protocol.TypeDDContainerDeleteRequest, tc.containerID, outcome})
			daemon.wantNoRequests(t)
		})
	}
}
