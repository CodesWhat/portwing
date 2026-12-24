// SPDX-License-Identifier: MIT

package edge

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/protocol"
)

// newSwitchTestClient is newTestClient with an audit ring, so a test can read
// the records the client wrote.
func newSwitchTestClient(t *testing.T) (*Client, *websocket.Conn) {
	t.Helper()
	c, ctrl := newTestClient(t)
	logger, closeAudit, err := audit.New("", 20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeAudit)
	c.auditor = logger
	return c, ctrl
}

func TestDisableExecRefusesExecRequests(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, method, path string
	}{
		{"create", http.MethodPost, "/containers/abc/exec"},
		{"create versioned", http.MethodPost, "/v1.47/containers/abc/exec"},
		{"create podman dev version", http.MethodPost, "/v5.0.0-dev/containers/x/exec"},
		{"start podman rc version", http.MethodPost, "/v4.0.0-rc1/exec/e1/start"},
		{"start", http.MethodPost, "/exec/e1/start"},
		{"start versioned with query", http.MethodPost, "/v1.47/exec/e1/start?x=1"},
		{"start encoded", http.MethodPost, "/v1.47/exec/e%31/start"},
		{"encoded slash in name", http.MethodPost, "/containers/a%2Fexec"},
		{"encoded action", http.MethodPost, "/v1.47/containers/abc/%65xec"},
		{"resize", http.MethodPost, "/exec/e1/resize?h=1&w=2"},
		{"inspect", http.MethodGet, "/v1.47/exec/e1/json"},
		{"attach", http.MethodPost, "/containers/abc/attach"},
		{"attach websocket", http.MethodGet, "/v1.47/containers/abc/attach/ws"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, ctrl := newSwitchTestClient(t)
			c.cfg.DisableExec = true
			c.handleRequest(context.Background(), protocol.RequestMessage{RequestID: "r1", Method: tc.method, Path: tc.path})
			var em protocol.ErrorMessage
			decodeData(t, expectType(t, ctrl, protocol.TypeError), &em)
			if em.Code != protocol.ErrorCodeCapabilityDisabled || em.RequestID != "r1" {
				t.Fatalf("error = %+v, want capability_disabled for r1", em)
			}
			var found bool
			for _, r := range c.auditor.Records(0) {
				if r.Reason == audit.ReasonCapabilityDisabled && r.Outcome == audit.OutcomeDenied {
					found = true
				}
			}
			if !found {
				t.Fatalf("no denied record with reason capability_disabled: %+v", c.auditor.Records(0))
			}
		})
	}
}

func TestDisableExecAuditsRawExecStartAsExecStart(t *testing.T) {
	t.Parallel()
	c, ctrl := newSwitchTestClient(t)
	c.cfg.DisableExec = true
	c.handleRequest(context.Background(), protocol.RequestMessage{RequestID: "r1", Method: http.MethodPost, Path: "/v1.47/exec/e1/start"})
	expectType(t, ctrl, protocol.TypeError)
	got := recordsOfEvent(c.auditor, audit.EventExecStart)
	if len(got) != 1 || got[0].ExecID != "e1" || got[0].Outcome != audit.OutcomeDenied || got[0].Reason != audit.ReasonCapabilityDisabled {
		t.Fatalf("exec_start records = %+v", got)
	}
}

func TestDisableExecRefusesTypedExecStart(t *testing.T) {
	t.Parallel()
	c, ctrl := newSwitchTestClient(t)
	c.cfg.DisableExec = true
	c.StartExec(context.Background(), protocol.ExecStartMessage{ExecID: "e1", ContainerID: "c1", Cmd: []string{"sh"}})

	var em protocol.ErrorMessage
	decodeData(t, expectType(t, ctrl, protocol.TypeError), &em)
	if em.Code != protocol.ErrorCodeCapabilityDisabled || em.RequestID != "e1" {
		t.Fatalf("error = %+v, want capability_disabled for e1", em)
	}
	var end protocol.ExecEndMessage
	decodeData(t, expectType(t, ctrl, protocol.TypeExecEnd), &end)
	if end.ExecID != "e1" || end.Reason == "" {
		t.Fatalf("exec_end = %+v", end)
	}
	if _, ok := c.execSessions.Load("e1"); ok {
		t.Fatal("a session was registered")
	}
	got := recordsOfEvent(c.auditor, audit.EventExecStart)
	if len(got) != 1 || got[0].Outcome != audit.OutcomeDenied || got[0].Reason != audit.ReasonCapabilityDisabled {
		t.Fatalf("exec_start records = %+v", got)
	}
}

func TestExecStartNotRefusedByDefault(t *testing.T) {
	t.Parallel()
	c, ctrl := newTestClient(t)
	// An empty ID takes the normal validation path, which proves the switch
	// being unset leaves StartExec alone.
	c.StartExec(context.Background(), protocol.ExecStartMessage{})
	var end protocol.ExecEndMessage
	decodeData(t, expectType(t, ctrl, protocol.TypeExecEnd), &end)
	if end.Reason != "exec ID is required" {
		t.Fatalf("exec_end = %+v, want the normal validation refusal", end)
	}
}

func TestDisableComposeRefusesComposeRequest(t *testing.T) {
	t.Parallel()
	c, ctrl := newSwitchTestClient(t)
	c.cfg.DisableCompose = true
	c.handleRequest(context.Background(), protocol.RequestMessage{RequestID: "r1", Method: http.MethodPost, Path: "/_portwing/compose?x=1", Body: []byte(`{}`)})
	var em protocol.ErrorMessage
	decodeData(t, expectType(t, ctrl, protocol.TypeError), &em)
	if em.Code != protocol.ErrorCodeCapabilityDisabled || em.RequestID != "r1" {
		t.Fatalf("error = %+v", em)
	}
	got := recordsOfEvent(c.auditor, audit.EventComposeOp)
	if len(got) != 1 || got[0].Outcome != audit.OutcomeDenied || got[0].Reason != audit.ReasonCapabilityDisabled {
		t.Fatalf("compose_op records = %+v", got)
	}
}

func TestComposeRequestNotRefusedByDefault(t *testing.T) {
	t.Parallel()
	c, ctrl := newTestClient(t)
	c.handleRequest(context.Background(), protocol.RequestMessage{RequestID: "r1", Method: http.MethodPost, Path: "/_portwing/compose", Body: []byte(`not json`)})
	var em protocol.ErrorMessage
	decodeData(t, expectType(t, ctrl, protocol.TypeError), &em)
	if em.Code == protocol.ErrorCodeCapabilityDisabled {
		t.Fatalf("compose refused with the switch unset: %+v", em)
	}
}

func TestHelloOmitsDisabledCapabilities(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		exec, compose   bool
		present, absent []string
	}{
		{"default", false, false, []string{"exec", "compose", "metrics", "events"}, nil},
		{"exec off", true, false, []string{"compose", "metrics", "events"}, []string{"exec"}},
		{"compose off", false, true, []string{"exec", "metrics", "events"}, []string{"compose"}},
		{"both off", true, true, []string{"metrics", "events"}, []string{"exec", "compose"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, ctrl := newSwitchTestClient(t)
			c.cfg.DisableExec, c.cfg.DisableCompose = tc.exec, tc.compose
			c.dockerClient = &fakeDocker{}
			c.adapter = &fakeAdapter{}
			if err := c.sendHello(context.Background()); err != nil {
				t.Fatalf("sendHello: %v", err)
			}
			var hello protocol.HelloMessage
			decodeData(t, expectType(t, ctrl, protocol.TypeHello), &hello)
			for _, cp := range tc.present {
				if !slices.Contains(hello.Capabilities, cp) {
					t.Errorf("capabilities %v missing %q", hello.Capabilities, cp)
				}
			}
			for _, cp := range tc.absent {
				if slices.Contains(hello.Capabilities, cp) {
					t.Errorf("capabilities %v still has %q", hello.Capabilities, cp)
				}
			}
		})
	}
}

// A refused streamed upload is answered from the read pump, before any pending
// body is registered, and its later frames reserve nothing.
func TestDisableComposeRefusesStreamedUploadBeforeRegistering(t *testing.T) {
	t.Parallel()
	c, _, w := newCancelClient(t)
	c.cfg.DisableCompose = true

	sendEnvelope(t, w.c, protocol.TypeRequest, protocol.RequestMessage{RequestID: "up1", Method: http.MethodPost, Path: "/_portwing/compose", BodyStream: true})
	var em protocol.ErrorMessage
	decodeData(t, expectType(t, w.c, protocol.TypeError), &em)
	if em.Code != protocol.ErrorCodeCapabilityDisabled || em.RequestID != "up1" {
		t.Fatalf("error = %+v, want capability_disabled for up1", em)
	}
	sendEnvelope(t, w.c, protocol.TypeStream, protocol.StreamMessage{RequestID: "up1", Data: "e30="})
	sendEnvelope(t, w.c, protocol.TypeStreamEnd, protocol.StreamEndMessage{RequestID: "up1"})
	pingBarrier(t, w)

	c.pendingBodiesMu.Lock()
	n := len(c.pendingBodies)
	c.pendingBodiesMu.Unlock()
	if n != 0 {
		t.Fatalf("%d pending bodies registered for the refused upload", n)
	}
}

// The read pump refuses an exec request before it takes a handler slot, so a
// full slot table can't turn it into "agent busy".
func TestDisableExecRefusesRequestInReadPump(t *testing.T) {
	t.Parallel()
	c, _, w := newCancelClient(t)
	c.cfg.DisableExec = true

	for _, path := range []string{"/v1.47/containers/abc/exec", "/exec/e1/start", "/containers/abc/attach"} {
		sendEnvelope(t, w.c, protocol.TypeRequest, protocol.RequestMessage{RequestID: "x1", Method: http.MethodPost, Path: path})
		var em protocol.ErrorMessage
		decodeData(t, expectType(t, w.c, protocol.TypeError), &em)
		if em.Code != protocol.ErrorCodeCapabilityDisabled || em.RequestID != "x1" {
			t.Fatalf("%s: error = %+v, want capability_disabled", path, em)
		}
	}
	pingBarrier(t, w)
}
