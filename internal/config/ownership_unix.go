// SPDX-License-Identifier: MIT

//go:build unix

package config

import (
	"io/fs"
	"os"
	"syscall"
)

// lstatOwnership reads ownership without following symlinks.
func lstatOwnership(path string) (fileOwnership, bool) {
	// #nosec G703 -- candidates are fixed well-known Podman socket paths plus XDG_RUNTIME_DIR-derived local paths.
	info, err := os.Lstat(path)
	if err != nil {
		return fileOwnership{}, false
	}
	return ownershipFromInfo(info)
}

// ownershipFromInfo reports ok=false when info carries no Unix stat data.
func ownershipFromInfo(info fs.FileInfo) (fileOwnership, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileOwnership{}, false
	}
	mode := info.Mode()
	return fileOwnership{
		IsDir:            mode.IsDir(),
		IsSocket:         mode&os.ModeSocket != 0,
		IsSymlink:        mode&os.ModeSymlink != 0,
		UID:              uint32(st.Uid),
		WritableByOthers: mode.Perm()&0o022 != 0,
		Sticky:           mode&os.ModeSticky != 0,
	}, true
}
