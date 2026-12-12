// SPDX-License-Identifier: MIT

//go:build !linux

package docker

import "golang.org/x/sys/unix"

// pinOpenFlags is pinOpenFlags without O_PATH, which only Linux has. The
// sandbox itself is Linux only; this keeps the pinning logic building and
// tested elsewhere.
const pinOpenFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
