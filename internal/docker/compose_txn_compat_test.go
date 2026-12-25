// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// These tests build the state a v1.11 agent leaves and check that this version
// reads it. They swap txnStep, so none of them runs in parallel.

// markRollingBack rewrites the journal of the one operation directory as a
// v1.11 recovery does before it restores a file.
func markRollingBack(t *testing.T, state string) (opDir string, j txnJournal) {
	t.Helper()
	opDir, j = readTxnJournal(t, state)
	j.State = txnRollingBack
	data, err := json.Marshal(&j)
	if err != nil {
		t.Fatal(err)
	}
	writeSealed(t, filepath.Join(opDir, txnJournalName), data)
	return opDir, j
}

// strandRestore leaves the stack as a v1.11 restore killed between the move
// aside and the link does: rel is renamed to its displaced name, and the
// restore temp file holds the content it was about to link in.
func strandRestore(t *testing.T, stacks, opDir string, j txnJournal, rel string, withTemp bool) (aside string) {
	t.Helper()
	app := filepath.Join(stacks, "app")
	for i, c := range j.Changes {
		if c.Rel != rel {
			continue
		}
		aside = filepath.Join(app, filepath.Dir(rel), displacedPrefix+filepath.Base(opDir)+"-"+strconv.Itoa(i))
		if err := os.Rename(filepath.Join(app, rel), aside); err != nil {
			t.Fatal(err)
		}
		if withTemp {
			backup, err := os.ReadFile(filepath.Join(opDir, c.Backup))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(app, c.Restore), backup, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return aside
	}
	t.Fatalf("%s is not in the journal", rel)
	return ""
}

// A v1.11 restore killed after it moved a file aside and before it linked the
// restored one in leaves the file absent. Recovery puts the entry back and
// restores the stack as it would have if the move had never happened.
func TestRecoveryPutsBackAFileAV111RestoreMovedAside(t *testing.T) {
	for _, rel := range []string{"compose.yaml", "conf/keep.txt"} {
		t.Run(rel, func(t *testing.T) {
			stacks, state := journalFixture(t)
			before := txnTreeSnapshot(t, stacks)
			crashAtStep(t, journalManager(stacks, state), "synced", 0)
			opDir, j := markRollingBack(t, state)
			strandRestore(t, stacks, opDir, j, rel, true)
			if _, err := os.Stat(filepath.Join(stacks, "app", rel)); err == nil {
				t.Fatalf("%s is still in place", rel)
			}
			logs := captureWarnings(t)

			journalManager(stacks, state)

			requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
			requireRetired(t, state, logs, "journal retired")
			if strings.Contains(logs.String(), "nothing restored") {
				t.Fatalf("the absent file was read as someone else's change:\n%s", logs)
			}
		})
	}
}

// With the restore temp file gone, the restored file had been linked in and the
// name was emptied afterwards: the entry is not put back, and the stack is
// treated as changed.
func TestRecoveryDoesNotPutBackAFileTheWorkloadDeleted(t *testing.T) {
	stacks, state := journalFixture(t)
	crashAtStep(t, journalManager(stacks, state), "synced", 0)
	opDir, j := markRollingBack(t, state)
	_ = strandRestore(t, stacks, opDir, j, "compose.yaml", false)
	logs := captureWarnings(t)

	journalManager(stacks, state)

	if _, err := os.Stat(filepath.Join(stacks, "app", "compose.yaml")); err == nil {
		t.Fatal("the deleted file was brought back")
	}
	// v1.11 moves the kept entry out of the stack into the retained
	// operation's displaced/ directory (v1.10 leaves it beside the file).
	requireNoDisplaced(t, filepath.Join(stacks, "app"))
	if ops := retainedOps(t, state); len(ops) != 1 {
		t.Fatalf("retained ops = %v, want exactly one", ops)
	}
	if kept, _ := filepath.Glob(filepath.Join(state, "compose-txn-retained", "*", txnDisplacedKeepDir, "*")); len(kept) == 0 {
		t.Fatal("the displaced entry was not kept in the retained operation")
	}
	if !strings.Contains(logs.String(), "nothing restored") {
		t.Fatalf("logs = %s, want the stack reported as changed", logs)
	}
}

// A v1.11 undo that kept a workload's save in the operation directory
// (displaced/) must not have it deleted when this version retires the
// operation: the directory is retained with the copy in it.
func TestRecoveryRetainsAnOperationHoldingAV111KeptCopy(t *testing.T) {
	stacks, state := journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	crashAtStep(t, journalManager(stacks, state), "armed", 0)
	opDir, _ := markRollingBack(t, state)
	kept := filepath.Join(opDir, txnDisplacedKeepDir)
	if err := os.Mkdir(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kept, "1"), []byte("workload save\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kept, "1.json"), []byte(`{"rel":"compose.yaml","aside":"x","mode":384,"size":14,"sha256":"00"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := captureWarnings(t)

	journalManager(stacks, state)

	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	requireRetired(t, state, logs, "retained")
	ops := retainedOps(t, state)
	if len(ops) != 1 {
		t.Fatalf("retained ops = %v, want the operation", ops)
	}
	if got := readText(t, filepath.Join(state, txnRetainedDirName, ops[0], txnDisplacedKeepDir, "1")); got != "workload save\n" {
		t.Fatalf("the kept copy = %q", got)
	}
	if strings.Contains(logs.String(), "journal retired") {
		t.Fatalf("an operation with a kept copy was logged as retired:\n%s", logs)
	}
}

// An empty displaced/ holds nothing to keep.
func TestRecoveryRetiresAnOperationWithAnEmptyDisplacedDirectory(t *testing.T) {
	stacks, state := journalFixture(t)
	crashAtStep(t, journalManager(stacks, state), "armed", 0)
	opDir, _ := markRollingBack(t, state)
	if err := os.Mkdir(filepath.Join(opDir, txnDisplacedKeepDir), 0o700); err != nil {
		t.Fatal(err)
	}
	logs := captureWarnings(t)

	journalManager(stacks, state)

	requireRetired(t, state, logs, "journal retired")
	if ops := retainedOps(t, state); len(ops) != 0 {
		t.Fatalf("retained ops = %v, want none", ops)
	}
}

// strandAs is strandRestore with the entry v1.11 moved aside made by mk, as the
// copyNo'th copy of the name: the live file is parked outside the stack, mk
// makes the aside, and the restore temp file holds the backup.
func strandAs(t *testing.T, stacks, opDir string, j txnJournal, rel string, copyNo int, mk func(aside string)) (aside string) {
	t.Helper()
	app := filepath.Join(stacks, "app")
	for i, c := range j.Changes {
		if c.Rel != rel {
			continue
		}
		if err := os.Rename(filepath.Join(app, rel), filepath.Join(t.TempDir(), "parked")); err != nil {
			t.Fatal(err)
		}
		aside = filepath.Join(app, filepath.Dir(rel), displacedPrefix+filepath.Base(opDir)+"-"+strconv.Itoa(i+copyNo*displacedStride))
		mk(aside)
		backup, err := os.ReadFile(filepath.Join(opDir, c.Backup))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(app, c.Restore), backup, 0o600); err != nil {
			t.Fatal(err)
		}
		return aside
	}
	t.Fatalf("%s is not in the journal", rel)
	return ""
}

// An entry that is a link goes back as the link: it is moved, never followed,
// so what it points at (here a file outside the stacks directory) is not
// touched and not read as the stack file.
func TestRecoveryPutsBackALinkEntryWithoutFollowingIt(t *testing.T) {
	stacks, state := journalFixture(t)
	crashAtStep(t, journalManager(stacks, state), "synced", 0)
	opDir, j := markRollingBack(t, state)
	outside := filepath.Join(t.TempDir(), "sentinel.txt")
	if err := os.WriteFile(outside, []byte("do not touch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	aside := strandAs(t, stacks, opDir, j, "compose.yaml", 0, func(aside string) {
		if err := os.Symlink(outside, aside); err != nil {
			t.Fatal(err)
		}
	})
	logs := captureWarnings(t)

	journalManager(stacks, state)

	name := filepath.Join(stacks, "app", "compose.yaml")
	if target, err := os.Readlink(name); err != nil || target != outside {
		t.Fatalf("compose.yaml = %q, %v; want the link to %s\n%s", target, err, outside, logs)
	}
	if _, err := os.Lstat(aside); err == nil {
		t.Fatal("the entry is still beside the name")
	}
	if got := readText(t, outside); got != "do not touch\n" {
		t.Fatalf("what the link points at was written: %q", got)
	}
	retained := requireKept(t, state, logs, "nothing restored")
	if got := retainedBackups(t, retained); !got["old compose\n"] {
		t.Fatalf("the backups were not kept: %v", got)
	}
}

// An entry that is a directory goes back as the directory, as v1.11's own
// recovery puts it back. The name is then not a file the update wrote, so the
// stack is read as changed and nothing in it is restored over the directory.
func TestRecoveryPutsBackADirectoryEntryAndRestoresNothingOverIt(t *testing.T) {
	stacks, state := journalFixture(t)
	crashAtStep(t, journalManager(stacks, state), "synced", 0)
	opDir, j := markRollingBack(t, state)
	strandAs(t, stacks, opDir, j, "compose.yaml", 0, func(aside string) {
		if err := os.Mkdir(aside, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(aside, "inner"), []byte("workload data\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	logs := captureWarnings(t)

	journalManager(stacks, state)

	if got := readText(t, filepath.Join(stacks, "app", "compose.yaml", "inner")); got != "workload data\n" {
		t.Fatalf("the directory's file = %q", got)
	}
	requireKept(t, state, logs, "nothing restored")
}

// A crash between the link and the unlink leaves the name and the entry as one
// file. The next recovery does not put anything back and restores the stack as
// it would have. The entry holds the applied copy, which the name held too, so
// it is a duplicate and is removed (v1.10 left it beside the name).
func TestRecoveryReadsAnEntryThatWasLinkedBackButNotUnlinked(t *testing.T) {
	stacks, state := journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	crashAtStep(t, journalManager(stacks, state), "synced", 0)
	opDir, j := markRollingBack(t, state)
	aside := strandRestore(t, stacks, opDir, j, "compose.yaml", true)
	if err := os.Link(aside, filepath.Join(stacks, "app", "compose.yaml")); err != nil {
		t.Fatal(err)
	}
	logs := captureWarnings(t)

	journalManager(stacks, state)

	requireRetired(t, state, logs, "journal retired")
	if strings.Contains(logs.String(), "put back") {
		t.Fatalf("a name that is there was put back over:\n%s", logs)
	}
	after := txnTreeSnapshot(t, stacks)
	if got, ok := after[filepath.Join("app", filepath.Base(aside))]; ok {
		t.Fatalf("the duplicate entry is still beside the name: %q", got)
	}
	requireSameTxnTree(t, after, before)
}

// Entries of one change that share its number modulo the stride are copies of
// the same name, and the newest, the highest number, is the one that held the
// live entry. The older copy holds the applied file, which the name held too
// once the newest was put back, so it is removed (v1.10 left it). Entries of
// another operation, and of a number past the journal's changes, are not this
// recovery's and stay.
func TestRecoveryPutsBackTheNewestOfSeveralEntriesOfOneChange(t *testing.T) {
	stacks, state := journalFixture(t)
	crashAtStep(t, journalManager(stacks, state), "synced", 0)
	opDir, j := markRollingBack(t, state)
	older := strandRestore(t, stacks, opDir, j, "compose.yaml", true)
	idx := slices.IndexFunc(j.Changes, func(c stackChange) bool { return c.Rel == "compose.yaml" })
	app := filepath.Join(stacks, "app")
	newest := filepath.Join(app, displacedPrefix+filepath.Base(opDir)+"-"+strconv.Itoa(idx+displacedStride))
	foreign := filepath.Join(app, displacedPrefix+"fedcba9876543210-"+strconv.Itoa(idx+displacedStride))
	beyond := filepath.Join(app, displacedPrefix+filepath.Base(opDir)+"-"+strconv.Itoa(len(j.Changes)))
	for path, data := range map[string]string{newest: "the workload's save\n", foreign: "foreign\n", beyond: "beyond\n"} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	logs := captureWarnings(t)

	journalManager(stacks, state)

	if got := readText(t, filepath.Join(app, "compose.yaml")); got != "the workload's save\n" {
		t.Fatalf("compose.yaml = %q, want the newest entry", got)
	}
	if _, err := os.Lstat(newest); err == nil {
		t.Fatal("the newest entry is still beside the name")
	}
	if _, err := os.Lstat(older); err == nil {
		t.Fatal("the older duplicate entry is still beside the name")
	}
	for path, want := range map[string]string{foreign: "foreign\n", beyond: "beyond\n"} {
		if got := readText(t, path); got != want {
			t.Fatalf("%s = %q, want %q", filepath.Base(path), got, want)
		}
	}
	requireKept(t, state, logs, "nothing restored")
}

func TestDisplacedRecoveryKeepsPendingOnLookupFailures(t *testing.T) {
	root := t.TempDir()
	pin, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pin.Close() })
	aside := displacedName("op", 0)
	writeTestFile(t, filepath.Join(root, aside), "saved", 0o600)
	writeTestFile(t, filepath.Join(root, "blocked"), "regular file", 0o600)
	for _, c := range []stackChange{
		{Rel: "blocked/file", Backup: "backup", Restore: "blocked/tmp"},
		{Rel: "file", Backup: "backup", Restore: "blocked/tmp"},
		{Rel: strings.Repeat("a", 400), Backup: "backup", Restore: "blocked"},
	} {
		j := txnJournal{Backed: 1, Changes: []stackChange{c}}
		if newDisplacer(pin, "op", &j).restoreStranded() {
			t.Fatalf("finished recovery despite failed lookup of %+v", c)
		}
	}
	d := newDisplacer(pin, "op", &txnJournal{})
	if d.putBack("blocked", aside, "file") || d.putBack(".", "missing", "file") {
		t.Fatal("reported success after losing the parent or source")
	}
	if got, err := os.ReadFile(filepath.Join(root, aside)); err != nil || string(got) != "saved" {
		t.Fatalf("displaced copy = %q, %v", got, err)
	}
	if _, err := opDirHasKeptCopies(filepath.Join(root, "blocked")); err == nil {
		t.Fatal("treated unreadable kept copies as absent")
	}
	if err := pin.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.listDisplaced("."); err == nil {
		t.Fatal("listed a closed stack")
	}
}

func TestDisplacedRecoveryRespectsMissingRestoreAndNewFiles(t *testing.T) {
	root := t.TempDir()
	pin, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pin.Close() }()
	d := newDisplacer(pin, "op", &txnJournal{})
	for _, path := range []string{"missing/tmp", "tmp"} {
		if gone, err := d.restoreTempGone(stackChange{Restore: path}); err != nil || !gone {
			t.Fatalf("%s absent = %t, %v", path, gone, err)
		}
	}
	aside := displacedName("op", 0)
	writeTestFile(t, filepath.Join(root, aside), "old", 0o600)
	writeTestFile(t, filepath.Join(root, "live"), "new", 0o600)
	ref, err := walkDir(pin, ".", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ref.close()
	if err := undisplace(ref, aside, "live"); err != nil {
		t.Fatal(err)
	}
	if !d.putBack(".", aside, "live") {
		t.Fatal("existing save blocked recovery")
	}
	j := txnJournal{Backed: 1, Changes: []stackChange{{Rel: "absent"}}}
	if !newDisplacer(pin, "op", &j).restoreStranded() {
		t.Fatal("no backup to recover")
	}
	for name, want := range map[string]string{aside: "old", "live": "new"} {
		if got, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v", name, got, err)
		}
	}
}

func TestClosedStackDescriptorCannotBeDuplicated(t *testing.T) {
	pin, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := pin.Close(); err != nil {
		t.Fatal(err)
	}
	if dup, err := dupFile(pin); err == nil {
		_ = dup.Close()
		t.Fatal("duplicated a closed stack descriptor")
	}
}
