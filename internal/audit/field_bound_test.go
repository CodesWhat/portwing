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

// The key ID and role are cut to their own limits before the sink line is
// written, not only when the ring stores them.
func TestCallerIdentityIsBoundedInSinkAndRing(t *testing.T) {
	t.Parallel()
	bounded := func(n, limit int) string {
		if n <= limit {
			return strings.Repeat("k", n)
		}
		return strings.Repeat("k", limit-len(truncationMarker)) + truncationMarker
	}
	for _, over := range []int{-1, 0, 1, 1000} {
		sink := filepath.Join(t.TempDir(), "audit.log")
		l, closeAudit, err := New(sink, 4)
		if err != nil {
			t.Fatal(err)
		}
		keyID := strings.Repeat("k", maxIDBytes+over)
		role := strings.Repeat("k", maxRoleBytes+over)
		l.APIRequest("10.0.0.1", "GET", "/x", OutcomeAllowed, 200, 1, WithCaller(keyID, role))
		closeAudit()

		line := readSinkLines(t, sink)[0]
		rec := l.Records(0)[0]
		for _, c := range []struct{ name, sink, ring, want string }{
			{"key_id", line["key_id"].(string), rec.KeyID, bounded(len(keyID), maxIDBytes)},
			{"role", line["role"].(string), rec.Role, bounded(len(role), maxRoleBytes)},
		} {
			if c.sink != c.want || c.ring != c.want {
				t.Fatalf("limit%+d: %s is %d bytes in the sink and %d in the ring, want %d",
					over, c.name, len(c.sink), len(c.ring), len(c.want))
			}
		}
	}
}

// A cut that lands on a stray continuation byte backs up over the whole item
// before it, so no half sequence sits next to the marker. A cut that lands on a
// rune start keeps everything up to the budget.
func TestBoundFieldCutOnAStrayContinuationByte(t *testing.T) {
	t.Parallel()
	const limit = 32
	budget := limit - len(truncationMarker)
	stray := func(n int) string { return strings.Repeat("\x80", n) }
	tail := strings.Repeat("z", limit)
	a := func(n int) string { return strings.Repeat("a", n) }
	cases := []struct {
		name, value, want string
	}{
		{"strays end one short of the budget", a(10) + stray(budget-11) + tail, a(10) + stray(budget-11) + "z"},
		{"strays end at the budget", a(10) + stray(budget-10) + tail, a(10) + stray(budget-10)},
		{"one stray over the budget", a(10) + stray(budget-9) + tail, a(9)},
		{"many strays after ASCII", a(10) + stray(2*limit), a(9)},
		{"many strays after a line break", a(8) + "\n" + stray(2*limit), a(8)},
		{"many strays after a carriage return", a(8) + "\r" + stray(2*limit), a(8)},
	}
	for _, tc := range cases {
		if got, want := boundField(tc.value, limit), tc.want+truncationMarker; got != want {
			t.Errorf("%s: got %q, want %q", tc.name, got, want)
		}
	}
}

// Every plain ASCII byte costs one, a line break costs the two bytes of its
// escape, and anything from 0x80 up is left to the per-rune path.
func TestASCIIItemTable(t *testing.T) {
	t.Parallel()
	for c := 0; c < len(asciiItem); c++ {
		out, cost := string([]byte{byte(c)}), 1
		switch {
		case c == '\n':
			out, cost = `\n`, 2
		case c == '\r':
			out, cost = `\r`, 2
		case c >= utf8.RuneSelf:
			out, cost = "", 0
		}
		item := asciiItem[c]
		got := string([]byte{byte(item), byte(item >> 8)})[:item>>16]
		if got != out || int(item>>16) != cost {
			t.Errorf("asciiItem[%#02x] = %q cost %d, want %q cost %d", c, got, item>>16, out, cost)
		}
	}
}

// The clean prefix stops utf8.UTFMax short of the budget, before the first line
// break, and on a rune start; a value that ends first is taken whole.
func TestCleanPrefixLen(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		value  string
		budget int
		want   int
	}{
		{"no budget", "abc", 0, 0},
		{"budget of one rune", "abc", utf8.UTFMax, 0},
		{"one short of the value", "abc", 2 + utf8.UTFMax, 2},
		{"exactly the value", "abc", 3 + utf8.UTFMax, 3},
		{"one past the value", "abc", 4 + utf8.UTFMax, 3},
		{"far past the value", "abc", 100, 3},
		{"stops at a line break", "ab\ncd", 100, 2},
		{"backs up to a rune start", "aébcdef", 2 + utf8.UTFMax, 1},
		{"stray bytes back to the start", "\x80\x80\x80", 2 + utf8.UTFMax, 0},
		{"empty value", "", 100, 0},
	}
	for _, tc := range cases {
		if got := cleanPrefixLen(tc.value, tc.budget); got != tc.want {
			t.Errorf("%s: cleanPrefixLen(%q, %d) = %d, want %d", tc.name, tc.value, tc.budget, got, tc.want)
		}
	}
}
