// SPDX-License-Identifier: MIT

//go:build !linux

package docker

import (
	"os"

	"golang.org/x/sys/unix"
)

// pinOpenFlags is pinOpenFlags without O_PATH, which only Linux has. The
// sandbox itself is Linux only; this keeps the pinning logic building and
// tested elsewhere.
const pinOpenFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC

// pinnedLoadDir is "" off Linux: there is no path that names a directory by its
// descriptor, so the guard reads by path and Execute checks the pinned directory
// again after it ran.
func pinnedLoadDir(*os.File) string { return "" }
