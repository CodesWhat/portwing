// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// unwritableStateDir returns a state directory that can't be created: its
// parent is a regular file.
func unwritableStateDir(t *testing.T) string {
	t.Helper()
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(blocker, "state")
}

func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// The default state directory (/data/credentials) doesn't exist on a bare
// binary install. Compose updates must keep working, with the temporary
// journal, and say once that recovery is off.
func TestDefaultStateDirThatIsntWritableKeepsTheTemporaryJournal(t *testing.T) {
	stacks, _ := journalFixture(t)
	logs := captureWarnings(t)
	state := TxnStateDir(unwritableStateDir(t), false)
	if state != "" {
		t.Fatalf("TxnStateDir = %q, want the temporary journal", state)
	}
	if got := strings.Count(logs.String(), "the state directory is not writable"); got != 1 {
		t.Fatalf("warned %d times, want once:\n%s", got, logs)
	}

	cm := journalManager(stacks, state)
	if cm.txnDir != "" {
		t.Fatalf("txnDir = %q, want empty", cm.txnDir)
	}
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatalf("a Compose write failed with the default state directory unwritable: %v", err)
	}
	defer txn.rollback()
	if txn.opDir == "" || !strings.Contains(filepath.Base(txn.opDir), "portwing-compose-txn-") {
		t.Fatalf("opDir = %q, want a temporary directory", txn.opDir)
	}
}

func TestMissingDefaultStateDirIsNotCreated(t *testing.T) {
	state := filepath.Join(t.TempDir(), "credentials")
	logs := captureWarnings(t)
	if got := TxnStateDir(state, false); got != "" {
		t.Errorf("TxnStateDir = %q, want the temporary journal", got)
	}
	if _, err := os.Lstat(state); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stat default state directory = %v, want it to remain missing", err)
	}
	if got := strings.Count(logs.String(), "the state directory is not writable"); got != 1 {
		t.Errorf("warned %d times, want once:\n%s", got, logs)
	}
}

func TestDefaultStateDirThatIsWritableKeepsTheJournalUnderIt(t *testing.T) {
	stacks, state := journalFixture(t)
	logs := captureWarnings(t)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := TxnStateDir(state, false); got != state {
		t.Fatalf("TxnStateDir = %q, want %q", got, state)
	}
	if logs.Len() != 0 {
		t.Fatalf("unexpected log output:\n%s", logs)
	}
	entries, err := os.ReadDir(filepath.Join(state, composeTxnDirName))
	if err != nil {
		t.Fatalf("the probe left no compose-txn directory: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("the probe left %d entries behind", len(entries))
	}

	cm := journalManager(stacks, state)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	defer txn.rollback()
	if want := filepath.Join(state, composeTxnDirName); filepath.Dir(txn.opDir) != want {
		t.Fatalf("opDir = %q, want under %s", txn.opDir, want)
	}
}

// An explicit STATE_DIR is the operator asking for durable recovery: the
// update is refused rather than quietly using a temporary directory.
func TestExplicitStateDirThatIsntWritableRefusesTheUpdate(t *testing.T) {
	stacks, _ := journalFixture(t)
	logs := captureWarnings(t)
	bad := unwritableStateDir(t)
	state := TxnStateDir(bad, true)
	if state != bad {
		t.Fatalf("TxnStateDir = %q, want the explicit directory passed through", state)
	}
	if logs.Len() != 0 {
		t.Fatalf("unexpected log output:\n%s", logs)
	}

	cm := journalManager(stacks, state)
	var txn stackTxn
	err := applyJournalRequest(cm, &txn)
	if err == nil || !strings.Contains(err.Error(), "is not usable") {
		t.Fatalf("err = %v, want the unusable state directory refused", err)
	}
	if txn.opDir != "" {
		t.Fatalf("opDir = %q, the backups went somewhere else", txn.opDir)
	}
	txn.rollback()
}

func TestProbeTxnDirReportsAnUnusableDirectory(t *testing.T) {
	if err := ProbeTxnDir(unwritableStateDir(t)); err == nil {
		t.Fatal("ProbeTxnDir succeeded on a state directory that can't be made")
	}
	if err := ProbeTxnDir(t.TempDir()); err != nil {
		t.Fatalf("ProbeTxnDir on a writable directory: %v", err)
	}
	failOpDirSync(t, syscall.EIO)
	if err := ProbeTxnDir(t.TempDir()); !errors.Is(err, syscall.EIO) {
		t.Fatalf("err = %v, want the sync failure", err)
	}
}

// A state directory that a link puts inside the stacks directory is reported at
// startup, by the paths the link resolves to.
func TestStartupNamesAStateDirectoryThatOverlapsTheStacks(t *testing.T) {
	stacks, _ := journalFixture(t)
	link := filepath.Join(t.TempDir(), "state")
	if err := os.Symlink(filepath.Join(stacks, "app"), link); err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(stacks)
	if err != nil {
		t.Fatal(err)
	}
	logs := captureWarnings(t)

	journalManager(stacks, link)

	txn := filepath.Join(canonical, "app", composeTxnDirName)
	want := "the transaction directory " + txn + " and STACKS_DIR " + canonical + " overlap"
	if got := strings.Count(logs.String(), want); got != 1 {
		t.Fatalf("%q logged %d times, want once:\n%s", want, got, logs)
	}
}
