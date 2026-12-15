// SPDX-License-Identifier: MIT

package audit

import (
	"math/rand/v2"
	"strings"
	"testing"
	"unicode/utf8"

	applog "github.com/codeswhat/portwing/internal/log"
)

// boundFieldReference is boundField's per-rune walk over the whole value, the
// form the bulk-copied prefix replaced. It is the oracle for the equivalence
// test below.
func boundFieldReference(value string, limit int) string {
	if len(value) <= limit {
		if !strings.ContainsAny(value, "\n\r") {
			return value
		}
		escaped := applog.Sanitize(value)
		if len(escaped) <= limit {
			return escaped
		}
	}
	budget := limit - len(truncationMarker)
	out := make([]byte, 0, limit)
	lastStart := 0
	i := 0
	for i < len(value) {
		r, size := utf8.DecodeRuneInString(value[i:])
		cost := size
		if r == '\n' || r == '\r' {
			cost = 2
		}
		if len(out)+cost > budget {
			break
		}
		if utf8.RuneStart(value[i]) {
			lastStart = len(out)
		}
		switch r {
		case '\n':
			out = append(out, `\n`...)
		case '\r':
			out = append(out, `\r`...)
		default:
			out = append(out, value[i:i+size]...)
		}
		i += size
	}
	if i < len(value) && !utf8.RuneStart(value[i]) {
		out = out[:lastStart]
	}
	return string(out) + truncationMarker
}

func TestBoundFieldMatchesPerRuneWalk(t *testing.T) {
	t.Parallel()
	pieces := []string{"a", "b", "/", "\n", "\r", "\r\n", "é", "€", "😀", "\x80", "\xe2", "\xe2\x82", "\xf0\x9f", "\xff"}
	rng := rand.New(rand.NewPCG(1, 2))
	limits := []int{len(truncationMarker) + 1, 16, 17, 40, 64, 255, 256, maxTextBytes}
	for iter := 0; iter < 6000; iter++ {
		limit := limits[rng.IntN(len(limits))]
		n := rng.IntN(limit/2 + 8)
		if iter%3 == 0 {
			n = limit + rng.IntN(64) // around the limit
		}
		// Mostly clean runs with the odd line break or malformed byte, so the
		// bulk prefix and the walk both get exercised, and the cut lands on
		// every kind of item.
		var b strings.Builder
		weight := rng.IntN(4)
		for b.Len() < n {
			if rng.IntN(12) < weight {
				b.WriteString(pieces[rng.IntN(len(pieces))])
			} else {
				b.WriteByte('p')
			}
		}
		v := b.String()
		if got, want := boundField(v, limit), boundFieldReference(v, limit); got != want {
			t.Fatalf("limit %d value %q:\n got %q\nwant %q", limit, v, got, want)
		}
	}
	// A multi-byte rune across every offset of the cut, with and without a line
	// break before it.
	cut := maxTextBytes - len(truncationMarker)
	for pad := cut - 8; pad <= cut+1; pad++ {
		for _, lead := range []string{"", "\n", "\r"} {
			for _, r := range []string{"é", "€", "😀", "\x80", "\xe2\x82"} {
				v := lead + strings.Repeat("a", pad) + r + strings.Repeat("a", 40)
				if got, want := boundField(v, maxTextBytes), boundFieldReference(v, maxTextBytes); got != want {
					t.Fatalf("pad %d lead %q rune %q: got %d bytes, want %d", pad, lead, r, len(got), len(want))
				}
			}
		}
	}
}
