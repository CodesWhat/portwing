// SPDX-License-Identifier: MIT

package docker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// A file a workload saved during a restore, under another user and mode 0600,
// can't be copied out by the agent. It stays where it was moved, the journal
// and backups are kept, and the stack is not held.
func TestAnUnreadableDisplacedFileDoesNotHoldTheStack(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its permission bits are")
	}
	// saveUnreadable replaces conf/keep.txt, just before the restore moves it
	// aside, with a save the agent can't open.
	saveUnreadable := func(t *testing.T, app string) {
		setBeforeDisplace(t, func(rel string) {
			if rel != "conf/keep.txt" {
				return
			}
			path := filepath.Join(app, rel)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("private save\n"), 0); err != nil {
				t.Fatal(err)
			}
		})
	}
	// check reads the kept entry back and then runs everything that could touch
	// it again: more operations on the stack, another update that is rolled
	// back, and another start.
	check := func(t *testing.T, cm *ComposeManager, stacks, state, logs string) {
		t.Helper()
		setBeforeDisplace(t, func(string) {})
		asides, err := filepath.Glob(filepath.Join(stacks, "app", "conf", displacedPrefix+"*"))
		if err != nil || len(asides) != 1 {
			t.Fatalf("asides = %v (%v), want the one the agent couldn't open:\n%s", asides, err, logs)
		}
		for _, want := range []string{"could not be opened", "file=conf/keep.txt", "conf/" + filepath.Base(asides[0])} {
			if !strings.Contains(logs, want) {
				t.Fatalf("the log doesn't say %q:\n%s", want, logs)
			}
		}
		if ops := retainedOps(t, state); len(ops) != 1 || len(opDirs(t, state)) != 0 {
			t.Fatalf("retained = %v, pending = %v, want the operation retained:\n%s", ops, opDirs(t, state), logs)
		}
		if _, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "app")); err != nil {
			t.Fatalf("the stack is held: %v", err)
		}
		requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")

		again := journalManager(stacks, state)
		var txn stackTxn
		if err := applyJournalRequest(again, &txn); err != nil {
			t.Fatal(err)
		}
		txn.rollback()
		journalManager(stacks, state)

		if err := os.Chmod(asides[0], 0o600); err != nil {
			t.Fatalf("the kept entry is gone: %v", err)
		}
		if got := readText(t, asides[0]); got != "private save\n" {
			t.Fatalf("the kept entry = %q, want the save", got)
		}
	}

	t.Run("recovery", func(t *testing.T) {
		stacks, state := crashApplied(t)
		revertTail(t, stacks)
		saveUnreadable(t, filepath.Join(stacks, "app"))
		logs := captureWarnings(t)
		cm := journalManager(stacks, state)
		check(t, cm, stacks, state, logs.String())
	})
	t.Run("live rollback", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		var txn stackTxn
		if err := applyJournalRequest(cm, &txn); err != nil {
			t.Fatal(err)
		}
		saveUnreadable(t, filepath.Join(stacks, "app"))
		logs := captureWarnings(t)
		txn.rollback()
		check(t, cm, stacks, state, logs.String())
	})
}

// With no state directory there is nowhere to retain an operation: it stays
// where it is, the log gives its path, nothing lands in the working directory
// and the stack is not held.
func TestNothingIsRetainedWithoutAStateDirectory(t *testing.T) {
	setup := func(t *testing.T) (cm *ComposeManager, stacks, cwd, tmp string, txn *stackTxn) {
		t.Helper()
		stacks, _ = journalFixture(t)
		cwd, tmp = t.TempDir(), t.TempDir()
		t.Chdir(cwd)
		t.Setenv("TMPDIR", tmp)
		cm = &ComposeManager{stacksDir: stacks}
		txn = &stackTxn{}
		if err := applyJournalRequest(cm, txn); err != nil {
			t.Fatal(err)
		}
		return cm, stacks, cwd, tmp, txn
	}
	check := func(t *testing.T, cm *ComposeManager, cwd, tmp string, buf fmt.Stringer) {
		t.Helper()
		// Locking the stack retries a rollback that didn't finish.
		_, lockErr := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "app"))
		logs := buf.String()
		if entries, err := os.ReadDir(cwd); err != nil || len(entries) != 0 {
			t.Fatalf("the working directory holds %v (%v), want nothing:\n%s", entries, err, logs)
		}
		ops, err := filepath.Glob(filepath.Join(tmp, "portwing-compose-txn-*"))
		if err != nil || len(ops) != 1 {
			t.Fatalf("operation directories = %v (%v), want one:\n%s", ops, err, logs)
		}
		if backups, _ := filepath.Glob(filepath.Join(ops[0], "*.bak")); len(backups) == 0 {
			t.Fatalf("the backups are gone:\n%s", logs)
		}
		if !strings.Contains(logs, "no state directory") || !strings.Contains(logs, ops[0]) {
			t.Fatalf("the log doesn't give the path %s:\n%s", ops[0], logs)
		}
		if lockErr != nil {
			t.Fatalf("the stack is held: %v\n%s", lockErr, logs)
		}
	}

	// The restored file is removed as soon as it is in place, so its displaced
	// copy is the only one.
	t.Run("live rollback", func(t *testing.T) {
		cm, stacks, cwd, tmp, txn := setup(t)
		setLinkat(t, func(od int, op string, nd int, np string, flags int) error {
			err := unix.Linkat(od, op, nd, np, flags)
			if err == nil && np == "keep.txt" {
				_ = os.Remove(filepath.Join(stacks, "app", "conf", "keep.txt"))
			}
			return err
		})
		logs := captureWarnings(t)
		txn.rollback()
		setLinkat(t, unix.Linkat)
		check(t, cm, cwd, tmp, logs)
	})
	// The rollback fails on one file, and by the retry another writer has
	// changed the stack, so the retry has a directory to keep.
	t.Run("retried rollback", func(t *testing.T) {
		cm, stacks, cwd, tmp, txn := setup(t)
		setLinkat(t, func(od int, op string, nd int, np string, flags int) error {
			if np == "keep.txt" && strings.HasPrefix(op, ".portwing-r") {
				return unix.EIO
			}
			return unix.Linkat(od, op, nd, np, flags)
		})
		logs := captureWarnings(t)
		txn.rollback()
		setLinkat(t, unix.Linkat)
		writeStackFile(t, stacks, "compose.yaml", "another writer's\n")
		check(t, cm, cwd, tmp, logs)
		requireStackFile(t, stacks, "compose.yaml", "another writer's\n")
	})
}

// Nothing copies into an operation directory without a state directory today.
// If one holds a kept copy all the same, retiring it must neither remove it nor
// move it to a path derived from the temp directory.
func TestAKeptCopyIsNotRetiredWithoutAStateDirectory(t *testing.T) {
	base := t.TempDir()
	tmp := filepath.Join(base, "tmp")
	opDir := filepath.Join(tmp, "portwing-compose-txn-1")
	kept := filepath.Join(opDir, txnDisplacedKeepDir, "1")
	covWrite(t, kept, "a save\n")
	logs := captureWarnings(t)

	retained, err := (&ComposeManager{stacksDir: t.TempDir()}).retireOp(opDir)

	if !retained || err != nil {
		t.Fatalf("retireOp = %v, %v, want it retained:\n%s", retained, err, logs)
	}
	if got := readText(t, kept); got != "a save\n" {
		t.Fatalf("the kept copy = %q, want the save", got)
	}
	if entries, err := os.ReadDir(base); err != nil || len(entries) != 1 {
		t.Fatalf("beside the temp directory there is %v (%v), want only it", entries, err)
	}
	if !strings.Contains(logs.String(), "no state directory") || !strings.Contains(logs.String(), opDir) {
		t.Fatalf("the log doesn't give the path %s:\n%s", opDir, logs)
	}
}
