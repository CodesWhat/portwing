// SPDX-License-Identifier: MIT

//go:build linux

package docker

import "golang.org/x/sys/unix"

func renameDisplacedNoReplace(fd int, oldName, newName string) error {
	return unix.Renameat2(fd, oldName, fd, newName, unix.RENAME_NOREPLACE)
}
