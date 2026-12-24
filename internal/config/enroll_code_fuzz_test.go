// SPDX-License-Identifier: MIT

package config

import (
	"regexp"
	"strings"
	"testing"
)

// enrollCodeAccepted is the accept rule for a trimmed code, written apart from
// validateEnrollCode: 20 to 128 bytes of [A-Za-z0-9_-].
var enrollCodeAccepted = regexp.MustCompile(`^[A-Za-z0-9_-]{20,128}$`)

// FuzzValidateEnrollCode feeds arbitrary text, as it would arrive from
// ENROLL_CODE or the first read of ENROLL_CODE_FILE, to the enrollment code
// check. It may not panic, and a code is accepted exactly when the trimmed
// input is 20 to 128 bytes of [A-Za-z0-9_-], as that trimmed text; a blank
// input is "not configured" (empty, no error); anything else yields no partial
// code and an error that is one of the two fixed messages, so the code can
// never be echoed back.
func FuzzValidateEnrollCode(f *testing.F) {
	f.Add("Zx9-test_enroll-CODE-0123456789")
	f.Add("  Zx9-test_enroll-CODE-0123456789\n")
	f.Add("\tabcdefghijklmnopqrst\r\n")
	f.Add("")
	f.Add("   \n\t ")
	f.Add("abc")
	f.Add(strings.Repeat("a", 19))
	f.Add(strings.Repeat("a", 20))
	f.Add(strings.Repeat("a", 128))
	f.Add(strings.Repeat("a", 129))
	f.Add("has spaces in the code!!!!")
	f.Add("abcdefghij klmnopqrstuvw")
	f.Add("abcdefghijklmnopqrst\nabcdefghijklmnopqrst")
	f.Add("abcdefghijklmnopqrst\x00")
	f.Add("abcdefghijklmnopqrstué")
	f.Add(" abcdefghijklmnopqrst ")
	f.Add("　abcdefghijklmnopqrst")
	f.Add("-_-_-_-_-_-_-_-_-_-_")
	f.Add("abcdefghij.klmnopqrst")

	_, lenErr := validateEnrollCode("a")
	_, runeErr := validateEnrollCode(strings.Repeat("!", enrollCodeMinLen))
	if lenErr == nil || runeErr == nil {
		f.Fatal("baseline rejections did not fail")
	}

	f.Fuzz(func(t *testing.T, raw string) {
		code, err := validateEnrollCode(raw)
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || enrollCodeAccepted.MatchString(trimmed) {
			if err != nil || code != trimmed {
				t.Fatalf("validateEnrollCode(%q) = (%q, %v), want (%q, nil)", raw, code, err, trimmed)
			}
			return
		}
		if err == nil || code != "" {
			t.Fatalf("validateEnrollCode(%q) = (%q, %v), want a rejection with no code", raw, code, err)
		}
		if msg := err.Error(); msg != lenErr.Error() && msg != runeErr.Error() {
			t.Fatalf("validateEnrollCode(%q) error %q is not one of the fixed messages", raw, msg)
		}
	})
}
