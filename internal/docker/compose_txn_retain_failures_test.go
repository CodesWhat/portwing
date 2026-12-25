// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestReconcileRetainedWithInvalidLock(t *testing.T) {
	_, state := journalFixture(t)
	const name = "00000000000000a1"
	seedRetained(t, state, name, 1, 10)
	root := filepath.Join(state, txnRetainedDirName)
	if err := os.Mkdir(root+txnRetainedLockSuffix, 0o700); err != nil {
		t.Fatal(err)
	}
	pruning := filepath.Join(root, txnPruningPrefix+name)
	if err := os.Rename(filepath.Join(root, name), pruning); err != nil {
		t.Fatal(err)
	}

	log := captureSlog(t)
	cm := &ComposeManager{txnDir: filepath.Join(state, composeTxnDirName)}
	cm.reconcileRetained(root)
	if !strings.Contains(log.String(), "could not lock the retained compose transactions") {
		t.Fatalf("missing lock error: %s", log.String())
	}
	if _, err := os.Stat(filepath.Join(pruning, txnRetainedMarkerName)); err != nil {
		t.Fatalf("startup with a failed lock must leave retained data alone: %v", err)
	}
}

func TestRetainingWithUnsyncedMarkerLeavesSource(t *testing.T) {
	state := t.TempDir()
	opDir := filepath.Join(state, "00000000000000a1")
	if err := os.Mkdir(opDir, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(state, txnRetainedDirName)
	gapsFailSync(t, func(f *os.File) bool {
		return filepath.Base(f.Name()) == txnRetainedMarkerName+".tmp"
	})

	if moved, err := retainOpDir(opDir, root); moved != "" || !errors.Is(err, syscall.EIO) {
		t.Fatalf("retain = %q, %v, want a sync failure before moving the source", moved, err)
	}
	if _, err := os.Stat(opDir); err != nil {
		t.Fatalf("the operation must stay pending: %v", err)
	}
}

func TestPruningContinuesAfterOldestRenameFails(t *testing.T) {
	_, state := journalFixture(t)
	const oldest, middle, newest = "00000000000000a1", "00000000000000a2", "00000000000000a3"
	for i, name := range []string{oldest, middle, newest} {
		seedRetained(t, state, name, uint64(i+1), 10)
	}
	root := filepath.Join(state, txnRetainedDirName)
	setInt(t, &txnMaxRetained, 2)
	original := txnRename
	txnRename = func(from, to string) error {
		if filepath.Base(from) == oldest {
			return syscall.EIO
		}
		return original(from, to)
	}
	t.Cleanup(func() { txnRename = original })

	pruneRetained(root, "")
	for _, name := range []string{oldest, newest} {
		if _, err := os.Stat(filepath.Join(root, name, txnRetainedMarkerName)); err != nil {
			t.Fatalf("retained data for %s must remain: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, middle)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("prune must continue with the next entry: %v", err)
	}
}

func TestSweepPrunedRetriesFailedRemoval(t *testing.T) {
	root := t.TempDir()
	pruning := filepath.Join(root, txnPruningPrefix+"00000000000000a1")
	if err := os.Mkdir(pruning, 0o700); err != nil {
		t.Fatal(err)
	}
	original := txnRemoveAll
	fail := true
	txnRemoveAll = func(path string) error {
		if fail {
			return syscall.EIO
		}
		return original(path)
	}
	t.Cleanup(func() { txnRemoveAll = original })

	sweepPruned(root)
	if _, err := os.Stat(pruning); err != nil {
		t.Fatalf("failed sweep must leave the directory in place: %v", err)
	}
	fail = false
	sweepPruned(root)
	if _, err := os.Stat(pruning); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("next sweep must retry the removal: %v", err)
	}
}
