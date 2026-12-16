// SPDX-License-Identifier: MIT

package docker

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// FuzzParseDisplaced feeds arbitrary operation ids and entry names to
// parseDisplaced, which recovery and settle use to decide whether a file in a
// stack directory is one of this operation's asides. A workload that can write
// its stack directory can plant any name, so the parser is input handling.
// Nothing may panic, and these properties hold.
//
// A name is read exactly when it is the displaced prefix, the operation id, a
// dash and one to nine ASCII digits, and the number is those digits. Every
// number below a billion round-trips through displacedName. The reader never
// accepts a name with a sign, a space, another operation's id or a tenth digit
// (a name made of the fuzzed text is held to the same reference). And
// asideInRange is the change index and slot split of the number: a name is in
// range exactly when its slot is below displacedSlots and its index is below
// the count of changes the journal backed up.
//
// The file is self-contained on purpose: ClusterFuzzLite lifts only the
// _test.go file that holds the Fuzz function into a package build.
func FuzzParseDisplaced(f *testing.F) {
	digits := regexp.MustCompile(`^[0-9]{1,9}$`)

	f.Fuzz(func(t *testing.T, opID, name string, n uint32, backed uint16) {
		// A name made of the fuzzed text, and the canonical name for n.
		for _, candidate := range []string{name, displacedPrefix + opID + "-" + name, displacedName(opID, int(n))} {
			got, ok := parseDisplaced(opID, candidate)
			want, wantOK := referenceParseDisplaced(digits, opID, candidate)
			if ok != wantOK || (ok && got != want) {
				t.Fatalf("parseDisplaced(%q, %q) = (%d, %v), reference = (%d, %v)", opID, candidate, got, ok, want, wantOK)
			}
		}

		if n < 1_000_000_000 {
			got, ok := parseDisplaced(opID, displacedName(opID, int(n)))
			if !ok || got != int(n) {
				t.Fatalf("parseDisplaced of displacedName(%q, %d) = (%d, %v)", opID, n, got, ok)
			}
		} else if _, ok := parseDisplaced(opID, displacedName(opID, int(n))); ok {
			t.Fatalf("parseDisplaced accepted %q, which has more than nine digits", displacedName(opID, int(n)))
		}

		// A parsed number is in range for a journal that backed up `backed`
		// changes exactly when its slot and index are, by shifting and
		// masking rather than the division the code uses.
		d := &displacer{j: &txnJournal{Backed: int(backed)}}
		slot, index := int(n)>>16, int(n)&(displacedStride-1)
		if displacedStride != 1<<16 {
			t.Skip("displacedStride is no longer a power of two")
		}
		if got, want := d.asideInRange(int(n)), slot < displacedSlots && index < int(backed); got != want {
			t.Fatalf("asideInRange(%d) = %v with %d backed, want %v (slot %d, index %d)", n, got, backed, want, slot, index)
		}
	})
}

// referenceParseDisplaced is the plain reading parseDisplaced must agree with.
func referenceParseDisplaced(digits *regexp.Regexp, opID, name string) (int, bool) {
	rest, ok := strings.CutPrefix(name, ".portwing-displaced-"+opID+"-")
	if !ok || !digits.MatchString(rest) {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	return n, err == nil
}
