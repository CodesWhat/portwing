// SPDX-License-Identifier: MIT

//go:build darwin

package docker

import (
	"errors"

	"golang.org/x/sys/unix"
)

// renameExclusive renames with RENAME_EXCL, which fails with EEXIST when the
// target exists.
func renameExclusive(fromfd int, from string, tofd int, to string) error {
	return unix.RenameatxNp(fromfd, from, tofd, to, unix.RENAME_EXCL)
}

// noExclusiveRename reports an error of renameExclusive that says the volume
// doesn't support the flag.
func noExclusiveRename(err error) bool {
	return errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS)
}
