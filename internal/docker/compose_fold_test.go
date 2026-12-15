// SPDX-License-Identifier: MIT

package docker

import (
	"math/rand/v2"
	"testing"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// slowFoldStackKey is the fold as specified, without the ASCII shortcut.
func slowFoldStackKey(path string) string {
	return norm.NFC.String(cases.Fold().String(norm.NFC.String(path)))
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
