// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"bytes"
	"strconv"
	"testing"
)

// FuzzParseProcGroupState feeds arbitrary bytes to the /proc/<pid>/stat parser
// that tells a live member of the build's process group from a zombie. Nothing
// may panic, and two properties hold for any input.
//
// A raw input has to agree with a plain reference parse: split at the last ')'
// (comm, field 2, can hold spaces, newlines and parentheses), split the rest on
// ASCII whitespace, and take the state from the first field (one byte) and the
// process group from the third (a decimal int). Whatever the reference refuses,
// the parser refuses, and whatever it accepts gives the same state and group.
//
// And a line built around any comm has to give back the state and group it was
// built with, whatever the comm holds.
//
// The file is self-contained on purpose: ClusterFuzzLite lifts only the
// _test.go file that holds the Fuzz function into a package build.
func FuzzParseProcGroupState(f *testing.F) {
	f.Fuzz(func(t *testing.T, raw, comm []byte, state byte, pgrp int) {
		gotState, gotPgrp, gotOK := parseProcGroupState(raw)
		wantState, wantPgrp, wantOK := referenceProcGroupState(raw)
		if gotOK != wantOK || (gotOK && (gotState != wantState || gotPgrp != wantPgrp)) {
			t.Fatalf("parseProcGroupState = (%q, %d, %v), reference = (%q, %d, %v)\ninput: %q", gotState, gotPgrp, gotOK, wantState, wantPgrp, wantOK, raw)
		}

		// pid (comm) state ppid pgrp, then the rest of the line. A state of
		// ')' or white space would not be the field after the last ')'.
		if state == ')' || referenceProcSpace(state) {
			state = 'S'
		}
		line := []byte("4242 (")
		line = append(line, comm...)
		line = append(line, ") "...)
		line = append(line, state)
		line = append(line, " 1 "...)
		line = strconv.AppendInt(line, int64(pgrp), 10)
		line = append(line, " 34816 4242 4194560 0 0\n"...)
		s, g, ok := parseProcGroupState(line)
		if !ok || s != state || g != pgrp {
			t.Fatalf("parseProcGroupState = (%q, %d, %v), want (%q, %d, true)\nline: %q", s, g, ok, state, pgrp, line)
		}
	})
}

// referenceProcGroupState is the plain parse the real one must agree with.
func referenceProcGroupState(stat []byte) (byte, int, bool) {
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, 0, false
	}
	fields := bytes.FieldsFunc(stat[i+1:], func(r rune) bool { return r < 0x80 && referenceProcSpace(byte(r)) })
	if len(fields) < 3 || len(fields[0]) != 1 {
		return 0, 0, false
	}
	g, err := strconv.Atoi(string(fields[2]))
	if err != nil {
		return 0, 0, false
	}
	return fields[0][0], g, true
}

// referenceProcSpace is the ASCII white space a stat line is split on.
func referenceProcSpace(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	}
	return false
}
