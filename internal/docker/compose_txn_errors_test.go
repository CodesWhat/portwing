// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestStackTxnDoesNotRecordItsRootForRollback(t *testing.T) {
	var txn stackTxn
	dir := t.TempDir()
	root, err := txn.open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer txn.rollback()

	txn.own = "app"
	txn.noteMissingDirs(root, ".")
	txn.noteMissingDirs(root, "app/..")
	if len(txn.dirs) != 0 {
		t.Fatalf("rollback recorded the transaction root: %v", txn.dirs)
	}
	txn.rollback()
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("stacks directory after rollback: %v", err)
	}
}

func TestStackTxnRemovePreservesFilesOnFailure(t *testing.T) {
	t.Run("metadata failure", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "compose.yaml")
		if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := root.Close(); err != nil {
			t.Fatal(err)
		}

		var txn stackTxn
		if err := txn.remove(root, "compose.yaml"); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("remove with closed root: %v", err)
		}
		if len(txn.changes) != 0 || readText(t, path) != "old" {
			t.Fatal("failed removal changed the transaction or source")
		}
	})

	t.Run("backup rename failure", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "compose.yaml")
		if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		originalSuffix := stagingSuffix
		stagingSuffix = func() string { return "fixed" }
		t.Cleanup(func() { stagingSuffix = originalSuffix })
		backup := filepath.Join(dir, stackBackupName("compose.yaml"))
		if err := os.Mkdir(backup, 0o700); err != nil {
			t.Fatal(err)
		}
		child := filepath.Join(backup, "keep")
		if err := os.WriteFile(child, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		var txn stackTxn
		root, err := txn.open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer txn.rollback()

		var linkErr *os.LinkError
		if err := txn.remove(root, "compose.yaml"); !errors.As(err, &linkErr) {
			t.Fatalf("remove with blocked backup destination: %v", err)
		}
		if len(txn.changes) != 0 || readText(t, path) != "old" || readText(t, child) != "keep" {
			t.Fatal("failed removal changed the transaction, source, or existing backup")
		}
	})
}

func TestCopyRootedDropsIncompleteBackup(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "src"), 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	if err := copyRooted(root, "src", "dst"); err == nil {
		t.Fatal("copied a directory as a backup file")
	}
	if _, err := root.Stat("dst"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incomplete backup after copy failed: %v", err)
	}
}

func TestStackBackupClosedSource(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	f, err := os.CreateTemp(dir, "source")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := writeStackBackup(root, "backup", f); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("closed source returned %v", err)
	}
	if _, err := root.Stat("backup"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected backup stat result %v", err)
	}
}
