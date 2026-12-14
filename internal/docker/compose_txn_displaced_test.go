// SPDX-License-Identifier: MIT

package docker

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// These tests swap the txn hooks, so none of them runs in parallel.

func setBeforeDisplace(t *testing.T, fn func(rel string)) {
	t.Helper()
	orig := txnBeforeDisplace
	txnBeforeDisplace = fn
	t.Cleanup(func() { txnBeforeDisplace = orig })
}

// displacedIn lists the displaced entries below dir, by path below dir, with
// their content.
func displacedIn(t *testing.T, dir string) map[string]string {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	found := map[string]string{}
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !strings.HasPrefix(d.Name(), displacedPrefix) {
			return nil
		}
		data, err := fs.ReadFile(root.FS(), path)
		if err != nil {
			return err
		}
		found[path] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// workloadSaves makes the write a workload does between the check and the
// replace: it saves the file in place, the way an editor or a deployer would.
func workloadSaves(t *testing.T, stack string, saves map[string]string) {
	t.Helper()
	setBeforeDisplace(t, func(rel string) {
		if data, ok := saves[rel]; ok {
			if err := os.WriteFile(filepath.Join(stack, rel), []byte(data), 0o600); err != nil {
				t.Errorf("the workload's save of %s failed: %v", rel, err)
			}
		}
	})
}

func requireDisplaced(t *testing.T, stack string, wantDir map[string]string) {
	t.Helper()
	got := displacedIn(t, stack)
	if len(got) != len(wantDir) {
		t.Fatalf("displaced entries = %v, want one for each of %v", got, wantDir)
	}
	for dir, content := range wantDir {
		found := false
		for rel, data := range got {
			if filepath.Dir(rel) == dir && data == content {
				found = true
			}
		}
		if !found {
			t.Fatalf("no displaced entry in %q holds %q: %v", dir, content, got)
		}
	}
}

// A workload saves a stack file after recovery classified it and before the
// restore replaces it: the restored file is in place and the save is beside it.
func TestRecoveryKeepsAFileSavedBetweenClassifyAndRestore(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	app := filepath.Join(stacks, "app")
	workloadSaves(t, app, map[string]string{
		// A file the update replaced, and one it added and recovery removes.
		"conf/keep.txt": "workload save\n",
		"a/b/c.conf":    "workload created\n",
	})
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireStackFile(t, stacks, ".env.drydock", "OLD=1\n")
	requireNoStackFile(t, stacks, "a/b/c.conf")
	requireNoDisplaced(t, app)
	requireKeptCopies(t, state, map[string]string{"conf/keep.txt": "workload save\n", "a/b/c.conf": "workload created\n"})
	requireRetired(t, state, logs, "was changed while the update was being undone", "stack=app", "file=conf/keep.txt", "file=a/b/c.conf", "retained="+filepath.Join(state, txnRetainedDirName)+string(filepath.Separator))
	if left := stagedTempFiles(t, app); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

// The same race in a live rollback, which doesn't classify anything.
func TestRollbackKeepsAFileSavedBeforeItIsReplaced(t *testing.T) {
	cm, dir := txnFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("old\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	req := ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n", "a/b/c.conf": "x\n"}}
	var txn stackTxn
	if err := cm.writeStackFilesTxn(req, &txn); err != nil {
		t.Fatal(err)
	}
	workloadSaves(t, dir, map[string]string{"compose.yaml": "workload save\n", "a/b/c.conf": "workload created\n"})
	logs := captureWarnings(t)
	txn.rollback()
	if got := readText(t, filepath.Join(dir, "compose.yaml")); got != "old\n" {
		t.Fatalf("compose.yaml = %q after the rollback", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "a", "b", "c.conf")); err == nil {
		t.Fatal("the file the update added survived the rollback")
	}
	requireDisplaced(t, dir, map[string]string{".": "workload save\n", "a/b": "workload created\n"})
	for _, want := range []string{"was changed while the update was being undone", "file=compose.yaml", "file=a/b/c.conf"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("log missing %q:\n%s", want, logs)
		}
	}
}

// Nothing saved in between: nothing is left beside the restored files, and the
// restore is silent about it.
func TestRestoreLeavesNoDisplacedEntryWhenNothingChanged(t *testing.T) {
	t.Run("recovery", func(t *testing.T) {
		stacks, state := crashApplied(t)
		revertTail(t, stacks)
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
		requireNoStackFile(t, stacks, "a/b/c.conf")
		if got := displacedIn(t, filepath.Join(stacks, "app")); len(got) != 0 {
			t.Fatalf("displaced entries = %v", got)
		}
		requireRetired(t, state, logs)
		if strings.Contains(logs.String(), "displaced") {
			t.Fatalf("unexpected warning:\n%s", logs)
		}
	})
	t.Run("rollback", func(t *testing.T) {
		cm, dir := txnFixture(t)
		if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("old\n"), 0o640); err != nil {
			t.Fatal(err)
		}
		req := ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n", "a/b/c.conf": "x\n"}}
		var txn stackTxn
		if err := cm.writeStackFilesTxn(req, &txn); err != nil {
			t.Fatal(err)
		}
		txn.rollback()
		if got := displacedIn(t, dir); len(got) != 0 {
			t.Fatalf("displaced entries = %v", got)
		}
		if got := readText(t, filepath.Join(dir, "compose.yaml")); got != "old\n" {
			t.Fatalf("compose.yaml = %q", got)
		}
	})
}

// A save that holds a state the journal knows (here the original's bytes, which
// the restore writes anyway) costs nothing, so nothing is kept.
func TestRestoreDropsADisplacedEntryHoldingAKnownState(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	workloadSaves(t, filepath.Join(stacks, "app"), map[string]string{"conf/keep.txt": "old keep\n"})
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	if got := displacedIn(t, filepath.Join(stacks, "app")); len(got) != 0 {
		t.Fatalf("displaced entries = %v", got)
	}
	requireRetired(t, state, logs)
}

// A directory where a restored file belongs is moved aside too, and kept.
func TestRestoreKeepsADirectoryThatTookTheFilesName(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	app := filepath.Join(stacks, "app")
	setBeforeDisplace(t, func(rel string) {
		if rel != "conf/keep.txt" {
			return
		}
		if err := os.Remove(filepath.Join(app, rel)); err != nil {
			t.Error(err)
		}
		if err := os.Mkdir(filepath.Join(app, rel), 0o750); err != nil {
			t.Error(err)
		}
	})
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	var kept string
	entries, err := os.ReadDir(filepath.Join(app, "conf"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), displacedPrefix) && e.IsDir() {
			kept = e.Name()
		}
	}
	if kept == "" {
		t.Fatalf("the directory was not kept: %v", entries)
	}
	requireRetired(t, state, logs, "displaced=conf/"+kept)
}

// A crash between the move aside and the restore is finished by the next
// recovery: unchanged copies go, changed ones stay and are reported.
func TestRecoveryFinishesAFileMovedAsideBeforeACrash(t *testing.T) {
	crashAfterAside := func(t *testing.T, stacks, state, target, save string) {
		t.Helper()
		app := filepath.Join(stacks, "app")
		current := ""
		setBeforeDisplace(t, func(rel string) {
			current = rel
			if rel == target && save != "" {
				if err := os.WriteFile(filepath.Join(app, rel), []byte(save), 0o600); err != nil {
					t.Error(err)
				}
			}
		})
		setTxnStep(t, func(step, _ string) {
			if step == "displaced" && current == target {
				panic(txnCrash{})
			}
		})
		func() {
			defer func() {
				if _, ok := recover().(txnCrash); !ok {
					t.Fatal("recovery did not reach the move aside")
				}
			}()
			journalManager(stacks, state)
		}()
		setBeforeDisplace(t, func(string) {})
		setTxnStep(t, func(string, string) {})
		if len(opDirs(t, state)) != 1 {
			t.Fatalf("op dirs = %v, want the interrupted one", opDirs(t, state))
		}
		// Files restored before the crash have their copies still beside them,
		// unsettled, and so has the one the crash cut off.
		found := false
		for rel := range displacedIn(t, app) {
			found = found || filepath.Dir(rel) == filepath.Dir(target)
		}
		if !found {
			t.Fatalf("no displaced entry beside %s: %v", target, displacedIn(t, app))
		}
	}

	t.Run("a replaced file, unchanged", func(t *testing.T) {
		stacks, state := crashApplied(t)
		revertTail(t, stacks)
		crashAfterAside(t, stacks, state, "conf/keep.txt", "")
		requireNoStackFile(t, stacks, "conf/keep.txt")
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
		requireStackFile(t, stacks, "compose.yaml", "old compose\n")
		requireNoStackFile(t, stacks, "a/b/c.conf")
		if got := displacedIn(t, filepath.Join(stacks, "app")); len(got) != 0 {
			t.Fatalf("displaced entries = %v", got)
		}
		requireRetired(t, state, logs)
	})
	t.Run("a replaced file, changed", func(t *testing.T) {
		stacks, state := crashApplied(t)
		revertTail(t, stacks)
		crashAfterAside(t, stacks, state, "conf/keep.txt", "workload save\n")
		requireNoStackFile(t, stacks, "conf/keep.txt")
		logs := captureWarnings(t)
		journalManager(stacks, state)
		// The save is back under its name, and the stack is left as another
		// writer changed it.
		requireStackFile(t, stacks, "conf/keep.txt", "workload save\n")
		if got := displacedIn(t, filepath.Join(stacks, "app")); len(got) != 0 {
			t.Fatalf("displaced entries = %v", got)
		}
		requireKept(t, state, logs, "nothing restored", "conf/keep.txt")
	})
	t.Run("a removed file, unchanged", func(t *testing.T) {
		stacks, state := crashApplied(t)
		revertTail(t, stacks)
		crashAfterAside(t, stacks, state, "a/b/c.conf", "")
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireNoStackFile(t, stacks, "a/b/c.conf")
		requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
		if got := displacedIn(t, filepath.Join(stacks, "app")); len(got) != 0 {
			t.Fatalf("displaced entries = %v", got)
		}
		requireRetired(t, state, logs)
	})
	t.Run("a removed file, changed", func(t *testing.T) {
		stacks, state := crashApplied(t)
		revertTail(t, stacks)
		crashAfterAside(t, stacks, state, "a/b/c.conf", "workload created\n")
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireNoStackFile(t, stacks, "a/b/c.conf")
		requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
		requireNoDisplaced(t, filepath.Join(stacks, "app"))
		requireKeptCopies(t, state, map[string]string{"a/b/c.conf": "workload created\n"})
		requireRetired(t, state, logs, "was changed while the update was being undone", "file=a/b/c.conf")
	})
}

// Only the displaced entries of an operation are its own: another name that
// starts the same way is left alone, and so is an entry of a change no journal
// lists.
func TestRecoveryLeavesOtherDisplacedLookingNamesAlone(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	app := filepath.Join(stacks, "app")
	others := map[string]string{
		filepath.Join(app, displacedPrefix+"ffffffffffffffff-0"): "another operation\n",
		filepath.Join(app, displacedPrefix+"notanumber"):         "not a copy\n",
		filepath.Join(app, "conf", displacedPrefix+"x-1"):        "no operation\n",
	}
	for path, data := range others {
		writeTestFile(t, path, data, 0o600)
	}
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireRetired(t, state, logs)
	for path, data := range others {
		if got := readText(t, path); got != data {
			t.Fatalf("%s = %q, want it untouched", path, got)
		}
	}
}

// A displaced entry sits in the stack directory but is no stack file: the guard
// reads the files the request selects and nothing else.
func TestGuardIgnoresDisplacedEntries(t *testing.T) {
	cm, stack, _ := guardFixture(t, "services:\n  web:\n    image: x\n", map[string]string{
		displacedPrefix + "0123456789abcdef-0":              "services:\n  web:\n    env_file: /etc/passwd\n",
		displacedPrefix + "0123456789abcdef-1/compose.yaml": "services:\n  web:\n    build: /\n",
	})
	plan, err := runGuard(t, cm, guardReq(), "app")
	if err != nil {
		t.Fatalf("the guard refused a stack with displaced entries: %v", err)
	}
	for _, f := range plan.files {
		if strings.Contains(f, displacedPrefix) {
			t.Fatalf("the plan names a displaced entry: %v", plan.files)
		}
	}
	if len(plan.files) != 1 || filepath.Base(plan.files[0]) != "compose.yaml" || !strings.HasPrefix(plan.files[0], stack) {
		t.Fatalf("plan files = %v, want only the stack's compose.yaml", plan.files)
	}
}

func setLinkat(t *testing.T, fn func(olddirfd int, oldpath string, newdirfd int, newpath string, flags int) error) {
	t.Helper()
	orig := txnLinkat
	txnLinkat = fn
	t.Cleanup(func() { txnLinkat = orig })
}

// A filesystem that can't make a hard link gets the restore by rename, after
// the move aside, and still keeps the save.
func TestRestoreWithoutHardLinksStillKeepsTheSave(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	setLinkat(t, func(int, string, int, string, int) error { return unix.EPERM })
	workloadSaves(t, filepath.Join(stacks, "app"), map[string]string{"conf/keep.txt": "workload save\n"})
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireNoDisplaced(t, filepath.Join(stacks, "app"))
	requireKeptCopies(t, state, map[string]string{"conf/keep.txt": "workload save\n"})
	requireRetired(t, state, logs, "file=conf/keep.txt")
}

// A restore that can't take the name after moving the file aside puts the file
// back, and leaves the journal for another attempt.
func TestRestoreThatCantTakeTheNamePutsTheFileBack(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	calls := 0
	setLinkat(t, func(od int, op string, nd int, np string, flags int) error {
		// The first link of the restore finds the name taken, the second fails.
		if np == "keep.txt" {
			calls++
			switch calls {
			case 1:
				return unix.EEXIST
			case 2:
				return unix.EIO
			}
		}
		return unix.Linkat(od, op, nd, np, flags)
	})
	logs := captureWarnings(t)
	journalManager(stacks, state)
	// The applied file is back where it was, and the operation is pending.
	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	if got := displacedIn(t, filepath.Join(stacks, "app")); len(got) != 0 {
		t.Fatalf("displaced entries = %v", got)
	}
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the pending one", opDirs(t, state))
	}
	if !strings.Contains(logs.String(), "restoring a compose stack file failed") {
		t.Fatalf("no failure logged:\n%s", logs)
	}
	// With links working again the next recovery finishes.
	setLinkat(t, unix.Linkat)
	logs = captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireRetired(t, state, logs)
}

// A name that is taken again each time the file is moved aside is given up on.
func TestRestoreGivesUpOnAFileThatKeepsComingBack(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	setLinkat(t, func(od int, op string, nd int, np string, flags int) error {
		if np == "keep.txt" {
			return unix.EEXIST
		}
		return unix.Linkat(od, op, nd, np, flags)
	})
	logs := captureWarnings(t)
	journalManager(stacks, state)
	if !strings.Contains(logs.String(), "was replaced again each time it was moved aside") {
		t.Fatalf("no failure logged:\n%s", logs)
	}
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the pending one", opDirs(t, state))
	}
}

// A restore that can't take the name, whose put-back fails too, leaves the
// file's only copy as the displaced entry. Settling the pass must not delete it
// as "unchanged": the retry puts it back, and the restore then goes through.
func TestRestoreThatCantPutTheFileBackKeepsTheDisplacedEntry(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	app := filepath.Join(stacks, "app")
	calls := 0
	setLinkat(t, func(od int, op string, nd int, np string, flags int) error {
		// The restore finds the name taken, then every link of keep.txt fails,
		// the put-back included.
		if np == "keep.txt" {
			calls++
			if calls == 1 {
				return unix.EEXIST
			}
			return unix.EIO
		}
		return unix.Linkat(od, op, nd, np, flags)
	})
	logs := captureWarnings(t)
	journalManager(stacks, state)
	if !strings.Contains(logs.String(), "restoring a compose stack file failed") {
		t.Fatalf("no failure logged:\n%s", logs)
	}
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the pending one", opDirs(t, state))
	}
	// The applied copy is the displaced entry, and nothing else holds it.
	requireNoStackFile(t, stacks, "conf/keep.txt")
	requireDisplaced(t, app, map[string]string{"conf": "new keep\n"})

	// With links working again the retry finds the entry, puts it back, and
	// restores the file.
	setLinkat(t, unix.Linkat)
	logs = captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	if got := displacedIn(t, app); len(got) != 0 {
		t.Fatalf("displaced entries = %v", got)
	}
	requireRetired(t, state, logs)
}

// A crash after the restored file was linked in, before the displaced entry
// was settled, and then the workload deletes the restored file: the stack must
// not get the applied copy back from the entry.
func TestRecoveryDoesNotPutBackAnEntryOverAFileDeletedAfterItsRestore(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	var order []string
	setBeforeDisplace(t, func(rel string) { order = append(order, rel) })
	journalManager(stacks, state)
	// Run it again from the start, crashing as the restore reaches the file
	// after conf/keep.txt, which has by then been restored and not settled.
	stacks, state = crashApplied(t)
	revertTail(t, stacks)
	app := filepath.Join(stacks, "app")
	after := ""
	for k, rel := range order {
		if rel == "conf/keep.txt" && k+1 < len(order) {
			after = order[k+1]
		}
	}
	if after == "" {
		t.Skipf("nothing is restored after conf/keep.txt: %v", order)
	}
	setBeforeDisplace(t, func(rel string) {
		if rel == after {
			panic(txnCrash{})
		}
	})
	func() {
		defer func() {
			if _, ok := recover().(txnCrash); !ok {
				t.Fatal("recovery did not reach the next file")
			}
		}()
		journalManager(stacks, state)
	}()
	setBeforeDisplace(t, func(string) {})
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	kept := false
	for rel, data := range displacedIn(t, app) {
		kept = kept || (filepath.Dir(rel) == "conf" && data == "new keep\n")
	}
	if !kept {
		t.Fatalf("no displaced entry holds the applied conf/keep.txt: %v", displacedIn(t, app))
	}

	// The workload removes the restored file.
	if err := os.Remove(filepath.Join(app, "conf", "keep.txt")); err != nil {
		t.Fatal(err)
	}
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireNoStackFile(t, stacks, "conf/keep.txt")
	if strings.Contains(logs.String(), "kept as they are") {
		t.Fatalf("the stack was rolled forward:\n%s", logs)
	}
}
