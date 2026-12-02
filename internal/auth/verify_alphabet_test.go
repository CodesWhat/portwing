// SPDX-License-Identifier: MIT

package auth

import (
	"strings"
	"testing"
)

// Every byte value is checked against the RFC 4648 section 5 alphabet, so each
// range edge and its neighbour are pinned.
func TestIsRawURLBase64Byte(t *testing.T) {
	t.Parallel()
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	for i := 0; i < 256; i++ {
		c := byte(i)
		want := strings.IndexByte(alphabet, c) >= 0
		if got := isRawURLBase64Byte(c); got != want {
			t.Errorf("isRawURLBase64Byte(%q) = %v, want %v", c, got, want)
		}
	}
}

func TestIsRawURLBase64(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"", true},
		{"AA", true},
		{"AAA", true},
		{"AAAA", true},
		{"Zz09-_", true},
		{"A", false},     // length 1 mod 4 can never decode
		{"AAAAA", false}, // same
		{"AA==", false},  // padding is not part of the raw alphabet
		{"AA+A", false},
		{"AAA\n", false},
		{"AA@A", false}, // one below 'A'
		{"AA[A", false}, // one above 'Z'
		{"AA`A", false}, // one below 'a'
		{"AA{A", false}, // one above 'z'
		{"AA/A", false}, // one below '0'
		{"AA:A", false}, // one above '9'
		{"AAA\xff", false},
	} {
		if got := isRawURLBase64(tc.in); got != tc.want {
			t.Errorf("isRawURLBase64(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
