// SPDX-License-Identifier: MIT

package docker

import (
	"regexp"
	"strings"
	"testing"
)

// timeoutHeaderShape is the whole accepted grammar of X-Portwing-Timeout-Ms:
// one to seven ASCII digits and nothing else.
var timeoutHeaderShape = regexp.MustCompile(`^[0-9]{1,7}$`)

// FuzzParseTimeoutHeader feeds arbitrary header values to the request-timeout
// hint parser. The header is attacker-controlled, so the parser may not panic,
// may accept exactly the documented grammar, and when it declines it must
// report no hint at all: a zero duration, never a partial parse.
func FuzzParseTimeoutHeader(f *testing.F) {
	f.Add("")
	f.Add("0")
	f.Add("1")
	f.Add("30000")
	f.Add("0000001")
	f.Add("9999999")
	f.Add("10000000")
	f.Add("-1")
	f.Add("+5")
	f.Add("1.5")
	f.Add("1e3")
	f.Add("0x10")
	f.Add(" 5")
	f.Add("5 ")
	f.Add("5\x00")
	f.Add("\x00")
	f.Add("٥٦")
	f.Add("１２")
	f.Add(strings.Repeat("9", 4096))
	f.Add("1234567\n")

	f.Fuzz(func(t *testing.T, value string) {
		ms, ok := ParseTimeoutHeader(value)
		if want := timeoutHeaderShape.MatchString(value); ok != want {
			t.Fatalf("ParseTimeoutHeader(%q) ok = %v, want %v", value, ok, want)
		}
		if !ok {
			if ms != 0 {
				t.Fatalf("ParseTimeoutHeader(%q) declined with ms = %d, want 0", value, ms)
			}
			return
		}
		if ms < 0 || ms > 9999999 {
			t.Fatalf("ParseTimeoutHeader(%q) = %d, outside the seven-digit range", value, ms)
		}
		// The digits are the value: reading them back by hand must agree.
		var want int64
		for i := 0; i < len(value); i++ {
			want = want*10 + int64(value[i]-'0')
		}
		if ms != want {
			t.Fatalf("ParseTimeoutHeader(%q) = %d, want %d", value, ms, want)
		}
	})
}
