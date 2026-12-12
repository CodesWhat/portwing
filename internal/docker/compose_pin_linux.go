// SPDX-License-Identifier: MIT

//go:build linux

package docker

import "golang.org/x/sys/unix"

// pinOpenFlags opens one path component as a bare directory reference: it
// needs no read access, names the directory without following a link, and
// refuses anything that isn't a directory (a FIFO or a device included) before
// it can block.
const pinOpenFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
