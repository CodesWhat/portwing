// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// A parent that can't be opened for a reason other than "not there" is an
// error, not a skipped sync.
func TestSyncOwnEntryReportsAParentItCannotOpen(t *testing.T) {
	skipIfRoot(t)
	stacks, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stacks, "a", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	lockDir(t, filepath.Join(stacks, "a"), 0o000)
	if err := syncOwnEntry(stacks, filepath.Join("a", "b"), nil); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("syncOwnEntry = %v, want the permission error of the parent", err)
	}
}

// The stack's own entry, reached through its parent, reports a failure that
// isn't "not there" too.
func TestSyncOwnEntryReportsAnEntryItCannotOpen(t *testing.T) {
	skipIfRoot(t)
	stacks, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stacks, "a", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	lockDir(t, filepath.Join(stacks, "a", "b"), 0o000)
	if err := syncOwnEntry(stacks, filepath.Join("a", "b"), nil); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("syncOwnEntry = %v, want the permission error of the entry", err)
	}
}

// An unlink that fails for a reason other than "gone" or "not empty" is
// reported, so the caller logs that the directory was left in place.
func TestRemoveOwnedDirReportsAnUnlinkItCannotDo(t *testing.T) {
	skipIfRoot(t)
	stacks, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	own := filepath.Join("a", "b")
	if err := os.MkdirAll(filepath.Join(stacks, own), 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(stacks, own))
	if err != nil {
		t.Fatal(err)
	}
	id, ok := dirIDOf(info)
	if !ok {
		t.Skip("no directory identity here")
	}
	lockDir(t, filepath.Join(stacks, "a"), 0o500)
	if err := removeOwnedDir(stacks, own, &id); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("removeOwnedDir = %v, want the permission error of the unlink", err)
	}
}
