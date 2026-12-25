// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"errors"

	"golang.org/x/sys/unix"
)

// renameExclusive renames with RENAME_NOREPLACE, which the kernel checks and
// applies in one step, and fails with EEXIST when the target exists.
func renameExclusive(fromfd int, from string, tofd int, to string) error {
	return unix.Renameat2(fromfd, from, tofd, to, unix.RENAME_NOREPLACE)
}

// noExclusiveRename reports an error of renameExclusive that says the kernel or
// the filesystem doesn't support the flag (ENOSYS on an old kernel, EINVAL on a
// filesystem without renameat2 support such as some overlay or network mounts).
func noExclusiveRename(err error) bool {
	return errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS)
}
