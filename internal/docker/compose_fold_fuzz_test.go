// SPDX-License-Identifier: MIT

package docker

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// FuzzFoldStackKey feeds arbitrary paths to the fold that makes a stack path a
// lock identity and compares journal owners. The fast path for ASCII has to
// give what the full fold gives (NFC, Unicode case fold, NFC again, with no
// shortcut), the result has to be stable when folded again, and for ASCII it
// is the lowercase. A case change never moves an ASCII path to another lock,
// and a valid UTF-8 path takes the same lock in its NFC and NFD spellings,
// which is the guarantee case- and normalization-insensitive volumes need.
// Output stays within a fixed multiple of the input, and valid UTF-8 stays
// valid.
//
// The file is self-contained on purpose: ClusterFuzzLite lifts only the
// _test.go file that holds the Fuzz function into a package build.
func FuzzFoldStackKey(f *testing.F) {
	f.Add("")
	f.Add("/")
	f.Add("app")
	f.Add("APP")
	f.Add("/srv/Stacks/Team/MyApp")
	f.Add("a-B_c.D/e")
	f.Add("Café")
	f.Add("Café")
	f.Add("CAFÉ")
	f.Add("straße")
	f.Add("STRASSE")
	f.Add("K")
	f.Add("K")
	f.Add("İstanbul")
	f.Add("team/Ångström")
	f.Add("ΐ")
	f.Add("ΐ")
	f.Add("ΐ")
	f.Add("ͅ")
	f.Add("áͅ")
	f.Add("ẞ")
	f.Add("ﬃ")
	f.Add("ᾈ")
	f.Add("\xff\xfe/App")
	f.Add("a\x00B")
	f.Add("\x80")
	f.Add(strings.Repeat("A", 256))
	f.Add(strings.Repeat("ß", 1024))
	f.Add(strings.Repeat("ΐ", 512))

	// The fold as specified, without the ASCII shortcut or the pooled Caser.
	// cases.Fold swaps the case of Cherokee letters, so each is then mapped to
	// the capital that Unicode's case folding table gives.
	reference := func(path string) string {
		folded := cases.Fold().String(norm.NFC.String(path))
		var b strings.Builder
		for i := 0; i < len(folded); {
			r, w := utf8.DecodeRuneInString(folded[i:])
			if unicode.Is(unicode.Cherokee, r) {
				b.WriteRune(unicode.ToUpper(r))
			} else {
				b.WriteString(folded[i : i+w])
			}
			i += w
		}
		return norm.NFC.String(b.String())
	}

	f.Fuzz(func(t *testing.T, path string) {
		got := foldStackKey(path)

		if want := reference(path); got != want {
			t.Fatalf("foldStackKey(%q) = %q, full fold gives %q", path, got, want)
		}

		if again := foldStackKey(got); again != got {
			t.Fatalf("foldStackKey is not stable: %q folds to %q, which folds to %q", path, got, again)
		}

		if len(got) > 6*len(path) {
			t.Fatalf("foldStackKey(%q) is %d bytes for %d bytes of input", path, len(got), len(path))
		}

		if isASCII(path) {
			if want := strings.ToLower(path); got != want {
				t.Fatalf("foldStackKey(%q) = %q, want the lowercase %q", path, got, want)
			}
			if upper := foldStackKey(strings.ToUpper(path)); upper != got {
				t.Fatalf("foldStackKey(%q) = %q but its uppercase folds to %q", path, got, upper)
			}
		}

		if utf8.ValidString(path) {
			if !utf8.ValidString(got) {
				t.Fatalf("foldStackKey(%q) = %q is not valid UTF-8", path, got)
			}
			if nfd := foldStackKey(norm.NFD.String(path)); nfd != got {
				t.Fatalf("NFD spelling of %q folds to %q, the path itself to %q", path, nfd, got)
			}
			if nfc := foldStackKey(norm.NFC.String(path)); nfc != got {
				t.Fatalf("NFC spelling of %q folds to %q, the path itself to %q", path, nfc, got)
			}
		}
	})
}
