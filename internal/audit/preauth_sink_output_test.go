// SPDX-License-Identifier: MIT

package audit

import (
	"path/filepath"
	"strings"
	"testing"
)

// The pre-auth sink path (denied API requests with no key, budgeted requests,
// auth failures and rate-limit blocks) writes the actor, method and path that
// boundField already cut at 256, 64 and 4096 bytes. These cases pin the exact
// text on the sink so a second cut in front of the sink can neither add nor
// remove anything.
func TestPreAuthSinkOutputIsBoundedOnce(t *testing.T) {
	t.Parallel()

	const (
		actorCap  = 256
		methodCap = 64
		pathCap   = 4096
		marker    = "[truncated]"
	)
	type fields struct{ actor, method, path string }
	cases := []struct {
		name string
		in   fields
		want fields
	}{
		{
			name: "within limits is untouched",
			in:   fields{"10.0.0.1", "GET", "/api/v1/containers"},
			want: fields{"10.0.0.1", "GET", "/api/v1/containers"},
		},
		{
			name: "exactly at every limit is untouched",
			in:   fields{strings.Repeat("a", actorCap), strings.Repeat("m", methodCap), strings.Repeat("p", pathCap)},
			want: fields{strings.Repeat("a", actorCap), strings.Repeat("m", methodCap), strings.Repeat("p", pathCap)},
		},
		{
			name: "one byte over every limit is cut with the marker",
			in:   fields{strings.Repeat("a", actorCap+1), strings.Repeat("m", methodCap+1), strings.Repeat("p", pathCap+1)},
			want: fields{
				strings.Repeat("a", actorCap-len(marker)) + marker,
				strings.Repeat("m", methodCap-len(marker)) + marker,
				strings.Repeat("p", pathCap-len(marker)) + marker,
			},
		},
		{
			name: "megabyte values are cut to the limit",
			in:   fields{strings.Repeat("a", 1<<20), strings.Repeat("m", 1<<20), strings.Repeat("p", 1<<20)},
			want: fields{
				strings.Repeat("a", actorCap-len(marker)) + marker,
				strings.Repeat("m", methodCap-len(marker)) + marker,
				strings.Repeat("p", pathCap-len(marker)) + marker,
			},
		},
		{
			name: "LF and CR are escaped within the limit",
			in:   fields{"a\nb", "G\rT", "/x\r\ny\nz"},
			want: fields{`a\nb`, `G\rT`, `/x\r\ny\nz`},
		},
		{
			name: "escaped newlines are cut when the input fits",
			in:   fields{"", "", strings.Repeat("\n", pathCap)},
			want: fields{"", "", strings.Repeat(`\n`, (pathCap-len(marker))/2) + marker},
		},
		{
			name: "escaped newlines are cut when the input exceeds the limit",
			in:   fields{"", "", strings.Repeat("\n", pathCap+1)},
			want: fields{"", "", strings.Repeat(`\n`, (pathCap-len(marker))/2) + marker},
		},
		{
			name: "U+2028 and U+2029 survive",
			in:   fields{"a b", "G T", "/x y z"},
			want: fields{"a b", "G T", "/x y z"},
		},
		{
			name: "invalid UTF-8 is written as the replacement rune",
			in:   fields{"a\xffb", "G\xc3", "/x\xe2\x80"},
			want: fields{"a�b", "G�", "/x��"},
		},
		{
			name: "oversized invalid UTF-8 is cut then replaced",
			in:   fields{strings.Repeat("\xff", actorCap+1), strings.Repeat("\xff", methodCap+1), strings.Repeat("\xff", pathCap+1)},
			want: fields{
				strings.Repeat("�", actorCap-len(marker)) + marker,
				strings.Repeat("�", methodCap-len(marker)) + marker,
				strings.Repeat("�", pathCap-len(marker)) + marker,
			},
		},
		{
			name: "a cut that lands inside a rune backs up to its start",
			in:   fields{strings.Repeat("é", actorCap), strings.Repeat("é", methodCap), strings.Repeat("é", pathCap)},
			want: fields{
				strings.Repeat("é", (actorCap-len(marker))/2) + marker,
				strings.Repeat("é", (methodCap-len(marker))/2) + marker,
				strings.Repeat("é", (pathCap-len(marker))/2) + marker,
			},
		},
	}

	entries := []struct {
		name string
		log  func(l *Logger, in fields)
	}{
		{"api denied without key", func(l *Logger, in fields) {
			l.APIRequest(in.actor, in.method, in.path, OutcomeDenied, 401, 1)
		}},
		{"api budgeted", func(l *Logger, in fields) {
			l.APIRequest(in.actor, in.method, in.path, OutcomeDenied, 429, 1, WithBudgeted(), WithKeyID("k1"))
		}},
		{"api authenticated", func(l *Logger, in fields) {
			l.APIRequest(in.actor, in.method, in.path, "ok", 200, 1, WithKeyID("k1"))
		}},
		{"auth failure", func(l *Logger, in fields) { l.AuthFailure(in.actor, in.method, in.path) }},
		{"rate limited", func(l *Logger, in fields) { l.RateLimited(in.actor, in.method, in.path) }},
	}

	for _, entry := range entries {
		for _, tc := range cases {
			t.Run(entry.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				sink := filepath.Join(t.TempDir(), "audit.log")
				l, closeAudit, err := New(sink, 4)
				if err != nil {
					t.Fatal(err)
				}
				entry.log(l, tc.in)
				closeAudit()

				lines := readSinkLines(t, sink)
				if len(lines) != 1 {
					t.Fatalf("sink has %d lines, want 1", len(lines))
				}
				got := fields{
					actor:  lines[0]["actor"].(string),
					method: lines[0]["method"].(string),
					path:   lines[0]["path"].(string),
				}
				if got != tc.want {
					t.Fatalf("sink fields differ\nactor  got %q want %q\nmethod got %q want %q\npath   got %q want %q",
						trunc(got.actor), trunc(tc.want.actor), trunc(got.method), trunc(tc.want.method), trunc(got.path), trunc(tc.want.path))
				}
			})
		}
	}
}

func trunc(s string) string {
	if len(s) > 80 {
		return s[:40] + "..." + s[len(s)-40:]
	}
	return s
}
