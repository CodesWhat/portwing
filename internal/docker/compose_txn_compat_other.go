// SPDX-License-Identifier: MIT

//go:build !linux && !darwin

package docker

import "golang.org/x/sys/unix"

func renameDisplacedNoReplace(fd int, oldName, newName string) error {
	return unix.ENOTSUP
}
