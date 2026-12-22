// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	applog "github.com/codeswhat/portwing/internal/log"
)

// Downgrade from v1.11. A v1.11 agent never destroys a stack file by name: it
// renames the file aside to .portwing-displaced-<operation>-<n> in the same
// directory, links the restored file in, and only then settles the entry. A
// crash between the rename and the link leaves the file absent with its entry
// beside it, and this version, which has no such step, would read the absent
// name as a change somebody else made, restore nothing and keep the stack
// without the file. So before the stack is classified, an absent file that
// has such an entry beside it gets the entry back, as v1.11's own recovery
// does. The entries are still there afterwards if they were not the only copy;
// this version does not settle them.
//
// An operation's names are a function of its directory's name and the index of
// the change in the journal: n is the index, plus compatDisplacedStride for
// each earlier copy of the name that was taken.
const (
	compatDisplacedPrefix = ".portwing-displaced-"
	compatDisplacedStride = 1 << 16
)

// compatDisplacedNumber returns the number in a displaced name of this
// operation.
func compatDisplacedNumber(opID, name string) (int, bool) {
	digits, ok := strings.CutPrefix(name, compatDisplacedPrefix+opID+"-")
	if !ok || digits == "" || len(digits) > 9 {
		return 0, false
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(digits)
	return n, err == nil
}

// compatNoHardLinks reports a link(2) error that says the filesystem can't make
// one, as opposed to one that says the name is taken.
func compatNoHardLinks(err error) bool {
	return errors.Is(err, unix.EPERM) || errors.Is(err, unix.EMLINK) || errors.Is(err, unix.ENOSYS) ||
		errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EXDEV)
}

// putBackDisplaced moves the displaced entry aside back to name when name is
// absent. A name that has been taken since leaves the entry where it is.
func putBackDisplaced(dir dirRef, aside, name string) error {
	err := unix.Linkat(dir.fd, aside, dir.fd, name, 0)
	if err == nil {
		return unix.Unlinkat(dir.fd, aside, 0)
	}
	if errors.Is(err, unix.EEXIST) {
		return nil
	}
	if !compatNoHardLinks(err) {
		return err
	}
	err = renameDisplacedNoReplace(dir.fd, aside, name)
	if errors.Is(err, unix.EEXIST) {
		return nil
	}
	return err
}

// listDisplacedNames returns the names in dirRel that are displaced entries of
// operation opID. A directory that isn't there has none.
func listDisplacedNames(pin *os.File, opID, dirRel string) ([]string, error) {
	ref, err := walkDir(pin, dirRel, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer ref.close()
	fd, err := unix.Openat(ref.fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), dirRel) // #nosec G115 -- a descriptor is not negative here.
	defer func() { _ = f.Close() }()
	return readDisplacedNames(f, opID)
}

func readDisplacedNames(f *os.File, opID string) ([]string, error) {
	var names []string
	for {
		entries, err := f.ReadDir(txnReadBatch)
		for _, e := range entries {
			if _, ok := compatDisplacedNumber(opID, e.Name()); ok {
				names = append(names, e.Name())
			}
		}
		if errors.Is(err, io.EOF) {
			return names, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// restoreTempAbsent reports whether the change's restore temp file is gone. A
// v1.11 restore links the restored file into place and only then unlinks the
// temp file, and a restore that could not put the file back keeps it. So an
// absent temp file means the restored file was put in place and the name was
// emptied afterwards, by the workload, and its displaced entry is not put back.
func restoreTempAbsent(pin *os.File, c stackChange) (bool, error) {
	ref, err := walkDir(pin, filepath.Dir(c.Restore), false)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer ref.close()
	var st unix.Stat_t
	err = unix.Fstatat(ref.fd, filepath.Base(c.Restore), &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return true, nil
	}
	return false, err
}

// putBackStranded undoes the move aside a v1.11 restore that a crash cut off
// before the restored file was linked in: the journaled file is absent and the
// newest displaced entry of its change is beside it. It reports false when
// something could not be read or moved, and the journal then stays pending.
func putBackStranded(pin *os.File, opDir string, j *txnJournal) bool {
	opID := filepath.Base(opDir)
	var dirs []string
	for _, c := range j.Changes[:j.Backed] {
		if dir := filepath.Dir(c.Rel); !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	slices.Sort(dirs)
	ok := true
	for _, dirRel := range dirs {
		names, err := listDisplacedNames(pin, opID, dirRel)
		if err != nil {
			slog.Error("listing displaced compose stack files failed, the journal stays pending", "stack", boundLog(j.Own, logNameBytes), "error", applog.Sanitize(err.Error()))
			return false
		}
		// Of the copies of one file's name, the newest moved the live entry.
		newest := map[int]string{}
		top := map[int]int{}
		for _, name := range names {
			n, _ := compatDisplacedNumber(opID, name)
			i := n % compatDisplacedStride
			if i >= j.Backed || filepath.Dir(j.Changes[i].Rel) != dirRel {
				continue
			}
			if cur, seen := top[i]; !seen || n > cur {
				top[i], newest[i] = n, name
			}
		}
		for i, name := range newest {
			c := j.Changes[i]
			if c.Backup == "" {
				continue
			}
			gone, err := restoreTempAbsent(pin, c)
			if err != nil {
				slog.Error("checking a compose restore temp file failed, the journal stays pending", "file", boundLog(c.Rel, logNameBytes), "error", applog.Sanitize(err.Error()))
				ok = false
				continue
			}
			if gone {
				continue
			}
			if !putBackIfAbsent(pin, dirRel, name, filepath.Base(c.Rel)) {
				ok = false
			}
		}
	}
	return ok
}

// putBackIfAbsent moves a displaced entry back to name when name is absent.
func putBackIfAbsent(pin *os.File, dirRel, aside, name string) bool {
	ref, err := walkDir(pin, dirRel, false)
	if err != nil {
		slog.Error("reaching a displaced compose stack file failed, the journal stays pending", "file", boundLog(filepath.Join(dirRel, name), logNameBytes), "error", applog.Sanitize(err.Error()))
		return false
	}
	defer ref.close()
	var st unix.Stat_t
	err = unix.Fstatat(ref.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		return true
	}
	if !errors.Is(err, unix.ENOENT) {
		slog.Error("checking a compose stack file failed, the journal stays pending", "file", boundLog(filepath.Join(dirRel, name), logNameBytes), "error", applog.Sanitize(err.Error()))
		return false
	}
	if err := putBackDisplaced(ref, aside, name); err != nil {
		slog.Error("putting a displaced compose stack file back failed, the journal stays pending", "file", boundLog(filepath.Join(dirRel, name), logNameBytes), "error", applog.Sanitize(err.Error()))
		return false
	}
	slog.Warn("a compose stack file a newer agent had moved aside was put back before the interrupted update was undone", "file", boundLog(filepath.Join(dirRel, name), logNameBytes))
	return true
}

// compatKeptDir is where a v1.11 undo keeps the copy of a file the workload
// saved while the update was being undone, inside the operation directory.
const compatKeptDir = "displaced"

// opDirHasKeptCopies reports whether the operation directory holds copies a v1.11
// undo kept. They can be the only copy of a file a workload saved, so the
// directory is retained with them, never retired.
func opDirHasKeptCopies(opDir string) (bool, error) {
	entries, err := os.ReadDir(filepath.Join(opDir, compatKeptDir))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return len(entries) > 0, nil
}
