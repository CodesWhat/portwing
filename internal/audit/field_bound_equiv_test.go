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

// TestBoundFieldCutWalkMatchesPerRuneWalk checks the cut walk against the
// per-rune reference on long clean runs broken by CR, LF, U+2028, U+2029,
// malformed UTF-8 and multi-byte runes, over values several times the limit
// with cuts that land on different kinds of item. It also checks that bounding
// the result again changes nothing.
func TestBoundFieldCutWalkMatchesPerRuneWalk(t *testing.T) {
	t.Parallel()
	pieces := []string{"\n", "\r", "\r\n", "\u2028", "\u2029", "é", "€", "😀", "\x80", "\xbf", "\xe2", "\xe2\x82", "\xf0\x9f\x98", "\xff", "\x00", "\t"}
	rng := rand.New(rand.NewPCG(7, 11))
	limits := []int{len(truncationMarker) + 1, len(truncationMarker) + 5, 40, 100, 255, 256, 600, maxTextBytes}
	for iter := 0; iter < 8000; iter++ {
		limit := limits[rng.IntN(len(limits))]
		target := limit/2 + rng.IntN(limit*3)
		var b strings.Builder
		for b.Len() < target {
			switch rng.IntN(3) {
			case 0:
				b.WriteString(strings.Repeat("p", rng.IntN(300)))
			case 1:
				b.WriteString(strings.Repeat("a", rng.IntN(5)))
			}
			b.WriteString(pieces[rng.IntN(len(pieces))])
		}
		v := b.String()
		if got, want := boundField(v, limit), boundFieldReference(v, limit); got != want {
			t.Fatalf("limit %d value %q:\n got %q\nwant %q", limit, v, got, want)
		}
		if got := boundField(boundField(v, limit), limit); got != boundField(v, limit) {
			t.Fatalf("limit %d value %q: second pass changed the result", limit, v)
		}
	}
	// Alternating and long escapes, for the walk's ASCII loop and buffer flushes.
	for _, unit := range []string{"a\n", "\n", "\r\n", "ab\r", "é\n"} {
		for _, reps := range []int{1, 20, 50, 4096} {
			v := strings.Repeat(unit, reps)
			for _, limit := range []int{20, 64, maxTextBytes} {
				if got, want := boundField(v, limit), boundFieldReference(v, limit); got != want {
					t.Fatalf("unit %q reps %d limit %d: got %d bytes, want %d", unit, reps, limit, len(got), len(want))
				}
			}
		}
	}
}

func TestIndexLineBreakMatchesLoop(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(3, 5))
	alphabet := []byte("ab/\n\r\t\x00\x0b\x0c\x0e\x80\xff")
	for iter := 0; iter < 20000; iter++ {
		n := rng.IntN(200)
		buf := make([]byte, n)
		for i := range buf {
			if rng.IntN(20) == 0 {
				buf[i] = alphabet[rng.IntN(len(alphabet))]
			} else {
				buf[i] = 'p'
			}
		}
		s := string(buf)
		if got, want := indexLineBreak(s), scanLineBreak(s, 0, len(s)); got != want {
			t.Fatalf("%q: got %d want %d", s, got, want)
		}
	}
}
