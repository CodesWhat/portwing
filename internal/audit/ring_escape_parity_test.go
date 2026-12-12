// SPDX-License-Identifier: MIT

package audit

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// The ring and the sink hold the same escaped, capped value for a caller field,
// and the export decodes to exactly the sink's field. Escape bytes count toward
// the cap, a cut never lands inside a \n or \r pair or a UTF-8 rune, and the
// marker stays inside the cap.
func TestRingExportAndSinkAgreeOnEscapedCappedFields(t *testing.T) {
	t.Parallel()
	const limit = maxTextBytes
	budget := limit - len(truncationMarker)

	cases := []struct {
		name   string
		value  string
		cut    bool
		wantEq string
	}{
		{name: "plain", value: strings.Repeat("a", 100), wantEq: strings.Repeat("a", 100)},
		{name: "plain over cap", value: strings.Repeat("a", limit+50), cut: true},
		{name: "LF just below the cut", value: strings.Repeat("a", budget-3) + "\n" + strings.Repeat("b", 100), cut: true},
		{name: "LF exactly at the cut", value: strings.Repeat("a", budget-2) + "\n" + strings.Repeat("b", 100), cut: true},
		{name: "LF straddling the cut", value: strings.Repeat("a", budget-1) + "\n" + strings.Repeat("b", 100), cut: true},
		{name: "CR near the cut", value: strings.Repeat("a", budget-2) + "\r" + strings.Repeat("b", 100), cut: true},
		{name: "CR straddling the cut", value: strings.Repeat("a", budget-1) + "\r" + strings.Repeat("b", 100), cut: true},
		{name: "rune near the cut", value: strings.Repeat("a", budget-2) + "€" + strings.Repeat("b", 100), cut: true},
		{name: "rune straddling the cut", value: strings.Repeat("a", budget-1) + "€" + strings.Repeat("b", 100), cut: true},
		{name: "short with LF and CR", value: "a\nb\rc", wantEq: `a\nb\rc`},
		{name: "escaped form fits only by a hair", value: strings.Repeat("\n", limit/2), wantEq: strings.Repeat(`\n`, limit/2)},
		{name: "escaped form one over", value: strings.Repeat("\n", limit/2) + "x", cut: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sinkPath := filepath.Join(t.TempDir(), "audit.log")
			l, closeAudit, err := New(sinkPath, 8)
			if err != nil {
				t.Fatal(err)
			}
			l.ComposeOp("10.0.0.1", "up", "stack", OutcomeError, WithKeyID("k1"), WithStackDir(tc.value), WithReason(tc.value))
			l.APIRequest("10.0.0.1", "GET", tc.value, OutcomeAllowed, 200, 1)
			closeAudit()

			lines := readSinkLines(t, sinkPath)
			if len(lines) != 2 {
				t.Fatalf("sink has %d lines, want 2", len(lines))
			}

			req := httptest.NewRequest(http.MethodGet, "/_portwing/audit/export", nil)
			rr := httptest.NewRecorder()
			ServeExportHTTP(rr, req, l, nil)
			if rr.Code != http.StatusOK {
				t.Fatalf("export status = %d: %s", rr.Code, rr.Body.String())
			}
			var exported []map[string]any
			sc := bufio.NewScanner(strings.NewReader(rr.Body.String()))
			sc.Buffer(make([]byte, 0, 1<<20), 1<<20)
			for sc.Scan() {
				var m map[string]any
				if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
					t.Fatalf("export line is not JSON: %v", err)
				}
				exported = append(exported, m)
			}
			if len(exported) != 2 {
				t.Fatalf("export has %d records, want 2", len(exported))
			}

			check := func(key string, sink, exp map[string]any) {
				t.Helper()
				sv, ok1 := sink[key].(string)
				ev, ok2 := exp[key].(string)
				if !ok1 || !ok2 {
					t.Fatalf("%s missing: sink=%v export=%v", key, sink[key], exp[key])
				}
				if sv != ev {
					t.Fatalf("%s differs: sink %d bytes, export %d bytes", key, len(sv), len(ev))
				}
				if len(sv) > limit {
					t.Fatalf("%s is %d bytes, over the %d cap", key, len(sv), limit)
				}
				if !utf8.ValidString(sv) {
					t.Fatalf("%s is not valid UTF-8", key)
				}
				if strings.ContainsAny(sv, "\n\r") {
					t.Fatalf("%s holds a raw line break", key)
				}
				if tc.wantEq != "" && sv != tc.wantEq {
					t.Fatalf("%s = %q, want %q", key, sv, tc.wantEq)
				}
				if tc.cut {
					if !strings.HasSuffix(sv, truncationMarker) {
						t.Fatalf("%s lacks the truncation marker", key)
					}
					body := strings.TrimSuffix(sv, truncationMarker)
					if trailing := len(body) - len(strings.TrimRight(body, `\`)); trailing%2 == 1 && !strings.HasSuffix(tc.value[:min(len(tc.value), len(body))], `\`) {
						t.Fatalf("%s ends on a lone backslash before the marker", key)
					}
					if len(sv) < limit-3 {
						t.Fatalf("%s is %d bytes, cut far below the %d cap", key, len(sv), limit)
					}
				}
			}
			check("path", lines[1], exported[1])
			check("reason", lines[0], exported[0])
			check("stack_dir", lines[0], exported[0])
		})
	}
}

// boundField is idempotent: the ring runs it again on a value the logger
// already bounded, and that second pass must not change anything.
func TestBoundFieldIsIdempotent(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"", "plain", "a\nb", strings.Repeat("\r\n", 5000), strings.Repeat("€\n", 3000)} {
		once := boundField(v, maxTextBytes)
		if twice := boundField(once, maxTextBytes); twice != once {
			t.Fatalf("second pass changed the value for input of %d bytes", len(v))
		}
		if len(once) > maxTextBytes {
			t.Fatalf("%d bytes over the cap", len(once))
		}
	}
}
