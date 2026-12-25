// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestTxnJournalRejectsArmedChangesWithoutStackIdentity(t *testing.T) {
	j := txnJournal{
		Version: txnJournalVersion,
		Own:     "app",
		Backed:  1,
		Changes: []stackChange{{Rel: "compose.yaml"}},
	}
	if err := j.validate(); err == nil || !strings.Contains(err.Error(), "does not record the stack directory") {
		t.Fatalf("validate = %v", err)
	}
}

func TestMakeOpDirStopsRetryingAnUnpublishedName(t *testing.T) {
	gapsNoSync(t)
	base := filepath.Join(t.TempDir(), "state")
	calls := 0
	setTxnRename(t, func(_, _ string) error {
		calls++
		return fs.ErrNotExist
	})
	dir, lock, err := makeOpDir(base, "")
	if lock != nil {
		_ = lock.Close()
	}
	if dir != "" || lock != nil || err == nil || !strings.Contains(err.Error(), "unique operation directory") || calls != 8 {
		t.Fatalf("makeOpDir = %q, %v, %v after %d attempts", dir, lock, err, calls)
	}
	if entries, err := os.ReadDir(base); err != nil || len(entries) != 0 {
		t.Fatalf("unpublished entries stayed: %v, %v", entries, err)
	}
}

func TestJournalAndBackupCloseFailuresLeaveNoTempFile(t *testing.T) {
	stacks, _ := journalFixture(t)
	opDir := t.TempDir()
	pin := gapsPinned(t, filepath.Join(stacks, "app"))
	txn := stackTxn{pin: pin, opDir: opDir}
	setTxnFsync(t, func(f *os.File) error { return f.Close() })

	journal := filepath.Join(opDir, txnJournalName)
	if renamed, err := writeFileDurably(journal, []byte("{}"), 0o600); renamed || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("writeFileDurably = %v, %v", renamed, err)
	}
	change := stackChange{Rel: "compose.yaml", Backup: backupName(0)}
	if err := txn.saveBackup(&change); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("saveBackup = %v", err)
	}
	if entries, err := os.ReadDir(opDir); err != nil || len(entries) != 0 {
		t.Fatalf("incomplete files stayed: %v, %v", entries, err)
	}
}

func TestReplaceDoesNotApplyWhenEffectiveModeCannotBeJournaled(t *testing.T) {
	dir := t.TempDir()
	c := stackChange{Rel: "compose.yaml", Staged: ".portwing-stage"}
	writeTestFile(t, filepath.Join(dir, c.Rel), "current", 0o600)
	writeTestFile(t, filepath.Join(dir, c.Staged), "staged", 0o600)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	txn := stackTxn{stack: root, opDir: filepath.Join(dir, "missing"), modesDirty: true}
	if err := txn.replace(c); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("replace = %v", err)
	}
	if got := readText(t, filepath.Join(dir, c.Rel)); got != "current" {
		t.Fatalf("target = %q", got)
	}
	if got := readText(t, filepath.Join(dir, c.Staged)); got != "staged" {
		t.Fatalf("stage = %q", got)
	}
}

func TestRecoveryInspectDistinguishesReadFailureFromGrowth(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "file"), "OK", 0o600)
	pin := gapsPinned(t, dir)
	limit, read := txnMaxBackupFile, txnHashRead
	t.Cleanup(func() { txnMaxBackupFile, txnHashRead = limit, read })
	txnMaxBackupFile = 2

	txnHashRead = func(f *os.File) io.Reader {
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return f
	}
	if _, err := inspectPinnedFile(pin, "file", nil); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("inspect after failed read = %v", err)
	}

	txnHashRead = func(f *os.File) io.Reader { return io.MultiReader(f, strings.NewReader("!")) }
	state, err := inspectPinnedFile(pin, "file", nil)
	if err != nil || !state.present || state.sum != "other" {
		t.Fatalf("inspect after growth = %+v, %v", state, err)
	}
}

func TestHashBackupRejectsMissingAndUnreadableCopies(t *testing.T) {
	dir := t.TempDir()
	if _, err := hashBackup(dir, "missing", nil); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("hash missing backup = %v", err)
	}
	name := backupName(0)
	if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := hashBackup(dir, name, nil); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("hash directory = %v", err)
	}
}

func TestRestoreBackupRefusesMissingFileOrBlockedParents(t *testing.T) {
	dir, opDir := t.TempDir(), t.TempDir()
	pin := gapsPinned(t, dir)
	c := stackChange{Rel: "compose.yaml", Restore: ".portwing-restore", Backup: backupName(0)}
	if err := restoreBackup(pin, opDir, c); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("restore missing backup = %v", err)
	}
	writeTestFile(t, filepath.Join(opDir, c.Backup), "backup", 0o600)
	writeTestFile(t, filepath.Join(dir, "blocker"), "keep", 0o600)
	for _, change := range []stackChange{
		{Rel: c.Rel, Restore: "blocker/restore", Backup: c.Backup},
		{Rel: "blocker/compose.yaml", Restore: c.Restore, Backup: c.Backup},
	} {
		if err := restoreBackup(pin, opDir, change); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("restore %q through %q = %v", change.Rel, change.Restore, err)
		}
	}
}

func TestRestoreBackupDiscardsIncompleteCopyAfterMetadataOrCloseFailure(t *testing.T) {
	for _, fail := range []string{"chmod", "changed backup", "close"} {
		t.Run(fail, func(t *testing.T) {
			dir, opDir := t.TempDir(), t.TempDir()
			pin := gapsPinned(t, dir)
			c := stackChange{Rel: "compose.yaml", Restore: ".portwing-restore", Backup: backupName(0), Mode: 0o600, HasOwner: true}
			backup := filepath.Join(opDir, c.Backup)
			writeTestFile(t, backup, "backup", 0o600)
			writeTestFile(t, filepath.Join(dir, c.Rel), "keep", 0o600)
			wantError := "file already closed"
			switch fail {
			case "chmod":
				setTxnChown(t, func(f *os.File, _, _ int) error { return f.Close() })
			case "changed backup":
				size := int64(len("backup"))
				c.BackupSize = &size
				setTxnChown(t, func(*os.File, int, int) error { return os.Truncate(backup, size-1) })
				wantError = "changed while it was being restored"
			case "close":
				setTxnChown(t, func(*os.File, int, int) error { return nil })
				setTxnFsync(t, func(f *os.File) error { return f.Close() })
			}
			if err := restoreBackup(pin, opDir, c); err == nil || !strings.Contains(err.Error(), wantError) {
				t.Fatalf("restore failure = %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, c.Restore)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("restore temp survived: %v", err)
			}
			if got := readText(t, filepath.Join(dir, c.Rel)); got != "keep" {
				t.Fatalf("target = %q", got)
			}
		})
	}
}

func TestRecoveryKeepsTheJournalWhenKeptCopiesCannotBeListed(t *testing.T) {
	stacks, state := journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	crashMidApply(t, stacks, state)
	opDir, _ := readTxnJournal(t, state)
	unreadable := filepath.Join(opDir, txnDisplacedKeepDir)
	writeTestFile(t, unreadable, "keep", 0o600)

	journalManager(stacks, state)
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if got := readText(t, unreadable); got != "keep" {
		t.Fatalf("unreadable kept copies marker was changed to %q", got)
	}
	if _, err := os.Stat(filepath.Join(opDir, txnJournalName)); err != nil {
		t.Fatalf("journal was retired: %v", err)
	}
	if retained, err := retireOpDir(opDir); retained || !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("retireOpDir = %v, %v", retained, err)
	}
}

func TestSaveBackupRefusesAnUnavailableOperationDirectory(t *testing.T) {
	stacks, _ := journalFixture(t)
	pin := gapsPinned(t, filepath.Join(stacks, "app"))
	txn := stackTxn{pin: pin, opDir: filepath.Join(t.TempDir(), "missing")}
	change := stackChange{Rel: "compose.yaml", Backup: backupName(0)}
	if err := txn.saveBackup(&change); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("saveBackup = %v", err)
	}
	if change.BackupSize != nil || txn.bytes != 0 {
		t.Fatalf("failed backup counted as saved: size %v, total %d", change.BackupSize, txn.bytes)
	}
}

func TestRetireOpDirKeepsCopiesWhenRetainedDirectoryOverlapsStacks(t *testing.T) {
	state := t.TempDir()
	stacks := filepath.Join(state, txnRetainedDirName, "stacks")
	opDir := keptOpDir(t, stacks, state, txnJournal{Own: "app", State: txnCommitted}, "copy")
	if _, err := retireOpDir(opDir); !errors.Is(err, errTxnDirOverlap) {
		t.Fatalf("retireOpDir = %v", err)
	}
	if got := readText(t, filepath.Join(opDir, txnDisplacedKeepDir, "0")); got != "copy" {
		t.Fatalf("kept copy = %q", got)
	}
}

func TestRecoveryPreservesBackupsWhenItCannotRemoveTheJournal(t *testing.T) {
	stacks, state := journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	crashMidApply(t, stacks, state)
	opDir, _ := readTxnJournal(t, state)
	journal := filepath.Join(opDir, txnJournalName)
	app, err := filepath.EvalSymlinks(filepath.Join(stacks, "app"))
	if err != nil {
		t.Fatal(err)
	}
	preserved := filepath.Join(opDir, "journal.saved")
	replaced := false
	setTxnFsync(t, func(f *os.File) error {
		if !replaced && f.Name() == app {
			if err := os.Rename(journal, preserved); err != nil {
				return err
			}
			if err := os.Mkdir(journal, 0o700); err != nil {
				return err
			}
			writeTestFile(t, filepath.Join(journal, "conflict"), "keep", 0o600)
			replaced = true
		}
		return nil
	})
	journalManager(stacks, state)
	if !replaced {
		t.Fatal("test did not exercise journal removal")
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if _, err := os.Stat(preserved); err != nil {
		t.Fatalf("journal discarded: %v", err)
	}
	backups, err := filepath.Glob(filepath.Join(opDir, "*.bak"))
	if err != nil || len(backups) == 0 {
		t.Fatalf("backups discarded: %v, %v", backups, err)
	}
}
