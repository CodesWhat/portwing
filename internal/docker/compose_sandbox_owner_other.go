// SPDX-License-Identifier: MIT

//go:build !linux

package docker

// procStartTime has no /proc to read off Linux, so a leader's start time is 0
// and the sweep skips the pid-reuse check.
func procStartTime(int) (uint64, bool) { return 0, false }

// groupHasLiveMember has no /proc to read off Linux, so the caller falls back
// to what kill(-pgid, 0) said.
func groupHasLiveMember(int) (live, known bool) { return false, false }
