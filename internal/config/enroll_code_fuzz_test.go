// SPDX-License-Identifier: MIT

package config

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzValidateEnrollCode feeds arbitrary text, as it would arrive from
// ENROLL_CODE or the first read of ENROLL_CODE_FILE, to the enrollment code
// check. It may not panic, and the verdict has to hold together: an accepted
// code is the trimmed input, 20 to 128 bytes of [A-Za-z0-9_-], and checks
// again to itself; a blank input is "not configured" (empty, no error); a
// rejected input yields no partial code and an error that is one of the two
// fixed messages, so the code can never be echoed back.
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

	_, lenErr := validateEnrollCode("a")
	_, runeErr := validateEnrollCode(strings.Repeat("!", enrollCodeMinLen))
	if lenErr == nil || runeErr == nil {
		f.Fatal("baseline rejections did not fail")
	}

	f.Fuzz(func(t *testing.T, raw string) {
		code, err := validateEnrollCode(raw)
		trimmed := strings.TrimSpace(raw)
		if err != nil {
			if code != "" {
				t.Fatalf("validateEnrollCode(%q) returned partial code %q with error %v", raw, code, err)
			}
			if trimmed == "" {
				t.Fatalf("validateEnrollCode(%q) rejected a blank input: %v", raw, err)
			}
			if msg := err.Error(); msg != lenErr.Error() && msg != runeErr.Error() {
				t.Fatalf("validateEnrollCode(%q) error %q is not one of the fixed messages", raw, msg)
			}
			return
		}
		if trimmed == "" {
			if code != "" {
				t.Fatalf("validateEnrollCode(%q) = %q for a blank input", raw, code)
			}
			return
		}
		if code != trimmed {
			t.Fatalf("validateEnrollCode(%q) = %q, want the trimmed input %q", raw, code, trimmed)
		}
		if len(code) < enrollCodeMinLen || len(code) > enrollCodeMaxLen {
			t.Fatalf("validateEnrollCode(%q) accepted a %d byte code", raw, len(code))
		}
		for i := 0; i < len(code); i++ {
			if c := code[i]; c >= utf8.RuneSelf || !isEnrollCodeRune(rune(c)) {
				t.Fatalf("validateEnrollCode(%q) accepted byte %q at %d", raw, c, i)
			}
		}
		again, err := validateEnrollCode(code)
		if err != nil || again != code {
			t.Fatalf("validateEnrollCode is not idempotent: %q -> %q, then (%q, %v)", raw, code, again, err)
		}
	})
}
