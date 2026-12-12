// SPDX-License-Identifier: MIT

//go:build !linux

package docker

// procStartTime has no /proc to read off Linux, so a leader's start time is 0
// and the sweep skips the pid-reuse check.
func procStartTime(int) (uint64, bool) { return 0, false }
