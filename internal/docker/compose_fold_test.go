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
