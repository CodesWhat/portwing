// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"os"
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
