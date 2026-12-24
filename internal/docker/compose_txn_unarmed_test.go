// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Tests for the backups past the journal's armed count, which recovery must not
// give up unless the live file still holds what they hold.

var unarmedRequest = ComposeRequest{
	StackName: "app",
	Files:     map[string]string{"compose.yaml": "new compose\n", "conf/keep.txt": "new keep\n"},
}

// crashUpdate runs unarmedRequest and kills it at the step with that name, after
// skip earlier ones of it.
func crashUpdate(t *testing.T, cm *ComposeManager, name string, skip int) {
	t.Helper()
	setTxnStep(t, func(step, _ string) {
		if step != name {
			return
		}
		if skip == 0 {
			panic(txnCrash{})
		}
		skip--
	})
	var txn stackTxn
	defer func() {
		r := recover()
		if _, ok := r.(txnCrash); !ok {
			t.Fatalf("no crash at %q: %v", name, r)
		}
		abandonTxn(&txn)
		setTxnStep(t, func(string, string) {})
	}()
	if err := cm.updateStackTxn(unarmedRequest, &txn); err != nil {
		t.Fatalf("apply: %v", err)
	}
}

// damageBacked rewrites the journal with a lower armed count.
func damageBacked(t *testing.T, state string, backed int, to string) {
	t.Helper()
	op, j := readTxnJournal(t, state)
	j.Backed, j.State = backed, to
	gapsWriteJournal(t, op, j)
}

// backupsIn maps the backups in an operation directory to their content.
func backupsIn(t *testing.T, op string) map[string]string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(op, "*.bak"))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		got[filepath.Base(p)] = string(data)
	}
	return got
}

// recoverAndRequireRetained runs recovery and requires that it left the files
// under stacks as they were and moved the operation directory, backups and all, aside.
func recoverAndRequireRetained(t *testing.T, stacks, state string) {
	t.Helper()
	recoverAndRequireRetainedWatching(t, stacks, state, stacks)
}

// recoverAndRequireRetainedWatching checks that the files under watch are left.
func recoverAndRequireRetainedWatching(t *testing.T, stacks, state, watch string) {
	t.Helper()
	op, _ := readTxnJournal(t, state)
	backups := backupsIn(t, op)
	if len(backups) == 0 {
		t.Fatal("no backups to lose")
	}
	before := txnTreeSnapshot(t, watch)
	logs := captureSlog(t)
	journalManager(stacks, state)
	requireSameTxnTree(t, txnTreeSnapshot(t, watch), before)
	if dirs := opDirs(t, state); len(dirs) != 0 {
		t.Fatalf("op dirs = %v, want none\n%s", dirs, logs)
	}
	got := backupsIn(t, filepath.Join(state, txnRetainedDirName, filepath.Base(op)))
	for name, want := range backups {
		if got[name] != want {
			t.Errorf("retained %s = %q, want %q", name, got[name], want)
		}
	}
	if !strings.Contains(logs.String(), "changed after an interrupted update, nothing restored") {
		t.Errorf("no warning naming the stack:\n%s", logs)
	}
}

func TestRecoveryKeepsTheBackupsOfAJournalCountingTooFew(t *testing.T) {
	for _, tc := range []struct {
		name   string
		backed int
		state  string
	}{
		{"applying, none", 0, txnApplying},
		{"applying, one of two", 1, txnApplying},
		{"rolling back, none", 0, txnRollingBack},
		{"rolling back, one of two", 1, txnRollingBack},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stacks, state := journalFixture(t)
			crashUpdate(t, journalManager(stacks, state), "applied", 1)
			damageBacked(t, state, tc.backed, tc.state)
			recoverAndRequireRetained(t, stacks, state)
		})
	}
}

// A crash while the backups are being made, then someone else's work on the
// stack: the backups are kept.
func TestRecoveryKeepsUnarmedBackupsOfAStackChangedSince(t *testing.T) {
	replace := func(t *testing.T, path string, with func() error) {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if with != nil {
			if err := with(); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, app string)
	}{
		{"edited", func(t *testing.T, app string) {
			path := filepath.Join(app, "compose.yaml")
			if err := os.WriteFile(path, []byte("someone else's\n"), 0o640); err != nil {
				t.Fatal(err)
			}
		}},
		{"edited at the same length", func(t *testing.T, app string) {
			path := filepath.Join(app, "compose.yaml")
			if err := os.WriteFile(path, []byte("OLD COMPOSE\n"), 0o640); err != nil {
				t.Fatal(err)
			}
		}},
		{"removed", func(t *testing.T, app string) { replace(t, filepath.Join(app, "compose.yaml"), nil) }},
		{"now a directory", func(t *testing.T, app string) {
			path := filepath.Join(app, "compose.yaml")
			replace(t, path, func() error { return os.Mkdir(path, 0o750) })
		}},
		{"now a link to the same content", func(t *testing.T, app string) {
			path := filepath.Join(app, "compose.yaml")
			replace(t, path, func() error {
				if err := os.WriteFile(filepath.Join(app, "copy"), []byte("old compose\n"), 0o640); err != nil {
					return err
				}
				return os.Symlink("copy", path)
			})
		}},
		{"stack directory removed", func(t *testing.T, app string) {
			if err := os.RemoveAll(app); err != nil {
				t.Fatal(err)
			}
		}},
		{"stack directory now a file", func(t *testing.T, app string) {
			if err := os.RemoveAll(app); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(app, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stacks, state := journalFixture(t)
			crashUpdate(t, journalManager(stacks, state), "backup", 1)
			tc.change(t, filepath.Join(stacks, "app"))
			recoverAndRequireRetained(t, stacks, state)
		})
	}
}

func TestRecoveryKeepsUnarmedBackupsWhenTheStackBecomesALink(t *testing.T) {
	stacks, state := journalFixture(t)
	crashUpdate(t, journalManager(stacks, state), "backup", 1)
	app := filepath.Join(stacks, "app")
	moved := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(app, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, app); err != nil {
		t.Fatal(err)
	}
	recoverAndRequireRetainedWatching(t, stacks, state, moved)
}

// A different directory in the stack's place that holds the same files loses
// nothing with the backups, so the transaction is retired as before.
func TestRecoveryRetiresWhenAReplacedStackHoldsTheSameFiles(t *testing.T) {
	stacks, state := journalFixture(t)
	crashUpdate(t, journalManager(stacks, state), "backup", 1)
	app := filepath.Join(stacks, "app")
	moved := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(app, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(app, os.DirFS(moved)); err != nil {
		t.Fatal(err)
	}
	journalManager(stacks, state)
	if dirs := opDirs(t, state); len(dirs) != 0 {
		t.Fatalf("op dirs = %v, want none", dirs)
	}
	requireNothingRetained(t, state)
}

// A stack directory the transaction made can be gone with nothing armed in it
// and a backup past the armed count: the backup is all there is.
func TestMissingCreatedStackKeepsAnUnarmedBackup(t *testing.T) {
	stacks, state := journalFixture(t)
	abs, err := filepath.Abs(stacks)
	if err != nil {
		t.Fatal(err)
	}
	op := seedJournal(t, state, map[string]any{
		"version": 2, "stacksDir": abs, "own": "ghost", "ownId": map[string]any{"dev": 1, "ino": 2},
		"ownCreated": true, "state": "applying", "backed": 1,
		"changes": []any{
			map[string]any{"rel": "new.yml", "backup": "", "staged": ".portwing-0000000000a1"},
			map[string]any{"rel": "compose.yaml", "backup": "0001.bak", "restore": ".portwing-r0000000000a2"},
		},
		"dirs": []any{},
	})
	if err := os.WriteFile(filepath.Join(op, "0001.bak"), []byte("old compose\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	recoverAndRequireRetained(t, stacks, state)
}

// A file or backup that can't be read says nothing, so the transaction waits.
func TestRecoveryWaitsWhenAnUnarmedFileCantBeRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(t *testing.T, stacks, op string) (mend func())
	}{
		{"the stack file", func(t *testing.T, _, _ string) func() {
			orig := txnOpenPinned
			txnOpenPinned = func(*os.File, string) (*os.File, error) { return nil, syscall.EIO }
			t.Cleanup(func() { txnOpenPinned = orig })
			return func() { txnOpenPinned = orig }
		}},
		{"the backup", func(t *testing.T, _, op string) func() {
			gapsSkipAsRoot(t)
			return chmodForTest(t, filepath.Join(op, "0000.bak"), 0, 0o600)
		}},
		{"the stack directory", func(t *testing.T, stacks, _ string) func() {
			gapsSkipAsRoot(t)
			return chmodForTest(t, filepath.Join(stacks, "app"), 0, 0o750)
		}},
		{"the backup's entry", func(t *testing.T, _, op string) func() {
			gapsSkipAsRoot(t)
			// Listable, so the journal's names are checked, but not searchable.
			// The journal itself is read before the mode matters.
			orig := txnReadJournal
			data, err := orig(op)
			if err != nil {
				t.Fatal(err)
			}
			txnReadJournal = func(string) ([]byte, error) { return data, nil }
			t.Cleanup(func() { txnReadJournal = orig })
			return chmodForTest(t, op, 0o400, 0o700)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stacks, state := journalFixture(t)
			crashUpdate(t, journalManager(stacks, state), "backup", 1)
			before := txnTreeSnapshot(t, stacks)
			op, _ := readTxnJournal(t, state)
			mend := tc.fail(t, stacks, op)
			logs := captureSlog(t)
			journalManager(stacks, state)
			mend()
			if !strings.Contains(logs.String(), "the journal stays pending") {
				t.Errorf("not reported as pending:\n%s", logs)
			}
			if dirs := opDirs(t, state); len(dirs) != 1 {
				t.Fatalf("op dirs = %v, want the pending one\n%s", dirs, logs)
			}
			requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
			journalManager(stacks, state)
			if dirs := opDirs(t, state); len(dirs) != 0 {
				t.Fatalf("op dirs after the file could be read = %v, want none", dirs)
			}
			requireNothingRetained(t, state)
		})
	}
}

// chmodForTest sets path to mode until the returned func, or the test's end,
// sets it back.
func chmodForTest(t *testing.T, path string, mode, back os.FileMode) func() {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	mend := func() { _ = os.Chmod(path, back) }
	t.Cleanup(mend)
	return mend
}

func requireNothingRetained(t *testing.T, state string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(state, txnRetainedDirName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovery retained the transaction: %v", err)
	}
}

// twicePlanned is a transaction planned twice, which a request never is: the
// first plan replaces conf/keep.txt and compose.yaml.
func twicePlanned(t *testing.T, cm *ComposeManager) *stackTxn {
	t.Helper()
	txn := &stackTxn{}
	if _, err := txn.open(cm); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { abandonTxn(txn) })
	if err := txn.setOwn("app"); err != nil {
		t.Fatal(err)
	}
	planAndApply(t, txn, "plan one\n", "conf/keep.txt", "compose.yaml")
	return txn
}

func planAndApply(t *testing.T, txn *stackTxn, data string, rels ...string) {
	t.Helper()
	files := make([]txnFile, len(rels))
	for i, rel := range rels {
		files[i] = txnFile{rel: rel, staged: true, data: []byte(data)}
	}
	first, err := txn.begin(files)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range txn.changes[first:] {
		if err := txn.stageFile(c, []byte(data), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := txn.replace(c); err != nil {
			t.Fatal(err)
		}
	}
}

// failSecondPlan begins a second plan that backs up compose.yaml, which the
// first one wrote, and then fails on the next backup.
func failSecondPlan(t *testing.T, txn *stackTxn) {
	t.Helper()
	limit := txnMaxBackupTotal
	txnMaxBackupTotal = txn.bytes + int64(len("plan one\n"))
	defer func() { txnMaxBackupTotal = limit }()
	_, err := txn.begin([]txnFile{
		{rel: "compose.yaml", staged: true, data: []byte("plan two\n")},
		{rel: ".env.drydock"},
	})
	if err == nil {
		t.Fatal("the second plan armed")
	}
}

// A rollback's own restore makes a file differ from the backup a later, unarmed
// plan made of it. The earlier change holds the original, so recovery finishes.
func TestRecoveryFinishesARestoreOfATwicePlannedTransaction(t *testing.T) {
	// crash rolls the transaction back and panics at the point arm sets up.
	crash := func(t *testing.T, txn *stackTxn, arm func()) {
		t.Helper()
		arm()
		defer func() {
			if _, ok := recover().(txnCrash); !ok {
				t.Fatal("the rollback did not crash")
			}
			abandonTxn(txn)
			setTxnStep(t, func(string, string) {})
			setTxnFsync(t, nil)
		}()
		txn.rollback()
	}
	for _, tc := range []struct {
		name string
		arm  func(t *testing.T)
		keep string
	}{
		{"after the restore", func(t *testing.T) {
			setTxnStep(t, func(step, _ string) {
				if step == "restored" {
					panic(txnCrash{})
				}
			})
		}, "old keep\n"},
		{"between two files of the restore", func(t *testing.T) {
			restores := 0
			setTxnFsync(t, func(f *os.File) error {
				if strings.HasPrefix(filepath.Base(f.Name()), txnTempPrefix+txnRestoreKind) {
					if restores++; restores == 2 {
						panic(txnCrash{})
					}
				}
				return f.Sync()
			})
		}, "plan one\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stacks, state := journalFixture(t)
			before := txnTreeSnapshot(t, stacks)
			txn := twicePlanned(t, journalManager(stacks, state))
			failSecondPlan(t, txn)
			crash(t, txn, func() { tc.arm(t) })
			for rel, want := range map[string]string{"compose.yaml": "old compose\n", "conf/keep.txt": tc.keep} {
				got, err := os.ReadFile(filepath.Join(stacks, "app", rel))
				if err != nil || string(got) != want {
					t.Fatalf("after the crash %s = %q, %v; want %q", rel, got, err, want)
				}
			}
			op, j := readTxnJournal(t, state)
			if j.Backed != 2 || backupsIn(t, op)["0002.bak"] != "plan one\n" {
				t.Fatalf("backed = %d, backups = %v", j.Backed, backupsIn(t, op))
			}
			journalManager(stacks, state)
			requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
			if dirs := opDirs(t, state); len(dirs) != 0 {
				t.Fatalf("op dirs = %v, want none", dirs)
			}
			requireNothingRetained(t, state)
		})
	}
}

// With the count lowered into the first of two plans, the first change naming a
// file still guards its original.
func TestRecoveryKeepsTheOriginalsOfADamagedTwicePlannedJournal(t *testing.T) {
	for _, backed := range []int{0, 1} {
		stacks, state := journalFixture(t)
		txn := twicePlanned(t, journalManager(stacks, state))
		planAndApply(t, txn, "plan two\n", "compose.yaml")
		abandonTxn(txn)
		damageBacked(t, state, backed, txnApplying)
		op, _ := readTxnJournal(t, state)
		if got := backupsIn(t, op); got["0000.bak"] != "old keep\n" || got["0001.bak"] != "old compose\n" {
			t.Fatalf("backups = %v", got)
		}
		recoverAndRequireRetained(t, stacks, state)
	}
}

// A refused journal's log says which stack it was and how many files, bounded.
func TestRefusedJournalNamesItsStack(t *testing.T) {
	own := "bad\n\x1b[31mstack/" + strings.Repeat("n", 4*logNameBytes)
	for _, tc := range []struct {
		name    string
		message string
		set     func(t *testing.T, j *txnJournal, op string)
		files   int
	}{
		{"invalid", "compose transaction journal is not one this version can use, left alone", func(_ *testing.T, j *txnJournal, _ string) {
			j.Version = 99
		}, 2},
		{"too many changes", "compose transaction journal is not one this version can use, left alone", func(t *testing.T, _ *txnJournal, _ string) {
			limit := txnMaxChanges
			txnMaxChanges = 1
			t.Cleanup(func() { txnMaxChanges = limit })
		}, 1},
		{"unnamed backup", "compose transaction journal is not one this version can use, left alone", func(t *testing.T, _ *txnJournal, op string) {
			if err := os.WriteFile(filepath.Join(op, "0007.bak"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, 2},
		{"listing error", "compose transaction directory can't be listed, left alone", func(t *testing.T, _ *txnJournal, op string) {
			orig := txnReadDirBatch
			txnReadDirBatch = func(d *os.File, n int) ([]os.DirEntry, error) {
				if d.Name() == op {
					return nil, io.ErrClosedPipe
				}
				return orig(d, n)
			}
			t.Cleanup(func() { txnReadDirBatch = orig })
		}, 2},
		{"unknown state", "compose transaction has an unknown state, left alone", func(_ *testing.T, j *txnJournal, _ string) {
			j.State = "paused"
		}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stacks, state := journalFixture(t)
			abs, err := filepath.Abs(stacks)
			if err != nil {
				t.Fatal(err)
			}
			op := seedJournal(t, state, nil)
			j := gapsJournal(abs, txnApplying)
			j.Own = own
			j.Changes = []stackChange{{Rel: "a.yml"}, {Rel: "b.yml"}}
			tc.set(t, &j, op)
			gapsWriteJournal(t, op, j)

			var buf bytes.Buffer
			orig := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
			t.Cleanup(func() { slog.SetDefault(orig) })
			journalManager(stacks, state)

			var entry struct {
				Msg   string `json:"msg"`
				Stack string `json:"stack"`
				Files int    `json:"files"`
			}
			for line := range strings.Lines(buf.String()) {
				if err := json.Unmarshal([]byte(line), &entry); err != nil {
					t.Fatal(err)
				}
				if entry.Msg == tc.message {
					break
				}
			}
			if entry.Msg != tc.message {
				t.Fatalf("no %q in:\n%s", tc.message, &buf)
			}
			if entry.Stack != boundLog(own, logNameBytes) || len(entry.Stack) > logNameBytes || strings.ContainsAny(entry.Stack, "\n\x1b") {
				t.Errorf("stack = %q", entry.Stack)
			}
			if entry.Files != tc.files {
				t.Errorf("files = %d, want %d", entry.Files, tc.files)
			}
		})
	}
}
