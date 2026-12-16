// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Rollback and recovery act on the stack through descriptors: each target's
// parent directory is opened one component at a time from the pinned stack
// directory without following a link, and the file is then created, renamed,
// unlinked and synced relative to that descriptor. A component a workload has
// since replaced with a link, inside the stack or out of it, fails the walk
// instead of redirecting the write, and the journal stays for another attempt.

// dirRef is a directory descriptor below the pinned stack directory. The
// pinned directory itself is borrowed and not closed.
type dirRef struct {
	fd    int
	owned bool
}

func (d dirRef) close() {
	if d.owned {
		_ = unix.Close(d.fd)
	}
}

// walkDir opens dir, a path below the pinned directory, without following a
// link in any component. With create, a missing component is made (0750),
// which is how a restore puts back a directory a workload has removed; without
// it a missing component is fs.ErrNotExist.
func walkDir(pin *os.File, dir string, create bool) (dirRef, error) {
	cur := dirRef{fd: int(pin.Fd())} // #nosec G115 -- a descriptor fits an int.
	if dir == "." || dir == "" {
		return cur, nil
	}
	for _, comp := range strings.Split(filepath.Clean(dir), string(filepath.Separator)) {
		next, err := unix.Openat(cur.fd, comp, pinOpenFlags, 0)
		if err != nil && create && errors.Is(err, unix.ENOENT) {
			if err = unix.Mkdirat(cur.fd, comp, 0o750); err == nil || errors.Is(err, unix.EEXIST) {
				next, err = unix.Openat(cur.fd, comp, pinOpenFlags, 0)
			}
		}
		cur.close()
		if err != nil {
			return dirRef{}, fmt.Errorf("opening %q below the stack directory: %w", comp, err)
		}
		cur = dirRef{fd: next, owned: true}
	}
	return cur, nil
}

// unlinkPinned removes the file rel below the pinned directory. A file or
// parent directory that is already gone is not an error.
func unlinkPinned(pin *os.File, rel string) error {
	parent, err := walkDir(pin, filepath.Dir(rel), false)
	if err != nil {
		return err
	}
	defer parent.close()
	return unix.Unlinkat(parent.fd, filepath.Base(rel), 0)
}

// fileID names an inode: the device and inode number of a file.
type fileID struct{ dev, ino uint64 }

func fileIDOf(st *unix.Stat_t) fileID {
	return fileID{dev: uint64(st.Dev), ino: uint64(st.Ino)} // #nosec G115 -- identity only, any width.
}

// fileIDOfFd is the identity of the file an open descriptor refers to.
func fileIDOfFd(fd int) (fileID, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fileID{}, err
	}
	return fileIDOf(&st), nil
}

// txnBeforeUnlinkInspected is called with the path of an entry just before the
// check that its name still refers to the file that was inspected, so a test
// can swap another file in at the moment a workload would.
var txnBeforeUnlinkInspected = func(rel string) {}

// unlinkInspected removes the file rel below the pinned directory only if the
// name still refers to the inode id, the one that was hashed or copied through
// a descriptor. A name that now holds another inode, or anything that is not a
// regular file, was not inspected: it stays and swapped is true. A name that is
// already gone is an ENOENT error, as for unlinkPinned.
func unlinkInspected(pin *os.File, rel string, id fileID) (swapped bool, err error) {
	parent, err := walkDir(pin, filepath.Dir(rel), false)
	if err != nil {
		return false, err
	}
	defer parent.close()
	return unlinkInspectedAt(parent.fd, filepath.Base(rel), rel, id, true)
}

// unlinkInspectedAt is unlinkInspected for a name below the directory
// descriptor dirfd. rel is the path handed to txnBeforeUnlinkInspected. With
// regular unset an entry of another type is removed when it is the same inode
// (undisplace puts links and directories back, so it moves any type).
//
// The check is an fstatat without following a link, and the unlink follows it.
// Linux has no unlink-if-inode, so a swap in the few instructions between the
// two still removes the new entry. The check shrinks the window from
// everything after the hash to those two system calls.
func unlinkInspectedAt(dirfd int, name, rel string, id fileID, regular bool) (swapped bool, err error) {
	txnBeforeUnlinkInspected(rel)
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, err
	}
	if (regular && st.Mode&unix.S_IFMT != unix.S_IFREG) || fileIDOf(&st) != id {
		return true, nil
	}
	return false, unix.Unlinkat(dirfd, name, 0)
}

// rmdirPinned removes the empty directory rel below the pinned directory.
func rmdirPinned(pin *os.File, rel string) error {
	parent, err := walkDir(pin, filepath.Dir(rel), false)
	if err != nil {
		return err
	}
	defer parent.close()
	return unix.Unlinkat(parent.fd, filepath.Base(rel), unix.AT_REMOVEDIR)
}

// syncPinnedDir flushes the directory dir below the pinned directory. A
// directory that is gone has nothing to sync.
func syncPinnedDir(pin *os.File, dir string) error {
	ref, err := walkDir(pin, dir, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer ref.close()
	// The walk opens bare references, which can't be synced. Reopen the
	// directory for reading through the descriptor.
	return syncDirAt(ref.fd, ".", filepath.Join(pin.Name(), dir))
}

// syncDirAt flushes the directory name below the descriptor dirfd. It opens it
// as a directory, without following a link and without blocking, so a FIFO, a
// device or a link put there since is an error and never a hang. label names it
// in errors.
func syncDirAt(dirfd int, name, label string) error {
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("syncing %s: %w", label, err)
	}
	d := os.NewFile(uintptr(fd), label) // #nosec G115 -- a descriptor is not negative here.
	defer func() { _ = d.Close() }()
	if err := txnFsync(d); err != nil {
		return fmt.Errorf("syncing %s: %w", label, err)
	}
	return nil
}

// notOurs reports an error that says the path is not the directory the
// transaction created: it is gone, or something that isn't a directory (or is a
// link) has taken its place.
func notOurs(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP)
}

// syncOwnEntry flushes the stack's own directory and the directory holding its
// entry, for a stack the transaction created. Both are reached without
// following a link: through the verified stack descriptor when the transaction
// got that far (pin), and through the pinned parent when it did not, where a
// FIFO or a link at the path is not a directory to sync and costs the recovery
// neither a hang nor a failure.
func syncOwnEntry(stacksDir, own string, pin *os.File) error {
	parent, err := pinBelow(stacksDir, filepath.Dir(own))
	if notOurs(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	pfd := int(parent.Fd()) // #nosec G115 -- a descriptor fits an int.
	if err := syncDirAt(pfd, ".", filepath.Join(stacksDir, filepath.Dir(own))); err != nil {
		return err
	}
	label := filepath.Join(stacksDir, own)
	if pin != nil {
		return syncDirAt(int(pin.Fd()), ".", label) // #nosec G115 -- a descriptor fits an int.
	}
	if err := syncDirAt(pfd, filepath.Base(own), label); err != nil && !notOurs(err) {
		return err
	}
	return nil
}

// pinBelow opens rel, a path below the stacks directory ("." for the directory
// itself), without following a link in any component. The caller closes it.
func pinBelow(stacksDir, rel string) (*os.File, error) {
	base, err := canonicalStackLockPath(stacksDir)
	if err != nil {
		return nil, fmt.Errorf("resolving the stacks directory: %w", err)
	}
	fd, err := unix.Open(base, pinOpenFlags, 0)
	if err != nil {
		return nil, fmt.Errorf("opening the stacks directory: %w", err)
	}
	if rel != "." && rel != "" {
		for _, comp := range strings.Split(filepath.Clean(rel), string(filepath.Separator)) {
			next, err := unix.Openat(fd, comp, pinOpenFlags, 0)
			_ = unix.Close(fd)
			if err != nil {
				return nil, fmt.Errorf("opening %q below the stacks directory: %w", comp, err)
			}
			fd = next
		}
	}
	return os.NewFile(uintptr(fd), filepath.Join(base, rel)), nil // #nosec G115 -- a descriptor is not negative here.
}

// ownedDirBeforeRemove runs between the last identity check of removeOwnedDir
// and the removal, a variable so tests can swap the directory in that window.
var ownedDirBeforeRemove = func() {}

// removeOwnedDir removes the stack directory a transaction created, only when
// the directory at that path is the one whose identity the journal recorded,
// and only if it is empty. It goes through a pinned parent and removes
// directories only, so a file or another directory placed at the path since is
// never touched. A directory whose identity was never recorded (the crash came
// before it was) is left in place.
//
// The directory is held open through the removal, and the entry that
// unlinkat is about to remove is checked against the recorded identity once
// more right before it: unlinkat names the entry, not the descriptor, so a
// directory swapped in after that check can't be told from ours. When the
// identity can't be held through the removal the empty directory stays.
func removeOwnedDir(stacksDir, own string, id *dirID) error {
	if id == nil {
		return nil
	}
	parent, err := pinBelow(stacksDir, filepath.Dir(own))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	pfd := int(parent.Fd()) // #nosec G115 -- a descriptor fits an int.
	name := filepath.Base(own)
	fd, err := unix.Openat(pfd, name, pinOpenFlags, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("opening %q: %w", own, err)
	}
	held := os.NewFile(uintptr(fd), own) // #nosec G115 -- a descriptor is not negative here.
	defer func() { _ = held.Close() }()
	info, err := held.Stat()
	if err != nil {
		return err
	}
	if got, ok := dirIDOf(info); !ok || got != *id {
		return fmt.Errorf("%q is not the directory the transaction created", own)
	}
	ownedDirBeforeRemove()
	var st unix.Stat_t
	if err := unix.Fstatat(pfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	if now := (dirID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}); now != *id { // #nosec G115 -- identities are only compared.
		return fmt.Errorf("%q was replaced while it was being removed, left in place", own)
	}
	if err := unix.Unlinkat(pfd, name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ENOTEMPTY) && !errors.Is(err, unix.EEXIST) {
		return err
	}
	return nil
}

// dupFile returns a second descriptor on f's open file, which stays usable
// after f is closed.
func dupFile(f *os.File) (*os.File, error) {
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), f.Name()), nil // #nosec G115 -- a descriptor is not negative here.
}
