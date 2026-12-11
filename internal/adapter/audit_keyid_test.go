// SPDX-License-Identifier: MIT

package adapter_test

import (
	"context"
	"testing"

	"github.com/codeswhat/portwing/internal/adapter"
)

func TestAuditKeyID_RoundTripsThroughContext(t *testing.T) {
	ctx := adapter.WithAuditKeyID(context.Background(), "key-abc")
	if got := adapter.AuditKeyID(ctx); got != "key-abc" {
		t.Fatalf("AuditKeyID = %q, want key-abc", got)
	}

	// A child context keeps the parent's key, and a later set overrides it.
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	if got := adapter.AuditKeyID(child); got != "key-abc" {
		t.Fatalf("child AuditKeyID = %q, want key-abc", got)
	}
	if got := adapter.AuditKeyID(adapter.WithAuditKeyID(child, "key-def")); got != "key-def" {
		t.Fatalf("overridden AuditKeyID = %q, want key-def", got)
	}
}

func TestAuditKeyID_EmptyWhenUnset(t *testing.T) {
	if got := adapter.AuditKeyID(context.Background()); got != "" {
		t.Fatalf("AuditKeyID = %q, want empty", got)
	}
}
