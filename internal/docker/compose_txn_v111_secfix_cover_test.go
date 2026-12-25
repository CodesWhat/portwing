// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// These tests swap the txn hooks, so none of them runs in parallel. They cover
// the remaining changed lines of the v1.11 security fixes: the pinned inspect
// read errors, the displaced-entry races, the descriptor identity helpers and
// the retained-operation prune and stack reads.

func setRenameNoReplace(t *testing.T, fn func(int, string, int, string) error) {
	t.Helper()
	orig := txnRenameNoReplace
	txnRenameNoReplace = fn
	t.Cleanup(func() { txnRenameNoReplace = orig })
}

func setPutBackRename(t *testing.T, fn func(int, string, string) error) {
	t.Helper()
	orig := txnPutBackRename
	txnPutBackRename = fn
	t.Cleanup(func() { txnPutBackRename = orig })
}

func TestInspectPinnedFileIDReadErrors(t *testing.T) {
	t.Run("a read that fails", func(t *testing.T) {
		dir := t.TempDir()
		covWrite(t, filepath.Join(dir, "f"), "x")
		orig := txnHashRead
		txnHashRead = func(*os.File) io.Reader { return covErrReader{} }
		t.Cleanup(func() { txnHashRead = orig })
		st, id, err := inspectPinnedFileID(gapsPinned(t, dir), "f", nil)
		if !errors.Is(err, syscall.EIO) || st.present || id != (fileID{}) {
			t.Fatalf("state = %+v, id = %+v, err = %v", st, id, err)
		}
	})
	t.Run("a file that grew past the limit while it was read is other", func(t *testing.T) {
		dir := t.TempDir()
		covWrite(t, filepath.Join(dir, "f"), "x")
		origMax, origRead := txnMaxBackupFile, txnHashRead
		txnMaxBackupFile = 16
		txnHashRead = func(*os.File) io.Reader { return strings.NewReader(strings.Repeat("y", 100)) }
		t.Cleanup(func() { txnMaxBackupFile, txnHashRead = origMax, origRead })
		st, id, err := inspectPinnedFileID(gapsPinned(t, dir), "f", nil)
		if err != nil || !st.present || st.sum != "other" || id == (fileID{}) {
			t.Fatalf("state = %+v, id = %+v, err = %v", st, id, err)
		}
	})
}

func TestFileIDOfFdRefusesABadDescriptor(t *testing.T) {
	if id, err := fileIDOfFd(-1); !errors.Is(err, unix.EBADF) || id != (fileID{}) {
		t.Fatalf("id = %+v, err = %v", id, err)
	}
}

func TestUnlinkInspectedReportsAMissingParentAndAMissingName(t *testing.T) {
	dir := t.TempDir()
	covWrite(t, filepath.Join(dir, "f"), "x")
	pin := gapsPinned(t, dir)
	if swapped, err := unlinkInspected(pin, "nodir/f", fileID{}); !errors.Is(err, unix.ENOENT) || swapped {
		t.Fatalf("swapped = %v, err = %v, want ENOENT", swapped, err)
	}
	if swapped, err := unlinkInspected(pin, "gone", fileID{}); !errors.Is(err, unix.ENOENT) || swapped {
		t.Fatalf("swapped = %v, err = %v, want ENOENT", swapped, err)
	}
	if v111Read(t, filepath.Join(dir, "f")) != "x" {
		t.Fatal("an unrelated file changed")
	}
}

func TestDisplacerPlaceMovesAsideAgainWhenTheNameIsRetaken(t *testing.T) {
	d, dir, _ := covDisplacer(t, nil, 0)
	covWrite(t, filepath.Join(dir, "x"), "live")
	covWrite(t, filepath.Join(dir, "x.restore"), "restored")
	ref, err := walkDir(d.pin, ".", false)
	if err != nil {
		t.Fatal(err)
	}
	setLinkat(t, func(int, string, int, string, int) error { return unix.EPERM })
	orig := txnRenameNoReplace
	calls := 0
	setRenameNoReplace(t, func(fromfd int, from string, tofd int, to string) error {
		if from != "x.restore" {
			// The move aside of the live name.
			return orig(fromfd, from, tofd, to)
		}
		if calls++; calls == 1 {
			// A workload creates the name after it was moved aside.
			covWrite(t, filepath.Join(dir, "x"), "workload")
			return unix.EEXIST
		}
		return orig(fromfd, from, tofd, to)
	})
	if err := d.place(ref, "x.restore", ref, ".", "x", 1); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("restore attempts = %d, want 2", calls)
	}
	if got := readText(t, filepath.Join(dir, "x")); got != "restored" {
		t.Fatalf("x = %q, want the restored file", got)
	}
}

func TestUndisplaceReportsWhatItCantCheckOrMove(t *testing.T) {
	t.Run("a link whose name vanished before the check", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "x.aside"), "aside")
		ref, _ := walkDir(d.pin, ".", false)
		setLinkat(t, func(olddirfd int, oldpath string, newdirfd int, newpath string, flags int) error {
			if err := unix.Linkat(olddirfd, oldpath, newdirfd, newpath, flags); err != nil {
				return err
			}
			return unix.Unlinkat(newdirfd, newpath, 0)
		})
		if err := undisplace(ref, "x.aside", "x"); !errors.Is(err, unix.ENOENT) {
			t.Fatalf("err = %v, want ENOENT", err)
		}
	})
	t.Run("a rename that fails for a reason other than a taken name", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "x.aside"), "aside")
		ref, _ := walkDir(d.pin, ".", false)
		setLinkat(t, func(int, string, int, string, int) error { return unix.EPERM })
		setPutBackRename(t, func(int, string, string) error { return unix.EIO })
		if err := undisplace(ref, "x.aside", "x"); !errors.Is(err, unix.EIO) {
			t.Fatalf("err = %v, want EIO", err)
		}
		if readText(t, filepath.Join(dir, "x.aside")) != "aside" {
			t.Fatal("the displaced entry moved")
		}
	})
}

func TestLoadKeptReportsAnUnreadableDirectory(t *testing.T) {
	d, _, opDir := covDisplacer(t, nil, 0)
	if err := d.loadKept(filepath.Join(opDir, "missing")); err == nil || !strings.Contains(err.Error(), "counting the kept copies") {
		t.Fatalf("err = %v", err)
	}
	if d.keptLoaded {
		t.Fatal("a failed count was recorded as loaded")
	}
}

func TestKeepAsideReportsAnUncountableKeptDirectory(t *testing.T) {
	gapsSkipAsRoot(t)
	d, dir, opDir := covDisplacer(t, nil, 0)
	covWrite(t, filepath.Join(dir, "f"), "x")
	keep := filepath.Join(opDir, txnDisplacedKeepDir)
	if err := os.MkdirAll(keep, 0o700); err != nil {
		t.Fatal(err)
	}
	// Searchable and writable but not readable: the slot lookups by name work,
	// listing the copies already kept does not.
	if err := os.Chmod(keep, 0o300); err != nil { //nolint:gosec // a test-owned directory, made unreadable on purpose
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(keep, 0o700) }) //nolint:gosec // restoring a test-owned directory so it can be cleaned up
	if res, _, err := d.keepAside("f", "f", 1); err == nil || res != keepStays {
		t.Fatalf("res = %v, err = %v", res, err)
	}
	if v111Read(t, filepath.Join(dir, "f")) != "x" {
		t.Fatal("the entry changed")
	}
}

func TestRetainedStackIgnoresAJournalThatIsNotAPlainFile(t *testing.T) {
	retained := t.TempDir()
	if err := os.MkdirAll(filepath.Join(retained, "op", txnJournalName), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, refused := retainedStack(retained, "op"); got != "" || refused {
		t.Fatalf("retainedStack = %q, want none", got)
	}
}

func TestPruneRetainedKeepsAnOperationItCouldNotRename(t *testing.T) {
	_, state := journalFixture(t)
	for _, name := range []string{"00000000000000a1", "00000000000000a2", "00000000000000a3"} {
		seedRetained(t, state, name, uint64(name[len(name)-1]-'0'), 10)
	}
	setInt(t, &txnMaxRetained, 1)
	orig := txnRename
	txnRename = func(string, string) error { return unix.EIO }
	t.Cleanup(func() { txnRename = orig })
	pruneRetained(filepath.Join(state, txnRetainedDirName), "")
	if got := len(retainedOps(t, state)); got != 3 {
		t.Fatalf("%d operations left, want all 3 after the failed removals", got)
	}
}

// A displaced name whose index belongs to a change in another directory is not
// that directory's to put back or settle.
func TestDisplacedNameOfAnotherDirectorysChangeIsLeftAlone(t *testing.T) {
	changes := []stackChange{
		{Rel: "conf/a.txt", Backup: "0001.bak", Restore: "conf/.restore-a", Hashed: true},
		{Rel: "other/b.txt", Backup: "0002.bak", Restore: "other/.restore-b", Hashed: true},
	}
	t.Run("restoreStranded skips it", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, changes, 2)
		name := displacedName(d.opID, 1)
		covWrite(t, filepath.Join(dir, "conf", name), "x")
		if !d.restoreStranded() {
			t.Fatal("restoreStranded failed")
		}
		if readText(t, filepath.Join(dir, "conf", name)) != "x" {
			t.Fatal("the entry was moved")
		}
		if v111Exists(t, filepath.Join(dir, "other", "b.txt")) || v111Exists(t, filepath.Join(dir, "conf", "b.txt")) {
			t.Fatal("an entry was put back under another change's name")
		}
	})
	t.Run("settleOne skips it", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, changes, 2)
		name := displacedName(d.opID, 1)
		covWrite(t, filepath.Join(dir, "conf", name), "x")
		if !d.settleOne("conf", name) {
			t.Fatal("settleOne reported failure")
		}
		if readText(t, filepath.Join(dir, "conf", name)) != "x" {
			t.Fatal("the entry was removed")
		}
	})
}
