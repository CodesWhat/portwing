// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests swap the txn hooks, so none of them runs in parallel.

// crashMidApply leaves a transaction that applied its first change and went no
// further.
func crashMidApply(t *testing.T, stacks, state string) {
	t.Helper()
	crashAtStep(t, journalManager(stacks, state), "applied", 0)
}

func writeTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// seedJournal writes journal fields under a valid operation directory name.
func seedJournal(t *testing.T, state string, fields map[string]any) string {
	t.Helper()
	op := filepath.Join(state, composeTxnDirName, "00000000000000aa")
	if err := os.MkdirAll(op, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	writeSealed(t, filepath.Join(op, txnJournalName), data)
	return op
}

// J3: every path in the journal is checked against the stack before anything
// is touched.
func TestRecoverRefusesAJournalPathOutsideTheStack(t *testing.T) {
	abs := func(p string) string { a, _ := filepath.Abs(p); return a }
	// Everything but the path is valid, so nothing else refuses the journal.
	staged := txnTempPrefix + txnStagedKind + strings.Repeat("0", 2*stagingSuffixBytes)
	if !txnStagedRe.MatchString(staged) {
		t.Fatalf("%q is not a staged file name", staged)
	}
	const outside = "is not a path inside the stack directory"
	cases := map[string]struct {
		reason string
		build  func(stacks string) map[string]any
	}{
		"changed file escapes": {"a changed file " + outside, func(stacks string) map[string]any {
			return map[string]any{"version": 2, "stacksDir": abs(stacks), "own": "app", "state": "applying", "backed": 0,
				"changes": []any{map[string]any{"rel": "../sibling/compose.yaml", "staged": "../sibling/" + staged}}, "dirs": []any{}}
		}},
		"own escapes": {"the stack directory is not a path inside the stacks directory", func(stacks string) map[string]any {
			return map[string]any{"version": 2, "stacksDir": abs(stacks), "own": "../elsewhere", "state": "applying", "backed": 0,
				"changes": []any{}, "dirs": []any{"x"}}
		}},
		"created directory is absolute": {"a created directory " + outside, func(stacks string) map[string]any {
			return map[string]any{"version": 2, "stacksDir": abs(stacks), "own": "app", "state": "applying", "backed": 0,
				"changes": []any{}, "dirs": []any{abs(stacks) + "/sibling"}}
		}},
		"temp file escapes": {"a temp file is not named as this agent names one", func(stacks string) map[string]any {
			return map[string]any{"version": 2, "stacksDir": abs(stacks), "own": "app", "state": "applying", "backed": 0,
				"changes": []any{map[string]any{"rel": "compose.yaml", "staged": "../sibling/" + staged}}, "dirs": []any{}}
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			stacks, state := journalFixture(t)
			before := txnTreeSnapshot(t, stacks)
			op := seedJournal(t, state, tc.build(stacks))
			logs := captureSlog(t)
			journalManager(stacks, state)
			if _, err := os.Stat(op); err != nil {
				t.Fatalf("the op dir was removed: %v", err)
			}
			if !strings.Contains(logs.String(), tc.reason) {
				t.Fatalf("the journal was refused for another reason than %q:\n%s", tc.reason, logs)
			}
			requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
		})
	}
}

// J3: a stack directory that is not the one the transaction started in is not
// rolled back, whether it was replaced by another directory or by a link.
func TestRecoverRefusesAReplacedStackDirectory(t *testing.T) {
	for _, how := range []string{"another directory", "a link to a sibling"} {
		t.Run(how, func(t *testing.T) {
			stacks, state := journalFixture(t)
			crashMidApply(t, stacks, state)
			moved := filepath.Join(stacks, "app.moved")
			if err := os.Rename(filepath.Join(stacks, "app"), moved); err != nil {
				t.Fatal(err)
			}
			if how == "another directory" {
				writeTestFile(t, filepath.Join(stacks, "app", "compose.yaml"), "somebody else's\n", 0o600)
			} else if err := os.Symlink("sibling", filepath.Join(stacks, "app")); err != nil {
				t.Fatal(err)
			}
			siblingBefore := txnTreeSnapshot(t, filepath.Join(stacks, "sibling"))
			movedBefore := txnTreeSnapshot(t, moved)

			journalManager(stacks, state)

			if len(opDirs(t, state)) != 1 {
				t.Fatalf("op dirs = %v, want the journal kept", opDirs(t, state))
			}
			requireSameTxnTree(t, txnTreeSnapshot(t, filepath.Join(stacks, "sibling")), siblingBefore)
			requireSameTxnTree(t, txnTreeSnapshot(t, moved), movedBefore)
			if how == "another directory" {
				if got := readText(t, filepath.Join(stacks, "app", "compose.yaml")); got != "somebody else's\n" {
					t.Fatalf("the replacement directory was changed: %q", got)
				}
			}
		})
	}
}

// J3: an interior directory swapped for a link out of the stack can't point the
// rollback at a sibling.
func TestRecoverRefusesAnInteriorLinkOutOfTheStack(t *testing.T) {
	stacks, state := journalFixture(t)
	// Both of the stack's own files in conf/ are replaced, so recovery has to
	// write into conf.
	crashAtStep(t, journalManager(stacks, state), "applied", 2)
	conf := filepath.Join(stacks, "app", "conf")
	if err := os.Rename(conf, filepath.Join(stacks, "app", "conf.moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../sibling", conf); err != nil {
		t.Fatal(err)
	}
	siblingBefore := txnTreeSnapshot(t, filepath.Join(stacks, "sibling"))

	journalManager(stacks, state)

	requireSameTxnTree(t, txnTreeSnapshot(t, filepath.Join(stacks, "sibling")), siblingBefore)
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the unfinished journal kept", opDirs(t, state))
	}
}

// J3: a live rollback works in the directory the transaction pinned, not the
// path that now names something else.
func TestStackTxnRollbackStaysInThePinnedDirectory(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(stacks, "app.moved")
	if err := os.Rename(filepath.Join(stacks, "app"), moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sibling", filepath.Join(stacks, "app")); err != nil {
		t.Fatal(err)
	}
	siblingBefore := txnTreeSnapshot(t, filepath.Join(stacks, "sibling"))

	txn.rollback()

	requireSameTxnTree(t, txnTreeSnapshot(t, filepath.Join(stacks, "sibling")), siblingBefore)
	if got := readText(t, filepath.Join(moved, "compose.yaml")); got != "old compose\n" {
		t.Fatalf("the pinned directory has compose.yaml = %q, want the previous revision", got)
	}
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs = %v", left)
	}
}

// J3: clearing the env file of a stack reached through an alias is rolled
// back where the file is, live and after a crash.
func TestStackTxnClearEnvFileThroughAnAliasRoundTrips(t *testing.T) {
	setup := func(t *testing.T) (stacks, state string, cm *ComposeManager) {
		stacks, state = journalFixture(t)
		if err := os.Symlink("app", filepath.Join(stacks, "alias")); err != nil {
			t.Fatal(err)
		}
		return stacks, state, journalManager(stacks, state)
	}
	req := ComposeRequest{StackName: "alias", ClearEnvFile: true}

	t.Run("live", func(t *testing.T) {
		stacks, state, cm := setup(t)
		before := txnTreeSnapshot(t, filepath.Join(stacks, "app"))
		var txn stackTxn
		if err := cm.removeEnvFileTxn(req, &txn); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(stacks, "app", ".env.drydock")); err == nil {
			t.Fatal("the env file was not removed")
		}
		txn.rollback()
		requireSameTxnTree(t, txnTreeSnapshot(t, filepath.Join(stacks, "app")), before)
		if left := opDirs(t, state); len(left) != 0 {
			t.Fatalf("op dirs = %v", left)
		}
	})

	t.Run("crash", func(t *testing.T) {
		stacks, state, cm := setup(t)
		before := txnTreeSnapshot(t, filepath.Join(stacks, "app"))
		setTxnStep(t, func(step, _ string) {
			if step == "applied" {
				panic(txnCrash{})
			}
		})
		var txn stackTxn
		func() {
			defer func() {
				if _, ok := recover().(txnCrash); !ok {
					t.Fatal("no crash")
				}
				abandonTxn(&txn)
			}()
			_ = cm.removeEnvFileTxn(req, &txn)
		}()
		setTxnStep(t, func(string, string) {})
		journalManager(stacks, state)
		// The one change was applied (the env file is gone), so the stack is at
		// the update's revision and recovery keeps it.
		want := maps.Clone(before)
		delete(want, ".env.drydock")
		requireSameTxnTree(t, txnTreeSnapshot(t, filepath.Join(stacks, "app")), want)
		if left := opDirs(t, state); len(left) != 0 {
			t.Fatalf("op dirs = %v", left)
		}
	})
}

// J4: a symlinked env file is refused, and one swapped in after the check is
// not followed: the sibling's bytes never reach a backup.
func TestStackTxnBackupDoesNotFollowALinkOrBlockOnAFIFO(t *testing.T) {
	siblingEnv := "SIBLING_MARKER=1\n"
	t.Run("a link at the planning check", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		env := filepath.Join(stacks, "app", ".env.drydock")
		if err := os.Remove(env); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(stacks, "sibling", ".env"), siblingEnv, 0o600)
		if err := os.Symlink("../sibling/.env", env); err != nil {
			t.Fatal(err)
		}
		var txn stackTxn
		err := cm.removeEnvFileTxn(ComposeRequest{StackName: "app", ClearEnvFile: true}, &txn)
		if err == nil || !strings.Contains(err.Error(), "non-regular") {
			t.Fatalf("err = %v, want the link refused", err)
		}
		txn.rollback()
		if got := readText(t, filepath.Join(stacks, "sibling", ".env")); got != siblingEnv {
			t.Fatalf("the sibling's file changed: %q", got)
		}
	})

	swap := func(t *testing.T, replace func(env string)) (opDir string, err error) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		writeTestFile(t, filepath.Join(stacks, "sibling", ".env"), siblingEnv, 0o600)
		env := filepath.Join(stacks, "app", ".env.drydock")
		setTxnStep(t, func(step, dir string) {
			if step == "journal" {
				opDir = dir
				_ = os.Remove(env)
				replace(env)
			}
		})
		done := make(chan error, 1)
		var txn stackTxn
		go func() { done <- cm.removeEnvFileTxn(ComposeRequest{StackName: "app", ClearEnvFile: true}, &txn) }()
		select {
		case err = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the backup blocked")
		}
		backups, _ := filepath.Glob(filepath.Join(opDir, "*"))
		for _, b := range backups {
			if data, readErr := os.ReadFile(b); readErr == nil && strings.Contains(string(data), "SIBLING_MARKER") {
				t.Errorf("%s holds the sibling's bytes", b)
			}
		}
		txn.rollback()
		return opDir, err
	}

	t.Run("a link swapped in after the check", func(t *testing.T) {
		_, err := swap(t, func(env string) { _ = os.Symlink("../sibling/.env", env) })
		if err == nil || !strings.Contains(err.Error(), "keeping a backup") {
			t.Fatalf("err = %v, want the backup refused", err)
		}
	})

	t.Run("a FIFO swapped in after the check", func(t *testing.T) {
		_, err := swap(t, func(env string) {
			if mkErr := syscall.Mkfifo(env, 0o600); mkErr != nil {
				t.Error(mkErr)
			}
		})
		if err == nil || !strings.Contains(err.Error(), "non-regular") {
			t.Fatalf("err = %v, want the FIFO refused", err)
		}
	})
}

// J5: a state directory inside the stacks directory, by path or through an
// alias, is neither scanned nor used for backups.
func TestTxnDirInsideTheStacksDirectoryIsRefused(t *testing.T) {
	stacks, _ := journalFixture(t)
	inside := filepath.Join(stacks, "inside")
	if err := os.MkdirAll(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "state-alias")
	if err := os.Symlink(inside, alias); err != nil {
		t.Fatal(err)
	}
	for name, state := range map[string]string{"by path": inside, "through an alias": alias} {
		t.Run(name, func(t *testing.T) {
			stale := filepath.Join(inside, composeTxnDirName, "00000000000000bb")
			if err := os.MkdirAll(stale, 0o700); err != nil {
				t.Fatal(err)
			}
			cm := &ComposeManager{stacksDir: stacks}
			cm.WithTxnDir(state)
			if _, err := os.Stat(stale); err != nil {
				t.Fatalf("the directory under the stacks directory was scanned and removed: %v", err)
			}

			// The configured directory is unusable, so the update is refused: its
			// backups don't go to a temporary directory, and none go into the stack.
			var opDir string
			setTxnStep(t, func(_, dir string) { opDir = dir })
			before := txnTreeSnapshot(t, stacks)
			var txn stackTxn
			err := applyJournalRequest(cm, &txn)
			if err == nil || !strings.Contains(err.Error(), "overlap") {
				t.Fatalf("err = %v, want the overlap refused", err)
			}
			txn.rollback()
			if opDir != "" {
				t.Fatalf("a transaction directory %s was made for a refused update", opDir)
			}
			requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
		})
	}
}

// J5: a stacks directory inside the transaction directory is not an operation
// directory to clean up, even under a name that looks like one.
func TestStacksDirInsideTheTxnDirIsNotScanned(t *testing.T) {
	state := t.TempDir()
	stacks := filepath.Join(state, composeTxnDirName, "0123456789abcdef")
	writeTestFile(t, filepath.Join(stacks, "app", "compose.yaml"), "keep me\n", 0o600)
	journalManager(stacks, state)
	if got := readText(t, filepath.Join(stacks, "app", "compose.yaml")); got != "keep me\n" {
		t.Fatalf("compose.yaml = %q", got)
	}
}

// J5: the temporary fallback is checked too.
func TestTempFallbackInsideTheStacksDirectoryIsRefused(t *testing.T) {
	stacks, _ := journalFixture(t)
	tmp := filepath.Join(stacks, "tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	cm := &ComposeManager{stacksDir: stacks}
	before := txnTreeSnapshot(t, stacks)
	var txn stackTxn
	err := applyJournalRequest(cm, &txn)
	if err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("err = %v, want the overlap refused", err)
	}
	txn.rollback()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
}

// J9: the temp names are in the journal before the files exist.
func TestStackTxnJournalsTempNamesBeforeCreatingThem(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	checked := false
	setTxnStep(t, func(step, _ string) {
		if step != "journal" || checked {
			return
		}
		checked = true
		_, j := readTxnJournal(t, state)
		temps := 0
		for _, c := range j.Changes {
			for _, tmp := range []string{c.Staged, c.Restore} {
				if tmp == "" {
					continue
				}
				temps++
				if _, err := os.Lstat(filepath.Join(stacks, j.Own, tmp)); err == nil {
					t.Errorf("%s exists before the journal that names it was written", tmp)
				}
			}
		}
		if temps != 6 { // three staged, three restore (the new file has none)
			t.Errorf("journal names %d temp files, want 6", temps)
		}
	})
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("no journal step")
	}
	txn.rollback()
}

// J9: a rollback removes only the temp files it journaled. A look-alike the
// request never touched survives, and nothing it made is left.
func TestStackTxnRollbackRemovesOnlyItsOwnTempFiles(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	lookalike := filepath.Join(stacks, "app", "conf", ".other.txt.portwing-0123456789ab")
	writeTestFile(t, lookalike, "someone else's\n", 0o600)
	before := txnTreeSnapshot(t, stacks)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	txn.rollback()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if got := readText(t, lookalike); got != "someone else's\n" {
		t.Fatalf("look-alike = %q", got)
	}
}

// J9: clearing the env file, crashed before the restore rename of a recovery
// retry, leaves no extra copy in the build context after recovery.
func TestRecoverClearEnvFileOnlyLeavesNoExtraCopy(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	before := txnTreeSnapshot(t, stacks)
	setTxnStep(t, func(step, _ string) {
		if step == "applied" {
			panic(txnCrash{})
		}
	})
	var txn stackTxn
	func() {
		defer func() {
			_ = recover()
			abandonTxn(&txn)
		}()
		_ = cm.removeEnvFileTxn(ComposeRequest{StackName: "app", ClearEnvFile: true}, &txn)
	}()
	setTxnStep(t, func(string, string) {})
	journalManager(stacks, state)
	// The one change was applied, so recovery keeps the removal.
	want := maps.Clone(before)
	delete(want, "app/.env.drydock")
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), want)
	if left := stagedTempFiles(t, stacks); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

// J10: a restore whose staged file vanished before the rename is a failure, not
// a success that costs the only backup.
func TestRecoverKeepsTheBackupWhenTheRestoreCantFinish(t *testing.T) {
	stacks, state := journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	crashAtStep(t, journalManager(stacks, state), "applied", 1)
	setTxnStep(t, func(string, string) {})

	// The restore temp disappears after it was synced.
	setTxnFsync(t, func(f *os.File) error {
		err := f.Sync()
		if strings.Contains(f.Name(), ".portwing-r") {
			_ = os.Remove(f.Name())
		}
		return err
	})
	logs := captureWarnings(t)
	journalManager(stacks, state)
	// A restore that was attempted and failed is a partial rollback.
	if !strings.Contains(logs.String(), "only partly rolled back") {
		t.Fatalf("no partial rollback line:\n%s", logs)
	}
	dir, _ := readTxnJournal(t, state)
	if backups, _ := filepath.Glob(filepath.Join(dir, "*.bak")); len(backups) == 0 {
		t.Fatal("the backups were discarded although a restore failed")
	}

	setTxnFsync(t, nil)
	journalManager(stacks, state)
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs after the retry = %v", left)
	}
}

// J10: a stack whose rollback is unresolved takes no operation, and takes the
// next one once the rollback has been finished.
func TestStackWithAnUnresolvedRollbackIsRefusedUntilItIsFinished(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	cm, stack, _ := guardFixture(t, "services:\n  a:\n    image: old\n", map[string]string{"conf/keep.txt": "old keep\n"})
	state := t.TempDir()
	cm.WithTxnDir(state)
	recordingCompose(t, cm)

	var txn stackTxn
	if err := cm.writeStackFilesTxn(ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "services: {}\n", "conf/keep.txt": "new keep\n"}}, &txn); err != nil {
		t.Fatal(err)
	}
	setTxnFsync(t, func(f *os.File) error {
		if strings.Contains(f.Name(), ".portwing-r") {
			return syscall.EIO
		}
		return f.Sync()
	})
	txn.rollback()
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the unresolved one kept", opDirs(t, state))
	}
	// Both files are still applied, which recovery would roll forward. Put one
	// back so the stack is the mix a partly finished rollback leaves.
	if err := os.WriteFile(filepath.Join(stack, "conf", "keep.txt"), []byte("old keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	req := ComposeRequest{StackName: "app", Operation: "up", Files: map[string]string{"conf/keep.txt": "newer keep\n"}}
	resp, err := cm.Execute(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || !strings.Contains(resp.Error, "could not be restored") {
		t.Fatalf("resp = %+v, want the stack refused", resp)
	}

	setTxnFsync(t, nil)
	resp, err = cm.Execute(t.Context(), req)
	if err != nil || !resp.Success {
		t.Fatalf("resp = %+v, err = %v, want the retry to succeed once the rollback finished", resp, err)
	}
	if got := readText(t, filepath.Join(stack, "compose.yaml")); got != "services:\n  a:\n    image: old\n" {
		t.Fatalf("compose.yaml = %q, want the previous revision back before the new request", got)
	}
	if got := readText(t, filepath.Join(stack, "conf", "keep.txt")); got != "newer keep\n" {
		t.Fatalf("conf/keep.txt = %q, want the new request applied", got)
	}
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs = %v", left)
	}
}

// J11: recovery leaves a transaction a live process holds, and finishes it once
// the holder is gone.
func TestRecoverSkipsALiveTransaction(t *testing.T) {
	stacks, state := journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	cm := journalManager(stacks, state)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	applied := txnTreeSnapshot(t, stacks)

	journalManager(stacks, state) // a second agent starting against the same state directory
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the live one kept", opDirs(t, state))
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), applied)

	txn.rollback()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
}

func TestRecoverSkipsAnOperationDirectoryNotYetPublished(t *testing.T) {
	stacks, state := journalFixture(t)
	tmp := filepath.Join(state, composeTxnDirName, "tmp-0123456789abcdef")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := lockOpDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	journalManager(stacks, state)
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("a locked, unpublished directory was removed: %v", err)
	}
	_ = lock.Close()
	journalManager(stacks, state)
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("an abandoned unpublished directory was kept: %v", err)
	}
}

// J12: a backup is bounded per file and per transaction.
func TestStackTxnBackupIsBounded(t *testing.T) {
	setLimits := func(t *testing.T, file, total int64) {
		of, ot := txnMaxBackupFile, txnMaxBackupTotal
		txnMaxBackupFile, txnMaxBackupTotal = file, total
		t.Cleanup(func() { txnMaxBackupFile, txnMaxBackupTotal = of, ot })
	}
	t.Run("one file", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		before := txnTreeSnapshot(t, stacks)
		setLimits(t, 8, 1<<20) // "old compose\n" is 12 bytes
		var txn stackTxn
		err := cm.writeStackFilesTxn(ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n"}}, &txn)
		if err == nil || !strings.Contains(err.Error(), "larger than") {
			t.Fatalf("err = %v, want the file refused", err)
		}
		txn.rollback()
		requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	})
	t.Run("the whole transaction", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		before := txnTreeSnapshot(t, stacks)
		setLimits(t, 1<<20, 20) // 12 + 10 bytes of old content
		var txn stackTxn
		err := cm.writeStackFilesTxn(ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n", "conf/keep.txt": "new\n"}}, &txn)
		if err == nil || !strings.Contains(err.Error(), "one transaction can back up") {
			t.Fatalf("err = %v, want the total refused", err)
		}
		txn.rollback()
		requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	})
	t.Run("a restore is bounded", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		before := txnTreeSnapshot(t, stacks)
		var txn stackTxn
		if err := applyJournalRequest(cm, &txn); err != nil {
			t.Fatal(err)
		}
		setLimits(t, 8, 1<<20)
		txn.rollback()
		if len(opDirs(t, state)) != 1 {
			t.Fatalf("op dirs = %v, want the unrestorable one kept", opDirs(t, state))
		}
		setLimits(t, 64<<20, 256<<20)
		journalManager(stacks, state)
		requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
		if left := opDirs(t, state); len(left) != 0 {
			t.Fatalf("op dirs after recovery = %v", left)
		}
	})
}

// J13: the plan has bounds, enforced before anything is staged.
func TestStackTxnPlanIsBounded(t *testing.T) {
	t.Run("file count", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		before := txnTreeSnapshot(t, stacks)
		orig := txnMaxChanges
		txnMaxChanges = 3
		t.Cleanup(func() { txnMaxChanges = orig })
		var txn stackTxn
		err := applyJournalRequest(cm, &txn)
		if err == nil || !strings.Contains(err.Error(), "more than the 3") {
			t.Fatalf("err = %v, want the file count refused", err)
		}
		txn.rollback()
		requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	})
	t.Run("directory count", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		before := txnTreeSnapshot(t, stacks)
		orig := txnMaxDirs
		txnMaxDirs = 2
		t.Cleanup(func() { txnMaxDirs = orig })
		var txn stackTxn
		err := cm.writeStackFilesTxn(ComposeRequest{StackName: "app", Files: map[string]string{"a/b/c/d.txt": "x"}}, &txn)
		if err == nil || !strings.Contains(err.Error(), "directories") {
			t.Fatalf("err = %v, want the directory count refused", err)
		}
		txn.rollback()
		requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	})
	t.Run("journal size", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		before := txnTreeSnapshot(t, stacks)
		orig := txnMaxJournal
		txnMaxJournal = 200
		t.Cleanup(func() { txnMaxJournal = orig })
		var txn stackTxn
		err := applyJournalRequest(cm, &txn)
		if err == nil || !strings.Contains(err.Error(), "too many files") {
			t.Fatalf("err = %v, want the journal size refused", err)
		}
		txn.rollback()
		requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	})
	t.Run("the plan is journaled once", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		writes := 0
		orig := txnRename
		txnRename = func(oldpath, newpath string) error {
			if filepath.Base(newpath) == txnJournalName {
				writes++
			}
			return os.Rename(oldpath, newpath)
		}
		t.Cleanup(func() { txnRename = orig })
		files := map[string]string{}
		for i := range 40 {
			files[fmt.Sprintf("many/f%02d.txt", i)] = "x"
		}
		var txn stackTxn
		if err := cm.writeStackFilesTxn(ComposeRequest{StackName: "app", Files: files}, &txn); err != nil {
			t.Fatal(err)
		}
		if writes != 2 { // the plan, then the plan again once the backups are durable
			t.Fatalf("%d journal writes for 40 files, want 2", writes)
		}
		txn.rollback()
	})
}

// J13: recovery reads a journal up to the limit and lists operation
// directories in batches.
func TestRecoverBoundsTheJournalAndListsInBatches(t *testing.T) {
	stacks, state := journalFixture(t)
	abs, _ := filepath.Abs(stacks)
	committed := map[string]any{"version": 2, "stacksDir": abs, "own": "app", "state": "committed", "backed": 0, "changes": []any{}, "dirs": []any{}}
	base := filepath.Join(state, composeTxnDirName)
	total := txnReadBatch*2 + 5
	for i := range total {
		op := filepath.Join(base, fmt.Sprintf("%016x", i+1))
		if err := os.MkdirAll(op, 0o700); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(committed)
		writeSealed(t, filepath.Join(op, txnJournalName), data)
	}
	big := filepath.Join(base, "ffffffffffffffff")
	if err := os.MkdirAll(big, 0o700); err != nil {
		t.Fatal(err)
	}
	huge := append([]byte(`{"version":2,"pad":"`), []byte(strings.Repeat("x", int(txnMaxJournal)))...)
	writeSealed(t, filepath.Join(big, txnJournalName), append(huge, []byte(`"}`)...))

	journalManager(stacks, state)

	left := opDirs(t, state)
	if len(left) != 1 || left[0] != "ffffffffffffffff" {
		t.Fatalf("op dirs after recovery = %d, %v; want only the oversized journal left", len(left), left)
	}
}

// J14: the previous owner is recorded from the source descriptor and given to
// the restored file. A failure to set it is logged and the restore goes on.
func TestStackTxnRestoreKeepsTheOwner(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	before := txnTreeSnapshot(t, stacks)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	_, j := readTxnJournal(t, state)
	for _, c := range j.Changes {
		if c.Backup == "" {
			continue
		}
		if !c.HasOwner || int(c.UID) != os.Getuid() {
			t.Errorf("%s records owner %v %d:%d, want uid %d", c.Rel, c.HasOwner, c.UID, c.GID, os.Getuid())
		}
	}

	var chowns [][2]int
	orig := txnChown
	txnChown = func(f *os.File, uid, gid int) error {
		chowns = append(chowns, [2]int{uid, gid})
		return syscall.EPERM
	}
	t.Cleanup(func() { txnChown = orig })
	txn.rollback()

	if len(chowns) != 3 { // the three files that existed before
		t.Fatalf("chown called %d times, want 3", len(chowns))
	}
	for _, c := range chowns {
		if c[0] != os.Getuid() {
			t.Errorf("chown to uid %d, want %d", c[0], os.Getuid())
		}
	}
	// EPERM is logged and the restore finishes.
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs = %v", left)
	}
}
