// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// stackTxn applies a request's file changes to the stacks directory so they
// can be undone. Compose reads the stack from disk, so the compose input guard
// can only validate a new stack once its files are in place. The guard runs
// under the stack lock, and a stack that fails it must not stay replaced, so
// every replaced or removed file keeps a backup until commit, and rollback
// puts the previous files back.
//
// The zero value is ready to use. commit and rollback are no-ops once either
// has run, which lets a caller defer rollback and commit on the success path.
type stackTxn struct {
	root *os.Root
	// own is the stack's own directory, relative to the stacks directory. Only
	// directories at or below it are rolled back: the request holds that
	// directory's lock exclusively, but only shares the locks of the
	// directories above it, where a sibling stack may be deploying into the
	// same parent right now. Those parents are left in place, empty.
	own     string
	changes []stackChange
	dirs    []string
	seen    map[string]bool
}

type stackChange struct {
	rel    string
	backup string // "" when the file didn't exist before
}

// open returns the stacks directory root the transaction works through,
// opening it on first use. The transaction closes it on commit or rollback.
func (t *stackTxn) open(dir string) (*os.Root, error) {
	if t.root != nil {
		return t.root, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	t.root = root
	return root, nil
}

// noteMissingDirs records the directories of dir that don't exist yet, so a
// rollback removes them again. Directories above the stack's own are never
// recorded, since a sibling may be using them (see stackTxn.own).
func (t *stackTxn) noteMissingDirs(root *os.Root, dir string) {
	if dir == "." || dir == "" || t.own == "" {
		return
	}
	cur := ""
	for _, component := range strings.Split(filepath.Clean(dir), string(filepath.Separator)) {
		if component == "" || component == "." {
			continue
		}
		cur = filepath.Join(cur, component)
		if !pathWithin(t.own, cur) {
			continue
		}
		if _, err := root.Lstat(cur); err == nil || t.seen[cur] {
			continue
		}
		if t.seen == nil {
			t.seen = map[string]bool{}
		}
		t.seen[cur] = true
		t.dirs = append(t.dirs, cur)
	}
}

func stackBackupName(rel string) string {
	return filepath.Join(filepath.Dir(rel), "."+filepath.Base(rel)+".portwing-bak-"+stagingSuffix())
}

// replace moves the staged file onto rel. A file already there is kept as a
// backup first: a hard link when the filesystem allows one, so the swap stays
// atomic, otherwise a copy.
func (t *stackTxn) replace(root *os.Root, staged, rel string) error {
	backup := ""
	if _, err := root.Lstat(rel); err == nil {
		backup = stackBackupName(rel)
		if err := root.Link(rel, backup); err != nil {
			if err := copyRooted(root, rel, backup); err != nil {
				return fmt.Errorf("keeping a backup: %w", err)
			}
		}
	}
	if err := root.Rename(staged, rel); err != nil {
		if backup != "" {
			_ = root.Remove(backup)
		}
		return err
	}
	t.changes = append(t.changes, stackChange{rel: rel, backup: backup})
	return nil
}

// remove takes rel out of the way, keeping it as a backup. A missing file is
// not an error. A directory is refused: it can't be put back, and clearing the
// env file is never a reason to delete one.
func (t *stackTxn) remove(root *os.Root, rel string) error {
	info, err := root.Lstat(rel)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("%q is a directory, not a file", rel)
	}
	backup := stackBackupName(rel)
	if err := root.Rename(rel, backup); err != nil {
		return err
	}
	t.changes = append(t.changes, stackChange{rel: rel, backup: backup})
	return nil
}

func copyRooted(root *os.Root, src, dst string) error {
	in, err := root.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	return writeStackBackup(root, dst, in)
}

func writeStackBackup(root *os.Root, dst string, in fs.File) error {
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := root.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	err = errors.Join(copyErr, out.Close())
	if err != nil {
		_ = root.Remove(dst)
	}
	return err
}

// commit keeps the new files and drops the backups.
func (t *stackTxn) commit() {
	if t.root == nil {
		return
	}
	for _, c := range t.changes {
		if c.backup != "" {
			_ = t.root.Remove(c.backup)
		}
	}
	t.finish()
}

// rollback puts every replaced or removed file back, removes the files and
// directories the transaction created, and drops the backups.
func (t *stackTxn) rollback() {
	if t.root == nil {
		return
	}
	for i := len(t.changes) - 1; i >= 0; i-- {
		c := t.changes[i]
		if c.backup == "" {
			_ = t.root.Remove(c.rel)
			continue
		}
		_ = t.root.Rename(c.backup, c.rel)
	}
	for i := len(t.dirs) - 1; i >= 0; i-- {
		_ = t.root.Remove(t.dirs[i])
	}
	t.finish()
}

func (t *stackTxn) finish() {
	_ = t.root.Close()
	*t = stackTxn{}
}
