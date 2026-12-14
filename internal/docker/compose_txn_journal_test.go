// SPDX-License-Identifier: MIT

package docker

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// These tests swap txnStep, so none of them runs in parallel.

type txnCrash struct{}

func setTxnStep(t *testing.T, fn func(step, opDir string)) {
	t.Helper()
	orig := txnStep
	txnStep = fn
	t.Cleanup(func() { txnStep = orig })
}

// abandonTxn releases what a transaction holds the way a killed process does:
// its descriptors and its lock go, and nothing is cleaned up.
func abandonTxn(txn *stackTxn) {
	for _, c := range []io.Closer{txn.stack, txn.pin, txn.lock, txn.root} {
		if c == nil || reflect.ValueOf(c).IsNil() {
			continue
		}
		_ = c.Close()
	}
}

// setTxnFsync swaps the fsync hook, nil restoring the real one.
func setTxnFsync(t *testing.T, fn func(*os.File) error) {
	t.Helper()
	orig := txnFsync
	if fn == nil {
		fn = func(f *os.File) error { return f.Sync() }
	}
	txnFsync = fn
	t.Cleanup(func() { txnFsync = orig })
}

// journalFixture is a stacks directory with one stack, app, holding files the
// transaction will replace and remove, plus a state directory for journals.
func journalFixture(t *testing.T) (stacks, state string) {
	t.Helper()
	base := t.TempDir()
	stacks = filepath.Join(base, "stacks")
	state = filepath.Join(base, "state")
	files := map[string]struct {
		data string
		mode os.FileMode
	}{
		"app/compose.yaml":     {"old compose\n", 0o640},
		"app/.env.drydock":     {"OLD=1\n", 0o600},
		"app/conf/keep.txt":    {"old keep\n", 0o644},
		"app/conf/other.txt":   {"untouched\n", 0o600},
		"sibling/compose.yaml": {"sibling\n", 0o600},
	}
	for rel, f := range files {
		path := filepath.Join(stacks, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(f.data), f.mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, f.mode); err != nil {
			t.Fatal(err)
		}
	}
	return stacks, state
}

func journalManager(stacks, state string) *ComposeManager {
	cm := &ComposeManager{stacksDir: stacks}
	return cm.WithTxnDir(state)
}

// txnTreeSnapshot lists every directory and file under dir with the file's
// permission bits and content, so two revisions compare exactly.
func txnTreeSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	got := map[string]string{}
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			got[path+"/"] = "dir"
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := fs.ReadFile(root.FS(), path)
		if err != nil {
			return err
		}
		got[path] = fmt.Sprintf("%04o %q", info.Mode().Perm(), data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func requireSameTxnTree(t *testing.T, got, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	for k, v := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("unexpected %s = %q", k, v)
		}
	}
}

// applyJournalRequest replaces two files, creates a file in a new directory,
// rewrites and then clears the env file: every kind of change the transaction
// makes.
func applyJournalRequest(cm *ComposeManager, txn *stackTxn) error {
	req := ComposeRequest{
		StackName: "app",
		Files: map[string]string{
			"compose.yaml":  "new compose\n",
			"conf/keep.txt": "new keep\n",
			"a/b/c.conf":    "created\n",
		},
		EnvVars: map[string]string{"NEW": "1"},
	}
	if err := cm.writeStackFilesTxn(req, txn); err != nil {
		return err
	}
	return cm.removeEnvFileTxn(ComposeRequest{StackName: "app"}, txn)
}

func opDirs(t *testing.T, state string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(state, composeTxnDirName))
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

// crashAt runs the request and panics at the n'th step the transaction reports
// (0-based), abandoning it the way a killed process would. It returns how many
// steps were seen.
func crashAt(t *testing.T, cm *ComposeManager, n int) (steps []string) {
	t.Helper()
	setTxnStep(t, func(step, _ string) {
		steps = append(steps, step)
		if len(steps)-1 == n {
			panic(txnCrash{})
		}
	})
	var txn stackTxn
	defer func() {
		r := recover()
		if r != nil {
			if _, ok := r.(txnCrash); !ok {
				panic(r)
			}
		}
		abandonTxn(&txn)
	}()
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if err := txn.commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	return steps
}

func TestStackTxnCrashAtEveryStepRecoversThePreviousRevision(t *testing.T) {
	// A run that never crashes tells how many steps there are.
	stacks, state := journalFixture(t)
	total := len(crashAt(t, journalManager(stacks, state), -1))
	if total < 10 {
		t.Fatalf("only %d steps reported", total)
	}
	applied := txnTreeSnapshot(t, stacks)
	// The request applies in two phases that share one journal. From the end of
	// the first phase every journaled file is at its applied state, except
	// between the second phase's "armed" step and its rename, where the file
	// it is about to change is still original. A crash while every file is
	// applied rolls forward (whole-stack rule 2); a crash in a mix of original
	// and applied files, or with everything original, restores the previous
	// revision.
	probeStacks, probeState := journalFixture(t)
	probe := crashAt(t, journalManager(probeStacks, probeState), -1)
	phase1End, lastArmed, lastApplied := -1, -1, -1
	for i, s := range probe {
		switch s {
		case "journal":
			if phase1End < 0 && i > 0 && lastApplied >= 0 {
				phase1End = i - 1
			}
		case "armed":
			lastArmed = i
		case "applied":
			lastApplied = i
		}
	}
	if phase1End < 0 {
		t.Fatalf("no second phase in %v", probe)
	}
	// What the stack holds once the first phase is applied: the env file is
	// rewritten there and only removed by the second phase.
	phase1Stacks, phase1State := journalFixture(t)
	crashAt(t, journalManager(phase1Stacks, phase1State), phase1End)
	phase1 := txnTreeSnapshot(t, phase1Stacks)

	for n := range total {
		t.Run(fmt.Sprintf("step %d", n), func(t *testing.T) {
			stacks, state := journalFixture(t)
			before := txnTreeSnapshot(t, stacks)
			steps := crashAt(t, journalManager(stacks, state), n)
			if len(steps) != n+1 {
				t.Fatalf("crashed after %d steps, wanted %d", len(steps), n+1)
			}
			if len(opDirs(t, state)) != 1 {
				t.Fatalf("op dirs after the crash = %v, want one", opDirs(t, state))
			}

			// A fresh manager, as after a restart.
			journalManager(stacks, state)
			want := before
			switch {
			case n >= lastApplied:
				// Every file was applied: the recovery keeps the new revision.
				want = applied
			case n >= phase1End && n < lastArmed:
				want = phase1
			}
			requireSameTxnTree(t, txnTreeSnapshot(t, stacks), want)
			if left := opDirs(t, state); len(left) != 0 {
				t.Fatalf("op dirs after recovery = %v", left)
			}
		})
	}
}

func TestStackTxnCrashWhileCommittingIsCleanedUp(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)

	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	applied := txnTreeSnapshot(t, stacks)
	setTxnStep(t, func(step, _ string) {
		if step == "committed" {
			panic(txnCrash{})
		}
	})
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("commit did not reach the committed step")
			}
			abandonTxn(&txn)
		}()
		_ = txn.commit()
	}()
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the committed one", opDirs(t, state))
	}

	journalManager(stacks, state)
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), applied)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs after recovery = %v", left)
	}
	if got := readText(t, filepath.Join(stacks, "app", "compose.yaml")); got != "new compose\n" {
		t.Fatalf("compose.yaml = %q, a committed stack must keep its new files", got)
	}
}

func TestStackTxnBackupsStayOutOfTheStack(t *testing.T) {
	cases := map[string]func(stacks, state string) *ComposeManager{
		"state directory": journalManager,
		"no state directory": func(stacks, _ string) *ComposeManager {
			return &ComposeManager{stacksDir: stacks}
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			stacks, state := journalFixture(t)
			cm := build(stacks, state)
			before := txnTreeSnapshot(t, stacks)

			var opDir string
			setTxnStep(t, func(_, dir string) { opDir = dir })
			var txn stackTxn
			if err := applyJournalRequest(cm, &txn); err != nil {
				t.Fatal(err)
			}
			if opDir == "" || pathWithin(stacks, opDir) {
				t.Fatalf("op dir %q is inside the stacks directory %q", opDir, stacks)
			}
			if backups, _ := filepath.Glob(filepath.Join(opDir, "*.bak")); len(backups) == 0 {
				t.Fatal("no backup in the op dir")
			}
			if name == "state directory" && filepath.Dir(opDir) != filepath.Join(state, composeTxnDirName) {
				t.Fatalf("op dir %q is not under the state directory", opDir)
			}
			// Nothing in the stack, which is the build context, is a backup.
			err := filepath.WalkDir(stacks, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if strings.Contains(d.Name(), "bak") || strings.Contains(d.Name(), ".portwing-") || d.Name() == txnJournalName {
					t.Errorf("%s is in the stack while the transaction is open", path)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}

			txn.rollback()
			requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
			if _, err := os.Stat(opDir); !os.IsNotExist(err) {
				t.Fatalf("op dir survived the rollback: %v", err)
			}
		})
	}
}

func TestStackTxnCommitRemovesTheOpDir(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	applied := txnTreeSnapshot(t, stacks)
	if err := txn.commit(); err != nil {
		t.Fatal(err)
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), applied)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs after commit = %v", left)
	}
}

func TestRecoverComposeTxnsLeavesAnotherStacksDirectoryAlone(t *testing.T) {
	stacks, state := journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	crashAt(t, journalManager(stacks, state), 6)
	crashed := txnTreeSnapshot(t, stacks)
	if len(crashed) == len(before) && fmt.Sprint(crashed) == fmt.Sprint(before) {
		t.Fatal("the crash left the stack unchanged, so the test shows nothing")
	}

	other := t.TempDir()
	journalManager(other, state)
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the other stack's journal kept", opDirs(t, state))
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), crashed)
	if len(txnTreeSnapshot(t, other)) != 1 { // only the root directory itself
		t.Fatalf("the other stacks directory was changed: %v", txnTreeSnapshot(t, other))
	}

	journalManager(stacks, state)
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs after recovery = %v", left)
	}
}

func TestRecoverComposeTxnsHandlesUnusableOpDirs(t *testing.T) {
	stacks, state := journalFixture(t)
	txnDir := filepath.Join(state, composeTxnDirName)
	mk := func(name, journal string) string {
		dir := filepath.Join(txnDir, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if journal != "" {
			if err := os.WriteFile(filepath.Join(dir, txnJournalName), []byte(journal), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	abs, err := filepath.Abs(stacks)
	if err != nil {
		t.Fatal(err)
	}
	noJournal := mk("0000000000000001", "")
	garbage := mk("0000000000000002", "{not json")
	future := mk("0000000000000003", `{"version":99}`)
	escape := mk("0000000000000004", fmt.Sprintf(`{"version":2,"stacksDir":%q,"own":"app","state":"applying","backed":1,"ownId":{"dev":1,"ino":1},"changes":[{"rel":"compose.yaml","backup":"../../x","restore":".compose.yaml.portwing-r1"}],"dirs":[]}`, abs))
	unknown := mk("0000000000000005", fmt.Sprintf(`{"version":2,"stacksDir":%q,"own":"app","state":"weird","changes":[],"dirs":[]}`, abs))
	// A directory that isn't an operation directory is never entered: the name
	// is the only thing that says a directory is the journal's own.
	foreign := mk("not-an-op", fmt.Sprintf(`{"version":2,"stacksDir":%q,"own":"app","state":"committed","changes":[],"dirs":[]}`, abs))
	before := txnTreeSnapshot(t, stacks)

	journalManager(stacks, state)

	if _, err := os.Stat(noJournal); !os.IsNotExist(err) {
		t.Errorf("an op dir with no journal was kept: %v", err)
	}
	for name, dir := range map[string]string{"garbage": garbage, "future": future, "escape": escape, "unknown": unknown, "foreign": foreign} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("%s op dir was removed: %v", name, err)
		}
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
}

func TestRecoverComposeTxnsRetriesAnIncompleteRollback(t *testing.T) {
	probe, probeState := journalFixture(t)
	total := len(crashAt(t, journalManager(probe, probeState), -1))
	stacks, state := journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	// Crash after every change was applied, then put one file back as it was:
	// a stack with every file applied rolls forward, a mix is restored.
	crashAt(t, journalManager(stacks, state), total-2)
	revertCompose(t, stacks)

	// A restore that fails keeps the op dir for the next start.
	setTxnStep(t, func(string, string) {})
	setTxnFsync(t, func(*os.File) error { return fmt.Errorf("disk full") })
	journalManager(stacks, state)
	setTxnFsync(t, nil)
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the unfinished one kept", opDirs(t, state))
	}

	journalManager(stacks, state)
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs after recovery = %v", left)
	}
}

func TestExecuteRegistryLoginFailureRestoresTheStack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	cm, stack, _ := guardFixture(t, "services:\n  a:\n    image: old\n", map[string]string{"conf/keep.txt": "old keep\n"})
	state := t.TempDir()
	cm.WithTxnDir(state)
	recordingCompose(t, cm)

	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte("#!/bin/sh\necho denied >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(filepath.ListSeparator)+os.Getenv("PATH"))
	before := txnTreeSnapshot(t, stack)

	resp, err := cm.Execute(t.Context(), ComposeRequest{
		StackName: "app",
		Operation: "up",
		Files: map[string]string{
			"compose.yaml":  "services:\n  b:\n    image: new\n",
			"conf/keep.txt": "new keep\n",
			"conf/new.txt":  "created\n",
		},
		RegistryAuth: &RegistryAuth{Server: "registry.example.com", Username: "u", Password: "p"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || !strings.Contains(resp.Error, "registry login") {
		t.Fatalf("resp = %+v, want a registry login failure", resp)
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, stack), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs after the failed login = %v", left)
	}
}
