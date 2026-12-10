// SPDX-License-Identifier: MIT

package mcp

import (
	"os"
	"strings"
	"testing"
)

func TestToolsCall_MalformedParamsRejected(t *testing.T) {
	h, shutdown := newTestHandler(t)
	defer shutdown()

	for name, params := range map[string]any{
		"name is not a string": map[string]any{"name": 5},
	} {
		t.Run(name, func(t *testing.T) {
			rr := postMCP(t, h, map[string]any{
				"jsonrpc": "2.0",
				"id":      7,
				"method":  "tools/call",
				"params":  params,
			})
			resp := decodeResponse(t, rr)
			if resp.Error == nil {
				t.Fatalf("expected a JSON-RPC error, got result %v", resp.Result)
			}
			if resp.Error.Code != errInvalidParams {
				t.Errorf("code = %d, want %d", resp.Error.Code, errInvalidParams)
			}
			if !strings.Contains(resp.Error.Message, "invalid tools/call params") {
				t.Errorf("message = %q", resp.Error.Message)
			}
		})
	}
}

func TestToolResult_UnmarshalablePayloadBecomesToolError(t *testing.T) {
	got := toolResult(make(chan int))
	if isErr, _ := got["isError"].(bool); !isErr {
		t.Fatalf("expected isError=true, got %v", got)
	}
	content, _ := got["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content = %v", got["content"])
	}
	block, _ := content[0].(map[string]any)
	if text, _ := block["text"].(string); !strings.Contains(text, "marshal result") {
		t.Errorf("text = %q, want marshal result error", text)
	}
}

// host_metrics only succeeds where procfs exists; elsewhere Collect reports
// ErrHostMetricsUnsupported and the tool surfaces it as a tool error.
func TestToolHostMetrics_ReportsSnapshotOrUnsupported(t *testing.T) {
	h, shutdown := newTestHandler(t)
	defer shutdown()

	_, procErr := os.Stat("/proc")
	got := h.toolHostMetrics()
	isErr, _ := got["isError"].(bool)
	if procErr == nil {
		if isErr {
			t.Fatalf("procfs present but host_metrics errored: %v", got)
		}
		return
	}
	if !isErr {
		t.Fatalf("no procfs but host_metrics succeeded: %v", got)
	}
}
