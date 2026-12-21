// SPDX-License-Identifier: MIT

package edge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

// onceThenFailBody yields data once, then fails, to model dockerd dying mid-body.
type onceThenFailBody struct {
	data []byte
	done bool
}

func (b *onceThenFailBody) Read(p []byte) (int, error) {
	if !b.done {
		b.done = true
		return copy(p, b.data), nil
	}
	return 0, errors.New("connection reset")
}
func (b *onceThenFailBody) Close() error { return nil }

type onceComposeStub struct {
	resp *docker.ComposeResponse
	err  error
}

func (s onceComposeStub) Execute(context.Context, docker.ComposeRequest) (*docker.ComposeResponse, error) {
	return s.resp, s.err
}

func cancelledCtx(reason string) context.Context {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(&controllerCancel{reason: reason})
	return ctx
}

// Each tested request outcome produces one audit record with the dispatch-time key ID.
func TestEdgeRequestAuditsExactlyOncePerExitPath(t *testing.T) {
	t.Parallel()

	const keyID = "dispatch-key"
	composeBody := func(op string) json.RawMessage {
		return json.RawMessage(`{"operation":"` + op + `","stackName":"web"}`)
	}
	okJSON := func() *http.Response { return mkResp(http.StatusOK, "application/json", `{}`) } //nolint:bodyclose // handler closes it

	tests := []struct {
		name    string
		req     protocol.RequestMessage
		ctx     context.Context
		setup   func(c *Client)
		want    audit.Record // only the asserted fields; zero means must be empty
		skipDur bool
	}{
		{
			name:  "success",
			req:   protocol.RequestMessage{RequestID: "r", Method: "GET", Path: "/_ping?x=secret"},
			setup: func(c *Client) { c.dockerClient = &fakeDocker{doResp: okJSON()} }, //nolint:bodyclose // handler closes it
			want:  audit.Record{Event: audit.EventAPIRequest, Method: "GET", Path: "/_ping", Outcome: audit.OutcomeAllowed, Status: 200},
		},
		{
			name:  "invalid path",
			req:   protocol.RequestMessage{RequestID: "r", Method: "GET", Path: "no-slash"},
			setup: func(c *Client) { c.dockerClient = &fakeDocker{} },
			want:  audit.Record{Event: audit.EventAPIRequest, Method: "GET", Path: "no-slash", Outcome: audit.OutcomeError},
		},
		{
			name:  "upstream error",
			req:   protocol.RequestMessage{RequestID: "r", Method: "GET", Path: "/info"},
			setup: func(c *Client) { c.dockerClient = &fakeDocker{doErr: errors.New("dial unix: refused")} },
			want:  audit.Record{Event: audit.EventAPIRequest, Method: "GET", Path: "/info", Outcome: audit.OutcomeError},
		},
		{
			name: "upstream error after controller cancel",
			req:  protocol.RequestMessage{RequestID: "r", Method: "GET", Path: "/info"},
			ctx:  cancelledCtx("too slow"),
			setup: func(c *Client) {
				c.dockerClient = &fakeDocker{doErr: context.Canceled}
			},
			want: audit.Record{Event: audit.EventAPIRequest, Method: "GET", Path: "/info", Outcome: audit.OutcomeCancelled, Reason: "too slow"},
		},
		{
			name: "oversized response body",
			req:  protocol.RequestMessage{RequestID: "r", Method: "GET", Path: "/images/big"},
			setup: func(c *Client) {
				c.dockerClient = &fakeDocker{doResp: mkResp(http.StatusOK, "application/json", strings.Repeat("a", maxResponseBody+1))} //nolint:bodyclose
			},
			want: audit.Record{Event: audit.EventAPIRequest, Method: "GET", Path: "/images/big", Outcome: audit.OutcomeError, Status: 200},
		},
		{
			name: "response read error",
			req:  protocol.RequestMessage{RequestID: "r", Method: "GET", Path: "/info"},
			setup: func(c *Client) {
				c.dockerClient = &fakeDocker{doResp: &http.Response{StatusCode: 200, Header: http.Header{}, Body: &onceThenFailBody{data: []byte("x")}}} //nolint:bodyclose
			},
			want: audit.Record{Event: audit.EventAPIRequest, Method: "GET", Path: "/info", Outcome: audit.OutcomeError, Status: 200},
		},
		{
			name: "response read error after controller cancel",
			req:  protocol.RequestMessage{RequestID: "r", Method: "GET", Path: "/info"},
			ctx:  cancelledCtx("stop"),
			setup: func(c *Client) {
				c.dockerClient = &fakeDocker{doResp: &http.Response{StatusCode: 200, Header: http.Header{}, Body: &onceThenFailBody{data: []byte("x")}}} //nolint:bodyclose
			},
			want: audit.Record{Event: audit.EventAPIRequest, Method: "GET", Path: "/info", Outcome: audit.OutcomeCancelled, Status: 200, Reason: "stop"},
		},
		{
			name: "stream success",
			req:  protocol.RequestMessage{RequestID: "r", Method: "GET", Path: "/events"},
			setup: func(c *Client) {
				c.dockerClient = &fakeDocker{streamResp: mkResp(http.StatusOK, "application/json", "event-data")} //nolint:bodyclose
			},
			want: audit.Record{Event: audit.EventAPIRequest, Method: "GET", Path: "/events", Outcome: audit.OutcomeAllowed, Status: 200},
		},
		{
			name: "stream truncated",
			req:  protocol.RequestMessage{RequestID: "r", Method: "GET", Path: "/events"},
			setup: func(c *Client) {
				c.dockerClient = &fakeDocker{streamResp: &http.Response{StatusCode: 200, Header: http.Header{}, Body: &onceThenFailBody{data: []byte("x")}}} //nolint:bodyclose
			},
			want: audit.Record{Event: audit.EventAPIRequest, Method: "GET", Path: "/events", Outcome: audit.OutcomeError, Status: 200},
		},
		{
			name: "stream cancelled by controller",
			req:  protocol.RequestMessage{RequestID: "r", Method: "GET", Path: "/events"},
			ctx:  cancelledCtx("user closed"),
			setup: func(c *Client) {
				c.dockerClient = &fakeDocker{streamResp: mkResp(http.StatusOK, "application/json", "event-data")} //nolint:bodyclose
			},
			want: audit.Record{Event: audit.EventAPIRequest, Method: "GET", Path: "/events", Outcome: audit.OutcomeCancelled, Status: 200, Reason: "user closed"},
		},
		{
			name: "exec route refused by capability switch",
			req:  protocol.RequestMessage{RequestID: "r", Method: "POST", Path: "/containers/abc/exec"},
			setup: func(c *Client) {
				c.cfg.DisableExec = true
				c.dockerClient = &fakeDocker{}
			},
			want: audit.Record{Event: audit.EventAPIRequest, Method: "POST", Path: "/containers/abc/exec", Outcome: audit.OutcomeDenied, Status: 403, Reason: audit.ReasonCapabilityDisabled},
		},
		{
			name:  "compose refused by capability switch",
			req:   protocol.RequestMessage{RequestID: "r", Method: "POST", Path: composeRequestPrefix, Body: composeBody("up")},
			setup: func(c *Client) { c.cfg.DisableCompose = true },
			want:  audit.Record{Event: audit.EventComposeOp, Outcome: audit.OutcomeDenied, Reason: audit.ReasonCapabilityDisabled},
		},
		{
			name:  "compose undecodable body",
			req:   protocol.RequestMessage{RequestID: "r", Method: "POST", Path: composeRequestPrefix, Body: json.RawMessage(`{not json`)},
			setup: func(c *Client) { c.compose = onceComposeStub{} },
			want:  audit.Record{Event: audit.EventComposeOp, Outcome: audit.OutcomeError},
		},
		{
			name:  "compose executor error",
			req:   protocol.RequestMessage{RequestID: "r", Method: "POST", Path: composeRequestPrefix, Body: composeBody("up")},
			setup: func(c *Client) { c.compose = onceComposeStub{err: errors.New("boom")} },
			want:  audit.Record{Event: audit.EventComposeOp, Operation: "up", Stack: "web", StackDir: "web", Outcome: audit.OutcomeError},
		},
		{
			name:  "compose unsuccessful result",
			req:   protocol.RequestMessage{RequestID: "r", Method: "POST", Path: composeRequestPrefix, Body: composeBody("up")},
			setup: func(c *Client) { c.compose = onceComposeStub{resp: &docker.ComposeResponse{Success: false}} },
			want:  audit.Record{Event: audit.EventComposeOp, Operation: "up", Stack: "web", StackDir: "web", Outcome: audit.OutcomeError},
		},
		{
			name:  "compose cancelled result",
			req:   protocol.RequestMessage{RequestID: "r", Method: "POST", Path: composeRequestPrefix, Body: composeBody("down")},
			setup: func(c *Client) { c.compose = onceComposeStub{resp: &docker.ComposeResponse{Cancelled: true}} },
			want:  audit.Record{Event: audit.EventComposeOp, Operation: "down", Stack: "web", StackDir: "web", Outcome: audit.OutcomeCancelled},
		},
		{
			name: "compose cancelled by controller",
			req:  protocol.RequestMessage{RequestID: "r", Method: "POST", Path: composeRequestPrefix, Body: composeBody("up")},
			ctx:  cancelledCtx("deploy aborted"),
			setup: func(c *Client) {
				c.compose = onceComposeStub{err: context.Canceled}
			},
			want: audit.Record{Event: audit.EventComposeOp, Operation: "up", Stack: "web", StackDir: "web", Outcome: audit.OutcomeCancelled, Reason: "deploy aborted"},
		},
		{
			name:  "compose success",
			req:   protocol.RequestMessage{RequestID: "r", Method: "POST", Path: composeRequestPrefix, Body: composeBody("up")},
			setup: func(c *Client) { c.compose = onceComposeStub{resp: &docker.ComposeResponse{Success: true}} },
			want:  audit.Record{Event: audit.EventComposeOp, Operation: "up", Stack: "web", StackDir: "web", Outcome: audit.OutcomeAllowed},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, _ := newTestClient(t)
			auditor, closeAudit, err := audit.New("", 32)
			if err != nil {
				t.Fatalf("audit.New: %v", err)
			}
			t.Cleanup(closeAudit)
			c.auditor = auditor
			tc.setup(c)

			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			target := c.currentOutboundTarget()
			target.keyID = keyID
			c.handleRequestTo(ctx, tc.req, target)

			recs := c.auditor.Records(10)
			if len(recs) != 1 {
				t.Fatalf("audit records = %d, want exactly 1: %+v", len(recs), recs)
			}
			got := recs[0]
			if got.Event != tc.want.Event || got.Method != tc.want.Method || got.Path != tc.want.Path ||
				got.Outcome != tc.want.Outcome || got.Status != tc.want.Status || got.Reason != tc.want.Reason ||
				got.Operation != tc.want.Operation || got.Stack != tc.want.Stack || got.StackDir != tc.want.StackDir {
				t.Errorf("record = %+v, want fields of %+v", got, tc.want)
			}
			if got.KeyID != keyID {
				t.Errorf("KeyID = %q, want %q", got.KeyID, keyID)
			}
			if got.Actor == "" && c.redactedControllerURL() != "" {
				t.Errorf("Actor empty, want %q", c.redactedControllerURL())
			}
		})
	}
}

// The Compose handler records once when called directly.
func TestHandleComposeRequestToAuditsOnceDirect(t *testing.T) {
	t.Parallel()
	c, _ := newTestClient(t)
	auditor, closeAudit, err := audit.New("", 8)
	if err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	t.Cleanup(closeAudit)
	c.auditor = auditor
	c.compose = onceComposeStub{resp: &docker.ComposeResponse{Success: true}}
	c.handleComposeRequestTo(context.Background(), protocol.RequestMessage{RequestID: "r", Path: composeRequestPrefix, Body: json.RawMessage(`{"operation":"up","stackName":"s"}`)}, c.currentOutboundTarget())
	if n := len(c.auditor.Records(10)); n != 1 {
		t.Fatalf("records = %d, want 1", n)
	}
}

func TestEdgeAuditsBeforeEnqueue(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		req  protocol.RequestMessage
		want string
	}{
		{
			name: "Docker API",
			req:  protocol.RequestMessage{RequestID: "r", Method: http.MethodGet, Path: "/info"},
			want: audit.EventAPIRequest,
		},
		{
			name: "Compose",
			req:  protocol.RequestMessage{RequestID: "r", Method: http.MethodPost, Path: composeRequestPrefix, Body: json.RawMessage(`{"operation":"up","stackName":"web"}`)},
			want: audit.EventComposeOp,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c, _ := newHandshakeTestClient(t)
			auditor, closeAudit, err := audit.New("", 8)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(closeAudit)
			c.auditor = auditor
			c.dockerClient = &fakeDocker{doResp: mkResp(http.StatusOK, "application/json", `{}`)} //nolint:bodyclose // handler closes it
			c.compose = onceComposeStub{resp: &docker.ComposeResponse{Success: true}}
			target := outboundTarget{ch: make(chan protocol.Envelope, 1), state: &outboundQueueState{}}
			done := make(chan struct{})

			// Hold the queue at the point where a terminal reply would be enqueued.
			target.state.mu.Lock()
			defer func() {
				target.state.mu.Unlock()
				<-done
			}()
			go func() {
				defer close(done)
				c.handleRequestTo(context.Background(), test.req, target)
			}()
			waitFor(t, "completion audit before enqueue", func() bool {
				recs := auditor.Records(1)
				return len(recs) == 1 && recs[0].Event == test.want && recs[0].Outcome == audit.OutcomeAllowed
			})
		})
	}
}

func TestEdgeRawExecKeepsAdmissionAndRequestAudit(t *testing.T) {
	t.Parallel()

	c, _ := newTestClient(t)
	auditor, closeAudit, err := audit.New("", 8)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeAudit)
	c.auditor = auditor
	c.dockerClient = &fakeDocker{streamErr: errors.New("upstream unavailable")}
	req := protocol.RequestMessage{RequestID: "r", Method: http.MethodPost, Path: "/exec/abc/start"}
	c.handleRequestTo(context.Background(), req, c.currentOutboundTarget())

	records, _ := auditor.RecordsAfter(0, 0)
	if len(records) != 2 || records[0].Event != audit.EventExecStart || records[0].Outcome != audit.OutcomeAllowed ||
		records[1].Event != audit.EventAPIRequest || records[1].Outcome != audit.OutcomeError {
		t.Fatalf("audit records = %+v, want exec admission followed by failed API request", records)
	}
}
