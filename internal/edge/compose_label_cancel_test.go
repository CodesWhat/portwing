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

// A label-mode operation cancelled partway by dd:cancel is recorded as standard
// mode records it: cancelled, with reason label_mode. Any other cancel keeps the
// controller's reason.
func TestComposeFrameAuditsACancelledLabelModeRun(t *testing.T) {
	t.Parallel()
	body, err := json.Marshal(docker.ComposeRequest{Operation: "stop", StackName: "app"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		resp       *docker.ComposeResponse
		wantReason string
	}{
		{"label mode", &docker.ComposeResponse{Cancelled: true, LabelMode: true}, audit.ReasonLabelMode},
		{"normal run", &docker.ComposeResponse{Cancelled: true}, "timeout"},
		{"cancelled before any launch", &docker.ComposeResponse{}, "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, _ := newTestClient(t)
			ring, closeAudit, err := audit.New("", 8)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(closeAudit)
			c.auditor = ring
			c.compose = scriptedCompose{resp: tc.resp}

			ctx, cancel := context.WithCancelCause(context.Background())
			cancel(&controllerCancel{reason: "timeout"})
			c.handleComposeRequestTo(ctx, protocol.RequestMessage{RequestID: "cp", Method: "POST", Path: composeRequestPrefix, Body: body}, c.currentOutboundTarget())

			records := recordsOfEvent(ring, audit.EventComposeOp)
			if len(records) != 1 {
				t.Fatalf("got %d compose_op records, want 1", len(records))
			}
			if r := records[0]; r.Outcome != audit.OutcomeCancelled || r.Reason != tc.wantReason {
				t.Fatalf("record = %+v, want cancelled with reason %q", r, tc.wantReason)
			}
		})
	}
}
