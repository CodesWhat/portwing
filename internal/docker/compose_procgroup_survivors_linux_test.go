// SPDX-License-Identifier: MIT

//go:build linux

package docker

import "testing"

// The minimum a stat line needs after comm is exactly three fields (state,
// ppid, pgrp), and comm's closing paren may be the very first byte when the
// line has no pid or name in front of it.
func TestParseProcStatBoundaries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		in    string
		state byte
		pgrp  int
		ok    bool
	}{
		{"exactly three fields after comm", "5 (x) S 1 42", 'S', 42, true},
		{"closing paren at index zero", ") R 1 99", 'R', 99, true},
		{"two fields after comm", "5 (x) S 1", 0, 0, false},
		{"nothing after comm", "5 (x)", 0, 0, false},
	} {
		state, pgrp, ok := parseProcStat([]byte(tc.in))
		if state != tc.state || pgrp != tc.pgrp || ok != tc.ok {
			t.Errorf("%s: got (%c, %d, %v), want (%c, %d, %v)", tc.name, state, pgrp, ok, tc.state, tc.pgrp, tc.ok)
		}
	}
}
