// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests swap the recovery guard and the txn hooks, so none of them runs
// in parallel.

// useRealRecoveryGuard puts the guard recovery runs in Execute's place of the
// stub the rest of the recovery tests use, and counts the stacks it was asked
// about.
func useRealRecoveryGuard(t *testing.T) *int {
	t.Helper()
	orig := recoveryGuard
	calls := 0
	recoveryGuard = func(cm *ComposeManager, own string, pin *os.File) error {
		calls++
		return (*ComposeManager).guardInterrupted(cm, own, pin)
	}
	t.Cleanup(func() { recoveryGuard = orig })
	return &calls
}

func setRecoveryGuard(t *testing.T, fn func() error) *int {
	t.Helper()
	orig := recoveryGuard
	calls := 0
	recoveryGuard = func(*ComposeManager, string, *os.File) error {
		calls++
		return fn()
	}
	t.Cleanup(func() { recoveryGuard = orig })
	return &calls
}

const (
	guardOldCompose = "name: app\nservices:\n  a:\n    image: old\n"
	guardNewCompose = "name: app\nservices:\n  a:\n    image: new\n"
)

// guardRefusedCompose is a revision the compose input guard refuses: it reads
// a file outside the stack.
func guardRefusedCompose(outside string) string {
	return "name: app\nservices:\n  a:\n    image: new\n    env_file: " + outside + "/secret.env\n"
}

// crashAppliedCompose leaves the journal of an update that installed compose as
// the stack's compose.yaml, a new conf/keep.txt and a created conf/extra.txt,
// still applying, the way a process that lost its rolling_back marker or the
// power before the directory sync does. The stack's files are all at the
// applied revision.
func crashAppliedCompose(t *testing.T, compose string, refused bool) (cm *ComposeManager, stacks, state string) {
	t.Helper()
	cm, _, outside := guardFixture(t, guardOldCompose, map[string]string{"conf/keep.txt": "old keep\n"})
	if refused {
		compose = guardRefusedCompose(outside)
	}
	stacks = cm.stacksDir
	state = t.TempDir()
	cm.WithTxnDir(state)
	req := ComposeRequest{StackName: "app", Files: map[string]string{
		"compose.yaml":   compose,
		"conf/keep.txt":  "new keep\n",
		"conf/extra.txt": "created\n",
	}}
	var txn stackTxn
	if err := cm.writeStackFilesTxn(req, &txn); err != nil {
		t.Fatal(err)
	}
	abandonTxn(&txn)
	if got := readStackFileOrEmpty(t, stacks, "conf/extra.txt"); got != "created\n" {
		t.Fatalf("the update was not applied: conf/extra.txt = %q", got)
	}
	if j := readTxnJournalState(t, state); j != txnApplying {
		t.Fatalf("journal state = %q, want applying", j)
	}
	return cm, stacks, state
}

func readStackFileOrEmpty(t *testing.T, stacks, rel string) string {
	t.Helper()
	got, _ := readStackFile(t, stacks, rel)
	return got
}

func recoverGuardStacks(stacks, state string) *ComposeManager {
	return (&ComposeManager{stacksDir: stacks, composeBin: "docker", isV2: true}).WithTxnDir(state)
}

// The guard refused the update's files, and the rolling_back marker that would
// have said so never reached the disk: the journal reads applying and every
// file is at the applied revision. Recovery must not roll that forward.
func TestRecoveryRestoresAnAppliedRevisionTheGuardRefuses(t *testing.T) {
	_, stacks, state := crashAppliedCompose(t, "", true)
	calls := useRealRecoveryGuard(t)
	logs := captureWarnings(t)
	recoverGuardStacks(stacks, state)
	if *calls != 1 {
		t.Fatalf("the guard ran %d times, want once", *calls)
	}
	requireStackFile(t, stacks, "compose.yaml", guardOldCompose)
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireNoStackFile(t, stacks, "conf/extra.txt")
	requireRetired(t, state, logs, "level=WARN", "revision is refused by the compose input guard", "stack=app", "reason=")
	if strings.Contains(logs.String(), "kept as they are") {
		t.Fatalf("the refused revision was reported as kept:\n%s", logs)
	}
}

// The upgrade case: a journal left applying, then another version deploys the
// same (valid) revision. The guard accepts it, so recovery keeps the files.
func TestRecoveryKeepsAnAppliedRevisionTheGuardAccepts(t *testing.T) {
	_, stacks, state := crashAppliedCompose(t, guardNewCompose, false)
	calls := useRealRecoveryGuard(t)
	logs := captureWarnings(t)
	recoverGuardStacks(stacks, state)
	if *calls != 1 {
		t.Fatalf("the guard ran %d times, want once", *calls)
	}
	requireStackFile(t, stacks, "compose.yaml", guardNewCompose)
	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	requireStackFile(t, stacks, "conf/extra.txt", "created\n")
	requireRetired(t, state, logs, "kept as they are", "stack=app")
}

// A guard that fails for a reason that isn't about the files (the loader, the
// Docker lookup, the context) decides nothing: the journal stays pending and
// the files stay as they are.
func TestRecoveryLeavesTheJournalPendingWhenTheGuardCantDecide(t *testing.T) {
	_, stacks, state := crashAppliedCompose(t, guardNewCompose, false)
	calls := setRecoveryGuard(t, func() error { return errors.New("the loader crashed") })
	logs := captureWarnings(t)
	cm := recoverGuardStacks(stacks, state)
	if *calls != 1 {
		t.Fatalf("the guard ran %d times, want once", *calls)
	}
	requireStackFile(t, stacks, "compose.yaml", guardNewCompose)
	requireStackFile(t, stacks, "conf/extra.txt", "created\n")
	if left := opDirs(t, state); len(left) != 1 {
		t.Fatalf("op dirs = %v, want the pending one kept", left)
	}
	if j := readTxnJournalState(t, state); j != txnApplying {
		t.Fatalf("journal state = %q, want applying", j)
	}
	if !strings.Contains(logs.String(), "stays pending") {
		t.Fatalf("no pending notice:\n%s", logs)
	}
	if err := cm.checkTxnPending(pwKey(t, cm, "app")); err == nil {
		t.Fatal("the stack takes operations while its journal is pending")
	}
}

// The guard has 30 s in production, and one that doesn't finish is a pending
// journal, not a refusal.
func TestRecoveryTreatsAGuardTimeoutAsPending(t *testing.T) {
	_, stacks, state := crashAppliedCompose(t, guardNewCompose, false)
	origTimeout, origInputs := recoveryGuardTimeout, guardInputs
	recoveryGuardTimeout = 20 * time.Millisecond
	guardInputs = func(_ *ComposeManager, ctx context.Context, _ ComposeRequest, _ []string, _ *os.File, _ func([]string) (string, error)) (*composePlan, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	t.Cleanup(func() { recoveryGuardTimeout, guardInputs = origTimeout, origInputs })
	useRealRecoveryGuard(t)
	recoverGuardStacks(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", guardNewCompose)
	requireStackFile(t, stacks, "conf/extra.txt", "created\n")
	if left := opDirs(t, state); len(left) != 1 {
		t.Fatalf("op dirs = %v, want the pending one kept", left)
	}
}

// A rollback in progress already means to restore, and a mix of files is
// restored without asking the guard: neither needs it.
func TestRecoveryAsksTheGuardOnlyBeforeRollingForward(t *testing.T) {
	_, stacks, state := crashAppliedCompose(t, guardNewCompose, false)
	// The update applies compose.yaml, conf/extra.txt and conf/keep.txt in that
	// order, so a crash leaves a prefix of them applied.
	writeStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	calls := setRecoveryGuard(t, func() error { return nil })
	recoverGuardStacks(stacks, state)
	if *calls != 0 {
		t.Fatalf("the guard ran %d times over a mix of files, want none", *calls)
	}
	requireNoStackFile(t, stacks, "conf/extra.txt")
}

// failRollingBackMarker makes the write of the rolling_back marker fail before
// its rename, which leaves the journal as it was.
func failRollingBackMarker(t *testing.T) {
	t.Helper()
	orig := txnRename
	txnRename = func(oldpath, newpath string) error {
		if filepath.Base(newpath) == txnJournalName {
			if data, err := os.ReadFile(oldpath); err == nil && strings.Contains(string(data), `"state":"`+txnRollingBack+`"`) {
				return syscall.EIO
			}
		}
		return orig(oldpath, newpath)
	}
	t.Cleanup(func() { txnRename = orig })
}

// The guard refuses the update and the rolling_back marker can't be written:
// the files are put back now, instead of waiting for the next start.
func TestExecuteRestoresARefusedUpdateWhenTheRollbackMarkerCantBeWritten(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	cm, stack, outside := guardFixture(t, guardOldCompose, map[string]string{"conf/keep.txt": "old keep\n"})
	state := t.TempDir()
	cm.WithTxnDir(state)
	recordingCompose(t, cm)
	failRollingBackMarker(t)
	logs := captureWarnings(t)

	resp, err := cm.Execute(t.Context(), ComposeRequest{
		StackName: "app",
		Operation: "up",
		Files: map[string]string{
			"compose.yaml":   guardRefusedCompose(outside),
			"conf/keep.txt":  "new keep\n",
			"conf/extra.txt": "created\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || !strings.Contains(resp.Error, "refusing compose input") {
		t.Fatalf("resp = %+v, want the guard's refusal", resp)
	}
	if got := readText(t, filepath.Join(stack, "compose.yaml")); got != guardOldCompose {
		t.Fatalf("compose.yaml = %q, want the previous revision restored at once", got)
	}
	if got := readText(t, filepath.Join(stack, "conf/keep.txt")); got != "old keep\n" {
		t.Fatalf("conf/keep.txt = %q, want the previous file", got)
	}
	if _, err := os.Lstat(filepath.Join(stack, "conf/extra.txt")); !os.IsNotExist(err) {
		t.Fatalf("conf/extra.txt survived the rollback: %v", err)
	}
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs = %v, want the rollback retired", left)
	}
	if !strings.Contains(logs.String(), "restoring its files anyway") {
		t.Fatalf("no notice that the marker was skipped:\n%s", logs)
	}
	// The stack takes its next operation without a recovery pass.
	if err := cm.checkTxnPending(pwKey(t, cm, "app")); err != nil {
		t.Fatalf("the stack is held after a completed rollback: %v", err)
	}
}

// The restore that follows a failed marker write can itself fail to finish
// (here its directory syncs). The journal still reads applying, the stack is
// held, and recovery finds nothing left to restore and retires it.
func TestRollbackWithoutAMarkerThatCantFinishIsRetiredByRecovery(t *testing.T) {
	cm, dir := txnFixture(t)
	state := t.TempDir()
	cm.WithTxnDir(state)
	for name, data := range map[string]string{"compose.yaml": "old\n", "other.txt": "old other\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	req := ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n", "other.txt": "new other\n"}}
	var txn stackTxn
	if err := cm.writeStackFilesTxn(req, &txn); err != nil {
		t.Fatal(err)
	}
	failRollingBackMarker(t)
	setTxnFsync(t, func(f *os.File) error {
		if info, err := f.Stat(); err == nil && info.IsDir() {
			return syscall.EIO
		}
		return f.Sync()
	})
	txn.rollback()
	if left := opDirs(t, state); len(left) != 1 {
		t.Fatalf("op dirs = %v, want the unfinished rollback kept", left)
	}
	if j := readTxnJournalState(t, state); j != txnApplying {
		t.Fatalf("journal state = %q, want applying", j)
	}
	if err := cm.checkTxnPending(pwKey(t, cm, "app")); err == nil {
		t.Fatal("the stack takes operations while its rollback is unfinished")
	}
	setTxnFsync(t, nil)
	txnRename = os.Rename
	recoverGuardStacks(cm.stacksDir, state)
	if got := readText(t, filepath.Join(dir, "compose.yaml")); got != "old\n" {
		t.Fatalf("compose.yaml = %q after recovery, want the original", got)
	}
	if got := readText(t, filepath.Join(dir, "other.txt")); got != "old other\n" {
		t.Fatalf("other.txt = %q after recovery, want the original", got)
	}
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs after recovery = %v", left)
	}
}
