// SPDX-License-Identifier: MIT

package docker

import (
	"math/rand/v2"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// slowFoldStackKey is the fold as specified, without the ASCII shortcut.
// cases.Fold swaps the case of Cherokee letters, so each one is then mapped to
// its capital, the form Unicode's case folding gives.
func slowFoldStackKey(path string) string {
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

func TestFoldStackKeyMatchesFullFold(t *testing.T) {
	t.Parallel()
	for _, p := range []string{
		"", "/", "app", "APP", "/srv/Stacks/Team/MyApp", "a-B_c.D/e",
		"Café", "Café", "CAFÉ", "straße", "STRASSE", "K", "K", "İstanbul", "team/Ångström",
	} {
		if got, want := foldStackKey(p), slowFoldStackKey(p); got != want {
			t.Errorf("foldStackKey(%q) = %q, want %q", p, got, want)
		}
	}
	// Every ASCII byte alone, and random strings over all of ASCII.
	for c := range 128 {
		p := "x" + string(rune(c)) + "Y"
		if got, want := foldStackKey(p), slowFoldStackKey(p); got != want {
			t.Errorf("foldStackKey(%q) = %q, want %q", p, got, want)
		}
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 2000 {
		b := make([]byte, rng.IntN(40))
		for i := range b {
			b[i] = byte(rng.IntN(128))
		}
		if got, want := foldStackKey(string(b)), slowFoldStackKey(string(b)); got != want {
			t.Fatalf("foldStackKey(%q) = %q, want %q", b, got, want)
		}
	}
}

// cases.Fold swaps the case of Cherokee letters instead of folding them, so
// without foldCherokee the capital and small spellings of one name, a single
// directory on a case-insensitive volume, took two locks.
func TestFoldStackKeyCherokeeCaseVariantsShareOneKey(t *testing.T) {
	t.Parallel()
	for _, pair := range [][2]string{
		{"\u13a0", "\uab70"},
		{"\u13d5", "\uaba5"},
		{"\u13f0", "\u13f8"},
		{"/s/\u13a0\u13d5/App", "/s/\uab70\uaba5/APP"},
		{"/s/\u13a0\uaba5", "/s/\uab70\u13d5"},
	} {
		a, b := foldStackKey(pair[0]), foldStackKey(pair[1])
		if a != b {
			t.Errorf("foldStackKey(%q) = %q but foldStackKey(%q) = %q", pair[0], a, pair[1], b)
		}
		if again := foldStackKey(a); again != a {
			t.Errorf("foldStackKey(%q) = %q is not stable, it folds again to %q", pair[0], a, again)
		}
		if want := slowFoldStackKey(pair[0]); a != want {
			t.Errorf("foldStackKey(%q) = %q, want %q", pair[0], a, want)
		}
	}
}

func TestFoldStackKeyConcurrent(t *testing.T) {
	t.Parallel()
	done := make(chan struct{})
	for range 8 {
		go func() {
			defer func() { done <- struct{}{} }()
			for range 500 {
				if got, want := foldStackKey("/s/Team/Café/APP"), slowFoldStackKey("/s/Team/Café/APP"); got != want {
					t.Errorf("foldStackKey = %q, want %q", got, want)
					return
				}
			}
		}()
	}
	for range 8 {
		<-done
	}
}

// TestFoldStackKeyLowercaseASCIIDoesNotAllocate pins the per-request path: the
// names Drydock generates are lowercase ASCII.
func TestFoldStackKeyLowercaseASCIIDoesNotAllocate(t *testing.T) {
	if n := testing.AllocsPerRun(100, func() { _ = foldStackKey("/srv/stacks/team/app") }); n != 0 {
		t.Fatalf("foldStackKey allocates %v times, want 0", n)
	}
}

// A lone 0x80 byte is the first non-ASCII value: it must take the full fold,
// which does not treat it as ASCII, rather than the lowercase shortcut.
func TestFoldStackKeyBoundaryByteTakesFullFold(t *testing.T) {
	t.Parallel()
	for _, p := range []string{"\x80", "a\x80B", "\x7f", "A\x7fB", "\xc2\x80X", "\xff"} {
		if got, want := foldStackKey(p), slowFoldStackKey(p); got != want {
			t.Errorf("foldStackKey(%q) = %q, want %q", p, got, want)
		}
	}
	if isASCII("\x80") || !isASCII("\x7f") {
		t.Errorf("isASCII boundary wrong: 0x80 = %v, 0x7f = %v", isASCII("\x80"), isASCII("\x7f"))
	}
}

// With nothing pending, unresolvedFor must skip the fold of its own path
// instead of paying for it on every request.
func TestUnresolvedForSkipsFoldWhenNothingPending(t *testing.T) {
	cm := &ComposeManager{txnPending: map[string]string{}}
	if n := testing.AllocsPerRun(100, func() { _, _ = cm.unresolvedFor("Team/APP") }); n != 0 {
		t.Fatalf("unresolvedFor allocates %v times with nothing pending, want 0", n)
	}
	cm.txnPending["op"] = "TEAM/app"
	if overlapping, _ := cm.unresolvedFor("team/App"); len(overlapping) != 1 {
		t.Fatalf("pending owner not matched through the fold: %v", overlapping)
	}
}
