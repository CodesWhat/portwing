// SPDX-License-Identifier: MIT

package banner

import (
	"strings"
	"testing"
)

// Zero and negative widths (no TTY) hand the block back untouched, even when
// the block has no trailing newline and so would change if it were rebuilt.
func TestCenterArtNonPositiveColsReturnsBlockUnchanged(t *testing.T) {
	t.Parallel()
	for _, cols := range []int{0, -1, -80} {
		for _, block := range []string{"abcd\nefgh", "", "\n\n"} {
			if got := centerArt(block, cols); got != block {
				t.Fatalf("centerArt(%q, %d) = %q, want the block unchanged", block, cols, got)
			}
		}
	}
}

// A terminal exactly as wide as the art is "no wider than the art", so the
// block comes back byte-for-byte. Without a trailing newline the rebuilt
// block would differ, which is what makes the boundary observable.
func TestCenterArtExactWidthKeepsMissingTrailingNewline(t *testing.T) {
	t.Parallel()
	block := "abcd\nefgh"
	if got := centerArt(block, 4); got != block {
		t.Fatalf("centerArt(%q, 4) = %q, want the block unchanged", block, got)
	}
}

// The pad is (cols-maxw)/2 spaces, integer division, and the widest row sets
// maxw. Every case compares the whole output so a wrong pad width shows up.
func TestCenterArtPadsHalfTheSlack(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		block string
		cols  int
		want  string
	}{
		{"even slack", "abcd\nefgh\n", 20, strings.Repeat(" ", 8) + "abcd\n" + strings.Repeat(" ", 8) + "efgh\n"},
		{"odd slack rounds down", "abcd\nefgh\n", 21, strings.Repeat(" ", 8) + "abcd\n" + strings.Repeat(" ", 8) + "efgh\n"},
		{"one column wider pads nothing", "abcd\nefgh\n", 5, "abcd\nefgh\n"},
		{"two columns wider pads one", "abcd\nefgh\n", 6, " abcd\n efgh\n"},
		{"widest row wins", "ab\nabcdef\nabc\n", 10, "  ab\n  abcdef\n  abc\n"},
		{"first row widest", "abcdef\nab\n", 10, "  abcdef\n  ab\n"},
		{"ansi codes do not count", "\x1b[31mabcd\x1b[0m\nefgh\n", 12, "    \x1b[31mabcd\x1b[0m\n    efgh\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := centerArt(tt.block, tt.cols); got != tt.want {
				t.Fatalf("centerArt(%q, %d) = %q, want %q", tt.block, tt.cols, got, tt.want)
			}
		})
	}
}
