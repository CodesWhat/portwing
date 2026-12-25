// SPDX-License-Identifier: MIT

//go:build !linux && !darwin

package docker

import (
	"errors"

	"golang.org/x/sys/unix"
)

// renameExclusive has no atomic no-replace rename to call here.
func renameExclusive(int, string, int, string) error {
	return unix.ENOTSUP
}

func noExclusiveRename(err error) bool {
	return errors.Is(err, unix.ENOTSUP)
}
