// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A filesystem that keeps no chmod (CIFS, FUSE) gives every file the same bits
// whatever the transaction asks for.
func ignoreChmod(t *testing.T, fixed os.FileMode) {
	t.Helper()
	orig := writeStaged
	writeStaged = func(f *os.File, data []byte, _ os.FileMode) error {
		if err := f.Chmod(fixed); err != nil {
			_ = f.Close()
			return err
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return err
		}
		return f.Close()
	}
	t.Cleanup(func() { writeStaged = orig })
}

// The journal records the bits the staged file really has, and has them on
// disk before the first file is renamed into place.
func TestJournalHoldsTheEffectiveModeBeforeTheFirstRename(t *testing.T) {
	ignoreChmod(t, 0o664)
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	var seen []stackChange
	setTxnStep(t, func(step, opDir string) {
		if step != "applied" || seen != nil {
			return
		}
		data, err := os.ReadFile(filepath.Join(opDir, txnJournalName))
		if err != nil {
			t.Error(err)
			return
		}
		var j txnJournal
		if body, err := openJournal(data); err != nil {
			t.Error(err)
		} else if err := json.Unmarshal(body, &j); err != nil {
			t.Error(err)
		}
		seen = j.Changes
	})
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	defer txn.rollback()
	staged := 0
	for _, c := range seen {
		if c.Staged == "" {
			continue
		}
		staged++
		if c.AppliedMode == nil {
			t.Fatalf("%s: no mode journaled before the first rename", c.Rel)
		}
		if *c.AppliedMode != 0o664 {
			t.Fatalf("%s: journaled mode %04o before the first rename, want 0664", c.Rel, *c.AppliedMode)
		}
	}
	if staged == 0 {
		t.Fatal("the journal listed no staged change at the first rename")
	}
}

// A filesystem that ignores chmod must not make every applied file look like
// someone else's: a crash between renames still restores the previous stack.
func TestRecoveryRestoresAMixOnAFilesystemThatIgnoresChmod(t *testing.T) {
	ignoreChmod(t, 0o664)
	stacks, state := crashApplied(t)
	if got := stackFileMode(t, stacks, "conf/keep.txt"); got != 0o664 {
		t.Fatalf("mode = %04o, the filesystem was not simulated", got)
	}
	revertCompose(t, stacks)
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireRetired(t, state, logs, "journal retired")
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireStackFile(t, stacks, ".env.drydock", "OLD=1\n")
	requireNoStackFile(t, stacks, "a/b/c.conf")
}

// crashSameBytes leaves a transaction that rewrote conf/other.txt with the bytes
// it already had and the given mode (it had 0600), applied and not yet
// committed: a permission-only change.
func crashSameBytes(t *testing.T, mode os.FileMode) (stacks, state string) {
	t.Helper()
	stacks, state = journalFixture(t)
	cm := journalManager(stacks, state)
	setTxnStep(t, func(step, _ string) {
		if step == "synced" {
			panic(txnCrash{})
		}
	})
	var txn stackTxn
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(txnCrash); !ok {
					panic(r)
				}
			}
			abandonTxn(&txn)
		}()
		if _, err := txn.open(cm); err != nil {
			t.Fatal(err)
		}
		if err := txn.setOwn("app"); err != nil {
			t.Fatal(err)
		}
		data := []byte("untouched\n")
		first, err := txn.begin([]txnFile{{rel: "conf/other.txt", staged: true, data: data, mode: mode}})
		if err != nil {
			t.Fatal(err)
		}
		if err := txn.stageFile(txn.changes[first], data, mode); err != nil {
			t.Fatal(err)
		}
		if err := txn.replace(txn.changes[first]); err != nil {
			t.Fatal(err)
		}
		if err := txn.prepare(); err != nil {
			t.Fatal(err)
		}
	}()
	setTxnStep(t, func(string, string) {})
	return stacks, state
}

// Where the original and the update have the same bytes, the permission bits
// are what tells them apart.
func TestRecoveryTellsAPermissionOnlyChangeByItsMode(t *testing.T) {
	for name, tc := range map[string]struct {
		live     os.FileMode
		want     string
		retained bool
	}{
		"the update's mode": {live: 0o640, want: "kept as they are"},
		"the original mode": {live: 0o600, want: "journal retired"},
		"neither, a chmod":  {live: 0o644, want: "nothing restored", retained: true},
	} {
		t.Run(name, func(t *testing.T) {
			stacks, state := crashSameBytes(t, 0o640)
			chmodStackFile(t, stacks, "conf/other.txt", tc.live)
			logs := captureWarnings(t)
			journalManager(stacks, state)
			if tc.retained {
				requireKept(t, state, logs, tc.want, "conf/other.txt")
			} else {
				requireRetired(t, state, logs, tc.want)
			}
			requireStackFile(t, stacks, "conf/other.txt", "untouched\n")
			if got := stackFileMode(t, stacks, "conf/other.txt"); got != tc.live {
				t.Fatalf("mode = %04o, want the file left at %04o", got, tc.live)
			}
		})
	}
}

// On a filesystem that keeps no chmod the update's bytes land with whatever mode
// the filesystem gives, and that is the mode the journal has to hold for the
// stack to read as the update's.
func TestPermissionOnlyChangeOnAFilesystemThatIgnoresChmod(t *testing.T) {
	ignoreChmod(t, 0o664)
	stacks, state := crashSameBytes(t, 0o640)
	if got := stackFileMode(t, stacks, "conf/other.txt"); got != 0o664 {
		t.Fatalf("mode = %04o, the filesystem was not simulated", got)
	}
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireRetired(t, state, logs, "kept as they are")
}

// A journal that records no applied mode can't tell them apart, and goes by
// content alone, as it always did.
func TestRecoveryOfAJournalWithoutModesGoesByContent(t *testing.T) {
	t.Run("same bytes", func(t *testing.T) {
		stacks, state := crashSameBytes(t, 0o640)
		stripJournalFields(t, state, "appliedMode")
		chmodStackFile(t, stacks, "conf/other.txt", 0o644)
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireRetired(t, state, logs, "kept as they are")
	})
	t.Run("a mix still restores", func(t *testing.T) {
		stacks, state := crashApplied(t)
		stripJournalFields(t, state, "appliedMode")
		revertCompose(t, stacks)
		chmodStackFile(t, stacks, "conf/keep.txt", 0o660)
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireRetired(t, state, logs, "journal retired")
		requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
		requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	})
}

// --- retained storage ---

// The retained directory is bounded in bytes as well: past the budget the
// oldest go first, by sequence.
func TestPruneRetainedBoundsTheBytesOldestFirst(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	var size int64
	for i := range 4 {
		dir := seedRetained(t, state, fmt.Sprintf("00000000000000a%d", i+1), uint64(10-i), 400) // a1 is the newest
		size = dirBytes(dir)
	}
	setInt64(t, &txnMaxRetainedBytes, 2*size+1)
	pruneRetained(retained, "")
	got := map[string]bool{}
	for _, n := range retainedOps(t, state) {
		got[n] = true
	}
	if len(got) != 2 || !got["00000000000000a1"] || !got["00000000000000a2"] {
		t.Fatalf("retained = %v, want the two newest (a1, a2)", got)
	}
}

// The directory just retained is never the one removed, even when it alone is
// over the budget, and that is logged.
func TestPruneRetainedKeepsTheJustRetainedOpOverTheBudget(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	seedRetained(t, state, "00000000000000a1", 1, 400) // the one just retained, with the lowest sequence
	seedRetained(t, state, "00000000000000a2", 2, 400)
	seedRetained(t, state, "00000000000000a3", 3, 400)
	setInt64(t, &txnMaxRetainedBytes, 10)
	logs := captureWarnings(t)
	pruneRetained(retained, "00000000000000a1")
	if got := retainedOps(t, state); len(got) != 1 || got[0] != "00000000000000a1" {
		t.Fatalf("retained = %v, want only the one just retained", got)
	}
	if !strings.Contains(logs.String(), "over their size bound") {
		t.Fatalf("the oversized keep is not logged:\n%s", logs)
	}
}

// Recovery that retains an update applies the byte budget to what is there.
func TestRetentionAppliesTheByteBudget(t *testing.T) {
	stacks, state := crashApplied(t)
	writeStackFile(t, stacks, "conf/keep.txt", "someone else\n")
	seedRetained(t, state, "00000000000000a1", 1, 4000)
	seedRetained(t, state, "00000000000000a2", 2, 4000)
	setInt64(t, &txnMaxRetainedBytes, 2000)
	logs := captureWarnings(t)
	journalManager(stacks, state)
	got := retainedOps(t, state)
	if len(got) != 1 {
		t.Fatalf("retained = %v, want the new op only", got)
	}
	if got[0] == "00000000000000a1" || got[0] == "00000000000000a2" {
		t.Fatalf("an older op outlived the new one: %v", got)
	}
	if !strings.Contains(logs.String(), "nothing restored") {
		t.Fatalf("the new op was not reported kept:\n%s", logs)
	}
}

// Startup applies the bounds to what an earlier run left, newest kept.
func TestStartupReconcilesTheRetainedDirectory(t *testing.T) {
	stacks, state := journalFixture(t)
	for i := range 4 {
		seedRetained(t, state, fmt.Sprintf("00000000000000a%d", i+1), uint64(i+1), 400)
	}
	old := txnMaxRetained
	txnMaxRetained = 2
	t.Cleanup(func() { txnMaxRetained = old })
	journalManager(stacks, state)
	got := map[string]bool{}
	for _, n := range retainedOps(t, state) {
		got[n] = true
	}
	if len(got) != 2 || !got["00000000000000a3"] || !got["00000000000000a4"] {
		t.Fatalf("retained = %v, want the two newest (a3, a4)", got)
	}
	// Over the byte budget the newest still stays.
	setInt64(t, &txnMaxRetainedBytes, 1)
	journalManager(stacks, state)
	if got := retainedOps(t, state); len(got) != 1 || got[0] != "00000000000000a4" {
		t.Fatalf("retained = %v, want the newest only", got)
	}
}

// Retaining stamps the directory with the next sequence number.
func TestRetainedDirectoryGetsAMarkerWithTheNextSequence(t *testing.T) {
	stacks, state := crashApplied(t)
	writeStackFile(t, stacks, "conf/keep.txt", "someone else\n")
	seedRetained(t, state, "00000000000000a1", 7, 1)
	logs := captureWarnings(t)
	journalManager(stacks, state)
	var fresh string
	for _, n := range retainedOps(t, state) {
		if n != "00000000000000a1" {
			fresh = n
		}
	}
	if fresh == "" {
		t.Fatalf("nothing retained:\n%s", logs)
	}
	dir := filepath.Join(state, txnRetainedDirName, fresh)
	m, ok := readRetainedMarker(dir)
	if !ok || m.Seq != 8 || m.At == "" {
		t.Fatalf("marker = %+v, %v, want sequence 8", m, ok)
	}
	info, err := os.Stat(filepath.Join(dir, txnRetainedMarkerName))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("marker mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestRetainedMarkerMustBeValid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, txnRetainedMarkerName)
	for name, content := range map[string]string{
		"not json":      "nope",
		"no sequence":   `{"version":1}`,
		"zero sequence": `{"version":1,"seq":0}`,
		"other version": `{"version":2,"seq":1}`,
		"too large":     `{"version":1,"seq":1,"at":"` + strings.Repeat("x", txnRetainedMarkerMax) + `"}`,
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := readRetainedMarker(dir); ok {
			t.Fatalf("%s: accepted", name)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, ok := readRetainedMarker(dir); ok {
		t.Fatal("a missing marker was accepted")
	}
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, []byte(`{"version":1,"seq":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, ok := readRetainedMarker(dir); ok {
		t.Fatal("a marker that is a link was followed")
	}
}

// Retaining and pruning are serialized by a lock in the state directory: while
// another holder has it the move waits a bounded time and, failing that,
// leaves the journal where it was.
func TestRetentionWaitsForTheRetainedLock(t *testing.T) {
	stacks, state := crashApplied(t)
	writeStackFile(t, stacks, "conf/keep.txt", "someone else\n")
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
	old := txnRetainedLockWait
	txnRetainedLockWait = 100 * time.Millisecond
	t.Cleanup(func() { txnRetainedLockWait = old })
	logs := captureWarnings(t)
	cm := journalManager(stacks, state)
	if ops := opDirs(t, state); len(ops) != 1 {
		t.Fatalf("op dirs = %v, want the journal pending", ops)
	}
	if ops := retainedOps(t, state); len(ops) != 0 {
		t.Fatalf("retained = %v while another holder had the lock", ops)
	}
	if !strings.Contains(logs.String(), "stays pending") {
		t.Fatalf("no pending line:\n%s", logs)
	}
	_ = held.Close()
	released = true
	logs = captureWarnings(t)
	cm.RecoverComposeTxns()
	requireKept(t, state, logs, "nothing restored")
}

func TestRetainedDirectoryMayNotOverlapTheStacksDirectory(t *testing.T) {
	base := t.TempDir()
	retained := filepath.Join(base, "state", txnRetainedDirName)
	for name, tc := range map[string]struct {
		stacks  string
		overlap bool
	}{
		"the same":        {retained, true},
		"inside it":       {filepath.Join(retained, "stacks"), true},
		"contains it":     {filepath.Join(base, "state"), true},
		"beside it":       {filepath.Join(base, "stacks"), false},
		"no stacks given": {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			err := checkRetainedOverlap(retained, tc.stacks)
			if (err != nil) != tc.overlap {
				t.Fatalf("checkRetainedOverlap = %v, want overlap %v", err, tc.overlap)
			}
		})
	}
	// An operation can't start with a stacks directory on the retained one.
	if _, _, err := makeOpDir(filepath.Join(base, "state", composeTxnDirName), retained); err == nil || !strings.Contains(err.Error(), "retained") {
		t.Fatalf("makeOpDir with STACKS_DIR on the retained directory = %v", err)
	}
	// And the startup pass doesn't prune a directory that overlaps the stacks.
	state := filepath.Join(base, "state")
	for i := range 4 {
		seedRetained(t, state, fmt.Sprintf("00000000000000a%d", i+1), uint64(i+1), 1)
	}
	old := txnMaxRetained
	txnMaxRetained = 1
	t.Cleanup(func() { txnMaxRetained = old })
	logs := captureWarnings(t)
	(&ComposeManager{stacksDir: retained}).WithTxnDir(state)
	if got := retainedOps(t, state); len(got) != 4 {
		t.Fatalf("retained = %v, an overlapping directory was pruned", got)
	}
	if !strings.Contains(logs.String(), "not reconciled") {
		t.Fatalf("no refusal logged:\n%s", logs)
	}
}

// A retained directory that is a link would move the backups to wherever it
// points, so nothing is moved.
func TestRetentionRefusesALinkedRetainedDirectory(t *testing.T) {
	stacks, state := crashApplied(t)
	writeStackFile(t, stacks, "conf/keep.txt", "someone else\n")
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(state, txnRetainedDirName)); err != nil {
		t.Fatal(err)
	}
	logs := captureWarnings(t)
	journalManager(stacks, state)
	if ops := opDirs(t, state); len(ops) != 1 {
		t.Fatalf("op dirs = %v, want the journal pending", ops)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("the link target holds %v, %v", entries, err)
	}
	if !strings.Contains(logs.String(), "stays pending") {
		t.Fatalf("no pending line:\n%s", logs)
	}
}

// --- retention after the rename ---

// failRetainedSyncs makes the sync of the retained directory and of the
// transaction directory fail while the op is in the retained directory, and
// counts the failures.
func failRetainedSyncs(t *testing.T, state string, failures int) *int {
	t.Helper()
	retained := filepath.Join(state, txnRetainedDirName)
	base := filepath.Join(state, composeTxnDirName)
	failed := new(int)
	setTxnFsync(t, func(f *os.File) error {
		if f.Name() == retained || f.Name() == base {
			if entries, err := os.ReadDir(retained); err == nil && len(entries) > 0 && *failed < failures {
				*failed++
				return syscall.EIO
			}
		}
		return f.Sync()
	})
	return failed
}

// Once the rename has happened the op is retained: a sync that keeps failing
// is a warning, and the stack is not held on a journal that isn't there.
func TestRetainedOpIsNotPendingWhenItsParentsCannotBeSynced(t *testing.T) {
	stacks, state := crashApplied(t)
	writeStackFile(t, stacks, "conf/keep.txt", "someone else\n")
	failed := failRetainedSyncs(t, state, 1000)
	logs := captureWarnings(t)
	cm := journalManager(stacks, state)
	if *failed < 2*txnRetainSyncTries {
		t.Fatalf("only %d sync attempts failed, want %d for the two parents", *failed, 2*txnRetainSyncTries)
	}
	requireKept(t, state, logs, "nothing restored", "could not be made durable")
	if strings.Contains(logs.String(), "stays pending") {
		t.Fatalf("a retained op was reported pending:\n%s", logs)
	}
	canonical, err := filepath.EvalSymlinks(stacks)
	if err != nil {
		t.Fatal(err)
	}
	if err := cm.checkTxnPending(filepath.Join(canonical, "app")); err != nil {
		t.Fatalf("the stack is held on an op that moved: %v", err)
	}
}

// A sync that fails and then works inside the retry bound is not worth a line.
func TestRetainedParentSyncIsRetried(t *testing.T) {
	stacks, state := crashApplied(t)
	writeStackFile(t, stacks, "conf/keep.txt", "someone else\n")
	failed := failRetainedSyncs(t, state, 2)
	logs := captureWarnings(t)
	journalManager(stacks, state)
	if *failed != 2 {
		t.Fatalf("%d failures were injected, want 2", *failed)
	}
	requireKept(t, state, logs, "nothing restored")
	if strings.Contains(logs.String(), "durable") {
		t.Fatalf("a sync that worked on a retry was reported:\n%s", logs)
	}
}

// --- backup length ---

func backupPath(t *testing.T, state, rel string) string {
	t.Helper()
	for _, c := range readJournalChanges(t, state) {
		if c.Rel == rel && c.Backup != "" {
			return filepath.Join(state, composeTxnDirName, opDirs(t, state)[0], c.Backup)
		}
	}
	t.Fatalf("no backup of %s", rel)
	return ""
}

// A backup that is not the length it was made at is not used to classify the
// stack or to restore it: the journal stays pending, once, until it is whole.
func TestRecoveryLeavesTheJournalPendingOnATruncatedBackup(t *testing.T) {
	stacks, state := crashApplied(t)
	revertCompose(t, stacks)
	backup := backupPath(t, state, "compose.yaml")
	if err := os.WriteFile(backup, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := captureWarnings(t)
	cm := journalManager(stacks, state)
	if ops := opDirs(t, state); len(ops) != 1 {
		t.Fatalf("op dirs = %v, want the journal pending", ops)
	}
	if ops := retainedOps(t, state); len(ops) != 0 {
		t.Fatalf("retained = %v", ops)
	}
	// Nothing was restored from a truncated copy, or from the others.
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	requireStackFile(t, stacks, "a/b/c.conf", "created\n")
	if got := strings.Count(logs.String(), "the journal stays pending"); got != 1 {
		t.Fatalf("logged %d pending lines, want once:\n%s", got, logs)
	}
	if !strings.Contains(logs.String(), "the journal recorded") {
		t.Fatalf("the length mismatch is not named:\n%s", logs)
	}
	// Whole again, the next attempt settles it.
	if err := os.WriteFile(backup, []byte("old compose\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cm.RecoverComposeTxns()
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	if ops := opDirs(t, state); len(ops) != 0 {
		t.Fatalf("op dirs after the retry = %v", ops)
	}
}

// The restore itself checks the length, so a copy that was cut after the
// classification is not written over the file.
func TestRestoreBackupRefusesABackupOfAnotherLength(t *testing.T) {
	for name, tc := range map[string]struct {
		content string
		size    *int64
		wantErr bool
	}{
		"recorded length":     {"abcdef", ptr(int64(6)), false},
		"truncated":           {"abc", ptr(int64(6)), true},
		"longer":              {"abcdefgh", ptr(int64(6)), true},
		"no length recorded":  {"abc", nil, false},
		"empty, recorded one": {"", ptr(int64(1)), true},
	} {
		t.Run(name, func(t *testing.T) {
			stack, opDir := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(opDir, "0001.bak"), []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stack, "f"), []byte("applied"), 0o600); err != nil {
				t.Fatal(err)
			}
			pin, err := os.Open(stack)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = pin.Close() }()
			c := stackChange{Rel: "f", Backup: "0001.bak", Restore: ".r", Mode: 0o600, BackupSize: tc.size}
			err = restoreBackup(pin, opDir, c)
			if (err != nil) != tc.wantErr {
				t.Fatalf("restoreBackup = %v, want error %v", err, tc.wantErr)
			}
			got, _ := os.ReadFile(filepath.Join(stack, "f"))
			if tc.wantErr && string(got) != "applied" {
				t.Fatalf("f = %q, a wrong backup was written over it", got)
			}
			if !tc.wantErr && string(got) != tc.content {
				t.Fatalf("f = %q, want %q", got, tc.content)
			}
			if _, err := os.Lstat(filepath.Join(stack, ".r")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("the restore temp file was left: %v", err)
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

// --- stat errors and ENXIO ---

// forceENXIO makes the open of the last component named name report ENXIO, as
// a socket does on Linux.
func forceENXIO(t *testing.T, name string) {
	t.Helper()
	orig := txnOpenLast
	txnOpenLast = func(dirfd int, p string, flags int, mode uint32) (int, error) {
		if p == name {
			return -1, unix.ENXIO
		}
		return orig(dirfd, p, flags, mode)
	}
	t.Cleanup(func() { txnOpenLast = orig })
}

// A name that opens with ENXIO and is a socket is a file nobody journaled.
func TestRecoveryReadsASocketAsChanged(t *testing.T) {
	stacks, state := crashApplied(t)
	path := filepath.Join(stacks, "app", "conf", "keep.txt")
	// A unix socket's path is limited to about 104 bytes, which a fixture
	// directory under TMPDIR can pass. The socket is bound through a short link
	// to the fixture's conf directory, in the same temp root, so it is made in
	// place and there is no rename across mounts.
	short, err := os.MkdirTemp("", "pw")
	if err != nil {
		t.Skipf("no short temp directory for a socket: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	if err := os.Symlink(filepath.Dir(path), filepath.Join(short, "c")); err != nil {
		t.Skipf("no link for a socket: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(short, "c", "keep.txt"))
	if err != nil {
		t.Skipf("unix sockets are not available: %v", err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	t.Cleanup(func() { _ = ln.Close() })
	if info, err := os.Lstat(path); err != nil || info.Mode().Type() != fs.ModeSocket {
		t.Fatalf("%s is not a socket: %v, %v", path, info, err)
	}
	forceENXIO(t, "keep.txt")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireKept(t, state, logs, "nothing restored", "conf/keep.txt")
}

// ENXIO on a name that is not a special file says nothing about it: the
// journal stays pending.
func TestRecoveryLeavesTheJournalPendingOnAnENXIONothingConfirms(t *testing.T) {
	stacks, state := crashApplied(t)
	revertCompose(t, stacks)
	forceENXIO(t, "keep.txt")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	if ops := opDirs(t, state); len(ops) != 1 {
		t.Fatalf("op dirs = %v, want the journal pending", ops)
	}
	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	if got := strings.Count(logs.String(), "the journal stays pending"); got != 1 {
		t.Fatalf("logged %d pending lines, want once:\n%s", got, logs)
	}
}

func TestConfirmSpecial(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "regular"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("regular", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	pin, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pin.Close() }()
	fd := int(pin.Fd())
	enxio := &fs.PathError{Op: "openat", Err: unix.ENXIO}
	for name, tc := range map[string]struct {
		file string
		want error
	}{
		"fifo":    {"fifo", errNotRegular},
		"regular": {"regular", errUnconfirmed},
		"link":    {"link", errUnconfirmed},
		"missing": {"gone", errUnconfirmed},
	} {
		t.Run(name, func(t *testing.T) {
			err := confirmSpecial(fd, tc.file, tc.file, enxio)
			if !errors.Is(err, tc.want) {
				t.Fatalf("confirmSpecial = %v, want %v", err, tc.want)
			}
			if errors.Is(tc.want, errNotRegular) && errors.Is(err, unix.ENXIO) {
				t.Fatalf("a confirmed special file still carries ENXIO: %v", err)
			}
		})
	}
	orig := txnFstatat
	txnFstatat = func(int, string, *unix.Stat_t) error { return unix.EIO }
	t.Cleanup(func() { txnFstatat = orig })
	if err := confirmSpecial(fd, "fifo", "fifo", enxio); !errors.Is(err, errUnconfirmed) {
		t.Fatalf("a failed fstatat = %v, want errUnconfirmed", err)
	}
}

// A stat of an opened file that fails, with an error that would read as
// absence or a wrong type, is neither: the journal stays pending.
func TestRecoveryLeavesTheJournalPendingWhenAnOpenedFileCannotBeStatted(t *testing.T) {
	for _, failOn := range []int{1, 2} {
		for name, errno := range map[string]error{"ENOENT": unix.ENOENT, "ENOTDIR": unix.ENOTDIR, "ELOOP": unix.ELOOP} {
			t.Run(fmt.Sprintf("%s on stat %d", name, failOn), func(t *testing.T) {
				stacks, state := crashApplied(t)
				revertCompose(t, stacks)
				orig := txnFstat
				calls := 0
				txnFstat = func(f *os.File) (fs.FileInfo, error) {
					if f.Name() == "conf/keep.txt" {
						if calls++; calls == failOn {
							return nil, &fs.PathError{Op: "fstat", Path: f.Name(), Err: errno}
						}
					}
					return f.Stat()
				}
				t.Cleanup(func() { txnFstat = orig })
				logs := captureWarnings(t)
				cm := journalManager(stacks, state)
				if ops := opDirs(t, state); len(ops) != 1 {
					t.Fatalf("op dirs = %v, want the journal pending", ops)
				}
				if ops := retainedOps(t, state); len(ops) != 0 {
					t.Fatalf("retained = %v", ops)
				}
				requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
				requireStackFile(t, stacks, "a/b/c.conf", "created\n")
				if got := strings.Count(logs.String(), "the journal stays pending"); got != 1 {
					t.Fatalf("logged %d pending lines, want once:\n%s", got, logs)
				}
				txnFstat = orig
				cm.RecoverComposeTxns()
				requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
			})
		}
	}
}
