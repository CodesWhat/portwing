// SPDX-License-Identifier: MIT

package docker

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// These tests swap the txn hooks, so none of them runs in parallel. They cover
// the error and edge paths of the v1.11 displaced-entry, kept-copy and guard
// code that the scenario tests don't reach.

// covDisplacer is a displacer over a fresh stack directory, with a journal of
// changes (the first backed of them journaled).
func covDisplacer(t *testing.T, changes []stackChange, backed int) (*displacer, string, string) {
	t.Helper()
	dir := t.TempDir()
	opDir := filepath.Join(t.TempDir(), "0123456789abcdef")
	if err := os.MkdirAll(opDir, 0o700); err != nil {
		t.Fatal(err)
	}
	j := &txnJournal{Own: "app", Backed: backed, Changes: changes}
	d := newDisplacer(gapsPinned(t, dir), opDir, j)
	d.retainable = true
	return d, dir, opDir
}

func covWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// covReadOnlyDir makes dir unwritable until the test ends.
func covReadOnlyDir(t *testing.T, dir string) {
	t.Helper()
	gapsSkipAsRoot(t)
	if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // a test-owned directory, made read-only on purpose
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // restoring a test-owned directory so it can be cleaned up
}

func TestParseDisplacedRejectsANonDigitSuffix(t *testing.T) {
	for _, name := range []string{displacedName("op", 5) + "x", displacedPrefix + "op-", displacedPrefix + "op-1234567890", displacedPrefix + "other-5"} {
		if n, ok := parseDisplaced("op", name); ok {
			t.Fatalf("parseDisplaced(%q) = %d, true", name, n)
		}
	}
	if n, ok := parseDisplaced("op", displacedName("op", 7)); !ok || n != 7 {
		t.Fatalf("parseDisplaced of a good name = %d, %v", n, ok)
	}
}

func TestDisplacerStatesRefusesWhatItCantVerify(t *testing.T) {
	t.Run("a change with no recorded hash", func(t *testing.T) {
		d, _, _ := covDisplacer(t, []stackChange{{Rel: "a"}}, 1)
		if _, err := d.statesOf("a"); err == nil || !strings.Contains(err.Error(), "no hash") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a file the journal does not list", func(t *testing.T) {
		d, _, _ := covDisplacer(t, []stackChange{{Rel: "a", Hashed: true}}, 1)
		if _, err := d.statesOf("b"); err == nil || !strings.Contains(err.Error(), "does not list") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a backup that can't be read", func(t *testing.T) {
		d, _, _ := covDisplacer(t, []stackChange{{Rel: "a", Hashed: true, Backup: "0001.bak"}}, 1)
		if _, err := d.statesOf("a"); err == nil {
			t.Fatal("hashed a backup that isn't there")
		}
	})
}

func TestDisplacerAsideErrors(t *testing.T) {
	t.Run("a directory that can't be read", func(t *testing.T) {
		d, _, _ := covDisplacer(t, nil, 0)
		if _, err := d.aside(dirRef{fd: -1}, ".", 0, "x"); err == nil {
			t.Fatal("moved an entry aside below a bad descriptor")
		}
	})
	t.Run("every slot taken", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "x"), "x")
		for k := range displacedSlots {
			covWrite(t, filepath.Join(dir, displacedName(d.opID, 3+k*displacedStride)), "taken")
		}
		ref, err := walkDir(d.pin, ".", false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.aside(ref, ".", 3, "x"); err == nil || !strings.Contains(err.Error(), "displaced more than") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a rename that is refused", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "x"), "x")
		ref, err := walkDir(d.pin, ".", false)
		if err != nil {
			t.Fatal(err)
		}
		covReadOnlyDir(t, dir)
		if _, err := d.aside(ref, ".", 1, "x"); !errors.Is(err, unix.EACCES) {
			t.Fatalf("err = %v, want EACCES", err)
		}
	})
}

func TestDisplacerPlaceErrors(t *testing.T) {
	t.Run("a name that is taken and can't be moved aside", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "x"), "live")
		covWrite(t, filepath.Join(dir, "x.restore"), "restored")
		ref, err := walkDir(d.pin, ".", false)
		if err != nil {
			t.Fatal(err)
		}
		setLinkat(t, func(int, string, int, string, int) error { return unix.EEXIST })
		covReadOnlyDir(t, dir)
		if err := d.place(ref, "x.restore", ref, ".", "x", 1); !errors.Is(err, unix.EACCES) {
			t.Fatalf("err = %v, want EACCES", err)
		}
	})
	t.Run("a rename that fails after the move aside puts the entry back", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "x"), "live")
		ref, err := walkDir(d.pin, ".", false)
		if err != nil {
			t.Fatal(err)
		}
		setLinkat(t, func(int, string, int, string, int) error { return unix.EPERM })
		if err := d.place(ref, "gone.restore", ref, ".", "x", 1); !errors.Is(err, unix.ENOENT) {
			t.Fatalf("err = %v, want ENOENT", err)
		}
		if got := readText(t, filepath.Join(dir, "x")); got != "live" {
			t.Fatalf("x = %q, want the live file put back", got)
		}
	})
}

func TestUndisplaceWithoutHardLinks(t *testing.T) {
	setLinkat(t, func(int, string, int, string, int) error { return unix.EPERM })
	t.Run("a name that has been taken is left alone", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "x"), "taken")
		covWrite(t, filepath.Join(dir, "x.aside"), "aside")
		ref, _ := walkDir(d.pin, ".", false)
		if err := undisplace(ref, "x.aside", "x"); err != nil {
			t.Fatal(err)
		}
		if readText(t, filepath.Join(dir, "x")) != "taken" || readText(t, filepath.Join(dir, "x.aside")) != "aside" {
			t.Fatal("an entry was moved over a taken name")
		}
	})
	t.Run("a free name gets the entry by rename", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "x.aside"), "aside")
		ref, _ := walkDir(d.pin, ".", false)
		if err := undisplace(ref, "x.aside", "x"); err != nil {
			t.Fatal(err)
		}
		if got := readText(t, filepath.Join(dir, "x")); got != "aside" {
			t.Fatalf("x = %q", got)
		}
		if _, err := os.Lstat(filepath.Join(dir, "x.aside")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the aside entry is still there: %v", err)
		}
	})
}

func TestRestoreStrandedEdges(t *testing.T) {
	changes := []stackChange{{Rel: "conf/a.txt", Backup: "0001.bak", Restore: "conf/.restore-a", Hashed: true}}
	t.Run("displaced names of other changes and directories are skipped", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, changes, 1)
		covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, 9)), "x")                 // no such change
		covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, 0+displacedStride)), "x") // change 0, newest
		if !d.restoreStranded() {
			t.Fatal("restoreStranded failed")
		}
	})
	t.Run("a restore temp file that can't be checked leaves the journal pending", func(t *testing.T) {
		c := stackChange{Rel: "conf/a.txt", Backup: "0001.bak", Restore: "link/.restore-a", Hashed: true}
		d, dir, _ := covDisplacer(t, []stackChange{c}, 1)
		covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, 0)), "x")
		if err := os.Symlink("conf", filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
		logs := captureWarnings(t)
		if d.restoreStranded() {
			t.Fatal("restoreStranded reported success")
		}
		if !strings.Contains(logs.String(), "checking a compose restore temp file failed") {
			t.Fatalf("log:\n%s", logs)
		}
	})
	t.Run("an entry that can't be put back leaves the journal pending", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, changes, 1)
		covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, 0)), "x")
		covWrite(t, filepath.Join(dir, "conf", ".restore-a"), "tmp")
		setLinkat(t, func(int, string, int, string, int) error { return unix.EIO })
		logs := captureWarnings(t)
		if d.restoreStranded() {
			t.Fatal("restoreStranded reported success")
		}
		if !strings.Contains(logs.String(), "putting a displaced compose stack file back failed") {
			t.Fatalf("log:\n%s", logs)
		}
	})
}

func TestPutBackEdges(t *testing.T) {
	t.Run("a directory that can't be reached", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		if err := os.Symlink(".", filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
		if d.putBack("link", "d", "x") {
			t.Fatal("putBack went through a link")
		}
	})
	t.Run("a name that is already there stays", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "x"), "live")
		covWrite(t, filepath.Join(dir, "d"), "aside")
		if !d.putBack(".", "d", "x") {
			t.Fatal("putBack failed")
		}
		if readText(t, filepath.Join(dir, "x")) != "live" || readText(t, filepath.Join(dir, "d")) != "aside" {
			t.Fatal("putBack moved an entry over a live name")
		}
	})
	t.Run("a name that can't be checked", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "file"), "f")
		if d.putBack(".", "d", "file/x") {
			t.Fatal("putBack checked a name below a file")
		}
	})
}

func TestSettleEdges(t *testing.T) {
	t.Run("a directory that can't be listed", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		if err := os.Symlink(".", filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
		d.dirs["link"] = true
		logs := captureWarnings(t)
		if d.settle(false) {
			t.Fatal("settle reported success")
		}
		if !strings.Contains(logs.String(), "listing displaced compose stack files failed") {
			t.Fatalf("log:\n%s", logs)
		}
	})
	t.Run("a kept-copies directory that can't be read", func(t *testing.T) {
		d, _, opDir := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(opDir, txnDisplacedKeepDir), "not a directory")
		logs := captureWarnings(t)
		if d.settle(false) {
			t.Fatal("settle reported success")
		}
		if !strings.Contains(logs.String(), "looking for kept displaced compose stack files failed") {
			t.Fatalf("log:\n%s", logs)
		}
	})
}

func TestSettleOneEdges(t *testing.T) {
	changes := []stackChange{{Rel: "conf/a.txt", Backup: "0001.bak", Restore: "conf/.restore-a", Hashed: true, Applied: "ab"}}
	t.Run("a number past the journaled changes is not ours", func(t *testing.T) {
		d, _, _ := covDisplacer(t, changes, 1)
		if !d.settleOne("conf", displacedName(d.opID, 5)) {
			t.Fatal("settleOne refused a foreign name")
		}
	})
	t.Run("an entry that can't be compared is kept with the reason", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, []stackChange{{Rel: "conf/a.txt", Backup: "0001.bak", Restore: "conf/.restore-a"}}, 1)
		covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, 0)), "whatever")
		d.retainable = false
		logs := captureWarnings(t)
		if !d.settleOne("conf", displacedName(d.opID, 0)) {
			t.Fatal("settleOne failed")
		}
		if !strings.Contains(logs.String(), "could not be compared") {
			t.Fatalf("log:\n%s", logs)
		}
	})
}

func TestSettleOneFailsWhenTheUnchangedEntryCantBeRemoved(t *testing.T) {
	d, dir, opDir := covDisplacer(t, nil, 0)
	covWrite(t, filepath.Join(opDir, "0001.bak"), "old\n")
	sum, err := hashBackup(opDir, "0001.bak", nil)
	if err != nil {
		t.Fatal(err)
	}
	// No Backup on the change: the entry is a duplicate without a live-name check.
	d.j.Changes = []stackChange{{Rel: "conf/a.txt", Hashed: true, Applied: sum, Staged: "conf/.s"}}
	d.j.Backed = 1
	covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, 0)), "old\n")
	covWrite(t, filepath.Join(dir, "conf", "a.txt"), "live\n")
	covReadOnlyDir(t, filepath.Join(dir, "conf"))
	logs := captureWarnings(t)
	if d.settleOne("conf", displacedName(d.opID, 0)) {
		t.Fatal("settleOne reported success")
	}
	if !strings.Contains(logs.String(), "removing a displaced compose stack file failed") {
		t.Fatalf("log:\n%s", logs)
	}
}

func TestSettleOneFailsWhenTheLiveNameCantBeChecked(t *testing.T) {
	d, dir, opDir := covDisplacer(t, nil, 0)
	covWrite(t, filepath.Join(opDir, "0001.bak"), "old\n")
	sum, err := hashBackup(opDir, "0001.bak", nil)
	if err != nil {
		t.Fatal(err)
	}
	// A file name longer than the filesystem allows can't be checked for.
	long := strings.Repeat("a", 300)
	d.j.Changes = []stackChange{{Rel: "conf/" + long, Backup: "0001.bak", Restore: "conf/.r", Hashed: true, Applied: sum}}
	d.j.Backed = 1
	covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, 0)), "old\n")
	logs := captureWarnings(t)
	if d.settleOne("conf", displacedName(d.opID, 0)) {
		t.Fatal("settleOne reported success")
	}
	if !strings.Contains(logs.String(), "checking a compose stack file before removing its displaced copy failed") {
		t.Fatalf("log:\n%s", logs)
	}
}

func TestLiveNameEdges(t *testing.T) {
	d, dir, _ := covDisplacer(t, nil, 0)
	if live, err := d.liveName("nodir", "x"); live || err != nil {
		t.Fatalf("a missing directory: %v, %v", live, err)
	}
	if err := os.Symlink(".", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.liveName("link", "x"); err == nil {
		t.Fatal("liveName went through a link")
	}
	covWrite(t, filepath.Join(dir, "file"), "f")
	if _, err := d.liveName(".", "file/x"); err == nil {
		t.Fatal("liveName checked a name below a file")
	}
	if live, err := d.liveName(".", "file"); !live || err != nil {
		t.Fatalf("an existing file: %v, %v", live, err)
	}
}

func TestKeepAsideErrors(t *testing.T) {
	t.Run("an open that fails for another reason", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "f"), "x")
		orig := txnOpenPinned
		txnOpenPinned = func(*os.File, string) (*os.File, error) { return nil, syscall.EIO }
		t.Cleanup(func() { txnOpenPinned = orig })
		if res, _, err := d.keepAside("f", "f", 1); !errors.Is(err, syscall.EIO) || res != keepStays {
			t.Fatalf("res = %v, err = %v", res, err)
		}
	})
	t.Run("an entry that is already gone", func(t *testing.T) {
		d, _, _ := covDisplacer(t, nil, 0)
		if res, _, err := d.keepAside("nope", "f", 1); err != nil || res != keepGone {
			t.Fatalf("res = %v, err = %v", res, err)
		}
	})
	t.Run("a stat that fails", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "f"), "x")
		orig := txnFstat
		calls := 0
		txnFstat = func(f *os.File) (fs.FileInfo, error) {
			// The first call is the pinned open's own check.
			if calls++; calls > 1 {
				return nil, syscall.EIO
			}
			return orig(f)
		}
		t.Cleanup(func() { txnFstat = orig })
		if _, _, err := d.keepAside("f", "f", 1); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a read that fails", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "f"), "x")
		orig := txnHashRead
		txnHashRead = func(*os.File) io.Reader { return covErrReader{} }
		t.Cleanup(func() { txnHashRead = orig })
		if _, _, err := d.keepAside("f", "f", 1); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("an entry that grew past the limit while it was read", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "f"), "x")
		origMax, origRead := txnMaxBackupFile, txnHashRead
		txnMaxBackupFile = 16
		txnHashRead = func(*os.File) io.Reader { return strings.NewReader(strings.Repeat("y", 100)) }
		t.Cleanup(func() { txnMaxBackupFile, txnHashRead = origMax, origRead })
		if res, _, err := d.keepAside("f", "f", 1); err != nil || res != keepStays {
			t.Fatalf("res = %v, err = %v", res, err)
		}
	})
	t.Run("a directory for the copies that can't be made", func(t *testing.T) {
		d, dir, opDir := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "f"), "x")
		covWrite(t, filepath.Join(opDir, txnDisplacedKeepDir), "a file")
		if res, _, err := d.keepAside("f", "f", 1); err == nil || res != keepStays {
			t.Fatalf("res = %v, err = %v", res, err)
		}
	})
	t.Run("a slot that can't be read", func(t *testing.T) {
		d, dir, opDir := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "f"), "x")
		if err := os.MkdirAll(filepath.Join(opDir, txnDisplacedKeepDir, "1"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, _, err := d.keepAside("f", "f", 1); err == nil || !strings.Contains(err.Error(), "reading the kept copy") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a sidecar that can't be written", func(t *testing.T) {
		d, dir, opDir := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "f"), "x")
		if err := os.MkdirAll(filepath.Join(opDir, txnDisplacedKeepDir, "1"+txnDisplacedSidecar, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, _, err := d.keepAside("f", "f", 1); err == nil || !strings.Contains(err.Error(), "recording a kept copy") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("an entry that can't be unlinked after its copy was kept", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "sub", "f"), "x")
		covReadOnlyDir(t, filepath.Join(dir, "sub"))
		if res, _, err := d.keepAside("sub/f", "f", 1); err == nil || res != keepStays || !strings.Contains(err.Error(), "removing the displaced entry") {
			t.Fatalf("res = %v, err = %v", res, err)
		}
	})
	t.Run("a directory sync that fails only warns", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(dir, "sub", "f"), "x")
		setTxnFsync(t, func(f *os.File) error {
			if strings.HasPrefix(f.Name(), dir) {
				return syscall.EIO
			}
			return nil
		})
		logs := captureWarnings(t)
		res, slot, err := d.keepAside("sub/f", "f", 1)
		if err != nil || res != keepMoved || slot != "1" {
			t.Fatalf("res = %v, slot = %q, err = %v", res, slot, err)
		}
		if !strings.Contains(logs.String(), "syncing a compose stack directory after a displaced copy was moved out failed") {
			t.Fatalf("log:\n%s", logs)
		}
	})
}

type covErrReader struct{}

func (covErrReader) Read([]byte) (int, error) { return 0, syscall.EIO }

func TestKeepSlotEdges(t *testing.T) {
	t.Run("a directory that can't be looked at", func(t *testing.T) {
		d, _, opDir := covDisplacer(t, nil, 0)
		covWrite(t, filepath.Join(opDir, "file"), "f")
		if _, _, err := d.keepSlot(filepath.Join(opDir, "file"), 1, "sum", 0o600); err == nil {
			t.Fatal("keepSlot looked below a file")
		}
	})
	t.Run("every slot holds other bytes", func(t *testing.T) {
		d, _, opDir := covDisplacer(t, nil, 0)
		dir := filepath.Join(opDir, txnDisplacedKeepDir)
		for k := range displacedSlots {
			covWrite(t, filepath.Join(dir, keepSlotName(2, k)), "other")
		}
		if _, _, err := d.keepSlot(dir, 2, "sum", 0o600); err == nil || !strings.Contains(err.Error(), "different copies") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("same bytes reuse a slot only with the same mode", func(t *testing.T) {
		d, _, opDir := covDisplacer(t, nil, 0)
		dir := filepath.Join(opDir, txnDisplacedKeepDir)
		covWrite(t, filepath.Join(dir, keepSlotName(3, 0)), "same\n")
		sum := sha256.Sum256([]byte("same\n"))
		hexSum := hex.EncodeToString(sum[:])
		slot, found, err := d.keepSlot(dir, 3, hexSum, 0o600)
		if err != nil || !found || slot != keepSlotName(3, 0) {
			t.Fatalf("same mode: slot %q found %v err %v", slot, found, err)
		}
		// A copy kept with other permission bits is a different entry: its
		// sidecar must not be rewritten to the new mode.
		slot, found, err = d.keepSlot(dir, 3, hexSum, 0o640)
		if err != nil || found || slot != keepSlotName(3, 1) {
			t.Fatalf("other mode: slot %q found %v err %v", slot, found, err)
		}
	})
}

func TestWriteKeptCopyErrors(t *testing.T) {
	sum := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	t.Run("a directory that is not there", func(t *testing.T) {
		if err := writeKeptCopy(filepath.Join(t.TempDir(), "nope"), "1", strings.NewReader(""), 0o600, 0, sum); err == nil {
			t.Fatal("wrote into a missing directory")
		}
	})
	t.Run("bytes that changed while they were copied", func(t *testing.T) {
		dir := t.TempDir()
		err := writeKeptCopy(dir, "1", strings.NewReader("changed"), 0o600, 7, sum)
		if err == nil || !strings.Contains(err.Error(), "changed while") {
			t.Fatalf("err = %v", err)
		}
		if _, serr := os.Lstat(filepath.Join(dir, "1"+txnDisplacedTmp)); !errors.Is(serr, fs.ErrNotExist) {
			t.Fatalf("the temp file stayed: %v", serr)
		}
	})
	t.Run("a sync that fails", func(t *testing.T) {
		setTxnFsync(t, func(*os.File) error { return syscall.EIO })
		if err := writeKeptCopy(t.TempDir(), "1", strings.NewReader(""), 0o600, 0, sum); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a rename that fails", func(t *testing.T) {
		setTxnRename(t, func(string, string) error { return syscall.EIO })
		if err := writeKeptCopy(t.TempDir(), "1", strings.NewReader(""), 0o600, 0, sum); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestComposeLoaderErrorSpeaksForItsRefusal(t *testing.T) {
	e := &composeLoaderError{refusal: &composeInputError{msg: "refusing compose input: x"}, cause: errors.New("boom")}
	if e.Error() != "refusing compose input: x" {
		t.Fatalf("Error() = %q", e.Error())
	}
}

func TestOrderApplyReportsAFailedSync(t *testing.T) {
	stacks, _ := journalFixture(t)
	app := filepath.Join(stacks, "app")
	newTxn := func(created ...string) *stackTxn {
		return &stackTxn{pin: gapsPinned(t, app), opDir: "op", hasApplied: true, appliedDir: "conf", dirs: created}
	}
	failFrom := func(n int) {
		calls := 0
		setTxnFsync(t, func(*os.File) error {
			calls++
			if calls >= n {
				return syscall.EIO
			}
			return nil
		})
	}
	t.Run("the directory the update moves on from", func(t *testing.T) {
		failFrom(1)
		if err := newTxn().orderApply("other.txt"); err == nil || !strings.Contains(err.Error(), "syncing the stack") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("the parent of a directory the update made", func(t *testing.T) {
		failFrom(2)
		if err := os.MkdirAll(filepath.Join(app, "conf", "made"), 0o750); err != nil {
			t.Fatal(err)
		}
		txn := newTxn("conf/made/deep")
		if err := txn.orderApply("other.txt"); err == nil || !strings.Contains(err.Error(), "syncing the stack") {
			t.Fatalf("err = %v", err)
		}
		if txn.parentsSynced["conf/made"] {
			t.Fatal("recorded a parent whose sync failed")
		}
	})
	t.Run("a replace and an unlink stop at it", func(t *testing.T) {
		failFrom(1)
		if err := newTxn().replace(stackChange{Rel: "other.txt", Staged: "s"}); err == nil {
			t.Fatal("replace went on after a failed sync")
		}
		if err := newTxn().unlink(stackChange{Rel: "other.txt"}); err == nil {
			t.Fatal("unlink went on after a failed sync")
		}
	})
}

func TestRetainKeptRefusesAnOverlappingDirectory(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	// The stacks directory taken to be the state directory's parent contains
	// the retained directory.
	retained, _ := cm.retainedDir()
	cm.stacksDir = filepath.Dir(retained)
	if _, err := cm.retainKept(filepath.Join(state, "op")); err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("err = %v", err)
	}
}

func TestLiveRollbackThatCantRetainAKeptCopyStaysPending(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(stacks, "app")
	workloadSaves(t, app, map[string]string{"compose.yaml": "workload save\n"})
	opDir := txn.opDir
	// Retaining is checked against the stacks directory when the rollback gets there.
	retained, _ := cm.retainedDir()
	cm.stacksDir = filepath.Dir(retained)
	logs := captureWarnings(t)

	txn.rollback()

	if !strings.Contains(logs.String(), "kept a displaced file but its directory could not be moved aside") {
		t.Fatalf("log:\n%s", logs)
	}
	if _, err := os.Stat(filepath.Join(opDir, txnJournalName)); err != nil {
		t.Fatalf("the journal did not stay for recovery: %v", err)
	}
	requireKeptCopies(t, state, map[string]string{}) // nothing was retained
}

func TestGuardInterruptedFailsClosedBeforeLoading(t *testing.T) {
	t.Run("a stack name that escapes the stacks directory", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		if err := cm.guardInterrupted("../escape", nil); err == nil {
			t.Fatal("the guard accepted a path outside the stacks directory")
		}
	})
	t.Run("a sandbox scratch directory that can't be made", func(t *testing.T) {
		// The scratch root is under the temp directory, so a stacks directory
		// that contains it is refused.
		cm := journalManager(os.TempDir(), "")
		cm.sandbox.info.Active = true
		if err := cm.guardInterrupted("app", nil); err == nil {
			t.Fatal("the guard went on without a scratch directory")
		}
	})
	t.Run("a load that is still running", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		cm.recoveryLoads.Store("app", &recoveryLoad{started: time.Now()})
		err := cm.guardInterrupted("app", nil)
		if err == nil || !strings.Contains(err.Error(), "still running") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestRestoreTempGoneAndUnchangedReportWhatTheyCantRead(t *testing.T) {
	t.Run("a restore temp directory that is gone", func(t *testing.T) {
		d, _, _ := covDisplacer(t, nil, 0)
		if gone, err := d.restoreTempGone(stackChange{Restore: "nodir/.r"}); !gone || err != nil {
			t.Fatalf("gone = %v, err = %v", gone, err)
		}
	})
	t.Run("a restore temp name no filesystem takes", func(t *testing.T) {
		d, _, _ := covDisplacer(t, nil, 0)
		_, err := d.restoreTempGone(stackChange{Restore: strings.Repeat("r", 300)})
		if !errors.Is(err, unix.ENAMETOOLONG) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a displaced entry that can't be inspected", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, []stackChange{{Rel: "a", Hashed: true}}, 1)
		covWrite(t, filepath.Join(dir, "d"), "x")
		orig := txnOpenPinned
		txnOpenPinned = func(*os.File, string) (*os.File, error) { return nil, syscall.EIO }
		t.Cleanup(func() { txnOpenPinned = orig })
		if _, _, err := d.unchanged("a", "d"); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v", err)
		}
	})
}
