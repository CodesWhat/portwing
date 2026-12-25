// SPDX-License-Identifier: MIT

package docker

import (
	"regexp"
	"strings"
	"testing"
)

// composeVersionShape is the whole accepted form of a parsed Compose version:
// a major.minor.patch triple of ASCII digits, then an optional suffix of the
// characters a pre-release or build tag uses.
var composeVersionShape = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+[0-9A-Za-z.+_-]*$`)

// FuzzParseComposeVersion feeds arbitrary `docker compose version` output to
// the version parser. The output comes from an executable the operator chose
// but whose text is free-form, and the result is compared against the tested
// range and logged. The parser may not panic, and its result is either empty
// (no version found) or a well-formed major.minor.patch that appears in the
// output as written, never a partial or invented one.
//
// The file is self-contained on purpose: ClusterFuzzLite lifts only the
// _test.go file that holds the Fuzz function into a package build.
func FuzzParseComposeVersion(f *testing.F) {
	f.Fuzz(func(t *testing.T, out string) {
		got := parseComposeVersion(out)
		if got == "" {
			return
		}
		if !composeVersionShape.MatchString(got) {
			t.Fatalf("parseComposeVersion(%q) = %q, not a major.minor.patch version", out, got)
		}
		if !strings.Contains(out, got) {
			t.Fatalf("parseComposeVersion(%q) = %q, which is not in the output", out, got)
		}
		// Parsing what it returned has to give the same answer back.
		if again := parseComposeVersion(got); again != got {
			t.Fatalf("parseComposeVersion(%q) = %q, but the result parses to %q", out, got, again)
		}
	})
}
