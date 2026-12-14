// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// txnFuzzOp is the operation directory name these tests use. The recovery fuzz
// target that lands later shares it and takes over this definition.
const txnFuzzOp = "0123456789abcdef"

// keptOpDir writes an operation directory for journal j under the state
// directory, with one copy a v1.11 undo kept in displaced/ and its sidecar, the
// way a v1.11 recovery pass that was cut off before the directory was retained
// leaves it for this version.
func keptOpDir(t *testing.T, stacks, state string, j txnJournal, content string) (opDir string) {
	t.Helper()
	abs, err := filepath.Abs(stacks)
	if err != nil {
		t.Fatal(err)
	}
	j.Version, j.StacksDir = txnJournalVersion, abs
	opDir = filepath.Join(state, composeTxnDirName, txnFuzzOp)
	keptDir := filepath.Join(opDir, compatKeptDir)
	if err := os.MkdirAll(keptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(&j)
	if err != nil {
		t.Fatal(err)
	}
	side, err := json.Marshal(map[string]any{"rel": "x.txt", "aside": compatDisplacedPrefix + txnFuzzOp + "-0", "mode": 0o600, "size": len(content), "sha256": "00"})
	if err != nil {
		t.Fatal(err)
	}
	for path, b := range map[string][]byte{
		filepath.Join(opDir, txnJournalName): data,
		filepath.Join(keptDir, "0"):          []byte(content),
		filepath.Join(keptDir, "0.json"):     side,
	} {
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return opDir
}

// requireKeptOpRetained checks that recovery retained the operation directory
// with its kept copy byte for byte and its journal, logged the retention once
// (by the warning that names the stack, or by the one the undo path logs) and
// claimed no removal, and holds no stack for it.
func requireKeptOpRetained(t *testing.T, cm *ComposeManager, state string, logs fmt.Stringer, stack, content string) {
	t.Helper()
	out := logs.String()
	retention := "holds kept copies"
	if strings.Contains(out, "copies a newer agent kept") {
		retention = "copies a newer agent kept"
	} else if !strings.Contains(out, retention) || !strings.Contains(out, "stack="+stack) {
		t.Fatalf("the log does not say the directory was retained for its kept copies:\n%s", out)
	}
	for _, claim := range []string{"journal retired", "backups removed", "had no journal, discarded", "discarding it", "could not be discarded"} {
		if strings.Contains(out, claim) {
			t.Fatalf("the log claims a removal (%q) of a directory that was retained:\n%s", claim, out)
		}
	}
	if got := strings.Count(out, retention); got != 1 {
		t.Fatalf("the retention is logged %d times, want once:\n%s", got, out)
	}
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("the operation directory is still in the transaction directory: %v", left)
	}
	ops := retainedOps(t, state)
	if len(ops) != 1 || ops[0] != txnFuzzOp {
		t.Fatalf("retained = %v, want only %s", ops, txnFuzzOp)
	}
	retained := filepath.Join(state, txnRetainedDirName, txnFuzzOp)
	got, err := os.ReadFile(filepath.Join(retained, compatKeptDir, "0"))
	if err != nil || string(got) != content {
		t.Fatalf("the retained kept copy = %q, %v; want %q", got, err, content)
	}
	if _, ok := readRetainedMarker(retained); !ok {
		t.Fatal("the retained directory has no valid marker")
	}
	data, err := os.ReadFile(filepath.Join(retained, txnJournalName))
	var j txnJournal
	if err != nil || json.Unmarshal(data, &j) != nil || j.validate() != nil {
		t.Fatalf("the retained journal does not read as a journal: %q, %v", data, err)
	}
	cm.txnMu.Lock()
	defer cm.txnMu.Unlock()
	if len(cm.txnPending) != 0 || len(cm.txnUnknown) != 0 {
		t.Fatalf("the stack is held for a retained directory: pending %v, unknown %v", cm.txnPending, cm.txnUnknown)
	}
}

// The stack directory the transaction created is gone and nothing it replaced
// was ever in it, which discards the journal. A copy a v1.11 undo kept before
// it was cut off is the workload's only copy of a file: the directory is
// retained with the copy, not removed.
func TestRecoveryRetainsKeptCopiesWhenTheStackItCreatedIsGone(t *testing.T) {
	stacks, state := journalFixture(t)
	keptOpDir(t, stacks, state, txnJournal{
		Own: "gone", OwnID: &dirID{Dev: 1, Ino: 2}, OwnCreated: true, State: txnRollingBack, Backed: 1,
		Changes: []stackChange{{Rel: "x.txt", Staged: ".new-x.txt"}},
	}, "the workload's save\n")
	logs := captureWarnings(t)

	cm := journalManager(stacks, state)

	requireKeptOpRetained(t, cm, state, logs, "gone", "the workload's save\n")
}

// A journal that backed up nothing has no stack directory to open, and its
// undo already retains a directory with a kept copy. It is pinned so a change
// to either path keeps doing so.
func TestRecoveryRetainsKeptCopiesOfAJournalThatBackedNothingUp(t *testing.T) {
	stacks, state := journalFixture(t)
	keptOpDir(t, stacks, state, txnJournal{Own: "app", State: txnRollingBack}, "a save\n")
	logs := captureWarnings(t)

	cm := journalManager(stacks, state)

	requireKeptOpRetained(t, cm, state, logs, "app", "a save\n")
}

// A committed journal is retired with its backups, and the same rule holds:
// nothing that holds a kept copy is removed.
func TestRecoveryRetainsKeptCopiesOfACommittedJournal(t *testing.T) {
	stacks, state := journalFixture(t)
	keptOpDir(t, stacks, state, txnJournal{Own: "app", State: txnCommitted}, "a save\n")
	logs := captureWarnings(t)

	cm := journalManager(stacks, state)

	requireKeptOpRetained(t, cm, state, logs, "app", "a save\n")
}

// A directory with no journal is only deleted by recovery, and the same rule
// holds for one that holds a kept copy.
func TestRecoveryRetainsKeptCopiesOfADirectoryWithNoJournal(t *testing.T) {
	stacks, state := journalFixture(t)
	opDir := keptOpDir(t, stacks, state, txnJournal{Own: "app", State: txnCommitted}, "a save\n")
	if err := os.Remove(filepath.Join(opDir, txnJournalName)); err != nil {
		t.Fatal(err)
	}
	logs := captureWarnings(t)

	journalManager(stacks, state)

	out := logs.String()
	if !strings.Contains(out, "holds kept copies") || strings.Contains(out, "had no journal, discarded") {
		t.Fatalf("the log does not say the directory was retained, or claims it was discarded:\n%s", out)
	}
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("the operation directory is still in the transaction directory: %v", left)
	}
	got, err := os.ReadFile(filepath.Join(state, txnRetainedDirName, txnFuzzOp, compatKeptDir, "0"))
	if err != nil || string(got) != "a save\n" {
		t.Fatalf("the retained kept copy = %q, %v", got, err)
	}
}

// A retention that fails returns the error and leaves the directory where it
// was, so the journal stays pending.
func TestRetireOpDirLeavesAKeptCopyWhereItIsWhenItCannotRetainIt(t *testing.T) {
	stacks, state := journalFixture(t)
	opDir := keptOpDir(t, stacks, state, txnJournal{Own: "app", State: txnRollingBack}, "a save\n")
	// A file where the retained directory belongs.
	if err := os.WriteFile(filepath.Join(state, txnRetainedDirName), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	retained, err := retireOpDir(opDir)
	if err == nil {
		t.Fatalf("retireOpDir = %v, nil; want the retention's error", retained)
	}
	got, readErr := os.ReadFile(filepath.Join(opDir, compatKeptDir, "0"))
	if readErr != nil || string(got) != "a save\n" {
		t.Fatalf("the kept copy = %q, %v; want it left in place", got, readErr)
	}
	if _, statErr := os.Lstat(filepath.Join(opDir, txnJournalName)); statErr != nil {
		t.Fatalf("the journal was removed: %v", statErr)
	}
}

// retireOpDir refuses to remove a directory with kept copies for every caller,
// and a directory whose displaced/ is empty is still removed.
func TestRetireOpDirRetainsKeptCopiesAndRemovesAnEmptyDisplacedDirectory(t *testing.T) {
	stacks, state := journalFixture(t)
	opDir := keptOpDir(t, stacks, state, txnJournal{Own: "app", State: txnRollingBack}, "a save\n")
	logs := captureWarnings(t)

	if retained, err := retireOpDir(opDir); err != nil || !retained {
		t.Fatalf("retireOpDir = %v, %v; want it retained", retained, err)
	}
	if _, err := os.Lstat(opDir); err == nil {
		t.Fatal("the operation directory is still in the transaction directory")
	}
	if got, err := os.ReadFile(filepath.Join(state, txnRetainedDirName, txnFuzzOp, compatKeptDir, "0")); err != nil || string(got) != "a save\n" {
		t.Fatalf("the retained kept copy = %q, %v", got, err)
	}
	if !strings.Contains(logs.String(), "holds kept copies") {
		t.Fatalf("no warning:\n%s", logs)
	}

	empty := filepath.Join(state, composeTxnDirName, "fedcba9876543210")
	if err := os.MkdirAll(filepath.Join(empty, compatKeptDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if retained, err := retireOpDir(empty); err != nil || retained {
		t.Fatalf("retireOpDir = %v, %v; want it removed", retained, err)
	}
	if _, err := os.Lstat(empty); err == nil {
		t.Fatal("an operation directory with an empty displaced directory was kept")
	}
	if ops := retainedOps(t, state); len(ops) != 1 {
		t.Fatalf("retained = %v, want only the directory with the copy", ops)
	}
}

// Kept-copy retention shares the scan's lock budget: with the retained
// directory's lock held elsewhere, one scan waits for it once however many
// operation directories hold kept copies. Each directory stays where it was
// with its journal pending, and the next scan, once the lock is free, retains
// them all.
func TestScanWaitsForTheRetainedLockOnceForKeptCopies(t *testing.T) {
	stacks, state := journalFixture(t)
	first := keptOpDir(t, stacks, state, txnJournal{Own: "app", State: txnCommitted}, "a save\n")
	base := filepath.Join(state, composeTxnDirName)
	copyTree(t, first, filepath.Join(base, "00000000000000b1"))
	copyTree(t, first, filepath.Join(base, "00000000000000b2"))
	retained := filepath.Join(state, txnRetainedDirName)
	held, err := lockRetained(retained)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			_ = held.Close()
		}
	}()
	const wait = 400 * time.Millisecond
	setDuration(t, &txnRetainedLockWait, wait)
	start := time.Now()
	cm := journalManager(stacks, state)
	elapsed := time.Since(start)
	if elapsed < wait {
		t.Fatalf("scan took %v, it should have waited %v for the lock once", elapsed, wait)
	}
	if elapsed >= 2*wait {
		t.Fatalf("scan took %v: it waited for the lock more than once (budget %v)", elapsed, wait)
	}
	if ops := opDirs(t, state); len(ops) != 3 {
		t.Fatalf("op dirs = %v, want all three left in place", ops)
	}
	for _, op := range opDirs(t, state) {
		if _, err := os.Stat(filepath.Join(base, op, txnJournalName)); err != nil {
			t.Fatalf("journal of %s is gone: %v", op, err)
		}
	}
	_ = held.Close()
	released = true
	cm.RecoverComposeTxns()
	if ops := opDirs(t, state); len(ops) != 0 {
		t.Fatalf("op dirs = %v after the lock was free, want none", ops)
	}
	if got := retainedOps(t, state); len(got) != 3 {
		t.Fatalf("retained = %v, want all three", got)
	}
}
