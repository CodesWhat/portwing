// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"bytes"
	"os"
	"strconv"
	"strings"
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

// parseProcGroupState extracts the state (field 3) and process group (field 5)
// from the content of a /proc/<pid>/stat.
func parseProcGroupState(stat []byte) (state byte, pgrp int, ok bool) {
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, 0, false
	}
	fields := bytes.Fields(stat[i+1:])
	if len(fields) < 3 || len(fields[0]) != 1 {
		return 0, 0, false
	}
	g, err := strconv.Atoi(string(fields[2]))
	if err != nil {
		return 0, 0, false
	}
	return fields[0][0], g, true
}

// groupHasLiveMember reports whether any process of group pgid is not a
// zombie, and false for known when /proc can't be read. kill(-pgid, 0) also
// succeeds for a zombie, and an orphan's zombie stays until its new parent
// reaps it: a container whose PID 1 never calls wait leaves one forever, which
// would keep the scratch of a finished build for good.
func groupHasLiveMember(pgid int) (live, known bool) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, false
	}
	for _, e := range entries {
		name := e.Name()
		if name == "" || name[0] < '0' || name[0] > '9' || strings.ContainsAny(name, "./") {
			continue
		}
		b, err := os.ReadFile("/proc/" + name + "/stat") // #nosec G304 -- a numeric pid under /proc.
		if err != nil {
			continue // exited between the listing and the read
		}
		state, g, ok := parseProcGroupState(b)
		if ok && g == pgid && state != 'Z' && state != 'X' {
			return true, true
		}
	}
	return false, true
}
