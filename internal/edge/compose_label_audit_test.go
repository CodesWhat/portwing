// SPDX-License-Identifier: MIT

package edge

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

// A compose frame the manager ran by project label only bypassed the input
// guard on purpose, and its audit record says so, once, as standard mode's
// handleCompose does. A normal run carries no reason.
func TestComposeFrameAuditsLabelMode(t *testing.T) {
	t.Parallel()
	body, err := json.Marshal(docker.ComposeRequest{Operation: "down", StackName: "app"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		resp       *docker.ComposeResponse
		wantReason string
		wantResult string
	}{
		{"label mode", &docker.ComposeResponse{Success: true, LabelMode: true}, audit.ReasonLabelMode, audit.OutcomeAllowed},
		{"label mode that failed", &docker.ComposeResponse{LabelMode: true}, audit.ReasonLabelMode, audit.OutcomeError},
		{"normal run", &docker.ComposeResponse{Success: true}, "", audit.OutcomeAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, ctrl := newTestClient(t)
			ring, closeAudit, err := audit.New("", 8)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(closeAudit)
			c.auditor = ring
			c.compose = scriptedCompose{resp: tc.resp}

			c.handleComposeRequestTo(context.Background(), protocol.RequestMessage{RequestID: "cp", Method: "POST", Path: composeRequestPrefix, Body: body}, c.currentOutboundTarget())
			expectType(t, ctrl, protocol.TypeResponse)

			records := recordsOfEvent(ring, audit.EventComposeOp)
			if len(records) != 1 {
				t.Fatalf("got %d compose_op records, want 1", len(records))
			}
			if r := records[0]; r.Outcome != tc.wantResult || r.Reason != tc.wantReason || r.StackDir != "app" {
				t.Fatalf("record = %+v, want %s with reason %q and stack_dir app", r, tc.wantResult, tc.wantReason)
			}
		})
	}
}
