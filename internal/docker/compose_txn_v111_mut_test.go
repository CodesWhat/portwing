// SPDX-License-Identifier: MIT

package docker

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// These tests kill the mutation survivors of the v1.11 recovery code
// (displaced entries, kept copies, the recovery guard). They swap txn hooks, so
// none of them runs in parallel.

func v111Sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func v111Exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	return err == nil
}

func v111Read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- a test-owned path.
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func v111NoHardLinks(t *testing.T) {
	t.Helper()
	orig := txnLinkat
	txnLinkat = func(int, string, int, string, int) error { return unix.EPERM }
	t.Cleanup(func() { txnLinkat = orig })
}

func TestV111ParseDisplacedAcceptsTheLargestSuffix(t *testing.T) {
	// Nine digits is the longest suffix (len > 9 is refused), and 9 is a digit.
	if n, ok := parseDisplaced("op", displacedPrefix+"op-999999999"); !ok || n != 999999999 {
		t.Fatalf("parseDisplaced of nine digits = %d, %v", n, ok)
	}
	if n, ok := parseDisplaced("op", displacedPrefix+"op-9"); !ok || n != 9 {
		t.Fatalf("parseDisplaced of the digit 9 = %d, %v", n, ok)
	}
	if n, ok := parseDisplaced("op", displacedPrefix+"op-0"); !ok || n != 0 {
		t.Fatalf("parseDisplaced of the digit 0 = %d, %v", n, ok)
	}
}

func TestV111SameFileStateComparesKnownModes(t *testing.T) {
	a := fileState{present: true, sum: "s", mode: 0o644, modeKnown: true}
	if !sameFileState(a, a) {
		t.Fatal("the same state with the same mode differs")
	}
	if sameFileState(a, fileState{present: true, sum: "s", mode: 0o600, modeKnown: true}) {
		t.Fatal("states with different known modes are the same")
	}
	if !sameFileState(a, fileState{present: true, sum: "s", mode: 0o600}) {
		t.Fatal("a mode that isn't known still counted")
	}
	if sameFileState(a, fileState{present: true, sum: "t", mode: 0o644, modeKnown: true}) {
		t.Fatal("different content is the same state")
	}
}

func TestV111SyncCreatedParentsReachesTheFirstDirectory(t *testing.T) {
	gapsNoSync(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub", "deep"), 0o750); err != nil {
		t.Fatal(err)
	}
	t.Run("one directory", func(t *testing.T) {
		tx := &stackTxn{pin: gapsPinned(t, dir), dirs: []string{"sub"}}
		if err := tx.syncCreatedParents("elsewhere", "other"); err != nil {
			t.Fatal(err)
		}
		if !tx.parentsSynced["."] {
			t.Fatalf("parentsSynced = %v, want the parent of the first directory", tx.parentsSynced)
		}
	})
	t.Run("two directories", func(t *testing.T) {
		tx := &stackTxn{pin: gapsPinned(t, dir), dirs: []string{"sub", "sub/deep"}}
		if err := tx.syncCreatedParents("elsewhere", "other"); err != nil {
			t.Fatal(err)
		}
		if !tx.parentsSynced["."] || !tx.parentsSynced["sub"] {
			t.Fatalf("parentsSynced = %v, want both parents", tx.parentsSynced)
		}
	})
}

func TestV111RestoreBackupOverADirectoryFailsAndCleansUp(t *testing.T) {
	gapsNoSync(t)
	stacks, _ := journalFixture(t)
	app := filepath.Join(stacks, "app")
	opDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(opDir, "0000.bak"), []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(app, "target", "x"), 0o750); err != nil {
		t.Fatal(err)
	}
	change := stackChange{Rel: "target", Backup: "0000.bak", Restore: ".portwing-r1", Mode: 0o640}
	if err := restoreBackup(gapsPinned(t, app), opDir, change); err == nil {
		t.Fatal("a file was renamed over a directory without an error")
	}
	if v111Exists(t, filepath.Join(app, ".portwing-r1")) {
		t.Fatal("the restore temp file was left behind")
	}
}

func TestV111StatesReturnsTheErrorOfAnUnreadableBackup(t *testing.T) {
	t.Run("a backup that is gone", func(t *testing.T) {
		d, _, _ := covDisplacer(t, []stackChange{{Rel: "a", Hashed: true, Backup: "missing.bak"}}, 1)
		if _, err := d.statesOf("a"); err == nil {
			t.Fatal("statesOf swallowed the error of a missing backup")
		}
		if _, cached := d.known["a"]; cached {
			t.Fatal("failed states were cached")
		}
	})
	t.Run("readable states are cached", func(t *testing.T) {
		d, _, _ := covDisplacer(t, []stackChange{{Rel: "a", Hashed: true, Staged: "s", Applied: v111Sum("x")}}, 1)
		cs, err := d.statesOf("a")
		if err != nil {
			t.Fatal(err)
		}
		if len(cs.states) != 2 {
			t.Fatalf("states = %v", cs.states)
		}
		if _, cached := d.known["a"]; !cached {
			t.Fatal("good states were not cached")
		}
	})
}

func TestV111AsideSkipsATakenSlot(t *testing.T) {
	d, dir, _ := covDisplacer(t, []stackChange{{Rel: "a", Hashed: true}}, 1)
	covWrite(t, filepath.Join(dir, "a"), "live")
	covWrite(t, filepath.Join(dir, displacedName(d.opID, 0)), "earlier")
	ref, err := walkDir(d.pin, ".", false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.aside(ref, ".", 0, "a")
	if err != nil {
		t.Fatal(err)
	}
	if want := displacedName(d.opID, displacedStride); got != want {
		t.Fatalf("aside used %q, want the next slot %q", got, want)
	}
	if v111Read(t, filepath.Join(dir, got)) != "live" || v111Read(t, filepath.Join(dir, displacedName(d.opID, 0))) != "earlier" {
		t.Fatal("an entry was overwritten")
	}
	if v111Exists(t, filepath.Join(dir, "a")) {
		t.Fatal("the live entry was not moved")
	}
}

func TestV111PlaceWithoutHardLinks(t *testing.T) {
	v111NoHardLinks(t)
	t.Run("a rename that fails is reported", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, []stackChange{{Rel: "f", Hashed: true}}, 1)
		ref, err := walkDir(d.pin, ".", false)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.place(ref, ".portwing-missing", ref, ".", "f", 0); err == nil {
			t.Fatal("place reported success though the restore file is not there")
		}
		if v111Exists(t, filepath.Join(dir, "f")) {
			t.Fatal("a file appeared")
		}
	})
	t.Run("a rename that works replaces the entry and keeps it displaced", func(t *testing.T) {
		d, dir, _ := covDisplacer(t, []stackChange{{Rel: "f", Hashed: true}}, 1)
		covWrite(t, filepath.Join(dir, "f"), "live")
		covWrite(t, filepath.Join(dir, ".portwing-r"), "restored")
		ref, err := walkDir(d.pin, ".", false)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.place(ref, ".portwing-r", ref, ".", "f", 0); err != nil {
			t.Fatal(err)
		}
		if got := v111Read(t, filepath.Join(dir, "f")); got != "restored" {
			t.Fatalf("f = %q", got)
		}
		if got := v111Read(t, filepath.Join(dir, displacedName(d.opID, 0))); got != "live" {
			t.Fatalf("displaced entry = %q", got)
		}
	})
}

func TestV111UndisplaceWithoutHardLinks(t *testing.T) {
	v111NoHardLinks(t)
	t.Run("a name that has been taken is left alone", func(t *testing.T) {
		dir := t.TempDir()
		covWrite(t, filepath.Join(dir, "name"), "taken")
		covWrite(t, filepath.Join(dir, "dname"), "displaced")
		if err := undisplace(dirRef{fd: int(gapsPinned(t, dir).Fd())}, "dname", "name"); err != nil {
			t.Fatal(err)
		}
		if got := v111Read(t, filepath.Join(dir, "name")); got != "taken" {
			t.Fatalf("name = %q, the taken name was overwritten", got)
		}
		if got := v111Read(t, filepath.Join(dir, "dname")); got != "displaced" {
			t.Fatalf("dname = %q", got)
		}
	})
	t.Run("a free name gets the entry back", func(t *testing.T) {
		dir := t.TempDir()
		covWrite(t, filepath.Join(dir, "dname"), "displaced")
		if err := undisplace(dirRef{fd: int(gapsPinned(t, dir).Fd())}, "dname", "name"); err != nil {
			t.Fatal(err)
		}
		if got := v111Read(t, filepath.Join(dir, "name")); got != "displaced" {
			t.Fatalf("name = %q", got)
		}
		if v111Exists(t, filepath.Join(dir, "dname")) {
			t.Fatal("the displaced name is still there")
		}
	})
}

func TestV111RestoreStrandedLeavesAnIndexPastTheBackedChanges(t *testing.T) {
	d, dir, _ := covDisplacer(t, []stackChange{
		{Rel: "a", Backup: "a.bak", Restore: ".r0", Hashed: true},
		{Rel: "b", Backup: "b.bak", Restore: ".r1", Hashed: true},
	}, 1)
	covWrite(t, filepath.Join(dir, ".r1"), "restore temp")
	disp := displacedName(d.opID, 1)
	covWrite(t, filepath.Join(dir, disp), "not ours to put back")
	if !d.restoreStranded() {
		t.Fatal("restoreStranded failed")
	}
	if v111Exists(t, filepath.Join(dir, "b")) {
		t.Fatal("an entry of a change that was never backed was put back")
	}
	if !v111Exists(t, filepath.Join(dir, disp)) {
		t.Fatal("the entry was moved")
	}
}

func TestV111RestoreStrandedPutsBackTheNewestCopy(t *testing.T) {
	d, dir, _ := covDisplacer(t, []stackChange{{Rel: "a", Backup: "a.bak", Restore: ".r0", Hashed: true}}, 1)
	covWrite(t, filepath.Join(dir, ".r0"), "restore temp")
	oldest := displacedName(d.opID, 0)
	newest := displacedName(d.opID, displacedStride)
	covWrite(t, filepath.Join(dir, oldest), "first move")
	covWrite(t, filepath.Join(dir, newest), "second move")
	if !d.restoreStranded() {
		t.Fatal("restoreStranded failed")
	}
	if got := v111Read(t, filepath.Join(dir, "a")); got != "second move" {
		t.Fatalf("a = %q, want the newest copy", got)
	}
	if got := v111Read(t, filepath.Join(dir, oldest)); got != "first move" {
		t.Fatalf("the older copy = %q", got)
	}
}

func TestV111SettleOneLeavesAnIndexPastTheBackedChanges(t *testing.T) {
	d, dir, _ := covDisplacer(t, []stackChange{
		{Rel: "a", Hashed: true, Staged: "s", Applied: v111Sum("x")},
		{Rel: "a", Hashed: true, Staged: "s2", Applied: v111Sum("x")},
	}, 1)
	past := displacedName(d.opID, 1)
	covWrite(t, filepath.Join(dir, past), "x")
	if !d.settleOne(".", past) {
		t.Fatal("settleOne failed")
	}
	if !v111Exists(t, filepath.Join(dir, past)) {
		t.Fatal("an entry of a change that was never backed was settled")
	}
	// The same entry of a backed change is the one the undo made, and goes.
	first := displacedName(d.opID, 0)
	covWrite(t, filepath.Join(dir, first), "x")
	if !d.settleOne(".", first) {
		t.Fatal("settleOne failed")
	}
	if v111Exists(t, filepath.Join(dir, first)) {
		t.Fatal("an unchanged entry of a backed change stayed")
	}
}

func TestV111SettleOneNamesWhyAnEntryCouldNotBeCompared(t *testing.T) {
	d, dir, _ := covDisplacer(t, []stackChange{{Rel: "a"}}, 1)
	d.retainable = false
	logs := captureWarnings(t)
	disp := displacedName(d.opID, 0)
	covWrite(t, filepath.Join(dir, disp), "x")
	if !d.settleOne(".", disp) {
		t.Fatal("settleOne failed")
	}
	if !strings.Contains(logs.String(), "it could not be compared: the journal records no hash") {
		t.Fatalf("the warning does not say why: %s", logs)
	}
}

func TestV111KeepOrStayLogsTheReasonOnlyWhenThereIsOne(t *testing.T) {
	d, _, _ := covDisplacer(t, []stackChange{{Rel: "a", Hashed: true}}, 1)
	d.retainable = false
	logs := captureWarnings(t)
	if !d.keepOrStay("x", "a", 0, "kept", "stays no reason", "", false) {
		t.Fatal("keepOrStay failed")
	}
	if got := logs.String(); !strings.Contains(got, "stays no reason") || strings.Contains(got, "reason=") {
		t.Fatalf("a warning without a reason has one: %s", got)
	}
	logs.Reset()
	if !d.keepOrStay("x", "a", 0, "kept", "stays with reason", "because", false) {
		t.Fatal("keepOrStay failed")
	}
	if got := logs.String(); !strings.Contains(got, "reason=because") {
		t.Fatalf("a warning with a reason lost it: %s", got)
	}
}

func TestV111UnchangedCountsTheOriginalState(t *testing.T) {
	d, dir, opDir := covDisplacer(t, []stackChange{{Rel: "a", Hashed: true, Backup: "a.bak", Staged: "s", Applied: v111Sum("new"), Mode: 0o644}}, 1)
	covWrite(t, filepath.Join(opDir, "a.bak"), "orig")
	for _, tc := range []struct {
		content string
		want    bool
	}{{"orig", true}, {"new", true}, {"other", false}} {
		disp := displacedName(d.opID, 0)
		covWrite(t, filepath.Join(dir, disp), tc.content)
		got, _, err := d.unchanged("a", disp)
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Fatalf("unchanged(%q) = %v, want %v", tc.content, got, tc.want)
		}
	}
}

func TestV111KeepAsideAtTheBackupLimit(t *testing.T) {
	orig := txnMaxBackupFile
	t.Cleanup(func() { txnMaxBackupFile = orig })
	txnMaxBackupFile = 16
	d, dir, opDir := covDisplacer(t, []stackChange{{Rel: "a", Hashed: true}}, 1)

	exact := displacedName(d.opID, 0)
	covWrite(t, filepath.Join(dir, exact), strings.Repeat("e", 16))
	res, slot, err := d.keepAside(exact, "a", 0)
	if err != nil || res != keepMoved {
		t.Fatalf("a file of exactly the limit: res %v, err %v, want it kept", res, err)
	}
	if got := v111Read(t, filepath.Join(opDir, txnDisplacedKeepDir, slot)); got != strings.Repeat("e", 16) {
		t.Fatalf("kept copy = %q", got)
	}
	if v111Exists(t, filepath.Join(dir, exact)) {
		t.Fatal("the kept entry is still in the stack")
	}

	over := displacedName(d.opID, 1)
	covWrite(t, filepath.Join(dir, over), strings.Repeat("o", 17))
	res, _, err = d.keepAside(over, "a", 1)
	if err != nil || res != keepStays {
		t.Fatalf("a file over the limit: res %v, err %v, want it to stay", res, err)
	}
	if !v111Exists(t, filepath.Join(dir, over)) {
		t.Fatal("an entry over the limit left the stack")
	}
}

func TestV111KeepAsideReturnsAnOpenFailure(t *testing.T) {
	d, dir, _ := covDisplacer(t, []stackChange{{Rel: "a", Hashed: true}}, 1)
	disp := displacedName(d.opID, 0)
	covWrite(t, filepath.Join(dir, disp), "x")
	orig := txnOpenPinned
	txnOpenPinned = func(*os.File, string) (*os.File, error) { return nil, syscall.EIO }
	t.Cleanup(func() { txnOpenPinned = orig })
	res, _, err := d.keepAside(disp, "a", 0)
	if err == nil || res != keepStays {
		t.Fatalf("res %v, err %v, want keepStays and the open error", res, err)
	}
}

func TestV111WriteKeptCopyReportsAFailedRename(t *testing.T) {
	dir := t.TempDir()
	orig := txnRename
	t.Cleanup(func() { txnRename = orig })
	txnRename = func(string, string) error { return syscall.EIO }
	err := writeKeptCopy(dir, "0", strings.NewReader("abc"), 0o600, 3, v111Sum("abc"))
	if err == nil {
		t.Fatal("a failed rename was swallowed")
	}
	if v111Exists(t, filepath.Join(dir, "0"+txnDisplacedTmp)) || v111Exists(t, filepath.Join(dir, "0")) {
		t.Fatal("a failed copy left a file")
	}
	txnRename = orig
	if err := writeKeptCopy(dir, "0", strings.NewReader("abc"), 0o600, 3, v111Sum("abc")); err != nil {
		t.Fatal(err)
	}
	if got := v111Read(t, filepath.Join(dir, "0")); got != "abc" {
		t.Fatalf("copy = %q", got)
	}
}

func TestV111HasKeptCopiesNeedsAnEntry(t *testing.T) {
	d, _, opDir := covDisplacer(t, []stackChange{{Rel: "a", Hashed: true}}, 1)
	keep := filepath.Join(opDir, txnDisplacedKeepDir)
	if err := os.MkdirAll(keep, 0o700); err != nil {
		t.Fatal(err)
	}
	if has, err := d.hasKeptCopies(); err != nil || has {
		t.Fatalf("an empty directory: has %v, err %v", has, err)
	}
	covWrite(t, filepath.Join(keep, "0"), "x")
	if has, err := d.hasKeptCopies(); err != nil || !has {
		t.Fatalf("a directory with a copy: has %v, err %v", has, err)
	}
}

// The package-level durations are variable initializers, which a coverage
// profile has no statements for, so the mutation run reports them as not
// covered. This pins the values the agent ships with.
func TestV111RecoveryDefaults(t *testing.T) {
	if recoveryGuardTimeout != 30*time.Second {
		t.Fatalf("recoveryGuardTimeout = %v", recoveryGuardTimeout)
	}
	if recoveryLoadExpiry != 10*time.Minute {
		t.Fatalf("recoveryLoadExpiry = %v", recoveryLoadExpiry)
	}
	if txnRetainedLockWait != 10*time.Second {
		t.Fatalf("txnRetainedLockWait = %v", txnRetainedLockWait)
	}
	if txnRetainSyncTries != 3 {
		t.Fatalf("txnRetainSyncTries = %d", txnRetainSyncTries)
	}
}
