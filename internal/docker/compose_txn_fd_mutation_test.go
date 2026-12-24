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
