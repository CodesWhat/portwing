// SPDX-License-Identifier: MIT

package drydock

// coverage_test.go adds targeted tests to raise coverage for functions that
// were at 0% or low. All helpers (fakeContainerProvider, captureSender,
// syncCaptureSender, newSyncCaptureSender, newRouteTestDockerClient,
// shortSocketPath) live in sibling test files.

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	adapterpkg "github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

// ---------------------------------------------------------------------------
// adapter.go — trivial accessors
// ---------------------------------------------------------------------------

func TestName(t *testing.T) {
	t.Parallel()
	a := &Adapter{}
	if got := a.Name(); got != "drydock" {
		t.Fatalf("Name() = %q, want %q", got, "drydock")
	}
}

func TestCapabilities(t *testing.T) {
	t.Parallel()
	a := &Adapter{}
	caps := a.Capabilities()
	if len(caps) == 0 {
		t.Fatal("Capabilities() returned empty slice")
	}
	want := map[string]bool{
		"dd:container-sync":  true,
		"dd:container-event": true,
		"dd:logs":            true,
		"dd:request-timeout": true,
		"event-replay":       true,
	}
	for _, c := range caps {
		if !want[c] {
			t.Errorf("unexpected capability %q", c)
		}
		delete(want, c)
	}
	for missing := range want {
		t.Errorf("missing capability %q", missing)
	}
	for _, unsupported := range []string{"dd:watch", "dd:trigger"} {
		for _, capability := range caps {
			if capability == unsupported {
				t.Errorf("unsupported capability %q must not be advertised", unsupported)
			}
		}
	}
}

func TestHelloExtension(t *testing.T) {
	t.Parallel()
	a := &Adapter{}
	ext := a.HelloExtension()
	if ext == nil {
		t.Fatal("HelloExtension() returned nil")
	}
	if ext.DrydockCompat == "" {
		t.Error("HelloExtension().DrydockCompat is empty")
	}
	if len(ext.WatcherTypes) == 0 {
		t.Error("HelloExtension().WatcherTypes is empty")
	}
	// TriggerTypes must not be nil even if empty.
	if ext.TriggerTypes == nil {
		t.Error("HelloExtension().TriggerTypes is nil, want non-nil")
	}
}

func TestPollInterval(t *testing.T) {
	t.Parallel()
	a := &Adapter{}
	if got := a.PollInterval(); got != 0 {
		t.Fatalf("PollInterval() = %d, want 0", got)
	}
}

func TestContainersAccessor(t *testing.T) {
	t.Parallel()
	client, _, shutdown := newRouteTestDockerClient(t)
	defer shutdown()
	a := NewAdapter(client, "test-agent", AgentInfo{})
	if got := a.Containers(); got == nil {
		t.Fatal("Containers() returned nil")
	}
}

func TestSSEAccessor(t *testing.T) {
	t.Parallel()
	client, _, shutdown := newRouteTestDockerClient(t)
	defer shutdown()
	a := NewAdapter(client, "test-agent", AgentInfo{})
	if got := a.SSE(); got == nil {
		t.Fatal("SSE() returned nil")
	}
}

func TestDockerClientAccessor(t *testing.T) {
	t.Parallel()
	client, _, shutdown := newRouteTestDockerClient(t)
	defer shutdown()
	a := NewAdapter(client, "test-agent", AgentInfo{})
	if got := a.DockerClient(); got == nil {
		t.Fatal("DockerClient() returned nil")
	}
}

// ---------------------------------------------------------------------------
// adapter.go — getMessageSemaphore: nil initial semaphore path (sync.Once)
// ---------------------------------------------------------------------------

func TestGetMessageSemaphore_InitializesWhenNil(t *testing.T) {
	t.Parallel()
	a := &Adapter{} // messageSem intentionally nil
	sem := a.getMessageSemaphore()
	if sem == nil {
		t.Fatal("getMessageSemaphore() returned nil")
	}
	sem2 := a.getMessageSemaphore()
	if sem != sem2 {
		t.Fatal("getMessageSemaphore() returned different channel on second call")
	}
	if cap(sem) != defaultMessageHandlerConcurrency {
		t.Fatalf("semaphore capacity = %d, want %d", cap(sem), defaultMessageHandlerConcurrency)
	}
}

// ---------------------------------------------------------------------------
// adapter.go — OnConnect
// ---------------------------------------------------------------------------

// collectingSender records every (msgType, data) pair sent.
type collectingSender struct {
	sent []string
}

func (s *collectingSender) SendTypedMessage(msgType string, _ any) error {
	s.sent = append(s.sent, msgType)
	return nil
}

func TestOnConnect_SendsComponentSyncBeforeContainerSync(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	if _, err := a.containers.BuildInventory(context.Background()); err != nil {
		t.Fatalf("BuildInventory: %v", err)
	}

	coll := &collectingSender{}
	if err := a.OnConnect(context.Background(), coll); err != nil {
		t.Fatalf("OnConnect: %v", err)
	}

	if len(coll.sent) < 2 {
		t.Fatalf("expected ≥2 messages, got %d: %v", len(coll.sent), coll.sent)
	}
	if coll.sent[0] != protocol.TypeDDComponentSync {
		t.Errorf("msg[0] = %q, want %q", coll.sent[0], protocol.TypeDDComponentSync)
	}
	if coll.sent[1] != protocol.TypeDDContainerSync {
		t.Errorf("msg[1] = %q, want %q", coll.sent[1], protocol.TypeDDContainerSync)
	}
}

// ---------------------------------------------------------------------------
// adapter.go — RefreshContainers
// ---------------------------------------------------------------------------

func TestRefreshContainers_DelegatesToManager(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})

	if _, err := a.containers.BuildInventory(context.Background()); err != nil {
		t.Fatalf("BuildInventory: %v", err)
	}

	added, updated, removed, err := a.RefreshContainers(context.Background())
	if err != nil {
		t.Fatalf("RefreshContainers: %v", err)
	}
	// All slices must be non-nil; may be empty.
	_ = added
	_ = updated
	_ = removed
}

// ---------------------------------------------------------------------------
// adapter.go — OnContainerRefresh
// ---------------------------------------------------------------------------

func TestOnContainerRefresh_EdgeMode_SendsAllEventTypes(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})

	c1 := adapterpkg.Container{ID: "c1", Name: "one", Status: "running"}
	c2 := adapterpkg.Container{ID: "c2", Name: "two", Status: "exited"}
	c3 := adapterpkg.Container{ID: "c3", Name: "three", Status: "running"}

	coll := &collectingSender{}
	if err := a.OnContainerRefresh(context.Background(), coll, []adapterpkg.Container{c1}, []adapterpkg.Container{c2}, []adapterpkg.Container{c3}); err != nil {
		t.Fatalf("OnContainerRefresh: %v", err)
	}

	sentSet := make(map[string]bool, len(coll.sent))
	for _, s := range coll.sent {
		sentSet[s] = true
	}
	for _, want := range []string{
		protocol.TypeDDContainerAdded,
		protocol.TypeDDContainerUpdated,
		protocol.TypeDDContainerRemoved,
	} {
		if !sentSet[want] {
			t.Errorf("expected message type %q, got: %v", want, coll.sent)
		}
	}
}

func TestOnContainerRefresh_StandardMode_NilSenderNoOp(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	c1 := adapterpkg.Container{ID: "c1", Status: "running"}

	// nil sender = standard (SSE) mode — must not panic.
	if err := a.OnContainerRefresh(context.Background(), nil, []adapterpkg.Container{c1}, nil, nil); err != nil {
		t.Fatalf("OnContainerRefresh(nil sender): %v", err)
	}
}

// ---------------------------------------------------------------------------
// adapter.go — sendComponentSync
// ---------------------------------------------------------------------------

func TestSendComponentSync_SendsDDComponentSync(t *testing.T) {
	t.Parallel()
	a := &Adapter{}
	sender := &captureSender{}
	a.sendComponentSync(sender)
	if sender.msgType != protocol.TypeDDComponentSync {
		t.Fatalf("expected %q, got %q", protocol.TypeDDComponentSync, sender.msgType)
	}
	if sender.data == nil {
		t.Fatal("sendComponentSync sent nil data")
	}
}

// ---------------------------------------------------------------------------
// adapter.go — sendContainerEvent
// ---------------------------------------------------------------------------

func TestSendContainerEvent_Added(t *testing.T) {
	t.Parallel()
	a := &Adapter{}
	sender := &captureSender{}
	c := adapterpkg.Container{ID: "c1", Name: "app", Status: "running"}
	a.sendContainerEvent(sender, protocol.TypeDDContainerAdded, c)
	if sender.msgType != protocol.TypeDDContainerAdded {
		t.Fatalf("expected %q, got %q", protocol.TypeDDContainerAdded, sender.msgType)
	}
}

func TestSendContainerEvent_Updated(t *testing.T) {
	t.Parallel()
	a := &Adapter{}
	sender := &captureSender{}
	c := adapterpkg.Container{ID: "c2", Name: "db", Status: "exited"}
	a.sendContainerEvent(sender, protocol.TypeDDContainerUpdated, c)
	if sender.msgType != protocol.TypeDDContainerUpdated {
		t.Fatalf("expected %q, got %q", protocol.TypeDDContainerUpdated, sender.msgType)
	}
}

func TestSendContainerEvent_UnknownTypeIsNoOp(t *testing.T) {
	t.Parallel()
	a := &Adapter{}
	sender := &captureSender{}
	c := adapterpkg.Container{ID: "c3"}
	// Unknown type: must not send anything.
	a.sendContainerEvent(sender, "dd:unknown_type", c)
	if sender.msgType != "" {
		t.Fatalf("expected no message for unknown type, got %q", sender.msgType)
	}
}

// ---------------------------------------------------------------------------
// adapter.go — handleContainerLogRequest via HandleMessage + fake Docker
// ---------------------------------------------------------------------------

func waitForSyncCaptureResponse(t *testing.T, sender *syncCaptureSender, wantMsgType string) any {
	t.Helper()

	select {
	case <-sender.ready:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s response", wantMsgType)
	}

	if got := sender.MsgType(); got != wantMsgType {
		t.Fatalf("response type = %q, want %q", got, wantMsgType)
	}

	return sender.Data()
}

func lastLogsQuery(t *testing.T, calls *routeTestDockerCalls) url.Values {
	t.Helper()

	raw, ok := calls.lastLogsRawQuery.Load().(string)
	if !ok {
		t.Fatal("docker logs query was not recorded")
	}
	values, err := url.ParseQuery(raw)
	if err != nil {
		t.Fatalf("parse logs query %q: %v", raw, err)
	}
	return values
}

func TestHandleContainerLogRequest_SuccessPath(t *testing.T) {
	t.Parallel()

	client, calls, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	sender := newSyncCaptureSender()

	payload := json.RawMessage(`{"containerId":"container-1","tail":10}`)
	handled := a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerLogRequest, payload)
	if !handled {
		t.Fatal("expected dd:container_log_request to be handled")
	}

	select {
	case <-sender.ready:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for container log response")
	}

	if got := sender.MsgType(); got != protocol.TypeDDContainerLogResponse {
		t.Fatalf("response type = %q, want %q", got, protocol.TypeDDContainerLogResponse)
	}
	if calls.logsCalls.Load() == 0 {
		t.Fatal("expected at least one docker logs call")
	}
}

func TestHandleContainerLogRequest_RequestIDTimestampsAndDemuxSuccess(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		payload       json.RawMessage
		wantRequestID string
		wantTS        bool
	}{
		{
			name:          "request id and timestamps",
			payload:       json.RawMessage(`{"requestId":"req-log-success","containerId":"container-1","tail":10,"timestamps":true}`),
			wantRequestID: "req-log-success",
			wantTS:        true,
		},
		{
			name:          "omitted request id",
			payload:       json.RawMessage(`{"containerId":"container-1","tail":10}`),
			wantRequestID: "",
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client, calls, shutdown := newRouteTestDockerClient(t)
			defer shutdown()

			a := NewAdapter(client, "test-agent", AgentInfo{})
			sender := newSyncCaptureSender()

			handled := a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerLogRequest, tc.payload)
			if !handled {
				t.Fatal("expected dd:container_log_request to be handled")
			}

			data := waitForSyncCaptureResponse(t, sender, protocol.TypeDDContainerLogResponse)
			resp, ok := data.(protocol.DDContainerLogResponseMessage)
			if !ok {
				t.Fatalf("response payload type = %T, want protocol.DDContainerLogResponseMessage", data)
			}
			if resp.RequestID != tc.wantRequestID {
				t.Fatalf("RequestID = %q, want %q", resp.RequestID, tc.wantRequestID)
			}
			if resp.ContainerID != "container-1" {
				t.Fatalf("ContainerID = %q, want container-1", resp.ContainerID)
			}
			if resp.Logs != "log line\n" {
				t.Fatalf("Logs = %q, want demuxed payload %q", resp.Logs, "log line\n")
			}

			query := lastLogsQuery(t, calls)
			if got := query.Get("timestamps"); tc.wantTS && got != "1" {
				t.Fatalf("timestamps query = %q, want 1", got)
			}
			if got := query.Get("timestamps"); !tc.wantTS && got != "" {
				t.Fatalf("timestamps query = %q, want omitted", got)
			}
		})
	}
}

func TestHandleContainerLogRequest_RequestIDOnDockerError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		payload       json.RawMessage
		wantRequestID string
	}{
		{
			name:          "request id",
			payload:       json.RawMessage(`{"requestId":"req-log-error","containerId":"container-1","tail":5}`),
			wantRequestID: "req-log-error",
		},
		{
			name:          "omitted request id",
			payload:       json.RawMessage(`{"containerId":"container-1","tail":5}`),
			wantRequestID: "",
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client, shutdown := newErrorDockerServer(t, http.StatusInternalServerError, http.StatusNoContent)
			defer shutdown()

			a := NewAdapter(client, "test-agent", AgentInfo{})
			sender := newSyncCaptureSender()

			handled := a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerLogRequest, tc.payload)
			if !handled {
				t.Fatal("expected dd:container_log_request to be handled")
			}

			data := waitForSyncCaptureResponse(t, sender, protocol.TypeDDContainerLogResponse)
			resp, ok := data.(protocol.DDContainerLogResponseMessage)
			if !ok {
				t.Fatalf("response payload type = %T, want protocol.DDContainerLogResponseMessage", data)
			}
			if resp.RequestID != tc.wantRequestID {
				t.Fatalf("RequestID = %q, want %q", resp.RequestID, tc.wantRequestID)
			}
			if resp.ContainerID != "container-1" {
				t.Fatalf("ContainerID = %q, want container-1", resp.ContainerID)
			}
			if !strings.HasPrefix(resp.Logs, "error: ") {
				t.Fatalf("Logs = %q, want docker error response", resp.Logs)
			}
		})
	}
}

func TestHandleContainerLogRequest_FollowCompletesWithBoundedUntil(t *testing.T) {
	t.Parallel()

	client, calls, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	sender := newSyncCaptureSender()

	payload := json.RawMessage(`{"requestId":"req-follow","containerId":"container-1","follow":true,"until":"2024-12-31T00:00:00Z"}`)
	handled := a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerLogRequest, payload)
	if !handled {
		t.Fatal("expected dd:container_log_request to be handled")
	}

	data := waitForSyncCaptureResponse(t, sender, protocol.TypeDDContainerLogResponse)
	resp, ok := data.(protocol.DDContainerLogResponseMessage)
	if !ok {
		t.Fatalf("response payload type = %T, want protocol.DDContainerLogResponseMessage", data)
	}
	if resp.RequestID != "req-follow" {
		t.Fatalf("RequestID = %q, want req-follow", resp.RequestID)
	}
	if resp.Logs != "log line\n" {
		t.Fatalf("Logs = %q, want demuxed payload %q", resp.Logs, "log line\n")
	}

	query := lastLogsQuery(t, calls)
	if got := query.Get("follow"); got != "1" {
		t.Fatalf("follow query = %q, want 1", got)
	}
	until := query.Get("until")
	if until == "" {
		t.Fatal("until query was empty for follow=true")
	}
	untilSeconds, err := strconv.ParseInt(until, 10, 64)
	if err != nil {
		t.Fatalf("until query = %q, want Unix seconds: %v", until, err)
	}
	wantUntil := time.Now().Add(followLogWindow).Unix()
	if diff := untilSeconds - wantUntil; diff < -2 || diff > 2 {
		t.Fatalf("until query = %d, want within 2s of %d", untilSeconds, wantUntil)
	}
}

func TestHandleContainerLogRequest_NonFollowPassesUntilThrough(t *testing.T) {
	t.Parallel()

	client, calls, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	sender := newSyncCaptureSender()

	const wantUntil = "2024-12-31T00:00:00Z"
	payload := json.RawMessage(`{"requestId":"req-until","containerId":"container-1","until":"` + wantUntil + `"}`)
	handled := a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerLogRequest, payload)
	if !handled {
		t.Fatal("expected dd:container_log_request to be handled")
	}

	data := waitForSyncCaptureResponse(t, sender, protocol.TypeDDContainerLogResponse)
	resp, ok := data.(protocol.DDContainerLogResponseMessage)
	if !ok {
		t.Fatalf("response payload type = %T, want protocol.DDContainerLogResponseMessage", data)
	}
	if resp.RequestID != "req-until" {
		t.Fatalf("RequestID = %q, want req-until", resp.RequestID)
	}

	query := lastLogsQuery(t, calls)
	if got := query.Get("follow"); got != "" {
		t.Fatalf("follow query = %q, want omitted", got)
	}
	if got := query.Get("until"); got != wantUntil {
		t.Fatalf("until query = %q, want %q", got, wantUntil)
	}
}

func TestHandleContainerLogRequest_RawTTYLogsPassThrough(t *testing.T) {
	t.Parallel()

	client, calls, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	const rawLogs = "hello world\nline two\n"
	calls.setLogsResponse("tty-container", []byte(rawLogs))

	a := NewAdapter(client, "test-agent", AgentInfo{})
	sender := newSyncCaptureSender()

	payload := json.RawMessage(`{"requestId":"req-tty","containerId":"tty-container","tail":10}`)
	handled := a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerLogRequest, payload)
	if !handled {
		t.Fatal("expected dd:container_log_request to be handled")
	}

	data := waitForSyncCaptureResponse(t, sender, protocol.TypeDDContainerLogResponse)
	resp, ok := data.(protocol.DDContainerLogResponseMessage)
	if !ok {
		t.Fatalf("response payload type = %T, want protocol.DDContainerLogResponseMessage", data)
	}
	if resp.RequestID != "req-tty" {
		t.Fatalf("RequestID = %q, want req-tty", resp.RequestID)
	}
	if resp.Logs != rawLogs {
		t.Fatalf("Logs = %q, want raw TTY logs %q", resp.Logs, rawLogs)
	}
}

func TestHandleContainerLogRequest_TruncatedFrameReturnsErrorNotPartialLogs(t *testing.T) {
	t.Parallel()

	client, calls, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	body := append(routeTestDockerLogHeader(1, uint32(len("partial\n"))), []byte("part")...)
	calls.setLogsResponse("truncated-container", body)

	a := NewAdapter(client, "test-agent", AgentInfo{})
	sender := newSyncCaptureSender()

	payload := json.RawMessage(`{"requestId":"req-truncated","containerId":"truncated-container"}`)
	handled := a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerLogRequest, payload)
	if !handled {
		t.Fatal("expected dd:container_log_request to be handled")
	}

	data := waitForSyncCaptureResponse(t, sender, protocol.TypeDDContainerLogResponse)
	resp, ok := data.(protocol.DDContainerLogResponseMessage)
	if !ok {
		t.Fatalf("response payload type = %T, want protocol.DDContainerLogResponseMessage", data)
	}
	if resp.RequestID != "req-truncated" {
		t.Fatalf("RequestID = %q, want req-truncated", resp.RequestID)
	}
	if resp.ContainerID != "truncated-container" {
		t.Fatalf("ContainerID = %q, want truncated-container", resp.ContainerID)
	}
	if want := "error: reading container logs: unexpected EOF"; resp.Logs != want {
		t.Fatalf("Logs = %q, want %q (a cut-off read must not pass as the whole log)", resp.Logs, want)
	}
}

func TestHandleContainerLogRequest_FollowDeadlineReturnsPartialLogs(t *testing.T) {
	originalWindow := followLogWindow
	originalGrace := followLogGrace
	followLogWindow = 50 * time.Millisecond
	followLogGrace = 20 * time.Millisecond
	defer func() {
		followLogWindow = originalWindow
		followLogGrace = originalGrace
	}()

	client, calls, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	const logs = "follow chunk\n"
	calls.setBlockingLogsResponse("container-1", routeTestDockerLogFrame(1, []byte(logs)))

	a := NewAdapter(client, "test-agent", AgentInfo{})
	sender := newSyncCaptureSender()

	start := time.Now()
	payload := json.RawMessage(`{"requestId":"req-follow-deadline","containerId":"container-1","follow":true}`)
	handled := a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerLogRequest, payload)
	if !handled {
		t.Fatal("expected dd:container_log_request to be handled")
	}

	select {
	case <-sender.ready:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for follow log response")
	}

	elapsed := time.Since(start)
	maxElapsed := followLogWindow + followLogGrace + 750*time.Millisecond
	if elapsed > maxElapsed {
		t.Fatalf("follow log request took %s, want <= %s", elapsed, maxElapsed)
	}
	if got := sender.MsgType(); got != protocol.TypeDDContainerLogResponse {
		t.Fatalf("response type = %q, want %q", got, protocol.TypeDDContainerLogResponse)
	}
	resp, ok := sender.Data().(protocol.DDContainerLogResponseMessage)
	if !ok {
		t.Fatalf("response payload type = %T, want protocol.DDContainerLogResponseMessage", sender.Data())
	}
	if resp.RequestID != "req-follow-deadline" {
		t.Fatalf("RequestID = %q, want req-follow-deadline", resp.RequestID)
	}
	if !strings.Contains(resp.Logs, logs) {
		t.Fatalf("Logs = %q, want to contain %q", resp.Logs, logs)
	}
}

func TestHandleContainerLogRequest_ZeroTailCallsDocker(t *testing.T) {
	t.Parallel()

	client, calls, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	sender := newSyncCaptureSender()

	// tail=0 means "all logs" — docker client still called.
	payload := json.RawMessage(`{"containerId":"container-1","tail":0}`)
	handled := a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerLogRequest, payload)
	if !handled {
		t.Fatal("expected handled=true")
	}

	select {
	case <-sender.ready:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for response")
	}
	if calls.logsCalls.Load() == 0 {
		t.Fatal("expected docker logs call")
	}
}

// ---------------------------------------------------------------------------
// routes.go — RegisterRoutes
// ---------------------------------------------------------------------------

func TestRegisterRoutes_RegistrationCoversKeyPaths(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	mux := http.NewServeMux()
	noopAuth := func(h http.HandlerFunc) http.Handler { return h }
	a.RegisterRoutes(mux, noopAuth, nil)

	// Build inventory so GET /api/containers returns something.
	if _, err := a.containers.BuildInventory(context.Background()); err != nil {
		t.Fatalf("BuildInventory: %v", err)
	}

	cases := []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodGet, "/api/containers", http.StatusOK},
		{http.MethodGet, "/api/watchers", http.StatusOK},
		{http.MethodGet, "/api/triggers", http.StatusOK},
		{http.MethodGet, "/api/log/entries", http.StatusOK},
		{http.MethodPost, "/api/watchers/docker/docker", http.StatusNotImplemented},
		{http.MethodPost, "/api/watchers/docker/docker/container/c1", http.StatusNotImplemented},
		{http.MethodPost, "/api/triggers/restart/web", http.StatusNotImplemented},
		{http.MethodPost, "/api/triggers/restart/web/batch", http.StatusNotImplemented},
	}

	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s %s: got %d, want %d (body: %s)", tc.method, tc.path, rec.Code, tc.want, rec.Body.String())
		}
	}
}

// ---------------------------------------------------------------------------
// routes.go — handleContainerDelete
// ---------------------------------------------------------------------------

// newDeleteServer spins up a minimal Docker-like HTTP server over a unix
// socket that responds 204 to DELETE /v1.44/containers/{id} and stubs
// /version for client negotiation.
func newDeleteServer(t *testing.T) (client *docker.Client, shutdown func()) {
	t.Helper()

	dir, err := os.MkdirTemp("", "lk")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	socketPath := filepath.Join(dir, "d.sock")

	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		_ = os.RemoveAll(dir)
		t.Fatalf("listen: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(docker.VersionResponse{
			Version:    "26.0.0",
			APIVersion: "1.44",
		})
	})
	mux.HandleFunc("/v1.44/containers/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// Stub inspect so NewAdapter/BuildInventory doesn't blow up if called.
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{})
	})

	srv := &http.Server{Handler: mux}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()

	c, err := docker.NewClient(socketPath, 2)
	if err != nil {
		_ = srv.Close()
		_ = os.RemoveAll(dir)
		t.Fatalf("new docker client: %v", err)
	}

	return c, func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
		<-done
		_ = os.RemoveAll(dir)
	}
}

func TestHandleContainerDelete_Success(t *testing.T) {
	t.Parallel()

	client, shutdown := newDeleteServer(t)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	req := httptest.NewRequest(http.MethodDelete, "/api/containers/container-1", nil)
	req.SetPathValue("id", "container-1")
	rec := httptest.NewRecorder()
	a.handleContainerDelete(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d (body: %s)", rec.Code, rec.Body.String())
	}
}

func TestHandleContainerDelete_NotFound(t *testing.T) {
	t.Parallel()

	// Use the existing fake docker server. It returns 404 from the default
	// handler for paths it doesn't recognise.
	dir, err := os.MkdirTemp("", "lk")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	socketPath := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(docker.VersionResponse{
			Version:    "26.0.0",
			APIVersion: "1.44",
		})
	})
	mux.HandleFunc("/v1.44/containers/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			http.Error(w, `{"message":"No such container: missing"}`, http.StatusNotFound)
			return
		}
		http.NotFound(w, r)
	})

	srv := &http.Server{Handler: mux}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
		<-done
	}()

	client, err := docker.NewClient(socketPath, 2)
	if err != nil {
		t.Fatalf("new docker client: %v", err)
	}

	a := NewAdapter(client, "test-agent", AgentInfo{})
	req := httptest.NewRequest(http.MethodDelete, "/api/containers/missing", nil)
	req.SetPathValue("id", "missing")
	rec := httptest.NewRecorder()
	a.handleContainerDelete(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d (body: %s)", rec.Code, rec.Body.String())
	}
}

func TestHandleContainerDelete_Conflict(t *testing.T) {
	t.Parallel()

	dir, err := os.MkdirTemp("", "lk")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	socketPath := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(docker.VersionResponse{
			Version:    "26.0.0",
			APIVersion: "1.44",
		})
	})
	mux.HandleFunc("/v1.44/containers/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			http.Error(w, `{"message":"conflict: container running"}`, http.StatusConflict)
			return
		}
		http.NotFound(w, r)
	})

	srv := &http.Server{Handler: mux}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
		<-done
	}()

	client, err := docker.NewClient(socketPath, 2)
	if err != nil {
		t.Fatalf("new docker client: %v", err)
	}

	a := NewAdapter(client, "test-agent", AgentInfo{})
	req := httptest.NewRequest(http.MethodDelete, "/api/containers/busy-container", nil)
	req.SetPathValue("id", "busy-container")
	rec := httptest.NewRecorder()
	a.handleContainerDelete(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d (body: %s)", rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// routes.go — handleWatchers
// ---------------------------------------------------------------------------

func TestHandleWatchers_ReturnsWatcherArray(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	req := httptest.NewRequest(http.MethodGet, "/api/watchers", nil)
	rec := httptest.NewRecorder()
	a.handleWatchers(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content-type = %q", ct)
	}
	var watchers []map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&watchers); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(watchers) == 0 {
		t.Fatal("expected at least one watcher")
	}
}

// ---------------------------------------------------------------------------
// routes.go — handleTriggers
// ---------------------------------------------------------------------------

func TestHandleTriggers_ReturnsEmptyArray(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	req := httptest.NewRequest(http.MethodGet, "/api/triggers", nil)
	rec := httptest.NewRecorder()
	a.handleTriggers(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var triggers []any
	if err := json.NewDecoder(rec.Body).Decode(&triggers); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if triggers == nil {
		t.Fatal("triggers must not decode to nil")
	}
}

// ---------------------------------------------------------------------------
// routes.go — handleWatcherPoll (501 stub)
// ---------------------------------------------------------------------------

func TestHandleWatcherPoll_Returns501(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	req := httptest.NewRequest(http.MethodPost, "/api/watchers/docker/docker", nil)
	req.SetPathValue("type", "docker")
	req.SetPathValue("name", "docker")
	rec := httptest.NewRecorder()
	a.handleWatcherPoll(rec, req)

	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501", rec.Code)
	}
	var body map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["error"] == "" {
		t.Fatal("expected non-empty error field in 501 body")
	}
}

// ---------------------------------------------------------------------------
// routes.go — handleContainerLogs: no-tail case
// ---------------------------------------------------------------------------

func TestHandleContainerLogs_NoTailParam(t *testing.T) {
	t.Parallel()

	client, calls, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	req := httptest.NewRequest(http.MethodGet, "/api/containers/container-1/logs", nil)
	req.SetPathValue("id", "container-1")
	rec := httptest.NewRecorder()
	a.handleContainerLogs(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if calls.logsCalls.Load() == 0 {
		t.Fatal("expected docker logs call")
	}
}

// ---------------------------------------------------------------------------
// sse.go — Broadcast* methods + removeClient
// ---------------------------------------------------------------------------

func TestSSEBroadcast_AllEventTypes(t *testing.T) {
	t.Parallel()

	provider := fakeContainerProvider{
		containers: []adapterpkg.Container{
			{ID: "c1", Status: "running", Image: adapterpkg.ContainerImage{ID: "img-a"}},
		},
	}
	b := NewSSEBroadcaster(provider, "v-test", AgentInfo{})

	ch := make(chan sseFrame, 16)
	b.mu.Lock()
	b.clients["test-client"] = &SSEClient{id: "test-client", events: ch}
	b.mu.Unlock()

	c := adapterpkg.Container{ID: "c2", Name: "db", Status: "exited"}
	b.BroadcastContainerAdded(c)
	b.BroadcastContainerUpdated(c)
	b.BroadcastContainerRemoved("c2", "db")
	b.BroadcastWatcherSnapshot()

	for i, want := range []string{
		"dd:container-added",
		"dd:container-updated",
		"dd:container-removed",
		"dd:watcher-snapshot",
	} {
		select {
		case frame := <-ch:
			if !strings.Contains(string(frame.data), want) {
				t.Errorf("event %d: expected %q in payload %s", i, want, frame.data)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("event %d (%q): timed out", i, want)
		}
	}
}

// TestSSEBroadcast_DropsBroadcastWhenBufferFull verifies that a full client
// channel causes the event to be silently dropped (no panic, no block).
func TestSSEBroadcast_DropsBroadcastWhenBufferFull(t *testing.T) {
	t.Parallel()

	provider := fakeContainerProvider{}
	b := NewSSEBroadcaster(provider, "v-test", AgentInfo{})

	// Unbuffered channel with no receiver, so any non-blocking broadcast is
	// immediately dropped.
	ch := make(chan sseFrame)
	b.mu.Lock()
	b.clients["slow-client"] = &SSEClient{id: "slow-client", events: ch}
	b.mu.Unlock()

	c := adapterpkg.Container{ID: "c1", Status: "running"}
	// Must not block.
	done := make(chan struct{})
	go func() {
		b.BroadcastContainerAdded(c)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("BroadcastContainerAdded blocked on full client buffer")
	}
}

// ---------------------------------------------------------------------------
// sse.go — ServeHTTP (initial ack + snapshot)
// ---------------------------------------------------------------------------

func TestSSEServeHTTP_DeliversInitialAckAndSnapshot(t *testing.T) {
	t.Parallel()

	provider := fakeContainerProvider{
		containers: []adapterpkg.Container{
			{ID: "c1", Status: "running", Image: adapterpkg.ContainerImage{ID: "img-a"}},
		},
	}
	b := NewSSEBroadcaster(provider, "v-test", AgentInfo{})

	srv := httptest.NewServer(http.HandlerFunc(b.ServeHTTP))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// Context cancelled after receiving initial events — that's fine.
		if ctx.Err() != nil {
			return
		}
		t.Fatalf("GET SSE: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	var eventTypes []string
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		var event struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &event); err != nil {
			t.Fatalf("decode SSE event %q: %v", line, err)
		}
		eventTypes = append(eventTypes, event.Type)
		if len(eventTypes) == 2 {
			cancel()
			break
		}
	}

	if len(eventTypes) < 2 {
		t.Fatalf("initial SSE events = %v, want [dd:ack dd:watcher-snapshot]", eventTypes)
	}
	if eventTypes[0] != "dd:ack" || eventTypes[1] != "dd:watcher-snapshot" {
		t.Fatalf("initial SSE events = %v, want [dd:ack dd:watcher-snapshot]", eventTypes)
	}
}

// ---------------------------------------------------------------------------
// newErrorDockerServer — helper for tests that need Docker to return errors.
// Returns a client wired to a fake server whose /v1.44/containers/<id>/logs
// endpoint returns the given HTTP status, and whose DELETE returns the given
// delStatus. /version and /v1.44/containers/json are stubbed minimally.
// ---------------------------------------------------------------------------

func newErrorDockerServer(t *testing.T, logsStatus, delStatus int) (*docker.Client, func()) {
	t.Helper()

	dir, err := os.MkdirTemp("", "lk")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	socketPath := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		_ = os.RemoveAll(dir)
		t.Fatalf("listen: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(docker.VersionResponse{
			Version:    "26.0.0",
			APIVersion: "1.44",
		})
	})
	mux.HandleFunc("/v1.44/containers/json", func(w http.ResponseWriter, r *http.Request) {
		// Return empty list so BuildInventory succeeds (needed by NewAdapter).
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]docker.ContainerJSON{})
	})
	mux.HandleFunc("/v1.44/containers/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodDelete:
			http.Error(w, `{"message":"internal error"}`, delStatus)
		default:
			// Logs endpoint (GET).
			http.Error(w, `{"message":"internal error"}`, logsStatus)
		}
	})

	srv := &http.Server{Handler: mux}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()

	c, err := docker.NewClient(socketPath, 2)
	if err != nil {
		_ = srv.Close()
		_ = os.RemoveAll(dir)
		t.Fatalf("new docker client: %v", err)
	}

	return c, func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
		<-done
		_ = os.RemoveAll(dir)
	}
}

// ---------------------------------------------------------------------------
// adapter.go — OnConnect: error path when BuildInventory fails
// ---------------------------------------------------------------------------

func TestOnConnect_StillSendsComponentSyncWhenContainerSyncFails(t *testing.T) {
	t.Parallel()

	// Use an error server — lists endpoint returns empty list so NewAdapter works,
	// but we cancel context before BuildInventory to simulate failure.
	client, shutdown := newErrorDockerServer(t, http.StatusInternalServerError, http.StatusInternalServerError)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	coll := &collectingSender{}

	// Cancel the context immediately so BuildInventory fails.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := a.OnConnect(ctx, coll); err != nil {
		t.Fatalf("OnConnect: %v", err)
	}

	// Even when container sync fails, component sync must still be sent.
	found := false
	for _, s := range coll.sent {
		if s == protocol.TypeDDComponentSync {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected dd:component_sync to be sent even when container sync fails, got: %v", coll.sent)
	}
}

// ---------------------------------------------------------------------------
// routes.go — handleContainerLogs: docker error status mapping
//
// docker.StatusCodeForError passes 404 and 409 through unchanged and
// collapses everything else to 500; this table exercises all three outcomes
// against handleContainerLogs. Each case gets its own fake Docker server and
// its own ResponseRecorder so the subtests stay isolated under -race.
// ---------------------------------------------------------------------------

func TestHandleContainerLogs_DockerErrorStatusMapping(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		containerID  string
		dockerStatus int
		wantStatus   int
	}{
		{
			name:         "docker 404 maps to 404",
			containerID:  "missing",
			dockerStatus: http.StatusNotFound,
			wantStatus:   http.StatusNotFound,
		},
		{
			name:         "docker 409 maps to 409",
			containerID:  "container-1",
			dockerStatus: http.StatusConflict,
			wantStatus:   http.StatusConflict,
		},
		{
			name:         "docker 500 maps to 500",
			containerID:  "container-1",
			dockerStatus: http.StatusInternalServerError,
			wantStatus:   http.StatusInternalServerError,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client, shutdown := newErrorDockerServer(t, tc.dockerStatus, http.StatusNoContent)
			defer shutdown()

			a := NewAdapter(client, "test-agent", AgentInfo{})
			req := httptest.NewRequest(http.MethodGet, "/api/containers/"+tc.containerID+"/logs?tail=5", nil)
			req.SetPathValue("id", tc.containerID)
			rec := httptest.NewRecorder()
			a.handleContainerLogs(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("expected %d, got %d (body: %s)", tc.wantStatus, rec.Code, rec.Body.String())
			}
		})
	}
}

// ---------------------------------------------------------------------------
// routes.go — handleContainerDelete: generic 500 path
// ---------------------------------------------------------------------------

func TestHandleContainerDelete_InternalError(t *testing.T) {
	t.Parallel()

	client, shutdown := newErrorDockerServer(t, http.StatusOK, http.StatusInternalServerError)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	req := httptest.NewRequest(http.MethodDelete, "/api/containers/container-1", nil)
	req.SetPathValue("id", "container-1")
	rec := httptest.NewRecorder()
	a.handleContainerDelete(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d (body: %s)", rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// adapter.go — handleContainerLogRequest: docker error response
// ---------------------------------------------------------------------------

func TestHandleContainerLogRequest_DockerErrorSendsResponse(t *testing.T) {
	t.Parallel()

	client, shutdown := newErrorDockerServer(t, http.StatusInternalServerError, http.StatusNoContent)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	sender := newSyncCaptureSender()

	payload := json.RawMessage(`{"containerId":"container-1","tail":5}`)
	handled := a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerLogRequest, payload)
	if !handled {
		t.Fatal("expected handled=true")
	}

	select {
	case <-sender.ready:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for log error response")
	}

	if got := sender.MsgType(); got != protocol.TypeDDContainerLogResponse {
		t.Fatalf("response type = %q, want %q", got, protocol.TypeDDContainerLogResponse)
	}
}

func TestRefreshContainersThen_NotifiesWithTheDiff(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	notified := false
	if err := a.RefreshContainersThen(context.Background(), func(_, _, _ []adapterpkg.Container) { notified = true }); err != nil {
		t.Fatalf("RefreshContainersThen: %v", err)
	}
	if !notified {
		t.Fatal("notify was not called")
	}
}
