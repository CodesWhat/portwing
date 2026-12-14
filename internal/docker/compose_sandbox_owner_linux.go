// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"bytes"
	"os"
	"strconv"
)

// procStartTime returns the start time (field 22 of /proc/<pid>/stat, in clock
// ticks since boot) of pid, and false when the process doesn't exist or the
// file can't be parsed. The comm field can hold spaces and parentheses, so the
// fields are counted from after the last ')'.
func procStartTime(pid int) (uint64, bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat") // #nosec G304 -- a numeric pid under /proc.
	if err != nil {
		return 0, false
	}
	return parseProcStartTime(b)
}

// parseProcStartTime extracts field 22 from the content of a /proc/<pid>/stat.
func parseProcStartTime(stat []byte) (uint64, bool) {
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, false
	}
	// Field 3 (state) is the first field after the ')'; starttime is field 22.
	fields := bytes.Fields(stat[i+1:])
	if len(fields) < 20 {
		return 0, false
	}
	v, err := strconv.ParseUint(string(fields[19]), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
