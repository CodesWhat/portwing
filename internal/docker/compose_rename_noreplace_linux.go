// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"errors"

	"golang.org/x/sys/unix"
)

// renameNoReplaceNative renames with RENAME_NOREPLACE, which the kernel checks
// and applies in one step. handled is false when the kernel or the filesystem
// doesn't support the flag (ENOSYS on an old kernel, EINVAL on a filesystem
// without renameat2 support such as some overlay or network mounts), and the
// caller falls back to a check followed by a plain rename.
func renameNoReplaceNative(fromfd int, from string, tofd int, to string) (handled bool, err error) {
	err = unix.Renameat2(fromfd, from, tofd, to, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		return false, nil
	}
	return true, err
}
