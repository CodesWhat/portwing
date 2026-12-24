// SPDX-License-Identifier: MIT

package edge

import (
	"context"
	"net/http"
	"testing"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/protocol"
)

var libpodPaths = []struct {
	name, method, path string
}{
	{"info", http.MethodGet, "/libpod/info"},
	{"versioned exec create", http.MethodPost, "/v1.41/libpod/containers/x/exec"},
	{"exec start", http.MethodPost, "/libpod/exec/e1/start"},
	{"podman version events", http.MethodGet, "/v4.0.0/libpod/events"},
	{"podman 5 version", http.MethodGet, "/v5.0.0/libpod/info"},
	{"podman dev version exec create", http.MethodPost, "/v5.0.0-dev/libpod/containers/x/exec"},
	{"podman rc version exec start", http.MethodPost, "/v4.0.0-rc1/libpod/exec/e/start"},
	{"letter suffix version", http.MethodGet, "/v1a/libpod/events"},
	{"hyphen version", http.MethodGet, "/v5-x/libpod/info"},
	{"logs with query", http.MethodGet, "/libpod/containers/x/logs?follow=true"},
	{"attach", http.MethodPost, "/libpod/containers/x/attach"},
	{"uppercase", http.MethodGet, "/LIBPOD/info"},
	{"encoded letter", http.MethodGet, "/v1.41/%6Cibpod/info"},
	{"encoded slash after version", http.MethodGet, "/v1.41%2Flibpod/info"},
	{"dot segment", http.MethodGet, "/v1.41/./libpod/info"},
	{"dot-dot segment", http.MethodGet, "/v1.41/containers/../libpod/info"},
	{"doubled slash", http.MethodGet, "//libpod/info"},
	{"encoded slashes climb out", http.MethodGet, "/libpod/quadlets/..%2f..%2fcontainers%2fx/file"},
	{"encoded dots climb out", http.MethodDelete, "/v5.0.0/libpod/quadlets/%2e%2e%2f%2e%2e%2fx"},
}

func assertLibpodRefusal(t *testing.T, c *Client, em protocol.ErrorMessage) {
	t.Helper()
	if em.Code != protocol.ErrorCodeUnsupportedAPI || em.RequestID != "r1" {
		t.Fatalf("error = %+v, want unsupported_api for r1", em)
	}
	var found bool
	for _, r := range c.auditor.Records(0) {
		if r.Reason == audit.ReasonUnsupportedAPI && r.Outcome == audit.OutcomeDenied {
			found = true
		}
	}
	if !found {
		t.Fatalf("no denied record with reason unsupported_api: %+v", c.auditor.Records(0))
	}
}

func TestEdgeRefusesLibpodRequests(t *testing.T) {
	t.Parallel()
	for _, disableExec := range []bool{false, true} {
		for _, tc := range libpodPaths {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				daemon := &edgeCleaningDaemon{}
				c, ctrl := newSwitchTestClient(t)
				c.cfg.DisableExec = disableExec
				c.dockerClient = newEdgeCleaningDockerClient(t, daemon)

				c.handleRequest(context.Background(), protocol.RequestMessage{RequestID: "r1", Method: tc.method, Path: tc.path})
				var em protocol.ErrorMessage
				decodeData(t, expectType(t, ctrl, protocol.TypeError), &em)
				assertLibpodRefusal(t, c, em)
				if got := daemon.seen(); len(got) != 0 {
					t.Fatalf("daemon saw %v, want nothing", got)
				}
			})
		}
	}
}

// The read loop refuses before a request takes a handler slot or registers a
// streamed body, so a refused upload reserves nothing.
func TestEdgeReadPumpRefusesLibpodBeforeDispatch(t *testing.T) {
	t.Parallel()
	for _, bodyStream := range []bool{false, true} {
		daemon := &edgeCleaningDaemon{}
		c, ctrl := newSwitchTestClient(t)
		c.dockerClient = newEdgeCleaningDockerClient(t, daemon)
		runReadPump(t, c)

		sendEnvelope(t, ctrl, protocol.TypeRequest, protocol.RequestMessage{RequestID: "r1", Method: http.MethodPost, Path: "/v1.41/libpod/containers/x/exec", BodyStream: bodyStream})
		var em protocol.ErrorMessage
		decodeData(t, expectType(t, ctrl, protocol.TypeError), &em)
		assertLibpodRefusal(t, c, em)
		if got := daemon.seen(); len(got) != 0 {
			t.Fatalf("daemon saw %v, want nothing", got)
		}
		if len(c.streamSem) != 0 {
			t.Fatalf("a handler slot is held: %d", len(c.streamSem))
		}
		c.pendingBodiesMu.Lock()
		pending := len(c.pendingBodies)
		c.pendingBodiesMu.Unlock()
		if pending != 0 {
			t.Fatalf("%d request bodies are registered, want none", pending)
		}
	}
}

func TestEdgeStillForwardsDockerPath(t *testing.T) {
	t.Parallel()
	daemon := &edgeCleaningDaemon{}
	c, _, next := newAuditedTestClient(t)
	c.dockerClient = newEdgeCleaningDockerClient(t, daemon)
	c.handleRequest(context.Background(), protocol.RequestMessage{RequestID: "r1", Method: http.MethodGet, Path: "/containers/json"})
	if env := next(); env.Type != protocol.TypeResponse {
		t.Fatalf("frame = %q (%s), want a response", env.Type, env.Data)
	}
	if got := daemon.seen(); len(got) != 1 || got[0] != "/v1.44/containers/json" {
		t.Fatalf("daemon saw %v", got)
	}
}
