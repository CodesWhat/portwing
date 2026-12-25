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

func TestListRetainedDistinguishesAbsentAndInaccessiblePaths(t *testing.T) {
	missing := filepath.Join(t.TempDir(), txnRetainedDirName)
	if ops, err := listRetained(missing); len(ops) != 0 || err != nil {
		t.Fatalf("listing absent retention directory = %v, %v", ops, err)
	}

	blocked := filepath.Join(gapsBlocker(t), txnRetainedDirName)
	if ops, err := listRetained(blocked); len(ops) != 0 || !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("listing retention below a file = %v, %v, want ENOTDIR", ops, err)
	}

	log := captureSlog(t)
	cm := &ComposeManager{txnDir: filepath.Join(filepath.Dir(blocked), composeTxnDirName)}
	cm.reconcileRetained(blocked)
	if !strings.Contains(log.String(), "could not look at the retained compose transactions") {
		t.Fatalf("missing retention lookup error: %s", log.String())
	}
}

func TestUnreadableRetentionDirectoryDoesNotLoseOperations(t *testing.T) {
	gapsSkipAsRoot(t)
	_, state := journalFixture(t)
	const name = "00000000000000a1"
	seedRetained(t, state, name, 1, 10)
	retained := filepath.Join(state, txnRetainedDirName)
	pruning := filepath.Join(retained, txnPruningPrefix+name)
	if err := os.Rename(filepath.Join(retained, name), pruning); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(retained, 0o100); err != nil { // #nosec G302 -- remove read access while keeping directory traversal.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(retained, 0o700) }) // #nosec G302 -- restore private directory access.
	log := captureSlog(t)
	cm := &ComposeManager{txnDir: filepath.Join(state, composeTxnDirName)}
	cm.reconcileRetained(retained)
	if !strings.Contains(log.String(), "could not list the retained compose transactions") {
		t.Fatalf("missing retention listing error: %s", log.String())
	}
	if _, err := os.Stat(filepath.Join(pruning, txnRetainedMarkerName)); err != nil {
		t.Fatalf("unreadable directory lost its pruning entry: %v", err)
	}

	if err := os.Chmod(retained, 0o700); err != nil { // #nosec G302 -- restore private directory access.
		t.Fatal(err)
	}
	cm.reconcileRetained(retained)
	if _, err := os.Stat(pruning); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("reconciliation did not retry the pruning entry: %v", err)
	}
}

func TestPutBackDisplacedDirectoryKeepsReplacement(t *testing.T) {
	stack := t.TempDir()
	const (
		aside = ".portwing-displaced-00000000000000a1-0"
		name  = "compose.yaml"
	)
	for _, dir := range []string{aside, name} {
		if err := os.Mkdir(filepath.Join(stack, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stack, dir, "data"), []byte(dir), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pin, err := os.Open(stack)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pin.Close() })
	ref, err := walkDir(pin, ".", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ref.close()
	if err := undisplace(ref, aside, name); err != nil {
		t.Fatalf("putting back a displaced directory with an occupied destination: %v", err)
	}
	for _, dir := range []string{aside, name} {
		data, err := os.ReadFile(filepath.Join(stack, dir, "data"))
		if err != nil || string(data) != dir {
			t.Fatalf("%s data = %q, %v", dir, data, err)
		}
	}
}
