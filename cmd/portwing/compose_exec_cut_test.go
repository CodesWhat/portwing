// SPDX-License-Identifier: MIT

package main

import "testing"

func TestCutAtRune(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		input string
		limit int
		want  string
	}{
		{"empty", "", 1, ""},
		{"zero", "é", 0, ""},
		{"short input", "é", 4, "é"},
		{"exact input", "é", 2, "é"},
		{"ASCII", "ab", 1, "a"},
		{"exact two-byte rune", "éa", 2, "é"},
		{"exact three-byte rune", "界a", 3, "界"},
		{"exact four-byte rune", "𐐀a", 4, "𐐀"},
		{"split at start", "éa", 1, ""},
		{"split after ASCII", "a界b", 3, "a"},
		{"split after three bytes of rune", "a𐐀b", 4, "a"},
		{"invalid lead byte", "a\xffb", 2, "a\xff"},
		{"invalid continuation bytes", "\x80\x80\x80\x80a", 4, "\x80\x80\x80\x80"},
		{"incomplete rune", "a\xe2\x82", 2, "a\xe2"},
		{"split replacement rune", "a�b", 3, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cutAtRune(tc.input, tc.limit); got != tc.want {
				t.Fatalf("cutAtRune(%q, %d) = %q, want %q", tc.input, tc.limit, got, tc.want)
			}
		})
	}
}
