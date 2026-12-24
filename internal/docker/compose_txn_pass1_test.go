// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

// These tests swap the txn hooks, so none of them runs in parallel.

// recordTxnEvents logs the transaction's steps and every fsync, in order.
func recordTxnEvents(t *testing.T) *[]string {
	t.Helper()
	var log []string
	setTxnStep(t, func(step, _ string) { log = append(log, "step:"+step) })
	setTxnFsync(t, func(f *os.File) error {
		log = append(log, "sync:"+f.Name())
		return f.Sync()
	})
	return &log
}

func indexOfEvent(log []string, from int, match func(string) bool) int {
	for i := from; i < len(log); i++ {
		if match(log[i]) {
			return i
		}
	}
	return -1
}

func isStep(name string) func(string) bool {
	return func(e string) bool { return e == "step:"+name }
}

func lastIndexOfEvent(log []string, match func(string) bool) int {
	for i := len(log) - 1; i >= 0; i-- {
		if match(log[i]) {
			return i
		}
	}
	return -1
}

// probeSteps lists the steps one uncrashed run reports, on a throwaway stack.
func probeSteps(t *testing.T) []string {
	t.Helper()
	stacks, state := journalFixture(t)
	return crashAt(t, journalManager(stacks, state), -1)
}

// crashAtStep crashes at the first step with the given name, after skip earlier
// ones of that name.
func crashAtStep(t *testing.T, cm *ComposeManager, name string, skip int) {
	t.Helper()
	steps := probeSteps(t)
	for i, s := range steps {
		if s != name {
			continue
		}
		if skip == 0 {
			crashAt(t, cm, i)
			return
		}
		skip--
	}
	t.Fatalf("no %q step in %v", name, steps)
}

// readTxnJournal reads the one operation directory's journal.
func readTxnJournal(t *testing.T, state string) (string, txnJournal) {
	t.Helper()
	names := opDirs(t, state)
	if len(names) != 1 {
		t.Fatalf("op dirs = %v, want one", names)
	}
	dir := filepath.Join(state, composeTxnDirName, names[0])
	data, err := os.ReadFile(filepath.Join(dir, txnJournalName))
	if err != nil {
		t.Fatal(err)
	}
	var j txnJournal
	if err := json.Unmarshal(data, &j); err != nil {
		t.Fatal(err)
	}
	return dir, j
}

// J2: staged files are synced before they are renamed, and every directory the
// transaction changed is synced before the commit marker is written.
func TestStackTxnSyncsFilesAndDirectoriesBeforeTheCommitMarker(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	log := recordTxnEvents(t)

	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	if err := txn.commit(); err != nil {
		t.Fatal(err)
	}

	firstApplied := indexOfEvent(*log, 0, isStep("applied"))
	stagedSyncs := 0
	for _, e := range (*log)[:firstApplied] {
		if strings.HasPrefix(e, "sync:") && strings.Contains(e, ".portwing-") {
			stagedSyncs++
		}
	}
	if stagedSyncs < 3 {
		t.Fatalf("%d staged files synced before the first rename, want 3:\n%s", stagedSyncs, strings.Join(*log, "\n"))
	}

	lastApplied := lastIndexOfEvent(*log, isStep("applied"))
	synced := indexOfEvent(*log, lastApplied, isStep("synced"))
	committed := indexOfEvent(*log, synced, isStep("committed"))
	if lastApplied < 0 || synced < 0 || committed < 0 {
		t.Fatalf("applied, synced and committed steps are out of order:\n%s", strings.Join(*log, "\n"))
	}
	for _, dir := range []string{"app", "app/conf", "app/a", "app/a/b"} {
		at := indexOfEvent(*log, lastApplied, func(e string) bool {
			return strings.HasPrefix(e, "sync:") && (strings.HasSuffix(e, "/"+dir) || strings.HasSuffix(e, "/"+dir+"/."))
		})
		if at < 0 || at > synced {
			t.Errorf("%s was not synced between the last change and the commit marker (at %d, marker at %d)", dir, at, synced)
		}
	}
	// The marker itself is synced after the directories.
	if at := indexOfEvent(*log, synced, func(e string) bool { return strings.HasSuffix(e, txnJournalName+".tmp") }); at < 0 || at > committed {
		t.Errorf("the committed journal was not synced before the committed step: %d, %d", at, committed)
	}
}

// J2: a rollback syncs the restored files and directories before it drops the
// backups.
func TestStackTxnRollbackSyncsBeforeItDropsTheBackups(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	before := txnTreeSnapshot(t, stacks)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	log := recordTxnEvents(t)
	txn.rollback()

	restored := indexOfEvent(*log, 0, isStep("restored"))
	if restored < 0 {
		t.Fatalf("no restored step:\n%s", strings.Join(*log, "\n"))
	}
	restoreSyncs, dirSyncs := 0, 0
	for _, e := range (*log)[:restored] {
		switch {
		case strings.HasPrefix(e, "sync:") && strings.Contains(e, ".portwing-r"):
			restoreSyncs++
		case strings.HasPrefix(e, "sync:") && strings.HasSuffix(e, "/app/conf"):
			dirSyncs++
		}
	}
	if restoreSyncs != 3 || dirSyncs == 0 {
		t.Fatalf("restore temp syncs = %d (want 3), conf syncs = %d before the backups were dropped:\n%s", restoreSyncs, dirSyncs, strings.Join(*log, "\n"))
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
}

// J2 and J7: a directory that can't be synced stops the commit marker. The
// journal still says applying, the backups are still there, and rolling back
// restores the previous stack.
func TestStackTxnCommitIsRefusedWhenTheStackCantBeSynced(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	before := txnTreeSnapshot(t, stacks)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	setTxnFsync(t, func(f *os.File) error {
		if info, err := f.Stat(); err == nil && info.IsDir() {
			return syscall.EIO
		}
		return f.Sync()
	})
	if err := txn.commit(); err == nil || !strings.Contains(err.Error(), "syncing") {
		t.Fatalf("commit = %v, want a sync failure", err)
	}
	_, j := readTxnJournal(t, state)
	if j.State != txnApplying {
		t.Fatalf("journal state = %q after a refused commit, want applying", j.State)
	}
	setTxnFsync(t, nil)
	txn.rollback()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs after rollback = %v", left)
	}
}

// J2: when the rollback's directory sync fails, the backups are kept.
func TestStackTxnRollbackKeepsTheBackupsWhenItCantSync(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	before := txnTreeSnapshot(t, stacks)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	setTxnFsync(t, func(f *os.File) error {
		if info, err := f.Stat(); err == nil && info.IsDir() {
			return syscall.EIO
		}
		return f.Sync()
	})
	txn.rollback()
	dir, _ := readTxnJournal(t, state)
	if backups, _ := filepath.Glob(filepath.Join(dir, "*.bak")); len(backups) == 0 {
		t.Fatal("the backups were dropped although the restore wasn't durable")
	}
	setTxnFsync(t, nil)
	journalManager(stacks, state)
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs after recovery = %v", left)
	}
}

// J6: creating the journal hierarchy syncs the state directory and compose-txn.
func TestStackTxnSyncsTheJournalHierarchy(t *testing.T) {
	stacks, state := journalFixture(t)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	cm := journalManager(stacks, state)
	log := recordTxnEvents(t)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	txn.rollback()
	for _, want := range []string{state, filepath.Join(state, composeTxnDirName)} {
		if indexOfEvent(*log, 0, func(e string) bool { return e == "sync:"+want }) < 0 {
			t.Errorf("%s was not synced:\n%s", want, strings.Join(*log, "\n"))
		}
	}
}

// J6: a directory sync that fails is an error, not a silent success.
func TestWriteFileDurablyReportsADirectorySyncFailure(t *testing.T) {
	setTxnFsync(t, func(f *os.File) error {
		if info, err := f.Stat(); err == nil && info.IsDir() {
			return syscall.EIO
		}
		return f.Sync()
	})
	renamed, err := writeFileDurably(filepath.Join(t.TempDir(), "journal.json"), []byte("{}"), 0o600)
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("err = %v, want the sync failure", err)
	}
	if !renamed {
		t.Fatal("the rename went through before the directory sync failed, renamed should say so")
	}
}

// J6: a journal that can't be written stops the update before anything is
// created in the stack.
func TestStackTxnJournalFailureCreatesNothingInTheStack(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	before := txnTreeSnapshot(t, stacks)

	orig := txnRename
	txnRename = func(oldpath, newpath string) error {
		if filepath.Base(newpath) == txnJournalName {
			return syscall.EIO
		}
		return os.Rename(oldpath, newpath)
	}
	t.Cleanup(func() { txnRename = orig })

	var txn stackTxn
	err := applyJournalRequest(cm, &txn)
	if err == nil || !strings.Contains(err.Error(), "journal") {
		t.Fatalf("err = %v, want a journal failure", err)
	}
	txn.rollback()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
}

// K9: the commit decision is made once Compose has started. When it can't be
// made durable then, Compose is already running on the new files, so they stay
// and the request reports it; the stack is held until recovery has read the
// journal, which still says applying and puts the previous files back before
// the stack's next operation.
func TestExecuteKeepsAStartedUpdateWhoseCommitCantBeRecorded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	cm, stack, _ := guardFixture(t, "services:\n  a:\n    image: old\n", map[string]string{"conf/keep.txt": "old keep\n"})
	state := t.TempDir()
	cm.WithTxnDir(state)
	recordingCompose(t, cm)
	synced := false
	setTxnStep(t, func(step, _ string) {
		if step == "synced" {
			synced = true
		}
	})
	setTxnFsync(t, func(f *os.File) error {
		if synced && strings.HasSuffix(f.Name(), txnJournalName+".tmp") {
			return syscall.EIO
		}
		return f.Sync()
	})

	req := ComposeRequest{
		StackName: "app",
		Operation: "up",
		Files:     map[string]string{"compose.yaml": "services:\n  b:\n    image: new\n", "conf/keep.txt": "new keep\n"},
	}
	resp, err := cm.Execute(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || !strings.Contains(resp.Error, "could not be recorded as committed") || !strings.Contains(resp.Output, "ARG up") {
		t.Fatalf("resp = %+v, want a started update reported as not committed", resp)
	}
	if got := readText(t, filepath.Join(stack, "compose.yaml")); got != "services:\n  b:\n    image: new\n" {
		t.Fatalf("compose.yaml = %q, want the new files to stay under a running Compose", got)
	}
	if left := opDirs(t, state); len(left) != 1 {
		t.Fatalf("op dirs = %v, want the unresolved one kept", left)
	}
	if j := readTxnJournalState(t, state); j != txnApplying {
		t.Fatalf("journal state = %q, want applying: the decision was never made", j)
	}

	// Recovery reads the journal, finds every file at the new revision and keeps
	// them, and the stack takes its next operation.
	setTxnFsync(t, nil)
	setTxnStep(t, func(string, string) {})
	resp, err = cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "ps"})
	if err != nil || !resp.Success {
		t.Fatalf("resp = %+v, err = %v, want the next operation to go ahead", resp, err)
	}
	if got := readText(t, filepath.Join(stack, "compose.yaml")); got != "services:\n  b:\n    image: new\n" {
		t.Fatalf("compose.yaml = %q, want the new revision kept", got)
	}
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs after recovery = %v", left)
	}
}

// readTxnJournalState is the state of the one operation directory's journal.
func readTxnJournalState(t *testing.T, state string) string {
	t.Helper()
	_, j := readTxnJournal(t, state)
	return j.State
}

// K9: a refused launch (the stack can't be synced before the start) leaves the
// previous files and no operation directory.
func TestExecuteRefusesTheLaunchWhenTheStackCantBeSynced(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	cm, stack, _ := guardFixture(t, "services:\n  a:\n    image: old\n", map[string]string{"conf/keep.txt": "old keep\n"})
	state := t.TempDir()
	cm.WithTxnDir(state)
	recordingCompose(t, cm)
	before := txnTreeSnapshot(t, stack)

	applied := false
	setTxnStep(t, func(step, _ string) {
		if step == "applied" {
			applied = true
		}
	})
	failed := false
	setTxnFsync(t, func(f *os.File) error {
		if info, err := f.Stat(); applied && !failed && err == nil && info.IsDir() && strings.HasSuffix(f.Name(), "/conf") {
			failed = true
			return syscall.EIO
		}
		return f.Sync()
	})

	resp, err := cm.Execute(t.Context(), ComposeRequest{
		StackName: "app",
		Operation: "up",
		Files:     map[string]string{"compose.yaml": "services:\n  b:\n    image: new\n", "conf/keep.txt": "new keep\n"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || resp.Output != "" {
		t.Fatalf("resp = %+v, want a refused launch", resp)
	}
	setTxnFsync(t, nil)
	requireSameTxnTree(t, txnTreeSnapshot(t, stack), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs after the refused launch = %v", left)
	}
}

// J8: the Compose executable changing after the files were written, which
// runCompose refuses, leaves the previous files in place.
func TestExecuteRestoresTheStackWhenTheComposeExecutableChanges(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	cm, stack, _ := guardFixture(t, "services:\n  a:\n    image: old\n", map[string]string{"conf/keep.txt": "old keep\n"})
	state := t.TempDir()
	cm.WithTxnDir(state)
	recordingCompose(t, cm)
	before := txnTreeSnapshot(t, stack)

	swapped := false
	setTxnStep(t, func(step, _ string) {
		if step == "applied" && !swapped {
			swapped = true
			if err := os.WriteFile(cm.composeBin, []byte("#!/bin/sh\necho swapped, longer than before\n"), 0o755); err != nil {
				t.Error(err)
			}
		}
	})

	resp, err := cm.Execute(t.Context(), ComposeRequest{
		StackName: "app",
		Operation: "up",
		Files:     map[string]string{"compose.yaml": "services:\n  b:\n    image: new\n", "conf/keep.txt": "new keep\n"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || !strings.Contains(resp.Error, "changed") {
		t.Fatalf("resp = %+v, want the executable change refused", resp)
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, stack), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs after the refused launch = %v", left)
	}
}

// J8: beforeStart refuses the launch, and a start failure leaves started unrun,
// so the transaction is still the caller's to roll back.
func TestRunComposeHooksAroundTheStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	cm, _, _ := guardFixture(t, "services: {}\n", nil)
	recordingCompose(t, cm)
	id, err := cm.verifyHostCompose()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran successfully")

	t.Run("a refusing hook starts nothing", func(t *testing.T) {
		started := false
		err := cm.runCompose(newTouchCmd(t, marker), composeLaunch{
			compose:     id,
			beforeStart: func() error { return errors.New("not durable") },
			started:     func() { started = true },
		})
		if err == nil || !strings.Contains(err.Error(), "not durable") {
			t.Fatalf("err = %v", err)
		}
		if _, statErr := os.Stat(marker); statErr == nil || started {
			t.Fatalf("the process ran (%v) or started was called (%v)", statErr, started)
		}
	})

	t.Run("a start failure leaves started unrun", func(t *testing.T) {
		before, started := false, false
		cmd := newTouchCmd(t, marker)
		cmd.Path = filepath.Join(t.TempDir(), "missing")
		err := cm.runCompose(cmd, composeLaunch{
			compose:     id,
			beforeStart: func() error { before = true; return nil },
			started:     func() { started = true },
		})
		if err == nil || !before || started {
			t.Fatalf("err = %v, before = %v, started = %v", err, before, started)
		}
	})

	t.Run("started runs once the process has started", func(t *testing.T) {
		order := []string{}
		err := cm.runCompose(newTouchCmd(t, marker), composeLaunch{
			compose:     id,
			beforeStart: func() error { order = append(order, "before"); return nil },
			started:     func() { order = append(order, "started") },
		})
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(order) != "[before started]" {
			t.Fatalf("order = %v", order)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("the process didn't run: %v", err)
		}
	})
}

func newTouchCmd(t *testing.T, marker string) *exec.Cmd {
	t.Helper()
	_ = os.Remove(marker)
	return exec.CommandContext(t.Context(), "/bin/sh", "-c", `touch "$1"`, "sh", marker)
}
