// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// swapRemoveAll replaces the tree removal for the test.
func swapRemoveAll(t *testing.T, fn func(string) error) {
	t.Helper()
	orig := txnRemoveAll
	txnRemoveAll = fn
	t.Cleanup(func() { txnRemoveAll = orig })
}

// Pruning renames the directory to a name that is not an operation's before it
// removes anything, so a crash part-way through the removal leaves nothing
// op-named without its marker (which would sit outside both bounds for good),
// and the next startup finishes it.
func TestPruningCrashLeavesNothingUnmarkedAndStartupFinishesIt(t *testing.T) {
	stacks, state := journalFixture(t)
	for i := range 3 {
		seedRetained(t, state, fmt.Sprintf("00000000000000a%d", i+1), uint64(i+1), 10)
	}
	setInt(t, &txnMaxRetained, 2)
	retained := filepath.Join(state, txnRetainedDirName)
	crashed := false
	swapRemoveAll(t, func(path string) error {
		if crashed {
			return os.RemoveAll(path)
		}
		crashed = true
		// The worst order: the marker goes first, then the process dies.
		_ = os.Remove(filepath.Join(path, txnRetainedMarkerName))
		return errors.New("killed")
	})
	pruneRetained(retained, "")
	if !crashed {
		t.Fatal("nothing was pruned")
	}
	for _, name := range retainedOps(t, state) {
		if !txnOpNameRe.MatchString(name) {
			continue
		}
		if _, ok := readRetainedMarker(filepath.Join(retained, name)); !ok {
			t.Fatalf("%s is op-named and has no marker: a startup would skip it for good", name)
		}
	}
	left := filepath.Join(retained, txnPruningPrefix+"00000000000000a1")
	if _, err := os.Stat(filepath.Join(left, "0001.bak")); err != nil {
		t.Fatalf("the half-removed directory is not where the next run looks: %v", err)
	}
	swapRemoveAll(t, os.RemoveAll)
	journalManager(stacks, state)
	got := retainedOps(t, state)
	if len(got) != 2 || got[0] != "00000000000000a2" || got[1] != "00000000000000a3" {
		t.Fatalf("retained = %v, want a2 and a3 only", got)
	}
}

// Only a plain directory with the pruning name is swept: a file, a link and a
// name that is not an operation's are left alone.
func TestSweepPrunedOnlyTouchesItsOwnDirectories(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	if err := os.MkdirAll(retained, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	keepFile := filepath.Join(outside, "keep")
	if err := os.WriteFile(keepFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(retained, txnPruningPrefix+"00000000000000a1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(retained, txnPruningPrefix+"00000000000000a2")
	link := filepath.Join(retained, txnPruningPrefix+"00000000000000a3")
	other := filepath.Join(retained, txnPruningPrefix+"not-an-op")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	sweepPruned(retained)
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("the pruning directory survived: %v", err)
	}
	for _, p := range []string{file, link, other, keepFile} {
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("%s was touched: %v", p, err)
		}
	}
}

// A retained.json that can't be read or isn't valid on an op-named directory
// fails the retention instead of being skipped, which would hand its sequence
// to the new one. The journal stays pending, logged once, and a directory with
// no marker file at all is still not counted.
func TestRetentionFailsOnAnUnreadableMarker(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, marker string){
		"not json": func(t *testing.T, marker string) {
			if err := os.WriteFile(marker, []byte("nope"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a directory": func(t *testing.T, marker string) {
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(marker, 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"a link": func(t *testing.T, marker string) {
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(t.TempDir(), "elsewhere"), marker); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			stacks, state := crashApplied(t)
			writeStackFile(t, stacks, "conf/keep.txt", "someone else\n")
			dir := seedRetained(t, state, "00000000000000a1", 7, 1)
			damage(t, filepath.Join(dir, txnRetainedMarkerName))
			logs := captureWarnings(t)
			journalManager(stacks, state)
			if ops := opDirs(t, state); len(ops) != 1 {
				t.Fatalf("op dirs = %v, want the journal pending", ops)
			}
			if got := retainedOps(t, state); len(got) != 1 || got[0] != "00000000000000a1" {
				t.Fatalf("retained = %v, want only the damaged one", got)
			}
			if got := strings.Count(logs.String(), "stays pending"); got != 1 {
				t.Fatalf("logged %d pending lines, want once:\n%s", got, logs)
			}
		})
	}
	t.Run("no marker file is not ours", func(t *testing.T) {
		stacks, state := crashApplied(t)
		writeStackFile(t, stacks, "conf/keep.txt", "someone else\n")
		dir := seedRetained(t, state, "00000000000000a1", 7, 1)
		if err := os.Remove(filepath.Join(dir, txnRetainedMarkerName)); err != nil {
			t.Fatal(err)
		}
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireRetired(t, state, logs, "nothing restored")
		if got := retainedOps(t, state); len(got) != 2 {
			t.Fatalf("retained = %v, want the unmarked one and the new one", got)
		}
	})
}

// Equal sequences are ordered by the time they were retained, then by name, so
// the newer retain time is the one kept whatever the random names say.
func TestRetainedTieBreaksByRetainTimeThenName(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	for name, at := range map[string]string{
		"00000000000000c3": "not a time",
		"00000000000000b2": "2026-01-01T00:00:00Z",
		"00000000000000a1": "2026-02-01T00:00:00Z", // the newest, with the smallest name
		"00000000000000a0": "2026-02-01T00:00:00Z", // the same time: the name decides
	} {
		dir := seedRetained(t, state, name, 5, 1)
		marker := fmt.Sprintf(`{"version":1,"seq":5,"at":%q}`, at)
		if err := os.WriteFile(filepath.Join(dir, txnRetainedMarkerName), []byte(marker), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ops, err := listRetained(retained)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range ops {
		got = append(got, o.name)
	}
	want := []string{"00000000000000c3", "00000000000000b2", "00000000000000a0", "00000000000000a1"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", got, want)
	}
	setInt(t, &txnMaxRetained, 1)
	pruneRetained(retained, "")
	if got := retainedOps(t, state); len(got) != 1 || got[0] != "00000000000000a1" {
		t.Fatalf("retained = %v, want the newest only", got)
	}
}

// Startup with nothing journaled doesn't wait for another process's lock: it
// tries it once and skips the reconcile.
func TestStartupDoesNotWaitForTheRetainedLock(t *testing.T) {
	stacks, state := journalFixture(t)
	for i := range 3 {
		seedRetained(t, state, fmt.Sprintf("00000000000000a%d", i+1), uint64(i+1), 10)
	}
	setInt(t, &txnMaxRetained, 1)
	retained := filepath.Join(state, txnRetainedDirName)
	held, err := lockRetained(retained)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			_ = held.Close()
		}
	}()
	setDuration(t, &txnRetainedLockWait, 5*time.Second)
	start := time.Now()
	journalManager(stacks, state)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("startup took %v with the lock held and nothing journaled", elapsed)
	}
	if got := retainedOps(t, state); len(got) != 3 {
		t.Fatalf("retained = %v, want all three untouched while the lock is held", got)
	}
	_ = held.Close()
	released = true
	journalManager(stacks, state)
	if got := retainedOps(t, state); len(got) != 1 || got[0] != "00000000000000a3" {
		t.Fatalf("retained = %v, want the newest only once the lock is free", got)
	}
}

// One scan waits for the retained directory's lock at most once: after the
// first timeout the other operations that need it stay pending at once.
func TestScanWaitsForTheRetainedLockOnce(t *testing.T) {
	stacks, state := crashApplied(t)
	writeStackFile(t, stacks, "conf/keep.txt", "someone else\n")
	base := filepath.Join(state, composeTxnDirName)
	first := opDirs(t, state)[0]
	copyTree(t, filepath.Join(base, first), filepath.Join(base, "00000000000000b1"))
	copyTree(t, filepath.Join(base, first), filepath.Join(base, "00000000000000b2"))
	retained := filepath.Join(state, txnRetainedDirName)
	held, err := lockRetained(retained)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			_ = held.Close()
		}
	}()
	const wait = 400 * time.Millisecond
	setDuration(t, &txnRetainedLockWait, wait)
	logs := captureWarnings(t)
	start := time.Now()
	cm := journalManager(stacks, state)
	elapsed := time.Since(start)
	if elapsed < wait {
		t.Fatalf("scan took %v, it should have waited %v for the lock once", elapsed, wait)
	}
	if elapsed >= 2*wait {
		t.Fatalf("scan took %v: it waited for the lock more than once (budget %v)", elapsed, wait)
	}
	if ops := opDirs(t, state); len(ops) != 3 {
		t.Fatalf("op dirs = %v, want all three pending", ops)
	}
	if got := strings.Count(logs.String(), "stays pending"); got != 3 {
		t.Fatalf("logged %d pending lines, want 3:\n%s", got, logs)
	}
	_ = held.Close()
	released = true
	cm.RecoverComposeTxns()
	if ops := opDirs(t, state); len(ops) != 0 {
		t.Fatalf("op dirs = %v after the lock was free, want none", ops)
	}
	if got := retainedOps(t, state); len(got) != 3 {
		t.Fatalf("retained = %v, want all three", got)
	}
}

// A backup the hash read fewer bytes of than the file holds is not hashed as if
// it were whole.
func TestHashBackupRefusesAShortRead(t *testing.T) {
	setInt64(t, &txnMaxBackupFile, 4)
	opDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(opDir, "0000.bak"), []byte("abcdefgh"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := hashBackup(opDir, "0000.bak", nil); err == nil {
		t.Fatalf("hashBackup = %q, nil; want an error for a file read short of its size", got)
	}
}

func setDuration(t *testing.T, p *time.Duration, v time.Duration) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}
