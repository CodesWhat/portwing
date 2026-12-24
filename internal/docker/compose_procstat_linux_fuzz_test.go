// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"bytes"
	"strconv"
	"testing"
)

// FuzzParseProcStat feeds arbitrary bytes to the /proc/<pid>/stat parser that
// liveGroupMembers uses to count the live members of a build's process group.
// Nothing may panic, and a parse has to agree with the documented layout: the
// state and group are the first and third fields after the last ')', the state
// is one byte, and the group is a decimal int. A refusal has to be for one of
// those reasons.
//
// The comm field (field 2) can hold spaces, newlines and parentheses, so a
// line built around any comm must parse to the state and group it was built
// with, whatever follows the group.
//
// parseProcGroupState reads the same two fields for the sandbox scratch check,
// written separately. On ASCII input the two must agree; they differ only in
// that parseProcStat also splits on non-ASCII white space.
//
// The file is self-contained on purpose: ClusterFuzzLite lifts only the
// _test.go file that holds the Fuzz function into a package build.
func FuzzParseProcStat(f *testing.F) {
	const maxInt = int(^uint(0) >> 1)
	f.Add([]byte("123 (sleep) S 1 77 77 0 -1 0\n"), []byte("sleep"), uint8(0), int32(1), 77, []byte(" 0 0"))
	f.Add([]byte("123 (a) Z 1) (b c) R 9 55 55 0"), []byte("a) Z 1) (b c"), uint8(3), int32(9), 55, []byte(""))
	f.Add([]byte("5 (x) Z 1 42 42 0"), []byte("x"), uint8(3), int32(1), 42, []byte(" 42 0"))
	f.Add([]byte("garbage"), []byte(""), uint8(0), int32(0), 0, []byte(""))
	f.Add([]byte("5 (x) S 1"), []byte("x"), uint8(1), int32(1), -1, []byte(""))
	f.Add([]byte("5 (x) S 1 nope 3"), []byte("x"), uint8(2), int32(-5), maxInt, []byte("\n"))
	f.Add([]byte("5 (x) SS 1 2 3"), []byte("(x)"), uint8(200), int32(0), -maxInt-1, []byte(")"))
	f.Add([]byte("5 (x)"), []byte("a\nb)\n("), uint8(4), int32(2147483647), 1, []byte("\x00\xff"))
	f.Add([]byte("5 (x)S 1 2 3"), []byte(""), uint8(5), int32(1), 2, []byte(" 3 4 5 6 7 8"))
	f.Add([]byte("5 (x) \xff 1 2 3"), []byte(")))"), uint8(6), int32(1), 3, []byte(""))
	f.Add([]byte("5 (x) S 1 +2 3"), []byte("x"), uint8(7), int32(1), 0, []byte(""))
	f.Add([]byte("5 (x) S 1 99999999999999999999 3"), []byte("x"), uint8(8), int32(1), 1, []byte(""))
	f.Add([]byte(")"), []byte(""), uint8(9), int32(1), 1, []byte(""))
	f.Add([]byte(""), []byte(""), uint8(0), int32(0), 0, []byte(""))
	f.Add([]byte(nil), []byte(nil), uint8(0), int32(0), 0, []byte(nil))

	// The states the kernel reports in /proc/<pid>/stat.
	const states = "RSDZTtXxKWPI"

	f.Fuzz(func(t *testing.T, raw, comm []byte, stateIdx uint8, ppid int32, pgrp int, tail []byte) {
		state, got, ok := parseProcStat(raw)
		if !ok {
			if state != 0 || got != 0 {
				t.Fatalf("refused input returned (%q, %d)\ninput: %q", state, got, raw)
			}
		}

		// The documented layout, read a second way.
		fields := [][]byte(nil)
		if i := bytes.LastIndexByte(raw, ')'); i >= 0 {
			fields = bytes.Fields(raw[i+1:])
		}
		var wantState byte
		wantPgrp, wantOK := 0, false
		if len(fields) >= 3 && len(fields[0]) == 1 {
			if n, err := strconv.Atoi(string(fields[2])); err == nil {
				wantState, wantPgrp, wantOK = fields[0][0], n, true
			}
		}
		if ok != wantOK || state != wantState || got != wantPgrp {
			t.Fatalf("parseProcStat = (%q, %d, %v), layout says (%q, %d, %v)\ninput: %q", state, got, ok, wantState, wantPgrp, wantOK, raw)
		}

		if bytes.IndexFunc(raw, func(r rune) bool { return r >= 0x80 }) < 0 {
			s, g, k := parseProcGroupState(raw)
			if s != state || g != got || k != ok {
				t.Fatalf("parseProcStat = (%q, %d, %v), parseProcGroupState = (%q, %d, %v)\ninput: %q", state, got, ok, s, g, k, raw)
			}
		}

		// A line built around any comm gives back what it was built with. The
		// tail follows the group and holds no ')', so it cannot move the split.
		tail = bytes.ReplaceAll(tail, []byte(")"), nil)
		want := states[int(stateIdx)%len(states)]
		line := []byte("4242 (")
		line = append(line, comm...)
		line = append(line, ") "...)
		line = append(line, want, ' ')
		line = strconv.AppendInt(line, int64(ppid), 10)
		line = append(line, ' ')
		line = strconv.AppendInt(line, int64(pgrp), 10)
		line = append(line, ' ')
		line = append(line, tail...)
		gotState, gotPgrp, gotOK := parseProcStat(line)
		if !gotOK || gotState != want || gotPgrp != pgrp {
			t.Fatalf("parseProcStat = (%q, %d, %v), want (%q, %d, true)\nline: %q", gotState, gotPgrp, gotOK, want, pgrp, line)
		}
	})
}
