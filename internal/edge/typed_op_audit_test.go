// SPDX-License-Identifier: MIT

package edge

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/adapter/drydock"
	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

// A typed dd:container_delete_request reaches the adapter through the read
// pump and writes exactly one api_request record: the frame type as method,
// the container ID as path, attributed to the session's signing key.
func TestReadPumpContainerDeleteWritesAuditRecord(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("", "lk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "docker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/version":
			_, _ = w.Write([]byte(`{"ApiVersion":"1.44"}`))
		case r.Method == http.MethodDelete:
			t.Errorf("delete reached Docker: %s", r.URL.RequestURI())
			w.WriteHeader(http.StatusNoContent)
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	_ = srv.Listener.Close()
	srv.Listener = listener
	srv.Start()
	t.Cleanup(srv.Close)
	dc, err := docker.NewClient(socket, 10)
	if err != nil {
		t.Fatal(err)
	}

	logger, closeAudit, err := audit.New("", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeAudit)

	// NewClient installs the adapter's audit hook; borrow the harness's
	// connection and outbound queue so the read pump has a live session.
	base, ctrl := newTestClient(t)
	c := NewClient(&config.Config{}, dc, drydock.NewAdapter(dc, "test-agent", drydock.AgentInfo{}), logger)
	c.conn = base.conn
	c.sendCh, c.sendState = base.sendCh, base.sendState
	c.signedHelloKeyID = "0123456789abcdef"

	ctx, cancel := context.WithCancel(context.Background())
	readDone := make(chan struct{})
	go func() { defer close(readDone); _ = c.readPump(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = ctrl.Close()
		select {
		case <-readDone:
		case <-time.After(2 * time.Second):
			t.Error("read pump did not stop")
		}
	})

	sendEnvelope(t, ctrl, protocol.TypeDDContainerDeleteRequest, protocol.DDContainerDeleteRequestMessage{RequestID: "r1", ContainerID: "prod-db"})
	var reply protocol.DDContainerDeleteResponseMessage
	decodeData(t, expectType(t, ctrl, protocol.TypeDDContainerDeleteResponse), &reply)
	if !reply.Success {
		t.Fatalf("delete reply = %+v, want success", reply)
	}

	recs := recordsOfEvent(logger, audit.EventAPIRequest)
	if len(recs) != 1 {
		t.Fatalf("api_request records = %+v, want exactly one", recs)
	}
	r := recs[0]
	if r.Method != protocol.TypeDDContainerDeleteRequest || r.Path != "prod-db" || r.Outcome != audit.OutcomeAllowed || r.KeyID != "0123456789abcdef" {
		t.Fatalf("record = %+v, want method %q path prod-db outcome allowed key_id 0123456789abcdef", r, protocol.TypeDDContainerDeleteRequest)
	}
}

// A typed request worker is spawned and unjoined, so it can finish after a
// key-rotation reconnect has replaced the session key. The record carries the
// key that was current when the frame arrived.
func TestTypedLogAuditKeepsDispatchTimeKeyAfterRotation(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("", "lk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "docker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	reached := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/version":
			_, _ = w.Write([]byte(`{"ApiVersion":"1.44"}`))
		case strings.HasSuffix(r.URL.Path, "/logs"):
			once.Do(func() { close(reached) })
			<-release
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	_ = srv.Listener.Close()
	srv.Listener = listener
	srv.Start()
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	dc, err := docker.NewClient(socket, 10)
	if err != nil {
		t.Fatal(err)
	}

	logger, closeAudit, err := audit.New("", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeAudit)

	base, ctrl := newTestClient(t)
	c := NewClient(&config.Config{}, dc, drydock.NewAdapter(dc, "test-agent", drydock.AgentInfo{}), logger)
	c.conn = base.conn
	c.sendCh, c.sendState = base.sendCh, base.sendState
	c.signedHelloKeyID = "0123456789abcdef"

	ctx, cancel := context.WithCancel(context.Background())
	readDone := make(chan struct{})
	go func() { defer close(readDone); _ = c.readPump(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = ctrl.Close()
		select {
		case <-readDone:
		case <-time.After(2 * time.Second):
			t.Error("read pump did not stop")
		}
	})

	sendEnvelope(t, ctrl, protocol.TypeDDContainerLogRequest, protocol.DDContainerLogRequestMessage{RequestID: "r1", ContainerID: "prod-db"})
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("log request never reached Docker")
	}

	// Key rotation reconnect: the session key changes while the worker runs.
	c.keyIDMu.Lock()
	c.signedHelloKeyID = "fedcba9876543210"
	c.keyIDMu.Unlock()
	close(release)

	var reply protocol.DDContainerLogResponseMessage
	decodeData(t, expectType(t, ctrl, protocol.TypeDDContainerLogResponse), &reply)
	if reply.RequestID != "r1" {
		t.Fatalf("log reply = %+v, want requestId r1", reply)
	}
	recs := recordsOfEvent(logger, audit.EventAPIRequest)
	if len(recs) != 1 {
		t.Fatalf("api_request records = %+v, want exactly one", recs)
	}
	if recs[0].KeyID != "0123456789abcdef" {
		t.Fatalf("record key_id = %q, want dispatch-time 0123456789abcdef", recs[0].KeyID)
	}
}
