// SPDX-License-Identifier: MIT

//go:build darwin

package docker

import "golang.org/x/sys/unix"

func renameDisplacedNoReplace(fd int, oldName, newName string) error {
	return unix.RenameatxNp(fd, oldName, fd, newName, unix.RENAME_EXCL)
}
