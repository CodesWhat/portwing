// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func setInt64(t *testing.T, p *int64, v int64) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func setInt(t *testing.T, p *int, v int) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// A journal of exactly the size limit is read whole, one byte over is refused.
func TestReadJournalAtTheExactLimit(t *testing.T) {
	setInt64(t, &txnMaxJournal, 64)
	dir := t.TempDir()
	write := func(size int) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, txnJournalName), []byte(strings.Repeat("x", size)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(64)
	data, err := readJournal(dir)
	if err != nil || len(data) != 64 {
		t.Fatalf("a journal of exactly the limit = %d bytes, %v", len(data), err)
	}
	write(65)
	if _, err := readJournal(dir); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("a journal one byte over the limit: %v", err)
	}
}

func TestJournalValidateEntryCountBounds(t *testing.T) {
	setInt(t, &txnMaxChanges, 2)
	setInt(t, &txnMaxDirs, 2)
	journal := func(changes, dirs int) *txnJournal {
		j := &txnJournal{Version: txnJournalVersion, Own: "app"}
		for range changes {
			n := len(j.Changes)
			j.Changes = append(j.Changes, stackChange{Rel: "f" + strconv.Itoa(n), Staged: fmt.Sprintf(".portwing-%012x", n)})
		}
		for range dirs {
			j.Dirs = append(j.Dirs, "d")
		}
		return j
	}
	if err := journal(2, 2).validate(); err != nil {
		t.Fatalf("a journal at both limits: %v", err)
	}
	if err := journal(3, 0).validate(); err == nil || !strings.Contains(err.Error(), "more entries") {
		t.Fatalf("one change over the limit: %v", err)
	}
	if err := journal(0, 3).validate(); err == nil || !strings.Contains(err.Error(), "more entries") {
		t.Fatalf("one directory over the limit: %v", err)
	}
}

func TestStackTxnBeginChangeCountBound(t *testing.T) {
	req := ComposeRequest{StackName: "app", Files: map[string]string{
		"compose.yaml": "new\n", "conf/keep.txt": "new\n", "a/b/c.conf": "new\n",
	}}
	t.Run("at the bound", func(t *testing.T) {
		setInt(t, &txnMaxChanges, 3)
		stacks, state := journalFixture(t)
		var txn stackTxn
		defer txn.rollback()
		if err := journalManager(stacks, state).writeStackFilesTxn(req, &txn); err != nil {
			t.Fatalf("three files with a limit of three: %v", err)
		}
	})
	t.Run("one over", func(t *testing.T) {
		setInt(t, &txnMaxChanges, 2)
		stacks, state := journalFixture(t)
		var txn stackTxn
		defer txn.rollback()
		err := journalManager(stacks, state).writeStackFilesTxn(req, &txn)
		if err == nil || !strings.Contains(err.Error(), "the update changes 3 files, more than the 2 one") {
			t.Fatalf("err = %v, want the count of 3 and the limit of 2 named", err)
		}
	})
}

// A backup of exactly the per-file limit is kept, and the total limit is named
// when the file alone would have fit.
func TestStackTxnBackupLimitEdges(t *testing.T) {
	t.Run("a file of exactly the per-file limit", func(t *testing.T) {
		setInt64(t, &txnMaxBackupFile, 12) // "old compose\n"
		setInt64(t, &txnMaxBackupTotal, 1<<20)
		stacks, state := journalFixture(t)
		var txn stackTxn
		defer txn.rollback()
		err := journalManager(stacks, state).writeStackFilesTxn(ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n"}}, &txn)
		if err != nil {
			t.Fatalf("a 12 byte file with a 12 byte limit: %v", err)
		}
	})
	t.Run("the total is what ran out", func(t *testing.T) {
		stacks, state := journalFixture(t)
		for name, size := range map[string]int{"one.txt": 1, "ten.txt": 10} {
			writeSized(t, filepath.Join(stacks, "app", name), size)
		}
		setInt64(t, &txnMaxBackupFile, 10)
		setInt64(t, &txnMaxBackupTotal, 10)
		var txn stackTxn
		defer txn.rollback()
		err := journalManager(stacks, state).writeStackFilesTxn(ComposeRequest{StackName: "app", Files: map[string]string{"one.txt": "n", "ten.txt": "n"}}, &txn)
		if err == nil || !strings.Contains(err.Error(), "one transaction can back up") {
			t.Fatalf("err = %v, want the total limit named", err)
		}
	})
}

// Finishing a transaction closes the directory pin it holds.
func TestStackTxnCommitClosesThePin(t *testing.T) {
	stacks, state := journalFixture(t)
	var txn stackTxn
	if err := applyJournalRequest(journalManager(stacks, state), &txn); err != nil {
		t.Fatal(err)
	}
	pin := txn.pin
	if pin == nil {
		t.Fatal("the transaction holds no pin to check")
	}
	if err := txn.commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := pin.Stat(); err == nil {
		t.Fatal("the pin is still open after the commit")
	}
}

// A restore temp file left by an earlier attempt is removed and the restore
// still happens.
func TestRestoreBackupReplacesALeftoverRestoreFile(t *testing.T) {
	stacks, state := journalFixture(t)
	var txn stackTxn
	if err := applyJournalRequest(journalManager(stacks, state), &txn); err != nil {
		t.Fatal(err)
	}
	var restore string
	for _, c := range txn.changes {
		if c.Rel == "compose.yaml" {
			restore = c.Restore
		}
	}
	if restore == "" {
		t.Fatal("compose.yaml has no restore name")
	}
	if err := os.WriteFile(filepath.Join(stacks, "app", restore), []byte("leftover"), 0o600); err != nil {
		t.Fatal(err)
	}
	txn.rollback()
	if got := readText(t, filepath.Join(stacks, "app", "compose.yaml")); got != "old compose\n" {
		t.Fatalf("compose.yaml = %q after the rollback, want the old content", got)
	}
}

func TestTempNameSkipsATakenNameAndReportsOtherErrors(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "app"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app", "plain.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	tx := &stackTxn{root: root, own: "app"}

	if err := os.WriteFile(filepath.Join(dir, "app", ".portwing-stage-taken"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	suffixes := []string{"-taken", "-fresh"}
	orig := stagingSuffix
	stagingSuffix = func() string { s := suffixes[0]; suffixes = suffixes[1:]; return s }
	t.Cleanup(func() { stagingSuffix = orig })
	name, err := tx.tempName("f.txt", "stage")
	if err != nil || name != ".portwing-stage-fresh" {
		t.Fatalf("tempName = %q, %v, want the second name after a collision", name, err)
	}

	stagingSuffix = func() string { return "-x" }
	_, err = tx.tempName("plain.txt/f", "stage")
	if err == nil || !strings.Contains(err.Error(), "checking a temp file") {
		t.Fatalf("a lookup that fails other than as absent: %v", err)
	}
}

func TestCheckTempInsideStacksRefusesATempDirInsideTheStacksDir(t *testing.T) {
	stacks, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(stacks, "tmp")
	if err := os.Mkdir(tmp, 0o750); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	if err := checkTempInsideStacks(stacks); err == nil || !strings.Contains(err.Error(), "inside STACKS_DIR") {
		t.Fatalf("a temp dir inside the stacks dir: %v", err)
	}
	if err := checkTempInsideStacks(""); err != nil {
		t.Fatalf("no stacks dir: %v", err)
	}
}

func TestWriteAndCloseReportsAFailedSync(t *testing.T) {
	orig := txnFsync
	txnFsync = func(*os.File) error { return errors.New("sync failed") }
	t.Cleanup(func() { txnFsync = orig })
	f, err := os.Create(filepath.Join(t.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAndClose(f, []byte("x"), 0o600); err == nil || !strings.Contains(err.Error(), "sync failed") {
		t.Fatalf("writeAndClose with a failing sync = %v", err)
	}
}

// Whatever sync fails, an update that reports success has made its commit
// durable: no operation directory is left with a journal still applying. A
// failed commit is rolled back and reported, never swallowed.
func TestWriteStackFilesNeverReportsSuccessForAnUncommittedUpdate(t *testing.T) {
	calls := 0
	failAt := 0
	orig := txnFsync
	txnFsync = func(f *os.File) error {
		calls++
		if calls == failAt {
			return errors.New("sync failed")
		}
		return f.Sync()
	}
	t.Cleanup(func() { txnFsync = orig })
	run := func() (state string, err error) {
		calls = 0
		stacks, state := journalFixture(t)
		err = journalManager(stacks, state).writeStackFiles(ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n"}})
		return state, err
	}
	state, err := run()
	if err != nil || len(opDirs(t, state)) != 0 {
		t.Fatalf("a clean run = %v, op dirs %v", err, opDirs(t, state))
	}
	total := calls
	if total == 0 {
		t.Fatal("the update synced nothing")
	}
	for failAt = 1; failAt <= total; failAt++ {
		state, err := run()
		if err != nil {
			continue
		}
		for _, dir := range opDirs(t, state) {
			data, rerr := os.ReadFile(filepath.Join(state, composeTxnDirName, dir, txnJournalName))
			if rerr == nil && strings.Contains(string(data), `"state":"`+txnApplying+`"`) {
				t.Fatalf("sync %d of %d failed: the update reported success with a journal still applying", failAt, total)
			}
		}
	}
}

// Every operation directory whose stack is not yet known is retried, not just
// the first one that finishes.
func TestRetryTxnsFinishesEveryUnknownOperationDirectory(t *testing.T) {
	stacks, state := journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	crashAt(t, journalManager(stacks, state), 6) // mid-apply: some files applied, some original
	dirs := opDirs(t, state)
	if len(dirs) != 1 {
		t.Fatalf("op dirs after the crash = %v, want one", dirs)
	}
	base := filepath.Join(state, composeTxnDirName)
	second := filepath.Join(base, "0123456789abcdef")
	if err := os.CopyFS(second, os.DirFS(filepath.Join(base, dirs[0]))); err != nil {
		t.Fatal(err)
	}

	cm := &ComposeManager{stacksDir: stacks, txnDir: base}
	cm.markTxnUnknown(filepath.Join(base, dirs[0]))
	cm.markTxnUnknown(second)
	canonical, err := canonicalStackLockPath(stacks)
	if err != nil {
		t.Fatal(err)
	}
	if err := cm.retryTxns(t.Context(), filepath.Join(canonical, "app")); err != nil {
		t.Fatal(err)
	}
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs after the retry = %v, want none", left)
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
}
