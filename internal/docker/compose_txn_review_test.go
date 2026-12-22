// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestRetainedPruningWaitsForDurableRename(t *testing.T) {
	_, state := journalFixture(t)
	const name = "00000000000000a1"
	seedRetained(t, state, name, 1, 10)
	root := filepath.Join(state, txnRetainedDirName)
	pruning := filepath.Join(root, txnPruningPrefix+name)

	original := txnFsync
	fail := true
	txnFsync = func(f *os.File) error {
		if fail && f.Name() == root {
			return syscall.EIO
		}
		return original(f)
	}
	t.Cleanup(func() { txnFsync = original })

	if err := removeRetained(root, name); err != nil {
		t.Fatal(err)
	}
	sweepPruned(root)
	if _, err := os.Stat(filepath.Join(pruning, txnRetainedMarkerName)); err != nil {
		t.Fatalf("marker must survive until the rename is durable: %v", err)
	}
	fail = false
	sweepPruned(root)
	if _, err := os.Stat(pruning); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("sweep should finish the durable removal: %v", err)
	}
}

func TestSweepPrunedLeavesLinkedRootUntouched(t *testing.T) {
	outside := t.TempDir()
	pruning := filepath.Join(outside, txnPruningPrefix+"00000000000000a1")
	if err := os.Mkdir(pruning, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), txnRetainedDirName)
	if err := os.Symlink(outside, root); err != nil {
		t.Fatal(err)
	}

	sweepPruned(root)
	if _, err := os.Stat(pruning); err != nil {
		t.Fatalf("sweep should leave entries below linked roots untouched: %v", err)
	}
}

func TestRenameDisplacedNoReplace(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"displaced", "current"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })

	err = renameDisplacedNoReplace(fd, "displaced", "current")
	switch runtime.GOOS {
	case "linux", "darwin":
		if !errors.Is(err, unix.EEXIST) {
			t.Fatalf("rename over an existing destination: %v", err)
		}
	default:
		if !errors.Is(err, unix.ENOTSUP) {
			t.Fatalf("rename must fail when no atomic operation is available: %v", err)
		}
	}
	for _, name := range []string{"displaced", "current"} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(got) != name {
			t.Fatalf("%s = %q, %v", name, got, err)
		}
	}
}
