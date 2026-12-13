// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOpenRefusesARelativeStacksDirWithNoWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	txn := &stackTxn{}
	if _, err := txn.open(&ComposeManager{stacksDir: "stacks"}); err == nil {
		t.Fatal("resolved a relative stacks directory with no working directory")
	}
	if txn.root != nil {
		t.Fatal("a refused open left a root behind")
	}
}

// /dev/full takes every open and refuses every write, which is how a full disk
// fails the journal's temp file.
func TestWriteFileDurablyReportsAFullDisk(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("no /dev/full")
	}
	path := filepath.Join(t.TempDir(), "journal.json")
	if err := os.Symlink("/dev/full", path+".tmp"); err != nil {
		t.Fatal(err)
	}
	renamed, err := writeFileDurably(path, []byte("journal"), 0o600)
	if err == nil || renamed {
		t.Fatalf("renamed = %v, err = %v, want a failed write", renamed, err)
	}
	if _, err := os.Lstat(path + ".tmp"); err == nil {
		t.Fatal("the temp file stayed after a failed write")
	}
}
