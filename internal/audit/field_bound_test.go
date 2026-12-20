// SPDX-License-Identifier: MIT

package audit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func readSinkLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("sink line is not JSON: %v", err)
		}
		out = append(out, m)
	}
	return out
}

// A hostile caller-supplied field is cut to the limit, marker included, in the
// sink line and the ring record alike, so a megabyte value can't grow the file.
func TestCallerFieldsAreBoundedInSinkAndRing(t *testing.T) {
	t.Parallel()
	const huge = 12 << 20
	sink := filepath.Join(t.TempDir(), "audit.log")
	l, closeAudit, err := New(sink, 16)
	if err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", huge)

	l.APIRequest("10.0.0.1", "dd:container_delete_request", big, OutcomeDenied, 0, 1, WithKeyID("k1"), WithReason(big))
	l.ComposeOp("10.0.0.1", "up", big, OutcomeError, WithKeyID("k1"), WithStackDir(big), WithReason(big))
	l.ExecStart("10.0.0.1", big, "exec-1", OutcomeDenied, WithKeyID("k1"), WithReason(big))
	l.TLSReload(OutcomeError, big)
	closeAudit()

	info, err := os.Stat(sink)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 9*maxTextBytes {
		t.Fatalf("sink grew to %d bytes for 4 records carrying 8 capped 12 MiB fields", info.Size())
	}

	for i, m := range readSinkLines(t, sink) {
		for _, k := range []string{"path", "stack", "stack_dir", "container", "reason"} {
			v, ok := m[k].(string)
			if !ok {
				continue
			}
			if len(v) != maxTextBytes || !strings.HasSuffix(v, truncationMarker) {
				t.Fatalf("line %d: %s has %d bytes, want %d ending %q", i, k, len(v), maxTextBytes, truncationMarker)
			}
		}
	}
	for _, r := range l.Records(0) {
		for _, v := range []string{r.Path, r.Stack, r.StackDir, r.Container, r.Reason} {
			if v != "" && (len(v) != maxTextBytes || !strings.HasSuffix(v, truncationMarker)) {
				t.Fatalf("ring record %s: field has %d bytes", r.Event, len(v))
			}
		}
	}
}

// The sink and the ring hold the same bounded value, including for a multi-byte
// value the ring would otherwise cut a second time.
func TestSinkAndRingAgreeOnBoundedField(t *testing.T) {
	t.Parallel()
	sink := filepath.Join(t.TempDir(), "audit.log")
	l, closeAudit, err := New(sink, 4)
	if err != nil {
		t.Fatal(err)
	}
	dir := strings.Repeat("é", 10000)
	l.ComposeOp("a", "up", "s", OutcomeError, WithStackDir(dir))
	closeAudit()

	got := readSinkLines(t, sink)[0]["stack_dir"].(string)
	recs := l.Records(0)
	if len(recs) != 1 || recs[0].StackDir != got {
		t.Fatalf("ring %q and sink %q disagree", recs[0].StackDir, got)
	}
}

func TestBoundFieldAtLimitIsUntouched(t *testing.T) {
	t.Parallel()
	exact := strings.Repeat("a", maxTextBytes)
	if got := boundField(exact, maxTextBytes); got != exact {
		t.Fatalf("a field exactly at the limit was changed: %d bytes", len(got))
	}
	over := exact + "a"
	got := boundField(over, maxTextBytes)
	if len(got) != maxTextBytes || !strings.HasSuffix(got, truncationMarker) {
		t.Fatalf("one byte over: got %d bytes, want %d ending %q", len(got), maxTextBytes, truncationMarker)
	}
}

func TestBoundFieldDoesNotSplitRunes(t *testing.T) {
	t.Parallel()
	// Place a 3-byte rune across every offset of the cut point.
	cut := maxTextBytes - len(truncationMarker)
	for pad := cut - 3; pad <= cut; pad++ {
		value := strings.Repeat("a", pad) + strings.Repeat("€", 100)
		got := boundField(value, maxTextBytes)
		if !utf8.ValidString(got) {
			t.Fatalf("pad %d: result is not valid UTF-8", pad)
		}
		if !strings.HasSuffix(got, truncationMarker) || len(got) > maxTextBytes {
			t.Fatalf("pad %d: %d bytes, suffix %q", pad, len(got), got[len(got)-len(truncationMarker):])
		}
	}
}

// Truncation must keep today's escaping: a newline becomes a literal \n and is
// not stripped, both inside the kept prefix and in a short field.
func TestBoundedFieldsStillEscapeNewlines(t *testing.T) {
	t.Parallel()
	sink := filepath.Join(t.TempDir(), "audit.log")
	l, closeAudit, err := New(sink, 4)
	if err != nil {
		t.Fatal(err)
	}
	l.ComposeOp("a", "up", "s", OutcomeError,
		WithStackDir("one\ntwo"), WithReason("line\r\nbreak"+strings.Repeat("y", 3*maxTextBytes)))
	closeAudit()

	raw, err := os.ReadFile(sink)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(strings.TrimSpace(string(raw)), "\n"); n != 0 {
		t.Fatalf("sink record spans %d lines", n+1)
	}
	m := readSinkLines(t, sink)[0]
	if got := m["stack_dir"]; got != `one\ntwo` {
		t.Fatalf("stack_dir = %q, want literal backslash-n", got)
	}
	reason := m["reason"].(string)
	if !strings.HasPrefix(reason, `line\r\nbreak`) || !strings.HasSuffix(reason, truncationMarker) {
		t.Fatalf("reason = %.40q...", reason)
	}
}

// Records with truncated fields still export as the same JSON the sink wrote,
// with strictly increasing cursors.
func TestTruncatedRecordsExportCleanly(t *testing.T) {
	t.Parallel()
	l, closeAudit, err := New("", 8)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeAudit)
	big := strings.Repeat("z", 1<<20)
	l.APIRequest("a", "GET", big, OutcomeAllowed, 200, 1, WithKeyID("k"))
	l.ComposeOp("a", "up", "s", OutcomeError, WithStackDir(big))
	recs, _ := l.RecordsAfter(0, 10)
	if len(recs) != 2 || recs[0].Cursor >= recs[1].Cursor {
		t.Fatalf("export = %+v", recs)
	}
	for _, r := range recs {
		if _, err := json.Marshal(r); err != nil {
			t.Fatal(err)
		}
		if len(r.Path) > maxTextBytes || len(r.StackDir) > maxTextBytes {
			t.Fatalf("exported record not bounded: %d, %d", len(r.Path), len(r.StackDir))
		}
	}
}
