// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"bytes"
	"strconv"
	"testing"
)

// FuzzParseProcStartTime feeds arbitrary bytes to the /proc/<pid>/stat parser
// whose start time tells a reused pid from the build's own leader. Nothing may
// panic, and two properties hold for any input.
//
// The comm field (field 2) can hold spaces, newlines and parentheses, so a
// line built around any comm must parse to the field after the last ')': a
// line made from the fuzzed comm and a known start time has to give that start
// time back. And a raw input that parses has to match a plain re-parse of the
// text after its last ')'.
//
// The file is self-contained on purpose: ClusterFuzzLite lifts only the
// _test.go file that holds the Fuzz function into a package build.
func FuzzParseProcStartTime(f *testing.F) {
	f.Fuzz(func(t *testing.T, raw, comm []byte, start uint64) {
		if v, ok := parseProcStartTime(raw); ok {
			i := bytes.LastIndexByte(raw, ')')
			if i < 0 {
				t.Fatalf("parsed %d from input with no ')'\ninput: %q", v, raw)
			}
			fields := bytes.Fields(raw[i+1:])
			if len(fields) < 20 {
				t.Fatalf("parsed %d from only %d fields after the last ')'\ninput: %q", v, len(fields), raw)
			}
			if want, err := strconv.ParseUint(string(fields[19]), 10, 64); err != nil || want != v {
				t.Fatalf("parsed %d but field 22 is %q\ninput: %q", v, fields[19], raw)
			}
		}

		// pid (comm) state, then fields 4 to 21, then the start time, then
		// the rest of the line.
		line := []byte("4242 (")
		line = append(line, comm...)
		line = append(line, ") S"...)
		for range 18 {
			line = append(line, " 0"...)
		}
		line = append(line, ' ')
		line = strconv.AppendUint(line, start, 10)
		line = append(line, " 0 0 0\n"...)
		got, ok := parseProcStartTime(line)
		if !ok || got != start {
			t.Fatalf("parseProcStartTime = (%d, %v), want (%d, true)\nline: %q", got, ok, start, line)
		}
	})
}
