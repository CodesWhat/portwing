// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestCheckBackupSizePropagatesStatError(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "backup")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	size := int64(0)
	if err := checkBackupSize(f, f.Name(), &size); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("checkBackupSize error = %v, want fs.ErrClosed", err)
	}
}

func TestStageNamedFileDescriptorFailures(t *testing.T) {
	for _, step := range []string{"dup", "stat"} {
		t.Run(step, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = root.Close() }()
			dup, stat := dupStaged, txnFstat
			t.Cleanup(func() { dupStaged, txnFstat = dup, stat })
			fault := errors.New("descriptor failure")
			if step == "dup" {
				dupStaged = func(*os.File) (*os.File, error) { return nil, fault }
			} else {
				txnFstat = func(*os.File) (fs.FileInfo, error) { return nil, fault }
			}
			if _, err := stageNamedFile(root, "stage", []byte("data"), 0600); !errors.Is(err, fault) {
				t.Fatalf("stage error = %v", err)
			}
			if _, err := root.Lstat("stage"); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("stage still present: %v", err)
			}
		})
	}
}

func TestClearEnvReportsInaccessibleStack(t *testing.T) {
	gapsSkipAsRoot(t)
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	dir := filepath.Join(stacks, "app")
	original, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, original.Mode().Perm()); err != nil {
			t.Error(err)
		}
	})

	var txn stackTxn
	defer txn.rollback()
	err = cm.updateStackTxn(ComposeRequest{StackName: "app", ClearEnvFile: true}, &txn)
	var pathErr *os.PathError
	if !errors.Is(err, fs.ErrPermission) || !errors.As(err, &pathErr) || pathErr.Path != "app/.env.drydock" {
		t.Fatalf("clear env error = %v, want permission error looking up app/.env.drydock", err)
	}
}

func TestClearEnvUnlinkFailureRollsBack(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	var txn stackTxn
	path := filepath.Join(stacks, "app", ".env.drydock")
	setTxnStep(t, func(step, _ string) {
		if step == "armed" {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
	})
	err := cm.updateStackTxn(ComposeRequest{StackName: "app", ClearEnvFile: true}, &txn)
	txn.rollback()
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unlink error = %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "OLD=1\n" {
		t.Fatalf("restored env = %q, %v", data, err)
	}
}

func TestRetainedMarkerDescriptorFailures(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, txnRetainedMarkerName), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	stat := txnFstat
	t.Cleanup(func() { txnFstat = stat })
	for _, step := range []string{"stat", "read"} {
		txnFstat = func(f *os.File) (fs.FileInfo, error) {
			info, err := stat(f)
			if step == "stat" {
				return nil, fs.ErrClosed
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			return info, err
		}
		if _, exists, err := loadRetainedMarker(dir); !exists || !errors.Is(err, fs.ErrClosed) {
			t.Fatalf("%s: exists=%v err=%v", step, exists, err)
		}
	}
}

func TestRecoveryRejectsClosedDescriptors(t *testing.T) {
	f, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	d := newDisplacer(f, "00000000000000a1", &txnJournal{})
	if _, _, err := d.readDisplaced(f); err == nil {
		t.Error("accepted failed directory read")
	}
	if _, err := lockRetainedFile(f, 0); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("retention lock error = %v", err)
	}
}
