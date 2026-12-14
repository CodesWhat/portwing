// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// How recovery reads a stack file decides whether it may give up the journal,
// so an error it has no rule for is never read as "someone else's content".

func TestClassifyOpenError(t *testing.T) {
	for name, tc := range map[string]struct {
		err         error
		wantSum     string
		wantPresent bool
		wantErr     bool
	}{
		"absent":           {err: &fs.PathError{Op: "openat", Err: unix.ENOENT}},
		"link":             {err: &fs.PathError{Op: "openat", Err: unix.ELOOP}, wantSum: "other", wantPresent: true},
		"file as dir":      {err: &fs.PathError{Op: "openat", Err: unix.ENOTDIR}, wantSum: "other", wantPresent: true},
		"socket":           {err: &fs.PathError{Op: "openat", Err: unix.ENXIO}, wantSum: "other", wantPresent: true},
		"directory":        {err: &fs.PathError{Op: "openat", Err: unix.EISDIR}, wantSum: "other", wantPresent: true},
		"wrong type":       {err: errNotRegular, wantSum: "other", wantPresent: true},
		"out of memory":    {err: &fs.PathError{Op: "openat", Err: unix.ENOMEM}, wantErr: true},
		"io error":         {err: &fs.PathError{Op: "openat", Err: unix.EIO}, wantErr: true},
		"denied":           {err: &fs.PathError{Op: "openat", Err: unix.EACCES}, wantErr: true},
		"descriptors":      {err: &fs.PathError{Op: "openat", Err: unix.EMFILE}, wantErr: true},
		"interrupted":      {err: &fs.PathError{Op: "openat", Err: unix.EINTR}, wantErr: true},
		"no unknown guess": {err: errors.New("something else"), wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			sum, present, err := classifyOpenError(tc.err)
			if (err != nil) != tc.wantErr || sum != tc.wantSum || present != tc.wantPresent {
				t.Fatalf("classifyOpenError(%v) = %q, %v, %v", tc.err, sum, present, err)
			}
		})
	}
}

// failOpenOf makes the open of rel fail with err, and leaves every other open
// alone.
func failOpenOf(t *testing.T, rel string, err error) {
	t.Helper()
	orig := txnOpenPinned
	txnOpenPinned = func(pin *os.File, r string) (*os.File, error) {
		if r == rel {
			return nil, &fs.PathError{Op: "openat", Path: r, Err: err}
		}
		return orig(pin, r)
	}
	t.Cleanup(func() { txnOpenPinned = orig })
}

// An open that fails for a reason outside the known set must not retire the
// journal, or keep it as "someone else changed this": the stack's file could be
// the update's or the original. The journal stays pending and is retried.
func TestRecoveryLeavesTheJournalPendingOnAnUnexpectedInspectionError(t *testing.T) {
	for name, errno := range map[string]error{"ENOMEM": syscall.ENOMEM, "EIO": syscall.EIO, "EINTR": syscall.EINTR} {
		t.Run(name, func(t *testing.T) {
			stacks, state := crashApplied(t)
			revertCompose(t, stacks)
			orig := txnOpenPinned
			failOpenOf(t, "conf/keep.txt", errno)
			logs := captureWarnings(t)
			cm := journalManager(stacks, state)
			if ops := opDirs(t, state); len(ops) != 1 {
				t.Fatalf("op dirs = %v, want the journal pending", ops)
			}
			if ops := retainedOps(t, state); len(ops) != 0 {
				t.Fatalf("retained ops = %v, want none", ops)
			}
			// Nothing was restored or removed while the stack was unreadable.
			requireStackFile(t, stacks, "compose.yaml", "old compose\n")
			requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
			requireStackFile(t, stacks, "a/b/c.conf", "created\n")
			if got := strings.Count(logs.String(), "the journal stays pending"); got != 1 {
				t.Fatalf("logged %d pending lines, want once:\n%s", got, logs)
			}
			if strings.Contains(logs.String(), "nothing restored") || strings.Contains(logs.String(), "journal retired") {
				t.Fatalf("an unreadable stack was reported as settled:\n%s", logs)
			}
			canonical, err := filepath.EvalSymlinks(stacks)
			if err != nil {
				t.Fatal(err)
			}
			if err := cm.checkTxnPending(filepath.Join(canonical, "app")); err == nil {
				t.Fatal("the stack takes operations while its journal is pending")
			}
			// The next attempt, with the stack readable, settles it as a mix.
			txnOpenPinned = orig
			cm.RecoverComposeTxns()
			requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
			requireNoStackFile(t, stacks, "a/b/c.conf")
			if ops := opDirs(t, state); len(ops) != 0 {
				t.Fatalf("op dirs after the retry = %v", ops)
			}
		})
	}
}

// A file replaced by a directory or a FIFO is positively not the update's
// content, so that is "someone else changed this", not an unreadable stack.
func TestRecoveryReadsAWrongTypeOfFileAsChanged(t *testing.T) {
	for name, replace := range map[string]func(t *testing.T, path string){
		"directory": func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o750); err != nil {
				t.Fatal(err)
			}
		},
		"fifo": func(t *testing.T, path string) {
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"symlink": func(t *testing.T, path string) {
			if err := os.Symlink("compose.yaml", path); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			stacks, state := crashApplied(t)
			path := filepath.Join(stacks, "app", "conf", "keep.txt")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			replace(t, path)
			logs := captureWarnings(t)
			journalManager(stacks, state)
			requireKept(t, state, logs, "nothing restored", "conf/keep.txt")
		})
	}
}
