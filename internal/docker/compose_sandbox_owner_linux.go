// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"bytes"
	"errors"
	"io"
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
// from the content of a /proc/<pid>/stat. It reads only those fields, and
// allocates nothing.
func parseProcGroupState(stat []byte) (state byte, pgrp int, ok bool) {
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, 0, false
	}
	rest := stat[i+1:]
	var f [3][]byte
	for k := range f {
		for len(rest) > 0 && isProcSpace(rest[0]) {
			rest = rest[1:]
		}
		n := 0
		for n < len(rest) && !isProcSpace(rest[n]) {
			n++
		}
		if n == 0 {
			return 0, 0, false
		}
		f[k], rest = rest[:n], rest[n:]
	}
	if len(f[0]) != 1 {
		return 0, 0, false
	}
	g, err := strconv.Atoi(string(f[2]))
	if err != nil {
		return 0, 0, false
	}
	return f[0][0], g, true
}

// isProcSpace reports the ASCII whitespace bytes bytes.Fields splits a stat on.
func isProcSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\v' || c == '\f' || c == '\r'
}

// groupHasLiveMember reports whether any process of group pgid is not a
// zombie, and false for known when /proc can't be read. kill(-pgid, 0) also
// succeeds for a zombie, and an orphan's zombie stays until its new parent
// reaps it: a container whose PID 1 never calls wait leaves one forever, which
// would keep the scratch of a finished build for good.
func groupHasLiveMember(pgid int) (live, known bool) {
	return groupHasLiveMemberIn("/proc", pgid)
}

// procListBatch is how many /proc entries are listed at a time, so a live
// member found early stops the listing of a host with thousands of processes.
const procListBatch = 256

// groupHasLiveMemberIn is groupHasLiveMember over the proc tree at procRoot.
// The group's leader is looked at first, which is one read and answers for a
// group whose leader is still running, the usual case for a build that is still
// going. Only when the leader is gone or a zombie does it go through the other
// processes, in batches, and it stops at the first live member.
func groupHasLiveMemberIn(procRoot string, pgid int) (live, known bool) {
	dir, err := os.Open(procRoot) // #nosec G304 -- the proc tree.
	if err != nil {
		return false, false
	}
	defer func() { _ = dir.Close() }()
	leader := strconv.Itoa(pgid)
	if b, err := os.ReadFile(procRoot + "/" + leader + "/stat"); err == nil { // #nosec G304 -- a numeric pid under /proc.
		if state, g, ok := parseProcGroupState(b); ok && g == pgid && state != 'Z' && state != 'X' {
			return true, true
		}
	}
	for {
		names, err := dir.Readdirnames(procListBatch)
		for _, name := range names {
			if name == "" || name[0] < '0' || name[0] > '9' || strings.ContainsAny(name, "./") || name == leader {
				continue
			}
			b, rerr := os.ReadFile(procRoot + "/" + name + "/stat") // #nosec G304 -- a numeric pid under /proc.
			if rerr != nil {
				continue // exited between the listing and the read
			}
			state, g, ok := parseProcGroupState(b)
			if ok && g == pgid && state != 'Z' && state != 'X' {
				return true, true
			}
		}
		if err != nil {
			// io.EOF ends the listing. Any other error means /proc can't be
			// read to the end, which is the same as not knowing.
			return false, errors.Is(err, io.EOF)
		}
	}
}
