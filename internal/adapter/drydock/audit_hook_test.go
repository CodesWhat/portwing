// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/protocol"
)

type auditCall struct {
	msgType, containerID, outcome string
}

type auditRecorder struct {
	mu    sync.Mutex
	calls []auditCall
	keys  []string
}

func (r *auditRecorder) hook(msgType, containerID, outcome, keyID string, _ float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, auditCall{msgType, containerID, outcome})
	r.keys = append(r.keys, keyID)
}

func (r *auditRecorder) snapshot() []auditCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]auditCall(nil), r.calls...)
}

func (r *auditRecorder) wantOne(t *testing.T, want auditCall) {
	t.Helper()
	got := r.snapshot()
	if len(got) != 1 || got[0] != want {
		t.Fatalf("audit calls = %+v, want exactly [%+v]", got, want)
	}
}

func TestContainerDeleteRequestAudited(t *testing.T) {
	t.Parallel()
	msg := json.RawMessage(`{"requestId":"r1","containerId":"prod-db"}`)

	for _, tc := range []struct {
		name    string
		status  int
		outcome string
	}{
		{"success", http.StatusNoContent, "allowed"},
		{"docker failure", http.StatusNotFound, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, _, shutdown := newDeleteTestDockerClient(t, tc.status)
			defer shutdown()
			a := NewAdapter(client, "test-agent", AgentInfo{})
			rec := &auditRecorder{}
			a.SetAuditHook(rec.hook)
			sender := newLogStreamTestSender()

			if !a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerDeleteRequest, msg) {
				t.Fatal("delete not handled")
			}
			waitForLogStreamEvent(t, sender)
			rec.wantOne(t, auditCall{protocol.TypeDDContainerDeleteRequest, "prod-db", tc.outcome})
		})
	}
}

func TestContainerDeleteRequestBusyAuditedDenied(t *testing.T) {
	t.Parallel()
	a := &Adapter{messageSem: make(chan struct{}, 1)}
	a.messageSem <- struct{}{}
	rec := &auditRecorder{}
	a.SetAuditHook(rec.hook)
	sender := newLogStreamTestSender()

	a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerDeleteRequest,
		json.RawMessage(`{"requestId":"r1","containerId":"prod-db"}`))
	waitForLogStreamEvent(t, sender)
	rec.wantOne(t, auditCall{protocol.TypeDDContainerDeleteRequest, "prod-db", "denied"})
}

func TestContainerLogRequestAudited(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		payload string
	}{
		{"buffered", `{"requestId":"r1","containerId":"container-1"}`},
		{"stream", `{"requestId":"r2","containerId":"container-1","stream":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, calls, shutdown := newRouteTestDockerClient(t)
			defer shutdown()
			calls.setLogsResponse("container-1", routeTestDockerLogFrame(1, []byte("out\n")))
			a := NewAdapter(client, "test-agent", AgentInfo{})
			rec := &auditRecorder{}
			a.SetAuditHook(rec.hook)
			sender := newLogStreamTestSender()

			if !a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerLogRequest, json.RawMessage(tc.payload)) {
				t.Fatal("log request not handled")
			}
			waitForLogStreamEvent(t, sender)
			rec.wantOne(t, auditCall{protocol.TypeDDContainerLogRequest, "container-1", "allowed"})
		})
	}
}

func TestContainerLogRequestDockerErrorAudited(t *testing.T) {
	t.Parallel()

	for _, payload := range []string{
		`{"requestId":"r1","containerId":"container-1"}`,
		`{"requestId":"r2","containerId":"container-1","stream":true}`,
	} {
		client, shutdown := newErrorDockerServer(t, http.StatusInternalServerError, http.StatusInternalServerError)
		a := NewAdapter(client, "test-agent", AgentInfo{})
		rec := &auditRecorder{}
		a.SetAuditHook(rec.hook)
		sender := newLogStreamTestSender()

		a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerLogRequest, json.RawMessage(payload))
		waitForLogStreamEvent(t, sender)
		rec.wantOne(t, auditCall{protocol.TypeDDContainerLogRequest, "container-1", "error"})
		shutdown()
	}
}

func TestContainerLogRequestRefusedAuditedDenied(t *testing.T) {
	t.Parallel()

	t.Run("buffered busy", func(t *testing.T) {
		t.Parallel()
		a := &Adapter{legacyLogSem: make(chan struct{}, 1)}
		a.legacyLogSem <- struct{}{}
		rec := &auditRecorder{}
		a.SetAuditHook(rec.hook)
		sender := newLogStreamTestSender()
		a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerLogRequest,
			json.RawMessage(`{"requestId":"r1","containerId":"container-1"}`))
		waitForLogStreamEvent(t, sender)
		rec.wantOne(t, auditCall{protocol.TypeDDContainerLogRequest, "container-1", "denied"})
	})

	t.Run("stream missing request id", func(t *testing.T) {
		t.Parallel()
		a := &Adapter{}
		rec := &auditRecorder{}
		a.SetAuditHook(rec.hook)
		sender := newLogStreamTestSender()
		a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerLogRequest,
			json.RawMessage(`{"containerId":"container-1","stream":true}`))
		waitForLogStreamEvent(t, sender)
		rec.wantOne(t, auditCall{protocol.TypeDDContainerLogRequest, "container-1", "denied"})
	})
}

func TestAuditHookNilIsSafe(t *testing.T) {
	t.Parallel()
	client, _, shutdown := newDeleteTestDockerClient(t, http.StatusNoContent)
	defer shutdown()
	a := NewAdapter(client, "test-agent", AgentInfo{})
	sender := newLogStreamTestSender()
	a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerDeleteRequest,
		json.RawMessage(`{"requestId":"r1","containerId":"c1"}`))
	waitForLogStreamEvent(t, sender)
}

var _ adapter.MessageSender = (*logStreamTestSender)(nil)

// The hook receives the key ID carried on the request context, so a handler
// that finishes after the session changed still reports the dispatch-time key.
func TestContainerDeleteRequestAuditUsesContextKeyID(t *testing.T) {
	t.Parallel()
	client, _, shutdown := newDeleteTestDockerClient(t, http.StatusNoContent)
	defer shutdown()
	a := NewAdapter(client, "test-agent", AgentInfo{})
	rec := &auditRecorder{}
	a.SetAuditHook(rec.hook)
	sender := newLogStreamTestSender()

	ctx := adapter.WithAuditKeyID(context.Background(), "dispatchkey00001")
	if !a.HandleMessage(ctx, sender, protocol.TypeDDContainerDeleteRequest, json.RawMessage(`{"requestId":"r1","containerId":"prod-db"}`)) {
		t.Fatal("delete not handled")
	}
	waitForLogStreamEvent(t, sender)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.keys) != 1 || rec.keys[0] != "dispatchkey00001" {
		t.Fatalf("hook key IDs = %v, want [dispatchkey00001]", rec.keys)
	}
}
