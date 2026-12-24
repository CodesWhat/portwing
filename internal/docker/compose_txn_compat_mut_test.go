// SPDX-License-Identifier: MIT

package docker

import "testing"

// compatDisplacedNumber reads the number out of a displaced name, and only out
// of a name made of this operation's prefix and plain decimal digits. The cases
// sit on both sides of each edge: the longest and shortest digit runs, and the
// characters just outside '0' and '9'.
func TestCompatDisplacedNumberReadsOnlyPlainDigits(t *testing.T) {
	const opID = "0123456789abcdef"
	prefix := compatDisplacedPrefix + opID + "-"
	cases := []struct {
		name   string
		digits string
		want   int
		ok     bool
	}{
		{"zero", "0", 0, true},
		{"nine", "9", 9, true},
		{"ten", "10", 10, true},
		{"ninety", "90", 90, true},
		{"nine digits", "123456789", 123456789, true},
		{"nine digits of zeros and nines", "909090909", 909090909, true},
		{"ten digits", "1234567890", 0, false},
		{"empty", "", 0, false},
		{"below zero", "1/", 0, false},
		{"above nine", "1:", 0, false},
		{"letter", "1a", 0, false},
		{"sign", "-1", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n, ok := compatDisplacedNumber(opID, prefix+tc.digits)
			if n != tc.want || ok != tc.ok {
				t.Fatalf("compatDisplacedNumber(%q) = %d, %v, want %d, %v", prefix+tc.digits, n, ok, tc.want, tc.ok)
			}
		})
	}
	if _, ok := compatDisplacedNumber(opID, compatDisplacedPrefix+"fedcba9876543210-1"); ok {
		t.Fatal("a name of another operation was read as this one's")
	}
	if _, ok := compatDisplacedNumber(opID, "compose.yaml"); ok {
		t.Fatal("a name without the displaced prefix was read")
	}
}
