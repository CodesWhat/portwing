// SPDX-License-Identifier: MIT

package docker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests swap the txn hooks, so none of them runs in parallel.

// keptCopy is one copy in a retained operation directory's displaced/.
type keptCopy struct {
	slot    string
	content string
	mode    os.FileMode
	meta    displacedCopy
}

// keptCopiesIn lists the kept copies in every retained operation directory
// under state, by the stack file they were displaced from.
func keptCopiesIn(t *testing.T, state string) map[string][]keptCopy {
	t.Helper()
	got := map[string][]keptCopy{}
	ops, err := os.ReadDir(filepath.Join(state, txnRetainedDirName))
	if errors.Is(err, fs.ErrNotExist) {
		return got
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range ops {
		if !op.IsDir() {
			continue
		}
		dir := filepath.Join(state, txnRetainedDirName, op.Name(), txnDisplacedKeepDir)
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			slot, ok := strings.CutSuffix(e.Name(), txnDisplacedSidecar)
			if !ok {
				continue
			}
			var c keptCopy
			c.slot = slot
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, &c.meta); err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(filepath.Join(dir, slot))
			if err != nil {
				t.Fatalf("a sidecar without its copy: %v", err)
			}
			info, err := os.Stat(filepath.Join(dir, slot))
			if err != nil {
				t.Fatal(err)
			}
			c.content, c.mode = string(body), info.Mode().Perm()
			got[c.meta.Rel] = append(got[c.meta.Rel], c)
		}
	}
	return got
}

// requireKeptCopies checks that the retained operation directories hold one
// copy for each stack file in want, with that content, and nothing else.
func requireKeptCopies(t *testing.T, state string, want map[string]string) {
	t.Helper()
	got := keptCopiesIn(t, state)
	if len(got) != len(want) {
		t.Fatalf("kept copies = %v, want one for each of %v", got, want)
	}
	for rel, content := range want {
		copies := got[rel]
		if len(copies) != 1 || copies[0].content != content {
			t.Fatalf("kept copies of %s = %+v, want one holding %q", rel, copies, content)
		}
		sum := sha256.Sum256([]byte(content))
		if m := copies[0].meta; m.Size != int64(len(content)) || m.SHA256 != hex.EncodeToString(sum[:]) || m.Aside == "" || !strings.Contains(m.Aside, displacedPrefix) {
			t.Fatalf("the sidecar of %s = %+v", rel, m)
		}
	}
}

// requireNoDisplaced fails when a displaced entry is left in the stack.
func requireNoDisplaced(t *testing.T, stack string) {
	t.Helper()
	if got := displacedIn(t, stack); len(got) != 0 {
		t.Fatalf("displaced entries left in the stack directory: %v", got)
	}
}

// A kept copy carries the bytes and the permission bits of the entry, and the
// warning names where it is, not the stack aside.
func TestRecoveryMovesAKeptDisplacedFileOutOfTheStack(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	app := filepath.Join(stacks, "app")
	setBeforeDisplace(t, func(rel string) {
		if rel == "conf/keep.txt" {
			if err := os.WriteFile(filepath.Join(app, rel), []byte("workload save\n"), 0o640); err != nil {
				t.Error(err)
			}
			if err := os.Chmod(filepath.Join(app, rel), 0o640); err != nil { //nolint:gosec // a test-owned file, checking the mode is kept
				t.Error(err)
			}
		}
	})
	logs := captureWarnings(t)
	journalManager(stacks, state)

	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireNoDisplaced(t, app)
	requireKeptCopies(t, state, map[string]string{"conf/keep.txt": "workload save\n"})
	if c := keptCopiesIn(t, state)["conf/keep.txt"][0]; c.mode != 0o640 || c.meta.Mode != 0o640 {
		t.Fatalf("mode = %v, sidecar %o, want 640", c.mode, c.meta.Mode)
	}
	out := logs.String()
	retained := filepath.Join(state, txnRetainedDirName)
	if !strings.Contains(out, "retained="+retained+string(filepath.Separator)) || !strings.Contains(out, string(filepath.Separator)+txnDisplacedKeepDir+string(filepath.Separator)) {
		t.Fatalf("the warning does not name the retained path:\n%s", out)
	}
	if strings.Contains(out, displacedPrefix) {
		t.Fatalf("the warning names a stack aside:\n%s", out)
	}
	requireRetired(t, state, logs)
	if ops := retainedOps(t, state); len(ops) != 1 {
		t.Fatalf("retained ops = %v, want the operation", ops)
	}
}

// The same in a live rollback, with a state directory.
func TestLiveRollbackMovesAKeptDisplacedFileOutOfTheStack(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(stacks, "app")
	workloadSaves(t, app, map[string]string{"compose.yaml": "workload save\n"})
	logs := captureWarnings(t)

	txn.rollback()

	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireNoDisplaced(t, app)
	requireKeptCopies(t, state, map[string]string{"compose.yaml": "workload save\n"})
	requireRetired(t, state, logs, "a displaced file was kept", "retained=")
	if ops := retainedOps(t, state); len(ops) != 1 {
		t.Fatalf("retained ops = %v, want the operation", ops)
	}
}

// A crash after the copy and before the unlink leaves both. The next recovery
// finds the identical copy and only unlinks: nothing is written a second time.
func TestDisplacedCrashBetweenTheKeptCopyAndTheUnlinkOnlyUnlinks(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	app := filepath.Join(stacks, "app")
	workloadSaves(t, app, map[string]string{"conf/keep.txt": "workload save\n"})
	setTxnStep(t, func(step, _ string) {
		if step == "kept-copied" {
			panic(txnCrash{})
		}
	})
	func() {
		defer func() {
			if _, ok := recover().(txnCrash); !ok {
				t.Fatal("recovery did not reach the kept copy")
			}
		}()
		journalManager(stacks, state)
	}()
	setTxnStep(t, func(string, string) {})
	setBeforeDisplace(t, func(string) {})
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the interrupted one", opDirs(t, state))
	}
	// Both the aside and its copy are on disk.
	if got := displacedIn(t, app); len(got) != 1 {
		t.Fatalf("displaced entries after the crash = %v, want the one cut off", got)
	}
	opDir, _ := readTxnJournal(t, state)
	if entries, err := os.ReadDir(filepath.Join(opDir, txnDisplacedKeepDir)); err != nil || len(entries) != 2 {
		t.Fatalf("kept entries after the crash = %v, %v, want the copy and its sidecar", entries, err)
	}
	writes := 0
	setKeepWriter(t, func(f *os.File) io.Writer { writes++; return f })

	journalManager(stacks, state)

	if writes != 0 {
		t.Fatalf("the copy was written %d more times", writes)
	}
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireNoDisplaced(t, app)
	requireKeptCopies(t, state, map[string]string{"conf/keep.txt": "workload save\n"})
	if len(opDirs(t, state)) != 0 {
		t.Fatalf("op dirs = %v, want the operation retained", opDirs(t, state))
	}
}

func setKeepWriter(t *testing.T, fn func(*os.File) io.Writer) {
	t.Helper()
	orig := txnKeepWriter
	txnKeepWriter = fn
	t.Cleanup(func() { txnKeepWriter = orig })
}

// A slot that holds other bytes is never overwritten: the copy goes to the
// next free one.
func TestDisplacedKeptCopyNeverOverwritesADifferingSlot(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	opDir, j := readTxnJournal(t, state)
	// Every slot the first aside of any change could take is taken by other
	// bytes, as a crashed earlier pass with another save would have left.
	dir := filepath.Join(opDir, txnDisplacedKeepDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range j.Backed {
		if err := os.WriteFile(filepath.Join(dir, keepSlotName(i, 0)), []byte("an earlier save\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	workloadSaves(t, filepath.Join(stacks, "app"), map[string]string{"conf/keep.txt": "workload save\n"})
	journalManager(stacks, state)

	requireNoDisplaced(t, filepath.Join(stacks, "app"))
	retained := filepath.Join(state, txnRetainedDirName, filepath.Base(opDir), txnDisplacedKeepDir)
	for i := range j.Backed {
		got, err := os.ReadFile(filepath.Join(retained, keepSlotName(i, 0)))
		if err != nil || string(got) != "an earlier save\n" {
			t.Fatalf("slot %d = %q, %v, want the earlier save untouched", i, got, err)
		}
	}
	copies := keptCopiesIn(t, state)["conf/keep.txt"]
	if len(copies) != 1 || copies[0].content != "workload save\n" || !strings.HasSuffix(copies[0].slot, "-1") {
		t.Fatalf("kept copies = %+v, want the save in the next slot", copies)
	}
}

// A copy that fails leaves the aside in the stack and the journal pending, and
// says so. Nothing is retained, and the next recovery finishes the move.
func TestDisplacedKeptCopyFailureLeavesTheAsideAndTheJournalPending(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	app := filepath.Join(stacks, "app")
	workloadSaves(t, app, map[string]string{"conf/keep.txt": "workload save\n"})
	setKeepWriter(t, func(*os.File) io.Writer { return failingWriter{syscall.ENOSPC} })
	logs := captureWarnings(t)

	journalManager(stacks, state)

	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	got := displacedIn(t, app)
	if len(got) != 1 {
		t.Fatalf("displaced entries = %v, want the save left in the stack", got)
	}
	for _, data := range got {
		if data != "workload save\n" {
			t.Fatalf("the aside holds %q, want the save", data)
		}
	}
	if len(opDirs(t, state)) != 1 || len(retainedOps(t, state)) != 0 {
		t.Fatalf("op dirs = %v, retained = %v, want the journal pending", opDirs(t, state), retainedOps(t, state))
	}
	if !strings.Contains(logs.String(), "stays beside the restored file and the journal stays pending") || !strings.Contains(logs.String(), displacedPrefix) {
		t.Fatalf("the failure is not reported:\n%s", logs)
	}
	if left, _ := filepath.Glob(filepath.Join(state, composeTxnDirName, "*", txnDisplacedKeepDir, "*"+txnDisplacedTmp)); len(left) != 0 {
		t.Fatalf("temp copies left behind: %v", left)
	}

	setKeepWriter(t, func(f *os.File) io.Writer { return f })
	journalManager(stacks, state)

	requireNoDisplaced(t, app)
	requireKeptCopies(t, state, map[string]string{"conf/keep.txt": "workload save\n"})
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

// A file that can't be copied by nature stays where it is and the journal is
// settled, as before: a directory has no bytes to keep.
func TestKeptDisplacedDirectoryStaysInTheStack(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	app := filepath.Join(stacks, "app")
	setBeforeDisplace(t, func(rel string) {
		if rel == "conf/keep.txt" {
			if err := os.Remove(filepath.Join(app, rel)); err != nil {
				t.Error(err)
			}
			if err := os.Mkdir(filepath.Join(app, rel), 0o750); err != nil {
				t.Error(err)
			}
		}
	})
	logs := captureWarnings(t)
	journalManager(stacks, state)

	kept := 0
	entries, err := os.ReadDir(filepath.Join(app, "conf"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), displacedPrefix) && e.IsDir() {
			kept++
		}
	}
	if kept != 1 {
		t.Fatalf("conf holds %v, want the displaced directory", entries)
	}
	if len(keptCopiesIn(t, state)) != 0 {
		t.Fatalf("a directory was copied: %v", keptCopiesIn(t, state))
	}
	requireRetired(t, state, logs, "stays beside the restored file", "displaced=conf/"+displacedPrefix)
}

// A file larger than a backup may be stays too.
func TestKeptDisplacedFileOverTheBackupLimitStaysInTheStack(t *testing.T) {
	orig := txnMaxBackupFile
	t.Cleanup(func() { txnMaxBackupFile = orig })
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	app := filepath.Join(stacks, "app")
	txnMaxBackupFile = 1 << 10
	workloadSaves(t, app, map[string]string{"conf/keep.txt": strings.Repeat("x", 2<<10)})
	logs := captureWarnings(t)
	journalManager(stacks, state)

	if got := displacedIn(t, app); len(got) != 1 {
		t.Fatalf("displaced entries = %v, want the large file", got)
	}
	requireRetired(t, state, logs, "stays beside the restored file")
}

// A pass cut off after the last aside left the stack and before the operation
// directory was retained must not end with the directory retired and the copy
// deleted with it. The aside is not copied again.
func TestDisplacedKeptCopiesKeepTheOperationDirectoryAfterACrashBeforeRetaining(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(stacks, "app")
	workloadSaves(t, app, map[string]string{"compose.yaml": "workload save\n"})
	setTxnStep(t, func(step, _ string) {
		if step == "restored" {
			panic(txnCrash{})
		}
	})
	func() {
		defer func() {
			if _, ok := recover().(txnCrash); !ok {
				t.Fatal("the rollback did not reach the end of the restore")
			}
			abandonTxn(&txn)
		}()
		txn.rollback()
	}()
	setTxnStep(t, func(string, string) {})
	setBeforeDisplace(t, func(string) {})
	requireNoDisplaced(t, app)
	if len(opDirs(t, state)) != 1 || len(retainedOps(t, state)) != 0 {
		t.Fatalf("op dirs = %v, retained = %v, want the unretained operation", opDirs(t, state), retainedOps(t, state))
	}
	writes := 0
	setKeepWriter(t, func(f *os.File) io.Writer { writes++; return f })

	journalManager(stacks, state)

	if writes != 0 {
		t.Fatalf("the copy was written again %d times", writes)
	}
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireNoDisplaced(t, app)
	requireKeptCopies(t, state, map[string]string{"compose.yaml": "workload save\n"})
	if len(opDirs(t, state)) != 0 {
		t.Fatalf("op dirs = %v, want the operation retained and not retired", opDirs(t, state))
	}
}

// The byte bound counts the copies as part of the operation directory.
func TestDisplacedRetentionBytesIncludeTheKeptCopies(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	big := strings.Repeat("s", 100<<10)
	workloadSaves(t, filepath.Join(stacks, "app"), map[string]string{"conf/keep.txt": big})
	// An older retained operation that only the copy pushes over the bound.
	retained := filepath.Join(state, txnRetainedDirName)
	old := filepath.Join(retained, "aaaaaaaaaaaaaaaa")
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	marker, err := json.Marshal(retainedMarker{Version: txnRetainedVersion, Seq: 1, At: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, txnRetainedMarkerName), marker, 0o600); err != nil {
		t.Fatal(err)
	}
	origBytes := txnMaxRetainedBytes
	t.Cleanup(func() { txnMaxRetainedBytes = origBytes })
	txnMaxRetainedBytes = 64 << 10

	journalManager(stacks, state)

	ops, err := listRetained(retained)
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 1 || ops[0].name == "aaaaaaaaaaaaaaaa" {
		t.Fatalf("retained = %+v, want only the new operation: the older one goes once the copy counts", ops)
	}
	var want int64
	err = filepath.WalkDir(filepath.Join(retained, ops[0].name), func(_ string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		info, err := d.Info()
		want += info.Size()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if ops[0].bytes != want || ops[0].bytes < int64(len(big)) {
		t.Fatalf("the operation counts %d bytes, its files hold %d (the copy alone is %d)", ops[0].bytes, want, len(big))
	}
}
