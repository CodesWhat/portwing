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
	fd, err := unix.Openat(ref.fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("syncing %s: %w", dir, err)
	}
	d := os.NewFile(uintptr(fd), filepath.Join(pin.Name(), dir)) // #nosec G115 -- a descriptor is not negative here.
	defer func() { _ = d.Close() }()
	if err := txnFsync(d); err != nil {
		return fmt.Errorf("syncing %s: %w", dir, err)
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
	return os.NewFile(uintptr(fd), rel), nil // #nosec G115 -- a descriptor is not negative here.
}

// removeOwnedDir removes the stack directory a transaction created, only when
// the directory at that path is the one whose identity the journal recorded,
// and only if it is empty. It goes through a pinned parent and removes
// directories only, so a file or another directory placed at the path since is
// never touched. A directory whose identity was never recorded (the crash came
// before it was) is left in place.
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
	f := os.NewFile(uintptr(fd), own) // #nosec G115 -- a descriptor is not negative here.
	info, err := f.Stat()
	_ = f.Close()
	if err != nil {
		return err
	}
	if got, ok := dirIDOf(info); !ok || got != *id {
		return fmt.Errorf("%q is not the directory the transaction created", own)
	}
	if err := unix.Unlinkat(pfd, name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ENOTEMPTY) && !errors.Is(err, unix.EEXIST) {
		return err
	}
	return nil
}
