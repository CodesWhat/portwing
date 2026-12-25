// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// These tests swap the txn hooks, so none of them runs in parallel.

// pwKey is the physical key an operation on the stack at rel locks.
func pwKey(t *testing.T, cm *ComposeManager, rel string) string {
	t.Helper()
	base, err := canonicalStackLockPath(cm.stacksDir)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(base, rel)
}

// setTxnRename swaps the rename hook, nil restoring the real one.
func setTxnRename(t *testing.T, fn func(oldpath, newpath string) error) {
	t.Helper()
	orig := txnRename
	if fn == nil {
		fn = os.Rename
	}
	txnRename = fn
	t.Cleanup(func() { txnRename = orig })
}

func setTxnChown(t *testing.T, fn func(f *os.File, uid, gid int) error) {
	t.Helper()
	orig := txnChown
	txnChown = fn
	t.Cleanup(func() { txnChown = orig })
}

func isDirFile(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.IsDir()
}

// failOpDirSync makes every sync of an operation directory fail with EIO.
func failOpDirSync(t *testing.T, err error) {
	t.Helper()
	setTxnFsync(t, func(f *os.File) error {
		if isDirFile(f) && strings.Contains(f.Name(), composeTxnDirName) {
			return err
		}
		return f.Sync()
	})
}

// K1: a marker write that fails before its rename leaves the journal applying,
// so the rollback is an ordinary one.
func TestMarkerWriteFailingBeforeItsRenameLeavesTheJournalApplying(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	before := txnTreeSnapshot(t, stacks)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	setTxnFsync(t, func(f *os.File) error {
		if strings.HasSuffix(f.Name(), txnJournalName+".tmp") {
			return syscall.EIO
		}
		return f.Sync()
	})
	if err := txn.mark(); !errors.Is(err, syscall.EIO) {
		t.Fatalf("mark = %v, want the sync failure", err)
	}
	if txn.uncertain || txn.marked {
		t.Fatalf("uncertain = %v, marked = %v: a write that never renamed has an outcome", txn.uncertain, txn.marked)
	}
	if j := readTxnJournalState(t, state); j != txnApplying {
		t.Fatalf("journal state = %q, want applying", j)
	}
	setTxnFsync(t, nil)
	txn.rollback()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs = %v", left)
	}
}

// K1: a marker write that fails after its rename is taken back, and once the
// journal durably says applying again the rollback goes ahead.
func TestMarkerWriteFailingAfterItsRenameIsTakenBack(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	before := txnTreeSnapshot(t, stacks)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	failures := 0
	setTxnFsync(t, func(f *os.File) error {
		if isDirFile(f) && strings.Contains(f.Name(), composeTxnDirName) && failures == 0 {
			failures++
			return syscall.EIO
		}
		return f.Sync()
	})
	if err := txn.mark(); !errors.Is(err, syscall.EIO) {
		t.Fatalf("mark = %v, want the sync failure", err)
	}
	if txn.uncertain || txn.marked {
		t.Fatalf("uncertain = %v, marked = %v, want the demotion to have settled it", txn.uncertain, txn.marked)
	}
	if j := readTxnJournalState(t, state); j != txnApplying {
		t.Fatalf("journal state = %q, want applying after the demotion", j)
	}
	txn.rollback()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs = %v", left)
	}
}

// K1: when the marker may be on disk and can't be taken back, nothing is undone.
// The files and backups stay, the stack is held, and recovery does what the
// journal says: here it says committed, so the new files stay.
func TestUncertainMarkerKeepsFilesAndBackupsForRecovery(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	applied := txnTreeSnapshot(t, stacks)
	renames := 0
	setTxnRename(t, func(oldpath, newpath string) error {
		if strings.HasSuffix(oldpath, txnJournalName+".tmp") {
			renames++
			if renames > 1 {
				return syscall.EIO
			}
		}
		return os.Rename(oldpath, newpath)
	})
	failOpDirSync(t, syscall.EIO)

	if err := txn.mark(); !errors.Is(err, syscall.EIO) {
		t.Fatalf("mark = %v, want the sync failure", err)
	}
	if !txn.uncertain {
		t.Fatal("the marker may be on disk and wasn't taken back, but the outcome isn't uncertain")
	}
	txn.rollback()

	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), applied)
	dir, j := readTxnJournal(t, state)
	if j.State != txnCommitted {
		t.Fatalf("journal state = %q, want what the first write left", j.State)
	}
	if backups, _ := filepath.Glob(filepath.Join(dir, "*.bak")); len(backups) == 0 {
		t.Fatal("the backups were dropped although the decision isn't known")
	}
	if err := cm.checkTxnPending(pwKey(t, cm, "app")); err == nil {
		t.Fatal("the stack takes operations while its transaction is uncertain")
	}

	setTxnRename(t, nil)
	setTxnFsync(t, nil)
	journalManager(stacks, state)
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), applied)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs after recovery = %v", left)
	}
}

// K1: a rollback of a marked transaction that can't durably take the commit
// back registers the transaction instead of releasing the stack, and the retry
// reads what the journal says.
func TestRollbackThatCantDemoteTheMarkerHoldsTheStack(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	before := txnTreeSnapshot(t, stacks)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	applied := txnTreeSnapshot(t, stacks)
	if err := txn.mark(); err != nil {
		t.Fatal(err)
	}
	// The demotion's rename goes through and its directory sync fails.
	failOpDirSync(t, syscall.EIO)
	txn.rollback()

	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), applied)
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the transaction kept", opDirs(t, state))
	}
	if err := cm.checkTxnPending(pwKey(t, cm, "app")); err == nil {
		t.Fatal("the stack was released with its transaction unresolved")
	}

	setTxnFsync(t, nil)
	unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "app"))
	if err != nil {
		t.Fatalf("admission after the retry: %v", err)
	}
	unlock()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs = %v", left)
	}
}

// K2: the temp names don't depend on the target's, so a target at the
// filesystem's name limit stages, and the next request on the stack goes
// through instead of failing on the same name.
func TestMaxLengthTargetStagesAndALaterRequestSucceeds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	cm, stack, _ := guardFixture(t, "services:\n  a:\n    image: old\n", nil)
	state := t.TempDir()
	cm.WithTxnDir(state)
	recordingCompose(t, cm)
	long := strings.Repeat("n", 251) + ".yml"
	if len(long) != 255 {
		t.Fatalf("name is %d bytes", len(long))
	}

	for _, req := range []ComposeRequest{
		{StackName: "app", Operation: "up", Files: map[string]string{long: "x: 1\n"}},
		{StackName: "app", Operation: "up", Files: map[string]string{long: "x: 2\n", "other.txt": "o\n"}},
	} {
		resp, err := cm.Execute(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if !resp.Success {
			t.Fatalf("resp = %+v, want the request to go through", resp)
		}
	}
	if got := readText(t, filepath.Join(stack, long)); got != "x: 2\n" {
		t.Fatalf("%s = %q", long, got)
	}
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs = %v", left)
	}
}

func TestTempNameIsShortAndOnlyAbsenceMeansFree(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	var txn stackTxn
	root, err := txn.open(cm)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	txn.own = "app"
	name, err := txn.tempName(strings.Repeat("n", 255), "r")
	if err != nil || len(filepath.Base(name)) > 40 {
		t.Fatalf("name = %q, err = %v, want a short name whatever the target is called", name, err)
	}

	orig := stagingSuffix
	stagingSuffix = func() string { return strings.Repeat("x", 300) }
	t.Cleanup(func() { stagingSuffix = orig })
	if name, err := txn.tempName("compose.yaml", ""); err == nil {
		t.Fatalf("name = %q: a lookup that failed for a reason other than absence counted as free", name)
	}
}

// K3: a directory on the way to a backed-up file that has become a link to
// another directory inside the stack is not followed by a restore, and the
// journal stays.
func TestRecoverRefusesAnInteriorLinkInsideTheStack(t *testing.T) {
	stacks, state := journalFixture(t)
	crashAtStep(t, journalManager(stacks, state), "applied", 2)
	app := filepath.Join(stacks, "app")
	decoy := filepath.Join(app, "decoy")
	if err := os.Mkdir(decoy, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(app, "conf"), filepath.Join(app, "conf.moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("decoy", filepath.Join(app, "conf")); err != nil {
		t.Fatal(err)
	}

	journalManager(stacks, state)

	if entries, _ := os.ReadDir(decoy); len(entries) != 0 {
		t.Fatalf("the restore wrote through the link: %v", entries)
	}
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the unfinished journal kept", opDirs(t, state))
	}
}

// K3: removing the files a transaction created doesn't follow a link either.
func TestRollbackCleanupDoesNotFollowAnInteriorLink(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(stacks, "app")
	decoy := filepath.Join(app, "decoy")
	writeTestFile(t, filepath.Join(decoy, "b", "c.conf"), "keep me\n", 0o600)
	if err := os.Rename(filepath.Join(app, "a"), filepath.Join(app, "a.moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("decoy", filepath.Join(app, "a")); err != nil {
		t.Fatal(err)
	}

	txn.rollback()

	if got := readText(t, filepath.Join(decoy, "b", "c.conf")); got != "keep me\n" {
		t.Fatalf("decoy/b/c.conf = %q, the cleanup followed the link", got)
	}
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the journal kept", opDirs(t, state))
	}
	if err := cm.checkTxnPending(pwKey(t, cm, "app")); err == nil {
		t.Fatal("the stack takes operations with an unfinished rollback")
	}
}

func TestRollbackLeavesTheStackDirectoryInPlace(t *testing.T) {
	// crash runs a request that creates the stack "fresh" and panics at the
	// named step.
	crash := func(t *testing.T, step string) (stacks, state string) {
		t.Helper()
		stacks, state = journalFixture(t)
		cm := journalManager(stacks, state)
		setTxnStep(t, func(s, _ string) {
			if s == step {
				panic(txnCrash{})
			}
		})
		var txn stackTxn
		func() {
			defer func() {
				if _, ok := recover().(txnCrash); !ok {
					t.Fatalf("no crash at %q", step)
				}
				abandonTxn(&txn)
			}()
			_ = cm.writeStackFilesTxn(ComposeRequest{StackName: "fresh", Files: map[string]string{"compose.yaml": "x\n"}}, &txn)
		}()
		setTxnStep(t, func(string, string) {})
		return stacks, state
	}

	t.Run("a path that was never recorded is left alone", func(t *testing.T) {
		stacks, state := crash(t, "journal")
		fresh := filepath.Join(stacks, "fresh")
		writeTestFile(t, filepath.Join(fresh, "theirs.txt"), "not ours\n", 0o600)
		journalManager(stacks, state)
		if got := readText(t, filepath.Join(fresh, "theirs.txt")); got != "not ours\n" {
			t.Fatalf("theirs.txt = %q", got)
		}
		if len(opDirs(t, state)) != 0 {
			t.Fatalf("op dirs = %v, the journal had nothing to undo", opDirs(t, state))
		}
	})

	t.Run("an empty directory at an unrecorded path is left alone", func(t *testing.T) {
		stacks, state := crash(t, "journal")
		fresh := filepath.Join(stacks, "fresh")
		if err := os.Mkdir(fresh, 0o750); err != nil {
			t.Fatal(err)
		}
		journalManager(stacks, state)
		if _, err := os.Stat(fresh); err != nil {
			t.Fatalf("the directory was removed: %v", err)
		}
	})

	t.Run("the directory it created is ready for a retry", func(t *testing.T) {
		stacks, state := crash(t, "pinned")
		fresh := filepath.Join(stacks, "fresh")
		if _, err := os.Stat(fresh); err != nil {
			t.Fatal(err)
		}
		cm := journalManager(stacks, state)
		entries, err := os.ReadDir(fresh)
		if err != nil || len(entries) != 0 {
			t.Fatalf("rollback should keep the stack directory empty, got %v, %v", entries, err)
		}
		if len(opDirs(t, state)) != 0 {
			t.Fatalf("op dirs = %v", opDirs(t, state))
		}
		const next = "services: {}\n"
		if err := cm.writeStackFiles(ComposeRequest{StackName: "fresh", Files: map[string]string{"compose.yaml": next}}); err != nil {
			t.Fatal(err)
		}
		if got := readText(t, filepath.Join(fresh, "compose.yaml")); got != next {
			t.Fatalf("retried compose.yaml = %q, want %q", got, next)
		}
	})

	t.Run("a different directory at the path is left alone", func(t *testing.T) {
		stacks, state := crash(t, "pinned")
		fresh := filepath.Join(stacks, "fresh")
		if err := os.Rename(fresh, fresh+".moved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(fresh, 0o750); err != nil {
			t.Fatal(err)
		}
		journalManager(stacks, state)
		if _, err := os.Stat(fresh); err != nil {
			t.Fatalf("the replacement directory was removed: %v", err)
		}
	})

	t.Run("a file at the path is left alone", func(t *testing.T) {
		stacks, state := crash(t, "pinned")
		fresh := filepath.Join(stacks, "fresh")
		if err := os.Rename(fresh, fresh+".moved"); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, fresh, "a file\n", 0o600)
		journalManager(stacks, state)
		if got := readText(t, fresh); got != "a file\n" {
			t.Fatalf("fresh = %q", got)
		}
	})
}

// holdOpDir takes the lock on the one operation directory the way a live
// holder in another agent does, and returns a release.
func holdOpDir(t *testing.T, state string) func() {
	t.Helper()
	names := opDirs(t, state)
	if len(names) != 1 {
		t.Fatalf("op dirs = %v, want one", names)
	}
	lock, err := lockOpDir(filepath.Join(state, composeTxnDirName, names[0]))
	if err != nil {
		t.Fatal(err)
	}
	released := false
	t.Cleanup(func() {
		if !released {
			_ = lock.Close()
		}
	})
	return func() {
		released = true
		_ = lock.Close()
	}
}

// K5: an unresolved transaction holds the stack it belongs to, the stacks above
// it and the stacks below it, and nothing else. It is retried under its own
// stack's lock chain before an overlapping operation is admitted.
func TestPendingRefusalCoversTheStackItsAncestorsAndDescendants(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	var txn stackTxn
	req := ComposeRequest{StackName: "app/conf", Files: map[string]string{"keep.txt": "new\n", "added.txt": "a\n", "zlast.txt": "z\n"}}
	if err := cm.writeStackFilesTxn(req, &txn); err != nil {
		t.Fatal(err)
	}
	abandonTxn(&txn)
	applied := txnTreeSnapshot(t, stacks)
	release := holdOpDir(t, state)
	cm = journalManager(stacks, state) // a restart that finds the holder alive

	ctx := t.Context()
	for _, rel := range []string{"app/conf", "app", "app/conf/deeper"} {
		if unlock, err := cm.lockStackAdmitted(ctx, pwKey(t, cm, rel)); !errors.Is(err, errTxnUnresolved) {
			if err == nil {
				unlock()
			}
			t.Errorf("%s: err = %v, want the refusal", rel, err)
		}
	}
	for _, rel := range []string{"sibling", "app/conf2", "app/other"} {
		unlock, err := cm.lockStackAdmitted(ctx, pwKey(t, cm, rel))
		if err != nil {
			t.Errorf("%s: err = %v, want the unrelated stack admitted", rel, err)
			continue
		}
		unlock()
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), applied)

	// The holder is gone. Recovery runs while the retry holds the owner's whole
	// lock chain: its exclusive lock, the one the ancestor's request would
	// otherwise be racing for, is taken during the restore.
	release()
	// A mix of original and applied files is restored: take the last created
	// file away, as it was before, so the files before it (keep.txt among them)
	// are applied, a prefix of the update's order, and get restored.
	if err := os.Remove(filepath.Join(stacks, "app", "conf", "zlast.txt")); err != nil {
		t.Fatal(err)
	}
	heldDuringRestore := false
	setTxnFsync(t, func(f *os.File) error {
		if !heldDuringRestore && strings.Contains(f.Name(), ".portwing-r") {
			short, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			if unlock, err := cm.lockStack(short, pwKey(t, cm, "app/conf")); err != nil {
				heldDuringRestore = true
			} else {
				unlock()
			}
		}
		return f.Sync()
	})
	unlock, err := cm.lockStackAdmitted(ctx, pwKey(t, cm, "app"))
	if err != nil {
		t.Fatalf("admission of the ancestor after the holder left: %v", err)
	}
	unlock()
	if !heldDuringRestore {
		t.Error("the retry restored without holding the owner's stack lock")
	}
	if got := readText(t, filepath.Join(stacks, "app", "conf", "keep.txt")); got != "old keep\n" {
		t.Fatalf("conf/keep.txt = %q, want the previous revision back before the ancestor's operation", got)
	}
	if len(opDirs(t, state)) != 0 {
		t.Fatalf("op dirs = %v", opDirs(t, state))
	}
}

// K6: a stack directory that is gone is only grounds for dropping the journal
// when the journal shows the transaction created it.
func TestMissingStackKeepsTheBackupsUnlessTheTransactionCreatedIt(t *testing.T) {
	t.Run("a pre-existing stack is kept", func(t *testing.T) {
		stacks, state := journalFixture(t)
		before := txnTreeSnapshot(t, stacks)
		crashMidApply(t, stacks, state)
		app := filepath.Join(stacks, "app")
		if err := os.Rename(app, app+".moved"); err != nil {
			t.Fatal(err)
		}
		journalManager(stacks, state)
		dir, _ := readTxnJournal(t, state)
		if backups, _ := filepath.Glob(filepath.Join(dir, "*.bak")); len(backups) == 0 {
			t.Fatal("the backups were dropped although the stack they belong to was only moved")
		}
		if err := os.Rename(app+".moved", app); err != nil {
			t.Fatal(err)
		}
		journalManager(stacks, state)
		requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
		if len(opDirs(t, state)) != 0 {
			t.Fatalf("op dirs = %v", opDirs(t, state))
		}
	})

	t.Run("a stack the transaction created is retired", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		var txn stackTxn
		if err := cm.writeStackFilesTxn(ComposeRequest{StackName: "fresh", Files: map[string]string{"compose.yaml": "x\n"}}, &txn); err != nil {
			t.Fatal(err)
		}
		abandonTxn(&txn)
		if err := os.RemoveAll(filepath.Join(stacks, "fresh")); err != nil {
			t.Fatal(err)
		}
		journalManager(stacks, state)
		if len(opDirs(t, state)) != 0 {
			t.Fatalf("op dirs = %v, want the journal retired", opDirs(t, state))
		}
	})
}

// K6: a restore into a stack whose interior parent has been removed makes the
// parent again.
func TestRestoreRecreatesAMissingInteriorParent(t *testing.T) {
	stacks, state := journalFixture(t)
	crashAtStep(t, journalManager(stacks, state), "applied", 2)
	app := filepath.Join(stacks, "app")
	if err := os.RemoveAll(filepath.Join(app, "conf")); err != nil {
		t.Fatal(err)
	}

	// Recovery would leave a stack with a missing file alone (it is not in
	// either state), so the restore itself is driven the way a live rollback
	// runs it.
	dir, j := readTxnJournal(t, state)
	if !undoTxn(gapsPinned(t, app), dir, &j, false) {
		t.Fatal("the restore failed")
	}

	info, err := os.Stat(filepath.Join(app, "conf", "keep.txt"))
	if err != nil {
		t.Fatalf("keep.txt was not restored: %v", err)
	}
	if got := readText(t, filepath.Join(app, "conf", "keep.txt")); got != "old keep\n" || info.Mode().Perm() != 0o644 {
		t.Fatalf("keep.txt = %q mode %v", got, info.Mode().Perm())
	}
}

// syncedPaths lists the directories synced in the log, cleaned.
func syncedPaths(log []string) map[string]bool {
	out := map[string]bool{}
	for _, e := range log {
		if p, ok := strings.CutPrefix(e, "sync:"); ok {
			out[filepath.Clean(p)] = true
		}
	}
	return out
}

// K7: every directory that got a new entry while a first deployment created its
// stack is synced, up to the first one that was already there, the stacks
// directory's own creation included.
func TestFirstDeploymentSyncsEveryNewParent(t *testing.T) {
	base := t.TempDir()
	stacks := filepath.Join(base, "made", "stacks")
	state := filepath.Join(base, "state")
	cm := journalManager(stacks, state)
	log := recordTxnEvents(t)

	var txn stackTxn
	req := ComposeRequest{StackName: "x/y/z", Files: map[string]string{"compose.yaml": "services: {}\n"}}
	if err := cm.writeStackFilesTxn(req, &txn); err != nil {
		t.Fatal(err)
	}
	if err := txn.commit(); err != nil {
		t.Fatal(err)
	}

	got := syncedPaths(*log)
	for _, rel := range []string{
		".",                 // holds "made"
		"made",              // holds "stacks"
		"made/stacks",       // holds "x"
		"made/stacks/x",     // holds "y"
		"made/stacks/x/y",   // holds "z"
		"made/stacks/x/y/z", // holds compose.yaml
	} {
		if !got[filepath.Join(base, rel)] {
			t.Errorf("%s was not synced:\n%s", rel, strings.Join(*log, "\n"))
		}
	}
}

// K8: a filesystem that can't sync a directory is an error wherever the sync is
// needed for ordering, not a success.
func TestUnsupportedDirectorySyncIsAnError(t *testing.T) {
	for name, unsupported := range map[string]error{"EINVAL": syscall.EINVAL, "ENOTSUP": syscall.ENOTSUP} {
		t.Run(name, func(t *testing.T) {
			stacks, state := journalFixture(t)
			cm := journalManager(stacks, state)
			before := txnTreeSnapshot(t, stacks)
			var txn stackTxn
			if err := applyJournalRequest(cm, &txn); err != nil {
				t.Fatal(err)
			}
			setTxnFsync(t, func(f *os.File) error {
				if isDirFile(f) {
					return unsupported
				}
				return f.Sync()
			})
			if err := txn.mark(); !errors.Is(err, unsupported) {
				t.Fatalf("mark = %v, want the unsupported sync reported", err)
			}
			setTxnFsync(t, nil)
			txn.rollback()
			requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
		})
	}
	t.Run("the journal's own directory", func(t *testing.T) {
		if err := syncDirPath(t.TempDir()); err != nil {
			t.Fatal(err)
		}
		setTxnFsync(t, func(*os.File) error { return syscall.EINVAL })
		if err := syncDirPath(t.TempDir()); !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("syncDirPath = %v, want the error", err)
		}
	})
}

// K8: the state directory's own parent is synced when setup created the state
// directory.
func TestStateDirectoryCreationSyncsItsParent(t *testing.T) {
	base := t.TempDir()
	stacks := filepath.Join(base, "stacks")
	if err := os.Mkdir(stacks, 0o750); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(base, "state-made-by-setup")
	cm := journalManager(stacks, state)
	log := recordTxnEvents(t)
	var txn stackTxn
	if err := cm.writeStackFilesTxn(ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "x\n"}}, &txn); err != nil {
		t.Fatal(err)
	}
	if err := txn.commit(); err != nil {
		t.Fatal(err)
	}
	if !syncedPaths(*log)[base] {
		t.Fatalf("the parent of the state directory was not synced:\n%s", strings.Join(*log, "\n"))
	}
}

// journalStateAt reads the journal state of the one operation directory, "" when
// there is none.
func journalStateAt(t *testing.T, state string) string {
	t.Helper()
	names := opDirs(t, state)
	if len(names) != 1 {
		return ""
	}
	_, j := readTxnJournal(t, state)
	return j.State
}

// copyTree copies dir to a fresh directory beside it, keeping modes.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		data, err := os.ReadFile(path) // #nosec G122 -- a test copying its own temp tree.
		if err != nil {
			return err
		}
		if err := os.WriteFile(target, data, info.Mode().Perm()); err != nil {
			return err
		}
		return os.Chmod(target, info.Mode().Perm())
	})
	if err != nil {
		t.Fatal(err)
	}
}

// replaceTree puts the copy back as dir, which is what a crash that happened at
// the moment of the copy leaves on disk. The directories that still exist keep
// their identity, as they would after a crash, and only what differs changes.
func replaceTree(t *testing.T, dir, copy string) {
	t.Helper()
	var stale []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if _, statErr := os.Lstat(filepath.Join(copy, rel)); statErr != nil {
			stale = append(stale, path)
			if d.IsDir() {
				return fs.SkipDir
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range stale {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
	copyTree(t, copy, dir)
}

// K9: the journal says applying through the launch and is promoted once the
// process has started. A crash before the start or after it, before the
// promotion, finds every file applied, so the next start keeps the new files
// and retires the journal.
func TestLaunchKeepsTheJournalApplyingUntilTheProcessHasStarted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	req := ComposeRequest{
		StackName: "app",
		Operation: "up",
		Files:     map[string]string{"compose.yaml": "services:\n  b:\n    image: new\n", "conf/keep.txt": "new keep\n"},
	}
	run := func(t *testing.T, crashStep string) (stacks, state string, after map[string]string, crashStacks, crashState string) {
		t.Helper()
		cm, stack, _ := guardFixture(t, "services:\n  a:\n    image: old\n", map[string]string{"conf/keep.txt": "old keep\n"})
		state = t.TempDir()
		cm.WithTxnDir(state)
		recordingCompose(t, cm)
		stacks = cm.stacksDir
		crashStacks, crashState = filepath.Join(t.TempDir(), "stacks"), filepath.Join(t.TempDir(), "state")
		states := map[string]string{}
		setTxnStep(t, func(step, _ string) {
			states[step] = journalStateAt(t, state)
			if step == crashStep {
				copyTree(t, stacks, crashStacks)
				copyTree(t, state, crashState)
			}
		})
		resp, err := cm.Execute(t.Context(), req)
		if err != nil || !resp.Success {
			t.Fatalf("resp = %+v, err = %v", resp, err)
		}
		if states["synced"] != txnApplying || states["promote"] != txnApplying {
			t.Fatalf("journal states at the launch = %v, want applying until the process has started", states)
		}
		if states["committed"] != txnCommitted {
			t.Fatalf("journal state at the committed step = %q", states["committed"])
		}
		if left := opDirs(t, state); len(left) != 0 {
			t.Fatalf("op dirs after the launch = %v", left)
		}
		after = txnTreeSnapshot(t, stack)
		return stacks, state, after, crashStacks, crashState
	}

	for name, step := range map[string]string{"before the start": "synced", "after the start, before the promotion": "promote"} {
		t.Run("a crash "+name+" rolls forward", func(t *testing.T) {
			stacks, state, after, crashStacks, crashState := run(t, step)
			replaceTree(t, stacks, crashStacks)
			replaceTree(t, state, crashState)
			if j := journalStateAt(t, state); j != txnApplying {
				t.Fatalf("journal state at the crash = %q, want applying", j)
			}
			setTxnStep(t, func(string, string) {})
			(&ComposeManager{stacksDir: stacks}).WithTxnDir(state)
			requireSameTxnTree(t, txnTreeSnapshot(t, filepath.Join(stacks, "app")), after)
			if left := opDirs(t, state); len(left) != 0 {
				t.Fatalf("op dirs after recovery = %v", left)
			}
		})
	}
}

// K10: a launcher that starts and then fails its setup reports it on the status
// descriptor, the update rolls back and the failure is the request's error.
func TestSandboxLauncherSetupFailureRollsTheUpdateBack(t *testing.T) {
	r := newSandboxRig(t)
	mkfile(t, r.self, []byte("#!/bin/sh\n"+
		"cat <&3 > '"+r.rec+"/policy.json'\n"+
		"echo '13 setting up the ruleset failed' >&5\n"+
		"exit 1\n"), 0o755)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")
	state := t.TempDir()
	r.cm.WithTxnDir(state)
	before := txnTreeSnapshot(t, filepath.Join(r.stacks, "app"))

	resp, err := r.cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up", Files: map[string]string{"added.txt": "new\n", "compose.yaml": "services: {}\n"}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || !strings.Contains(resp.Error, "setting up the ruleset failed") {
		t.Fatalf("resp = %+v, want the launcher's failure", resp)
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, filepath.Join(r.stacks, "app")), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs = %v, want the rollback finished", left)
	}
	raw, _ := r.read(t, "policy.json")
	if !strings.Contains(raw, `"status_fd":5`) {
		t.Fatalf("policy %s doesn't name the status descriptor", raw)
	}
	if composeSandboxStatusFD != 5 || composeSandboxStatusFD == composeSandboxStackFD {
		t.Fatalf("status descriptor %d collides with the stack descriptor %d or the policy's", composeSandboxStatusFD, composeSandboxStackFD)
	}
}

// K10: the update is promoted once the status descriptor reads end of file,
// which is the exec of Compose, and not before.
func TestSandboxPromotesTheUpdateWhenTheStatusDescriptorCloses(t *testing.T) {
	r := newSandboxRig(t)
	state := t.TempDir()
	opParent := filepath.Join(state, composeTxnDirName)
	mkfile(t, r.self, []byte("#!/bin/sh\n"+
		"cat <&3 > '"+r.rec+"/policy.json'\n"+
		"cat '"+opParent+"'/*/journal.json > '"+r.rec+"/journal-before'\n"+
		fakeLauncherExecs+
		"exec 5>&-\n"+
		"i=0\n"+
		"while [ -n \"$(ls '"+opParent+"')\" ] && [ $i -lt 200 ]; do sleep 0.05; i=$((i+1)); done\n"+
		"ls '"+opParent+"' > '"+r.rec+"/ops-after'\n"), 0o755)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")
	r.cm.WithTxnDir(state)

	resp, err := r.cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up", Files: map[string]string{"added.txt": "new\n"}})
	if err != nil || !resp.Success {
		t.Fatalf("resp = %+v, err = %v", resp, err)
	}
	if before, _ := r.read(t, "journal-before"); !strings.Contains(before, `"state":"applying"`) {
		t.Fatalf("journal while the launcher was setting up = %s, want applying", before)
	}
	if after, _ := r.read(t, "ops-after"); strings.TrimSpace(after) != "" {
		t.Fatalf("operation directories after the exec: %q, want the update promoted and retired", after)
	}
	if got := readText(t, filepath.Join(r.stacks, "app", "added.txt")); got != "new\n" {
		t.Fatalf("added.txt = %q, want the committed file", got)
	}
}

// K10: a run cancelled before the exec was confirmed is not promoted, even
// though the status descriptor closes when the launcher dies.
func TestSandboxCancelBeforeTheExecIsConfirmedRollsBack(t *testing.T) {
	r := newSandboxRig(t)
	state := t.TempDir()
	mkfile(t, r.self, []byte("#!/bin/sh\n"+
		"cat <&3 > '"+r.rec+"/policy.json'\n"+
		fakeLauncherExecs+
		"echo up > '"+r.rec+"/ready'\n"+
		"sleep 30\n"), 0o755)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")
	r.cm.WithTxnDir(state)
	before := txnTreeSnapshot(t, filepath.Join(r.stacks, "app"))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for range 400 {
			if _, err := os.Stat(filepath.Join(r.rec, "ready")); err == nil {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		cancel()
	}()
	resp, err := r.cm.Execute(ctx, ComposeRequest{StackName: "app", Operation: "up", Files: map[string]string{"added.txt": "new\n"}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || !resp.Cancelled {
		t.Fatalf("resp = %+v, want a cancelled failure", resp)
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, filepath.Join(r.stacks, "app")), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs = %v", left)
	}
}

// K11: a journal that can't be read at startup is kept and retried before any
// stack takes an update, then finished.
func TestStartupRetriesAnUnreadableJournalBeforeAdmittingAnUpdate(t *testing.T) {
	stacks, state := journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	crashMidApply(t, stacks, state)

	orig := txnReadJournal
	txnReadJournal = func(string) ([]byte, error) { return nil, syscall.EIO }
	t.Cleanup(func() { txnReadJournal = orig })
	cm := journalManager(stacks, state)

	for _, rel := range []string{"app", "sibling"} {
		if unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, rel)); !errors.Is(err, errTxnUnresolved) {
			if err == nil {
				unlock()
			}
			t.Fatalf("%s: err = %v, want the refusal while the journal can't be read", rel, err)
		}
	}

	txnReadJournal = orig
	unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "sibling"))
	if err != nil {
		t.Fatalf("admission after the journal became readable: %v", err)
	}
	unlock()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if len(opDirs(t, state)) != 0 {
		t.Fatalf("op dirs = %v", opDirs(t, state))
	}
}

// K11: a journal a live holder has locked is kept against its stack, and
// finished after the holder is gone.
func TestStartupKeepsAJournalAHolderHasLocked(t *testing.T) {
	stacks, state := journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	crashMidApply(t, stacks, state)
	release := holdOpDir(t, state)
	cm := journalManager(stacks, state)

	if unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "app")); !errors.Is(err, errTxnUnresolved) {
		if err == nil {
			unlock()
		}
		t.Fatalf("err = %v, want the stack held while the holder lives", err)
	}
	unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "sibling"))
	if err != nil {
		t.Fatalf("an unrelated stack was held: %v", err)
	}
	unlock()

	release() // the holder crashes
	unlock, err = cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "app"))
	if err != nil {
		t.Fatalf("admission after the holder left: %v", err)
	}
	unlock()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if len(opDirs(t, state)) != 0 {
		t.Fatalf("op dirs = %v", opDirs(t, state))
	}
}

// K11: a journal that belongs to another stacks directory is verified foreign
// and doesn't hold this one.
func TestAForeignJournalDoesNotHoldTheStack(t *testing.T) {
	stacks, state := journalFixture(t)
	crashMidApply(t, stacks, state)
	other := filepath.Join(t.TempDir(), "other-stacks")
	if err := os.Mkdir(other, 0o750); err != nil {
		t.Fatal(err)
	}
	release := holdOpDir(t, state)
	defer release()
	cm := (&ComposeManager{stacksDir: other}).WithTxnDir(state)
	unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "app"))
	if err != nil {
		t.Fatalf("a foreign journal held the stack: %v", err)
	}
	unlock()
}

// K12: a publication rename that finds its temporary name gone, because a scan
// removed it after the directory was opened, tries again under a fresh name and
// keeps the lock; the update does not fall back to a temporary directory.
func TestPublicationRenameThatLostItsNameRetries(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	calls := 0
	setTxnRename(t, func(oldpath, newpath string) error {
		if strings.Contains(oldpath, "tmp-") && !strings.HasSuffix(oldpath, ".tmp") {
			calls++
			if calls == 1 {
				if err := os.Remove(oldpath); err != nil {
					t.Error(err)
				}
			}
		}
		return os.Rename(oldpath, newpath)
	})
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	defer txn.rollback()
	if calls < 2 {
		t.Fatalf("publication renames = %d, want a retry", calls)
	}
	if !strings.HasPrefix(txn.opDir, filepath.Join(state, composeTxnDirName)) {
		t.Fatalf("opDir = %s, want it under the state directory, not a temporary fallback", txn.opDir)
	}
	if lock, err := lockOpDir(txn.opDir); !errors.Is(err, errTxnBusy) {
		if err == nil {
			_ = lock.Close()
		}
		t.Fatalf("the published directory isn't locked by its transaction: %v", err)
	}
}

// K13: restoring an owner is skipped only when it isn't permitted. Any other
// error fails the restore and keeps the backup.
func TestRestoreFailsOnAnOwnerErrorOtherThanEPERM(t *testing.T) {
	stacks, state := journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	crashAtStep(t, journalManager(stacks, state), "applied", 2)

	setTxnStep(t, func(string, string) {})
	setTxnChown(t, func(*os.File, int, int) error { return syscall.EIO })
	journalManager(stacks, state)
	dir, _ := readTxnJournal(t, state)
	if backups, _ := filepath.Glob(filepath.Join(dir, "*.bak")); len(backups) == 0 {
		t.Fatal("the backups were discarded although an owner couldn't be restored")
	}
	if got := readText(t, filepath.Join(stacks, "app", "conf", "keep.txt")); got != "new keep\n" {
		t.Fatalf("conf/keep.txt = %q, want the failed restore to have left the file alone", got)
	}

	setTxnChown(t, func(*os.File, int, int) error { return syscall.EPERM })
	journalManager(stacks, state)
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs = %v, want EPERM to be tolerated", left)
	}
}

// K14: the env file's removal is part of the plan the uploads are checked
// against, so a request that is too large changes nothing.
func TestClearEnvFileJoinsTheUploadPlan(t *testing.T) {
	run := func(t *testing.T, tune func(), req ComposeRequest) {
		t.Helper()
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		before := txnTreeSnapshot(t, stacks)
		tune()
		touched := false
		setTxnStep(t, func(step, _ string) {
			if step == "applied" {
				touched = true
			}
		})
		var txn stackTxn
		err := cm.updateStackTxn(req, &txn)
		if err == nil {
			t.Fatal("the update was accepted")
		}
		if touched {
			t.Fatal("a file was applied before the plan was refused")
		}
		txn.rollback()
		requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
		if left := opDirs(t, state); len(left) != 0 {
			t.Fatalf("op dirs = %v", left)
		}
	}

	t.Run("the change count", func(t *testing.T) {
		old := txnMaxChanges
		t.Cleanup(func() { txnMaxChanges = old })
		run(t, func() { txnMaxChanges = 3 }, ComposeRequest{
			StackName:    "app",
			Files:        map[string]string{"compose.yaml": "a\n", "conf/keep.txt": "b\n", "added.txt": "c\n"},
			ClearEnvFile: true,
		})
	})
	t.Run("the backup total", func(t *testing.T) {
		old := txnMaxBackupTotal
		t.Cleanup(func() { txnMaxBackupTotal = old })
		// compose.yaml (12 bytes) and the env file (6) are both replaced or removed.
		run(t, func() { txnMaxBackupTotal = 15 }, ComposeRequest{
			StackName:    "app",
			Files:        map[string]string{"compose.yaml": "a\n"},
			ClearEnvFile: true,
		})
	})
}

// K16: an empty files object with no env vars writes nothing, so it takes no
// part in the update, whether it was omitted or sent empty.
func TestEmptyFilesObjectSkipsTheUploadPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks and shell script")
	}
	for name, files := range map[string]map[string]string{"omitted": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			cm, stack, _ := guardFixture(t, "services:\n  a:\n    image: old\n", map[string]string{".env.drydock": "OLD=1\n"})
			if err := os.Symlink("app", filepath.Join(cm.stacksDir, "alias")); err != nil {
				t.Fatal(err)
			}
			state := t.TempDir()
			cm.WithTxnDir(state)
			recordingCompose(t, cm)

			resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "alias", Operation: "up", Files: files, ClearEnvFile: true})
			if err != nil || !resp.Success {
				t.Fatalf("resp = %+v, err = %v", resp, err)
			}
			if _, err := os.Stat(filepath.Join(stack, ".env.drydock")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("the env file was not cleared: %v", err)
			}
			if left := opDirs(t, state); len(left) != 0 {
				t.Fatalf("op dirs = %v", left)
			}
		})
	}
	t.Run("nothing at all", func(t *testing.T) {
		cm, stack, _ := guardFixture(t, "services:\n  a:\n    image: old\n", nil)
		if err := os.Symlink("app", filepath.Join(cm.stacksDir, "alias")); err != nil {
			t.Fatal(err)
		}
		recordingCompose(t, cm)
		before := txnTreeSnapshot(t, stack)
		resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "alias", Operation: "up", Files: map[string]string{}})
		if err != nil || !resp.Success {
			t.Fatalf("resp = %+v, err = %v, want an empty files object to be ignored", resp, err)
		}
		requireSameTxnTree(t, txnTreeSnapshot(t, stack), before)
	})
}

// A launcher that ends before it writes the exec marker never ran Compose, so
// the update is rolled back and never promoted. One killed after the marker
// can't be told from a Compose that was killed, so its files stay.
func TestSandboxLauncherThatDiesBeforeTheExecRollsTheUpdateBack(t *testing.T) {
	const ended = "the Compose sandbox launcher ended before it ran Compose"
	for _, tc := range []struct {
		name     string
		body     string
		promoted bool
		want     []string
	}{
		{"killed with SIGKILL", "kill -9 $$\n", false, []string{ended, "signal: killed"}},
		{"exits with an error", "exit 3\n", false, []string{ended, "exit status 3"}},
		{"exits successfully", "exit 0\n", false, []string{ended}},
		{"killed part way through the marker", "printf 'exe' >&5\nkill -9 $$\n", false, []string{ended, "signal: killed"}},
		{"killed after the marker", fakeLauncherExecs + "kill -9 $$\n", true, []string{"signal: killed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSandboxRig(t)
			mkfile(t, r.self, []byte("#!/bin/sh\ncat <&3 > '"+r.rec+"/policy.json'\n"+tc.body), 0o755)
			stubSandbox(t, true, 4, r.self, nil)
			captureSlog(t)
			r.cm.WithSandbox("auto")
			state := t.TempDir()
			r.cm.WithTxnDir(state)
			appDir := filepath.Join(r.stacks, "app")
			before := txnTreeSnapshot(t, appDir)
			var promoted atomic.Bool
			setTxnStep(t, func(step, _ string) {
				if step == "promote" {
					promoted.Store(true)
				}
			})

			resp, err := r.cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up", Files: map[string]string{"added.txt": "new\n", "compose.yaml": "services: {}\n"}})
			if err != nil {
				t.Fatal(err)
			}
			if resp.Success || resp.Cancelled {
				t.Fatalf("resp = %+v, want a failure that isn't a cancellation", resp)
			}
			for _, want := range tc.want {
				if !strings.Contains(resp.Error, want) {
					t.Errorf("error %q lacks %q", resp.Error, want)
				}
			}
			if promoted.Load() != tc.promoted {
				t.Errorf("promoted = %v, want %v", promoted.Load(), tc.promoted)
			}
			if tc.promoted {
				if strings.Contains(resp.Error, ended) {
					t.Errorf("error %q says Compose never ran", resp.Error)
				}
				if got := readText(t, filepath.Join(appDir, "added.txt")); got != "new\n" {
					t.Errorf("added.txt = %q, want the committed file", got)
				}
			} else {
				requireSameTxnTree(t, txnTreeSnapshot(t, appDir), before)
			}
			if left := opDirs(t, state); len(left) != 0 {
				t.Fatalf("op dirs = %v, want the transaction finished", left)
			}
		})
	}
}
