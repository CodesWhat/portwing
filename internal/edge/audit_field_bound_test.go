// SPDX-License-Identifier: MIT

package edge

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/adapter/drydock"
	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

// hookCapture keeps the typed-op audit hook NewClient installs so a test can
// call it directly with the largest container ID a controller frame can carry.
type hookCapture struct {
	*drydock.Adapter
	hook func(msgType, containerID, outcome, keyID string, durationMs float64)
}

func (h *hookCapture) SetAuditHook(f func(msgType, containerID, outcome, keyID string, durationMs float64)) {
	h.hook = f
}

const hostileFieldBytes = 12 << 20 // under maxReadSize, so a controller can send it

func boundedFieldCap() int { return 4096 }

// A 12 MiB container ID on a rejected typed log or delete request reaches the
// audit hook and must not reach the sink at that length.
func TestTypedOpAuditHookBoundsHostileContainerID(t *testing.T) {
	t.Parallel()
	if hostileFieldBytes >= maxReadSize {
		t.Fatalf("test field %d must fit a frame (maxReadSize %d)", hostileFieldBytes, maxReadSize)
	}
	sink := filepath.Join(t.TempDir(), "audit.log")
	logger, closeAudit, err := audit.New(sink, 16)
	if err != nil {
		t.Fatal(err)
	}
	capture := &hookCapture{Adapter: drydock.NewAdapter(nil, "test-agent", drydock.AgentInfo{})}
	NewClient(&config.Config{}, &docker.Client{}, capture, logger)
	if capture.hook == nil {
		t.Fatal("NewClient did not install the audit hook")
	}

	big := strings.Repeat("c", hostileFieldBytes)
	for _, msgType := range []string{protocol.TypeDDContainerDeleteRequest, protocol.TypeDDContainerLogRequest} {
		capture.hook(msgType, big, audit.OutcomeDenied, "0123456789abcdef", 1)
	}
	closeAudit()

	info, err := os.Stat(sink)
	if err != nil {
		t.Fatal(err)
	}
	if limit := int64(2 * (boundedFieldCap() + 512)); info.Size() > limit {
		t.Fatalf("sink grew to %d bytes for two 12 MiB container IDs, want under %d", info.Size(), limit)
	}
	recs := logger.Records(0)
	if len(recs) != 2 {
		t.Fatalf("records = %d, want 2", len(recs))
	}
	for _, r := range recs {
		if len(r.Path) != boundedFieldCap() || !strings.HasSuffix(r.Path, "[truncated]") {
			t.Fatalf("record path has %d bytes, want %d ending [truncated]", len(r.Path), boundedFieldCap())
		}
	}
	data, _ := os.ReadFile(sink)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		if p := m["path"].(string); len(p) != boundedFieldCap() || !strings.HasSuffix(p, "[truncated]") {
			t.Fatalf("sink path has %d bytes", len(p))
		}
	}
}

type rejectedCompose struct{}

func (rejectedCompose) Execute(context.Context, docker.ComposeRequest) (*docker.ComposeResponse, error) {
	return &docker.ComposeResponse{Success: false, Error: "rejected"}, nil
}

// A 12 MiB stackDir on a rejected compose operation is cut in the sink and in
// the ring.
func TestRejectedComposeBoundsHostileStackDir(t *testing.T) {
	t.Parallel()
	sink := filepath.Join(t.TempDir(), "audit.log")
	logger, closeAudit, err := audit.New(sink, 16)
	if err != nil {
		t.Fatal(err)
	}
	c, _, next := newAuditedTestClient(t)
	c.auditor = logger
	c.compose = rejectedCompose{}

	body, err := json.Marshal(docker.ComposeRequest{Operation: "up", StackName: "app", StackDir: strings.Repeat("d", hostileFieldBytes)})
	if err != nil {
		t.Fatal(err)
	}
	c.handleRequest(context.Background(), protocol.RequestMessage{
		RequestID: "compose-hostile", Method: http.MethodPost, Path: "/_portwing/compose", Body: body,
	})
	next() // drain the response frame
	closeAudit()

	info, err := os.Stat(sink)
	if err != nil {
		t.Fatal(err)
	}
	if limit := int64(2 * boundedFieldCap()); info.Size() > limit {
		t.Fatalf("sink grew to %d bytes for a 12 MiB stack dir, want under %d", info.Size(), limit)
	}
	recs := recordsOfEvent(logger, audit.EventComposeOp)
	if len(recs) != 1 || recs[0].Outcome != audit.OutcomeError {
		t.Fatalf("compose_op records = %+v, want one error record", recs)
	}
	if got := recs[0].StackDir; len(got) != boundedFieldCap() || !strings.HasSuffix(got, "[truncated]") {
		t.Fatalf("stack_dir has %d bytes, want %d ending [truncated]", len(got), boundedFieldCap())
	}
}
