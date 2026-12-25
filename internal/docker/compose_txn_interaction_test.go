// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// These tests cover where per-stack recovery and kept displaced files meet the
// sealed journal, its strict checks and v1.10.0's reading of the same files.
// They swap the txn hooks, so none of them runs in parallel.

// The names a restore leaves behind, in the stack and in the operation
// directory, are none of the names the strict journal checks own. The literals
// are v1.10.0's (compose_txn_compat.go), which reads them after a downgrade.
func TestDisplacedNamesStayClearOfJournalNames(t *testing.T) {
	const opID = "0123456789abcdef"
	v110Name := regexp.MustCompile(`^\.portwing-displaced-` + opID + `-[0-9]{1,9}$`)
	names := []string{txnDisplacedKeepDir, "0", "0" + txnDisplacedSidecar}
	for _, n := range []int{0, 1, displacedStride, displacedSlots*displacedStride - 1} {
		name := displacedName(opID, n)
		if !v110Name.MatchString(name) {
			t.Errorf("v1.10.0 would not read %q as a displaced entry", name)
		}
		names = append(names, name)
	}
	for _, name := range names {
		for _, re := range []*regexp.Regexp{txnBackupRe, txnStagedRe, txnRestoreRe} {
			if re.MatchString(name) {
				t.Errorf("%q matches %s", name, re)
			}
		}
	}
	if displacedStride != 1<<16 || txnDisplacedKeepDir != "displaced" {
		t.Fatalf("stride = %d, kept directory = %q, v1.10.0 reads 65536 and displaced", displacedStride, txnDisplacedKeepDir)
	}
}

// A recovery that kept a copy and then couldn't move the operation aside leaves
// it inside a pending operation directory. The next pass reads that directory
// under the same journal checks and still retains the copy.
func TestKeptCopySurvivesASecondRecoveryOfItsOperation(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	workloadSaves(t, filepath.Join(stacks, "app"), map[string]string{"conf/keep.txt": "workload save\n"})
	setTxnRename(t, func(oldpath, newpath string) error {
		if filepath.Dir(newpath) == filepath.Join(state, txnRetainedDirName) {
			return syscall.EIO
		}
		return os.Rename(oldpath, newpath)
	})
	logs := captureWarnings(t)
	journalManager(stacks, state)
	if out := logs.String(); !strings.Contains(out, "could not be moved aside") || !strings.Contains(out, "restored=true") {
		t.Fatalf("the pending notice doesn't say the files were restored:\n%s", out)
	}
	ops := opDirs(t, state)
	if len(ops) != 1 {
		t.Fatalf("op dirs = %v, want the pending one", ops)
	}
	opDir, _ := readTxnJournal(t, state)
	if has, err := opDirHasKeptCopies(opDir); err != nil || !has {
		t.Fatalf("kept copies in %s = %v, %v", opDir, has, err)
	}

	setTxnRename(t, nil)
	setBeforeDisplace(t, func(string) {})
	logs.Reset()
	journalManager(stacks, state)
	if out := logs.String(); !strings.Contains(out, "needed no file restored, a displaced file was kept") || strings.Contains(out, "restored nothing") {
		t.Fatalf("the second pass is reported wrongly:\n%s", out)
	}

	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireKeptCopies(t, state, map[string]string{"conf/keep.txt": "workload save\n"})
	requireRetired(t, state, logs)
	if strings.Contains(logs.String(), "not usable") || strings.Contains(logs.String(), "checksum") {
		t.Fatalf("the operation directory was refused:\n%s", logs)
	}
}

// A directory is retained for two different reasons, and the log says which:
// the stack couldn't be checked and nothing was touched, or the files were put
// back and a displaced copy stays with the backups.
func TestRecoveryLogSaysWhatItDidWithTheStack(t *testing.T) {
	const (
		rolledBack = "rolled back, a displaced file was kept and so are its journal and backups"
		untouched  = "restored nothing, its journal and backups are kept"
	)
	for _, tc := range []struct {
		name      string
		prepare   func(t *testing.T, stacks string)
		keep      string
		want, not string
	}{
		{"files restored beside a kept copy", func(t *testing.T, stacks string) {
			workloadSaves(t, filepath.Join(stacks, "app"), map[string]string{"conf/keep.txt": "workload save\n"})
		}, "old keep\n", rolledBack, "restored nothing"},
		{"a file somebody else wrote", func(t *testing.T, stacks string) {
			writeStackFile(t, stacks, "conf/keep.txt", "someone else\n")
		}, "someone else\n", untouched, "rolled back"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stacks, state := crashApplied(t)
			revertTail(t, stacks)
			tc.prepare(t, stacks)
			logs := captureWarnings(t)
			journalManager(stacks, state)
			requireStackFile(t, stacks, "conf/keep.txt", tc.keep)
			requireRetired(t, state, logs, tc.want)
			if strings.Contains(logs.String(), tc.not) {
				t.Fatalf("the log says %q:\n%s", tc.not, logs)
			}
		})
	}
}

// Without the rolling_back marker a rollback still restores. If one file's
// restore also fails, the journal still reads applying over files an update
// could not have left in that order, so recovery changes nothing and keeps the
// backups rather than guessing.
func TestRecoveryKeepsAPartialRollbackThatHasNoMarker(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	failRollingBackMarker(t)
	setLinkat(t, func(od int, op string, nd int, np string, flags int) error {
		if np == "keep.txt" && strings.HasPrefix(op, ".portwing-r") {
			return unix.EIO
		}
		return unix.Linkat(od, op, nd, np, flags)
	})
	txn.rollback()

	mixed := txnTreeSnapshot(t, stacks)
	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	if j := readTxnJournalState(t, state); j != txnApplying {
		t.Fatalf("journal state = %q, want applying", j)
	}
	if err := cm.checkTxnPending(pwKey(t, cm, "app")); err == nil {
		t.Fatal("the stack takes operations after a rollback that didn't finish")
	}

	setLinkat(t, unix.Linkat)
	journalManager(stacks, state)
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), mixed)
	ops := retainedOps(t, state)
	if len(ops) != 1 {
		t.Fatalf("retained ops = %v, want one", ops)
	}
	if backups, _ := filepath.Glob(filepath.Join(state, txnRetainedDirName, ops[0], "*.bak")); len(backups) == 0 {
		t.Fatal("the backups of the unrestored file were dropped")
	}
}

// With neither hard links nor a rename that refuses a taken name, an entry a
// crash left aside stays aside and the journal stays pending. The log says
// which file to move where, and moving it lets the recovery finish on that same
// filesystem.
func TestStrandedEntryStaysAsideWithoutAnAtomicPutBack(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	opDir, j := readTxnJournal(t, state)
	i := slices.IndexFunc(j.Changes, func(c stackChange) bool { return strings.HasSuffix(c.Rel, "conf/keep.txt") })
	if i < 0 {
		t.Fatalf("no conf/keep.txt change in %+v", j.Changes)
	}
	aside := filepath.Join(stacks, "app", "conf", displacedName(filepath.Base(opDir), i))
	keep := filepath.Join(stacks, "app", "conf", "keep.txt")
	if err := os.Rename(keep, aside); err != nil {
		t.Fatal(err)
	}
	// The restore's temp file is still there, so the restored file never took
	// the name.
	covWrite(t, filepath.Join(stacks, "app", j.Changes[i].Restore), "old keep\n")
	setLinkat(t, func(int, string, int, string, int) error { return unix.EPERM })
	setPutBackRename(t, func(int, string, string) error { return unix.ENOSYS })
	logs := captureWarnings(t)
	journalManager(stacks, state)
	for _, want := range []string{"by hand", "stack=app", "file=conf/keep.txt", "displaced=conf/" + filepath.Base(aside)} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("the log doesn't say %q:\n%s", want, logs)
		}
	}

	if got := readText(t, aside); got != "new keep\n" {
		t.Fatalf("the aside = %q, want it untouched", got)
	}
	requireNoStackFile(t, stacks, "conf/keep.txt")
	if ops := opDirs(t, state); len(ops) != 1 {
		t.Fatalf("op dirs = %v, want the pending one", ops)
	}

	if err := os.Rename(aside, keep); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	journalManager(stacks, state)
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireNoDisplaced(t, filepath.Join(stacks, "app"))
	requireRetired(t, state, logs)
}

// A name taken before the put-back keeps both entries, and no rename is tried.
func TestUndisplaceLeavesBothEntriesWhenTheNameIsTaken(t *testing.T) {
	d, dir, _ := covDisplacer(t, nil, 0)
	covWrite(t, filepath.Join(dir, "x.aside"), "aside")
	covWrite(t, filepath.Join(dir, "x"), "taken")
	ref, err := walkDir(d.pin, ".", false)
	if err != nil {
		t.Fatal(err)
	}
	setPutBackRename(t, func(int, string, string) error {
		t.Error("renamed over a taken name")
		return nil
	})
	if err := undisplace(ref, "x.aside", "x"); err != nil {
		t.Fatal(err)
	}
	if readText(t, filepath.Join(dir, "x")) != "taken" || readText(t, filepath.Join(dir, "x.aside")) != "aside" {
		t.Fatal("an entry changed")
	}
}

// A final refusal from the confined loader is about the sandbox, the
// executables or the stack directory, and a stack directory swapped during the
// load means the loader read something else. Neither is a judgement on the
// files, so recovery changes nothing.
func TestRecoveryIgnoresARefusalThatIsNotAboutTheFiles(t *testing.T) {
	const refusal = `{"refusal":"refusing compose input: the reason"`
	for _, tc := range []struct {
		name string
		body func(stack string) string
	}{
		{"a final refusal", func(string) string { return `printf '%s' '` + refusal + `,"final":true}'` }},
		{"the stack directory was swapped", func(stack string) string {
			q := strconv.Quote(stack)
			return "mv " + q + " " + q + ".moved && cp -R " + q + ".moved " + q + " && printf '%s' '" + refusal + "}'"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, state := crashedUnderSandbox(t, "exit 1")
			r.loader(t, tc.body(r.stack))
			useRealRecoveryGuard(t)
			logs := captureWarnings(t)
			r.cm.RecoverComposeTxns()

			requireStackFile(t, r.stacks, "compose.yaml", guardNewCompose)
			if left := opDirs(t, state); len(left) != 1 {
				t.Fatalf("op dirs = %v, want the pending one kept", left)
			}
			if j := readTxnJournalState(t, state); j != txnApplying {
				t.Fatalf("journal state = %q, want applying", j)
			}
			if !strings.Contains(logs.String(), "could not decide") {
				t.Fatalf("no notice that the guard didn't decide:\n%s", logs)
			}
		})
	}
}

// The loader's response carries a long refusal cut to what the agent takes,
// beside its finality.
func TestComposeLoadResponseBoundsALongRefusal(t *testing.T) {
	service := strings.Repeat("a", composeLoadMaxRefusal)
	cm, stack, outside := guardFixture(t, "services: {}\n", nil)
	covWrite(t, filepath.Join(stack, "compose.yaml"), "name: app\nservices:\n  "+service+":\n    image: x\n    env_file: "+outside+"/secret.env\n")
	_, err := cm.guardLoad(t.Context(), "app", "", nil, nil, false, func(*composeGuard, []string) (string, error) { return "p", nil })
	var refused *composeInputError
	if !errors.As(err, &refused) || len(err.Error()) <= composeLoadMaxRefusal {
		t.Fatalf("err = %v, want a refusal over %d bytes", err, composeLoadMaxRefusal)
	}
	resp, lerr := RunComposeLoad(t.Context(), loadRequestJSON(t, ComposeLoadRequest{StacksDir: filepath.Dir(stack), StackDir: "app", ProjectName: "p"}), []string{"PATH=/usr/bin"})
	if lerr != nil || resp.Final || resp.Refusal != boundRefusal(err.Error()) || len(resp.Refusal) >= len(err.Error()) {
		t.Fatalf("response = %d bytes of %d, final %v, %v", len(resp.Refusal), len(err.Error()), resp.Final, lerr)
	}
}
