// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// pinOpenFlags opens one path component as a bare directory reference: it
// needs no read access, names the directory without following a link, and
// refuses anything that isn't a directory (a FIFO or a device included) before
// it can block.
const pinOpenFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// pinnedLoadDir returns a path that names the pinned directory by its
// descriptor, /proc/self/fd/N, so every read through it lands in that directory
// whatever the stack's pathname does afterwards. It returns "" when procfs
// doesn't resolve that to the same directory, and the caller reads by path.
func pinnedLoadDir(pinned *os.File) string {
	p := fmt.Sprintf("/proc/self/fd/%d", pinned.Fd())
	want, err := pinned.Stat()
	if err != nil {
		return ""
	}
	got, err := os.Stat(p)
	if err != nil || !os.SameFile(want, got) {
		return ""
	}
	return p
}
