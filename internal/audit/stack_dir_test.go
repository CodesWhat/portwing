// SPDX-License-Identifier: MIT

package audit

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestComposeOpStackDir(t *testing.T) {
	t.Parallel()
	sink := filepath.Join(t.TempDir(), "audit.log")
	l, closeAudit, err := New(sink, 8)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeAudit)

	l.ComposeOp("10.0.0.1", "down", "scratch-test", OutcomeAllowed, WithStackDir("prod-db"))
	l.ComposeOp("10.0.0.1", "up", "app", OutcomeAllowed)

	recs := l.Records(0) // newest first
	recs[0], recs[1] = recs[1], recs[0]
	if len(recs) != 2 {
		t.Fatalf("records = %d, want 2", len(recs))
	}
	if recs[0].Stack != "scratch-test" || recs[0].StackDir != "prod-db" {
		t.Fatalf("record = %+v, want stack scratch-test and stack_dir prod-db", recs[0])
	}
	if recs[1].StackDir != "" {
		t.Fatalf("record without the option has StackDir %q", recs[1].StackDir)
	}
	raw, err := json.Marshal(recs[1])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "stack_dir") {
		t.Fatalf("ring JSON %s carries stack_dir without the option", raw)
	}
}

func TestComposeOpStackDirSink(t *testing.T) {
	t.Parallel()
	l, read := captureLogger(t)

	l.ComposeOp("10.0.0.1", "down", "scratch-test", OutcomeAllowed, WithStackDir("prod-db"))
	l.ComposeOp("10.0.0.1", "up", "app", OutcomeAllowed)

	lines := strings.Split(strings.TrimSpace(read()), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want 2", len(lines))
	}
	with := decodeEvent(t, lines[0])
	if with["stack_dir"] != "prod-db" || with["stack"] != "scratch-test" {
		t.Fatalf("event = %v, want stack_dir=prod-db stack=scratch-test", with)
	}
	without := decodeEvent(t, lines[1])
	if _, ok := without["stack_dir"]; ok {
		t.Fatalf("event = %v, want no stack_dir attribute", without)
	}
}
