// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/auth"
	"github.com/codeswhat/portwing/internal/docker"
)

// failingCompose returns an error from Execute, which the real manager never does.
type failingCompose struct{}

func (failingCompose) Execute(context.Context, docker.ComposeRequest) (*docker.ComposeResponse, error) {
	return nil, errors.New("compose exploded")
}

// An Execute error answers 500 and records an error-outcome compose_op
// attributed to the Ed25519 key that signed the request.
func TestHandleComposeExecuteErrorAudits(t *testing.T) {
	t.Parallel()

	ed, priv := setupEd25519(t)
	auditor, closeAudit, err := audit.New("", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeAudit)
	rl := NewRateLimiter()
	t.Cleanup(rl.Stop)
	s := &Server{compose: failingCompose{}, rateLimiter: rl, auditor: auditor, cfg: minimalConfig()}

	h := rl.AuthMiddlewareWithEd25519(nil, ed, auditor, nil, http.HandlerFunc(s.handleCompose))
	body := []byte(`{"operation":"up","stackName":"app"}`)
	req := httptest.NewRequest(http.MethodPost, "/_portwing/compose", bytes.NewReader(body))
	req.RemoteAddr = "192.0.2.7:4000"
	signEd25519Request(t, req, body, priv, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body.String())
	}
	wantID := auth.KeyIDForPublicKey(priv.Public().(ed25519.PublicKey))
	var found bool
	for _, r := range auditor.Records(0) {
		if r.Event != audit.EventComposeOp {
			continue
		}
		found = true
		if r.Outcome != audit.OutcomeError || r.KeyID != wantID {
			t.Fatalf("compose_op record = %+v, want error outcome with key_id %q", r, wantID)
		}
	}
	if !found {
		t.Fatal("no compose_op record")
	}
}

// cancelledCompose reports a deploy whose request ended while compose ran.
type cancelledCompose struct{}

func (cancelledCompose) Execute(context.Context, docker.ComposeRequest) (*docker.ComposeResponse, error) {
	return &docker.ComposeResponse{Cancelled: true, Error: "signal: terminated"}, nil
}

// A deploy stopped by a client disconnect is audited as cancelled, not error.
func TestHandleComposeCancelledAudits(t *testing.T) {
	t.Parallel()

	auditor, closeAudit, err := audit.New("", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeAudit)
	rl := NewRateLimiter()
	t.Cleanup(rl.Stop)
	s := &Server{compose: cancelledCompose{}, rateLimiter: rl, auditor: auditor, cfg: minimalConfig()}

	req := httptest.NewRequest(http.MethodPost, "/_portwing/compose", bytes.NewReader([]byte(`{"operation":"up","stackName":"app"}`)))
	req.RemoteAddr = "192.0.2.7:4000"
	s.handleCompose(httptest.NewRecorder(), req)

	for _, r := range auditor.Records(0) {
		if r.Event == audit.EventComposeOp {
			if r.Outcome != audit.OutcomeCancelled {
				t.Fatalf("compose_op outcome = %q, want %q", r.Outcome, audit.OutcomeCancelled)
			}
			return
		}
	}
	t.Fatal("no compose_op record")
}

// The compose_op record carries the stack directory the operation ran against
// next to the caller's stack label.
func TestHandleComposeAuditsStackDir(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, body, wantStack, wantDir string
	}{
		{"stackDir selects target", `{"operation":"down","stackName":"scratch-test","stackDir":"prod-db"}`, "scratch-test", "prod-db"},
		{"stackName only", `{"operation":"up","stackName":"app"}`, "app", "app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			auditor, closeAudit, err := audit.New("", 16)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(closeAudit)
			rl := NewRateLimiter()
			t.Cleanup(rl.Stop)
			s := &Server{compose: cancelledCompose{}, rateLimiter: rl, auditor: auditor, cfg: minimalConfig()}

			req := httptest.NewRequest(http.MethodPost, "/_portwing/compose", bytes.NewReader([]byte(tc.body)))
			req.RemoteAddr = "192.0.2.7:4000"
			s.handleCompose(httptest.NewRecorder(), req)

			var n int
			for _, r := range auditor.Records(0) {
				if r.Event != audit.EventComposeOp {
					continue
				}
				n++
				if r.Stack != tc.wantStack || r.StackDir != tc.wantDir {
					t.Fatalf("record = %+v, want stack %q and stack_dir %q", r, tc.wantStack, tc.wantDir)
				}
			}
			if n != 1 {
				t.Fatalf("compose_op records = %d, want 1", n)
			}
		})
	}
}

// labelModeCompose reports an operation the compose manager ran by project
// label only, because the input guard refused the stack.
type labelModeCompose struct{ labelMode bool }

func (c labelModeCompose) Execute(context.Context, docker.ComposeRequest) (*docker.ComposeResponse, error) {
	return &docker.ComposeResponse{Success: true, LabelMode: c.labelMode}, nil
}

// A label-mode run is allowed, and its record says the guard was bypassed on
// purpose. A normal run carries no reason.
func TestHandleComposeAuditsLabelMode(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		labelMode  bool
		wantReason string
	}{
		{"label mode", true, audit.ReasonLabelMode},
		{"normal run", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			auditor, closeAudit, err := audit.New("", 16)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(closeAudit)
			rl := NewRateLimiter()
			t.Cleanup(rl.Stop)
			s := &Server{compose: labelModeCompose{labelMode: tc.labelMode}, rateLimiter: rl, auditor: auditor, cfg: minimalConfig()}

			req := httptest.NewRequest(http.MethodPost, "/_portwing/compose", bytes.NewReader([]byte(`{"operation":"down","stackName":"app"}`)))
			req.RemoteAddr = "192.0.2.7:4000"
			s.handleCompose(httptest.NewRecorder(), req)

			var n int
			for _, r := range auditor.Records(0) {
				if r.Event != audit.EventComposeOp {
					continue
				}
				n++
				if r.Outcome != audit.OutcomeAllowed || r.Reason != tc.wantReason || r.StackDir != "app" {
					t.Fatalf("record = %+v, want allowed with reason %q and stack_dir app", r, tc.wantReason)
				}
			}
			if n != 1 {
				t.Fatalf("got %d compose_op records, want 1", n)
			}
		})
	}
}
