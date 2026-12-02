// SPDX-License-Identifier: MIT

package audit

import (
	"strconv"
	"strings"
	"testing"
)

// FuzzParseCursor feeds arbitrary cursor text, straight from the export
// endpoint's query string, to the cursor decoder. It may not panic, and a
// cursor it accepts must say what it decoded: the sequence is the cursor's
// trailing digits, an epoch-qualified cursor re-encodes through FormatCursor
// and decodes back to the same pair, and a bare number is the pre-generation
// form with no epoch and no dot.
func FuzzParseCursor(f *testing.F) {
	f.Add("")
	f.Add("0")
	f.Add("42")
	f.Add("007")
	f.Add("18446744073709551615")
	f.Add("18446744073709551616")
	f.Add("epoch.17")
	f.Add("a.b.c.5")
	f.Add(".5")
	f.Add("epoch.")
	f.Add("epoch.-1")
	f.Add("epoch.+1")
	f.Add("epoch.1_0")
	f.Add("epoch.0x10")
	f.Add("epoch. 1")
	f.Add("ep\x00och.1")
	f.Add("\x00")
	f.Add("époque.3")
	f.Add("٣")
	f.Add(strings.Repeat(".", 4096))
	f.Add(strings.Repeat("9", 4096))

	f.Fuzz(func(t *testing.T, raw string) {
		epoch, seq, err := parseCursor(raw)
		if err != nil {
			return
		}
		numeric := raw[strings.LastIndexByte(raw, '.')+1:]
		if numeric == "" {
			t.Fatalf("parseCursor(%q) accepted a cursor with no sequence", raw)
		}
		if want := strings.TrimLeft(numeric, "0"); strconv.FormatUint(seq, 10) != want && (want != "" || seq != 0) {
			t.Fatalf("parseCursor(%q) = (%q, %d), the sequence is not the cursor's digits", raw, epoch, seq)
		}
		if epoch == "" {
			// The bare, pre-generation form.
			if strings.Contains(raw, ".") {
				t.Fatalf("parseCursor(%q) returned an empty epoch for a dotted cursor", raw)
			}
			return
		}
		formatted := FormatCursor(epoch, seq)
		epoch2, seq2, err := parseCursor(formatted)
		if err != nil || epoch2 != epoch || seq2 != seq {
			t.Fatalf("cursor (%q, %d) does not survive FormatCursor: %q decodes to (%q, %d, %v)", epoch, seq, formatted, epoch2, seq2, err)
		}
	})
}
