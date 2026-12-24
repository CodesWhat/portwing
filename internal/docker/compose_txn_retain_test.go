// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// stripJournalFields deletes the named keys from every change of the journal,
// the way a journal written by a build that didn't know them looks.
func stripJournalFields(t *testing.T, state string, keys ...string) {
	t.Helper()
	path := filepath.Join(state, composeTxnDirName, opDirs(t, state)[0], txnJournalName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var j map[string]any
	if err := json.Unmarshal(data, &j); err != nil {
		t.Fatal(err)
	}
	for _, c := range j["changes"].([]any) {
		for _, k := range keys {
			delete(c.(map[string]any), k)
		}
	}
	if data, err = json.Marshal(j); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// retainedOps lists the operation directories recovery kept in
// <state>/compose-txn-retained.
func retainedOps(t *testing.T, state string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(state, txnRetainedDirName))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// requireKept is requireRetired for a recovery that restored nothing: the
// journal left the transaction directory, but its backups were moved aside
// whole, not deleted, and the log names the operation and where it went.
func requireKept(t *testing.T, state string, logs fmt.Stringer, want ...string) (retained string) {
	t.Helper()
	requireRetired(t, state, logs, want...)
	ops := retainedOps(t, state)
	if len(ops) != 1 {
		t.Fatalf("retained ops = %v, want exactly one", ops)
	}
	retained = filepath.Join(state, txnRetainedDirName, ops[0])
	out := logs.String()
	if got := strings.Count(out, retained); got != 1 {
		t.Fatalf("the retained path is logged %d times, want once:\n%s", got, out)
	}
	if !strings.Contains(out, "op="+ops[0]) {
		t.Fatalf("log does not name op %s:\n%s", ops[0], out)
	}
	if strings.Contains(out, "journal retired") {
		t.Fatalf("a kept journal must not be logged as retired:\n%s", out)
	}
	for _, dir := range []string{filepath.Join(state, txnRetainedDirName), retained} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf("%s mode = %v, want 0700", dir, info.Mode().Perm())
		}
	}
	if _, err := os.Stat(filepath.Join(retained, txnJournalName)); err != nil {
		t.Fatalf("the retained journal is missing: %v", err)
	}
	return retained
}

// retainedBackups returns the content of every backup in a retained directory.
func retainedBackups(t *testing.T, retained string) map[string]bool {
	t.Helper()
	baks, err := filepath.Glob(filepath.Join(retained, "*.bak"))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, b := range baks {
		data, err := os.ReadFile(b)
		if err != nil {
			t.Fatal(err)
		}
		got[string(data)] = true
	}
	return got
}

// An operator's edit made after the interrupted update can be the only copy of
// a file the update replaced: the backups are kept, not deleted with the journal.
func TestRecoveryKeepsTheBackupsWhenTheStackWasChanged(t *testing.T) {
	stacks, state := crashApplied(t)
	writeStackFile(t, stacks, "conf/keep.txt", "someone else\n")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	retained := requireKept(t, state, logs, "nothing restored")
	got := retainedBackups(t, retained)
	for _, want := range []string{"old compose\n", "old keep\n", "OLD=1\n"} {
		if !got[want] {
			t.Fatalf("backup %q was not kept: %v", want, got)
		}
	}
	requireStackFile(t, stacks, "conf/keep.txt", "someone else\n")
}

func TestRecoveryKeepsTheBackupsOfAJournalWithoutHashes(t *testing.T) {
	stacks, state := crashApplied(t)
	stripJournalFields(t, state, "hashed", "applied")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	retained := requireKept(t, state, logs, "records no hash")
	if got := retainedBackups(t, retained); !got["old compose\n"] || !got["OLD=1\n"] {
		t.Fatalf("backups were not kept: %v", got)
	}
}

// Everything else still deletes the operation directory: a clean roll-forward,
// a restore, a committed update.
func TestRecoveryStillDeletesWhatItSettledCleanly(t *testing.T) {
	t.Run("roll forward", func(t *testing.T) {
		stacks, state := crashApplied(t)
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireRetired(t, state, logs, "kept as they are")
		if ops := retainedOps(t, state); len(ops) != 0 {
			t.Fatalf("retained ops = %v, want none", ops)
		}
	})
	t.Run("restore", func(t *testing.T) {
		stacks, state := crashApplied(t)
		revertCompose(t, stacks)
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireRetired(t, state, logs, "journal retired")
		if ops := retainedOps(t, state); len(ops) != 0 {
			t.Fatalf("retained ops = %v, want none", ops)
		}
	})
}

// Retention is one rename, so a failure to make it leaves the journal and its
// backups where they were, pending, and the log does not claim they were kept.
func TestRecoveryLeavesTheJournalPendingWhenRetentionFails(t *testing.T) {
	stacks, state := crashApplied(t)
	writeStackFile(t, stacks, "conf/keep.txt", "someone else\n")
	orig := txnRename
	txnRename = func(oldpath, newpath string) error {
		if strings.Contains(newpath, txnRetainedDirName) {
			return syscall.EXDEV
		}
		return orig(oldpath, newpath)
	}
	t.Cleanup(func() { txnRename = orig })
	logs := captureWarnings(t)
	cm := journalManager(stacks, state)
	if ops := opDirs(t, state); len(ops) != 1 {
		t.Fatalf("op dirs = %v, want the journal pending", ops)
	}
	if ops := retainedOps(t, state); len(ops) != 0 {
		t.Fatalf("retained ops = %v, want none", ops)
	}
	out := logs.String()
	if !strings.Contains(out, "stays pending") || strings.Contains(out, "are kept") || strings.Contains(out, "journal retired") {
		t.Fatalf("log must say the journal stays pending and nothing else:\n%s", out)
	}
	canonical, err := filepath.EvalSymlinks(stacks)
	if err != nil {
		t.Fatal(err)
	}
	if err := cm.checkTxnPending(filepath.Join(canonical, "app")); err == nil {
		t.Fatal("the stack takes operations while its journal is pending")
	}
	// The next attempt, with the rename working, keeps it.
	txnRename = orig
	logs = captureWarnings(t)
	cm.RecoverComposeTxns()
	requireKept(t, state, logs, "nothing restored")
}

// seedRetained makes a retained operation directory with a valid marker, a
// journal and a payload of the given size.
func seedRetained(t *testing.T, state, name string, seq uint64, payload int) string {
	t.Helper()
	dir := filepath.Join(state, txnRetainedDirName, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := fmt.Sprintf(`{"version":1,"seq":%d,"at":"2026-01-01T00:00:00Z"}`, seq)
	for file, data := range map[string]string{
		txnJournalName:        "{}",
		txnRetainedMarkerName: marker,
		"0001.bak":            strings.Repeat("x", payload),
	} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// At most txnMaxRetained operation directories are kept, the one retained
// first going first. The order is the marker's sequence, not the directory's
// age or name, and only a directory with a valid marker is counted or removed:
// entries that are not ours, an operation-named directory with no marker and a
// link to a directory included, are left alone.
func TestRetainedDirectoryIsBounded(t *testing.T) {
	stacks, state := crashApplied(t)
	writeStackFile(t, stacks, "conf/keep.txt", "someone else\n")
	old := txnMaxRetained
	txnMaxRetained = 3
	t.Cleanup(func() { txnMaxRetained = old })

	base := filepath.Join(state, txnRetainedDirName)
	now := time.Now()
	// a3 has the lowest sequence although it sorts in the middle and has the
	// newest mtime: the sequence decides.
	seq := map[string]uint64{"00000000000000a1": 3, "00000000000000a2": 4, "00000000000000a3": 1, "00000000000000a4": 5}
	for _, name := range []string{"00000000000000a1", "00000000000000a2", "00000000000000a3", "00000000000000a4"} {
		dir := seedRetained(t, state, name, seq[name], 1)
		if err := os.Chtimes(dir, now, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "notes.txt"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(base, "keepme"), 0o700); err != nil {
		t.Fatal(err)
	}
	// An operation-named directory without a marker is not counted or removed.
	unmarked := filepath.Join(base, "00000000000000b1")
	if err := os.Mkdir(unmarked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unmarked, "precious"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A link named like an operation directory is not followed.
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, txnRetainedMarkerName), []byte(`{"version":1,"seq":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(base, "00000000000000c1")); err != nil {
		t.Fatal(err)
	}

	journalManager(stacks, state)
	got := map[string]bool{}
	for _, n := range retainedOps(t, state) {
		got[n] = true
	}
	// 4 seeded + the new one = 5 operation directories, three allowed: the new
	// one (sequence 6) and the two newest seeded (a4, a2).
	if len(got) != 7 {
		t.Fatalf("retained entries = %v, want 3 operation directories plus the 4 entries that are not ours", got)
	}
	for _, gone := range []string{"00000000000000a3", "00000000000000a1"} {
		if got[gone] {
			t.Fatalf("%s should have been removed, have %v", gone, got)
		}
	}
	for _, kept := range []string{"00000000000000a4", "00000000000000a2", "notes.txt", "keepme", "00000000000000b1", "00000000000000c1"} {
		if !got[kept] {
			t.Fatalf("%s should have been kept, have %v", kept, got)
		}
	}
	if _, err := os.Stat(filepath.Join(unmarked, "precious")); err != nil {
		t.Fatalf("a directory without a marker was touched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, txnRetainedMarkerName)); err != nil {
		t.Fatalf("a link in the retained directory was followed: %v", err)
	}
	if len(opDirs(t, state)) != 0 {
		t.Fatalf("op dirs = %v", opDirs(t, state))
	}
}

func TestBoundLog(t *testing.T) {
	for name, tc := range map[string]struct {
		in    string
		limit int
		want  string
	}{
		"short":          {"app", 8, "app"},
		"exact":          {"12345678", 8, "12345678"},
		"cut":            {"123456789", 8, "12345..."},
		"controls":       {"a\nb\r\x00c\x1b[31m", 64, "abc[31m"},
		"multibyte cut":  {"ééééé", 8, "éé..."},
		"multibyte fits": {"ééé", 8, "ééé"},
	} {
		t.Run(name, func(t *testing.T) {
			got := boundLog(tc.in, tc.limit)
			if got != tc.want || len(got) > tc.limit {
				t.Fatalf("boundLog(%q, %d) = %q, want %q", tc.in, tc.limit, got, tc.want)
			}
		})
	}
}

// A journal can list thousands of long paths. The warning names how many
// changed and a bounded sample, whatever the names hold.
func TestChangedFilesWarningIsBounded(t *testing.T) {
	logs := captureWarnings(t)
	files := make([]string, 1000)
	for i := range files {
		files[i] = fmt.Sprintf("dir/%04d-%s\nforged line", i, strings.Repeat("n", 1000))
	}
	warnChangedSince(strings.Repeat("s", 5000), files)
	out := logs.String()
	if len(out) > 4096 {
		t.Fatalf("the warning is %d bytes:\n%s", len(out), out)
	}
	if !strings.Contains(out, "changed=1000") {
		t.Fatalf("no count:\n%s", out)
	}
	if strings.Count(out, "dir/") != logSampleNames {
		t.Fatalf("sampled %d names, want %d:\n%s", strings.Count(out, "dir/"), logSampleNames, out)
	}
	if strings.Contains(out, "dir/0008") || strings.Contains(out, "forged line") {
		t.Fatalf("the sample runs past its bound or keeps a line break:\n%s", out)
	}
	if strings.Count(out, "\n") != 1 {
		t.Fatalf("a name split the log line:\n%s", out)
	}
	if strings.Contains(out, strings.Repeat("s", 300)) {
		t.Fatalf("the stack is not bounded:\n%s", out)
	}
}

// The sample as a whole is bounded even when every name is at its own limit.
func TestChangedFilesSampleTotalIsBounded(t *testing.T) {
	logs := captureWarnings(t)
	files := make([]string, 8)
	for i := range files {
		files[i] = strings.Repeat(string(rune('a'+i)), logNameBytes+100)
	}
	warnChangedSince("app", files)
	if out := logs.String(); !strings.Contains(out, "...") || len(out) > 2*logSampleBytes {
		t.Fatalf("sample not bounded (%d bytes):\n%s", len(out), out)
	}
}

// The retired wording is for a retirement that happened. A restore that
// finished but whose directory couldn't be removed, after the journal was
// unlinked, says the cleanup is incomplete, and does not say it was retired or
// that a journal is pending.
func TestRecoveryDoesNotClaimRetirementItDidNotDo(t *testing.T) {
	stacks, state := crashApplied(t)
	revertCompose(t, stacks)
	opDir := filepath.Join(state, composeTxnDirName, opDirs(t, state)[0])
	setTxnFsync(t, func(f *os.File) error {
		// retireOpDir syncs the operation directory once the journal is gone.
		if f.Name() == opDir {
			if _, err := os.Stat(filepath.Join(opDir, txnJournalName)); os.IsNotExist(err) {
				return syscall.EIO
			}
		}
		return f.Sync()
	})
	logs := captureWarnings(t)
	journalManager(stacks, state)
	out := logs.String()
	if !strings.Contains(out, "removing its directory is incomplete") {
		t.Fatalf("no incomplete-cleanup line:\n%s", out)
	}
	if strings.Contains(out, "stays pending") {
		t.Fatalf("the journal is gone, so nothing is pending on it:\n%s", out)
	}
	if strings.Contains(out, "journal retired") {
		t.Fatalf("claimed a retirement that failed:\n%s", out)
	}
}
