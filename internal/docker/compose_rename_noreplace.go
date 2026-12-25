// SPDX-License-Identifier: MIT

package docker

import "golang.org/x/sys/unix"

// txnRenameNoReplace is a variable so tests can create the target between the
// caller's decision and the rename.
var txnRenameNoReplace = renameNoReplace

// txnRenameExclusive is renameExclusive, a variable so tests can have it answer
// as a filesystem without a no-replace rename does.
var txnRenameExclusive = renameExclusive

// renameNoReplace renames from (below fromfd) to to (below tofd) and fails with
// EEXIST, replacing nothing, when to exists. The stack directory is writable
// by the workload, so a free check followed by a plain rename lets it create
// the name in between and lose the file to the rename. Where the kernel can't
// refuse the replacement itself (see noExclusiveRename), the check comes first
// and the window stays. A caller that can't accept that window uses
// renameExclusive.
func renameNoReplace(fromfd int, from string, tofd int, to string) error {
	err := txnRenameExclusive(fromfd, from, tofd, to)
	if !noExclusiveRename(err) {
		return err
	}
	return renameCheckedFree(fromfd, from, tofd, to)
}

// renameCheckedFree is the fallback: stat the target, then rename.
func renameCheckedFree(fromfd int, from string, tofd int, to string) error {
	var st unix.Stat_t
	err := unix.Fstatat(tofd, to, &st, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		return unix.EEXIST
	}
	if err != unix.ENOENT {
		return err
	}
	return unix.Renameat(fromfd, from, tofd, to)
}
