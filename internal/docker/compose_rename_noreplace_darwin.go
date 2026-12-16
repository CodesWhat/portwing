// SPDX-License-Identifier: MIT

//go:build darwin

package docker

import (
	"errors"

	"golang.org/x/sys/unix"
)

// renameNoReplaceNative renames with RENAME_EXCL, which fails with EEXIST when
// the target exists. handled is false on a volume that doesn't support the
// flag (ENOTSUP or EINVAL), and the caller falls back to a check followed by a
// plain rename.
func renameNoReplaceNative(fromfd int, from string, tofd int, to string) (handled bool, err error) {
	err = unix.RenameatxNp(fromfd, from, tofd, to, unix.RENAME_EXCL)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		return false, nil
	}
	return true, err
}
