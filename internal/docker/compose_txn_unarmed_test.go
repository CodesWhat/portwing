// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unicode"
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
	crashRequest(t, cm, unarmedRequest, name, skip)
}

// crashRequest is crashUpdate for another request.
func crashRequest(t *testing.T, cm *ComposeManager, req ComposeRequest, name string, skip int) {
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
	if err := cm.updateStackTxn(req, &txn); err != nil {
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

func TestRecoveryKeepsTheBackupsOfAJournalCountingNone(t *testing.T) {
	for _, state := range []string{txnApplying, txnRollingBack} {
		t.Run(state, func(t *testing.T) {
			stacks, dir := journalFixture(t)
			crashUpdate(t, journalManager(stacks, dir), "applied", 1)
			damageBacked(t, dir, 0, state)
			recoverAndRequireRetained(t, stacks, dir)
		})
	}
}

// requireRefused runs recovery and requires that it refused the journal: the
// stacks, the journal and its backups are all left where they were.
func requireRefused(t *testing.T, stacks, state, why string) {
	t.Helper()
	op, _ := readTxnJournal(t, state)
	backups := backupsIn(t, op)
	if len(backups) == 0 {
		t.Fatal("no backups to lose")
	}
	before := txnTreeSnapshot(t, stacks)
	journal := txnTreeSnapshot(t, op)
	logs := captureSlog(t)
	cm := journalManager(stacks, state)
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if dirs := opDirs(t, state); len(dirs) != 1 {
		t.Fatalf("op dirs = %v, want the refused one\n%s", dirs, logs)
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, op), journal)
	requireNothingRetained(t, state)
	if !strings.Contains(logs.String(), why) {
		t.Errorf("not refused for %q:\n%s", why, logs)
	}
	requireAdmitted(t, cm, stacks)
}

// requireAdmitted requires that the app stack takes an operation.
func requireAdmitted(t *testing.T, cm *ComposeManager, stacks string) {
	t.Helper()
	base, err := canonicalStackLockPath(stacks)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := cm.lockStackAdmitted(t.Context(), filepath.Join(base, "app"))
	if err != nil {
		t.Fatalf("the stack is held: %v", err)
	}
	unlock()
}

// A count of some of the changes is one no transaction writes. After a crash
// between two renames it would leave every counted change applied, and the
// update would be kept and the first original given up.
func TestRecoveryRefusesAJournalCountingSomeChanges(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  ComposeRequest
	}{
		{"two replaced files", unarmedRequest},
		{"a created file not counted", ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n", "zz/new.txt": "n\n"}}},
		{"the env file's removal not counted", ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n"}, ClearEnvFile: true}},
	} {
		for _, state := range []string{txnApplying, txnRollingBack} {
			t.Run(tc.name+" "+state, func(t *testing.T) {
				stacks, dir := journalFixture(t)
				crashRequest(t, journalManager(stacks, dir), tc.req, "applied", 0)
				damageBacked(t, dir, 1, state)
				requireRefused(t, stacks, dir, "the backup count is out of range")
			})
		}
	}
}

// A file listed twice, the first time as created, puts the original's only
// backup on a change that neither count judges by it.
func TestRecoveryRefusesAJournalListingAFileTwice(t *testing.T) {
	for _, backed := range []int{0, 2} {
		for _, state := range []string{txnApplying, txnRollingBack} {
			t.Run(fmt.Sprintf("backed %d %s", backed, state), func(t *testing.T) {
				stacks, dir := journalFixture(t)
				// Two files in one directory, so their temp files are beside both.
				req := ComposeRequest{StackName: "app", Files: map[string]string{"conf/keep.txt": "new\n", "conf/other.txt": "new\n"}}
				crashRequest(t, journalManager(stacks, dir), req, "applied", 1)
				op, j := readTxnJournal(t, dir)
				// The writes are in no fixed order: make the first change a
				// creation of the second one's file.
				first, second := &j.Changes[0], j.Changes[1]
				if err := os.Remove(filepath.Join(op, first.Backup)); err != nil {
					t.Fatal(err)
				}
				*first = stackChange{Rel: second.Rel, Staged: first.Staged, Hashed: true, Applied: second.Applied}
				j.Backed, j.State = backed, state
				gapsWriteJournal(t, op, j)
				requireRefused(t, stacks, dir, "a file is changed twice")
			})
		}
	}
}

// The hash decides whether a file still holds what its backup holds, whatever
// length the journal recorded for a backup that was never counted.
func TestRecoveryRetiresDespiteAWrongRecordedBackupSize(t *testing.T) {
	stacks, state := journalFixture(t)
	crashUpdate(t, journalManager(stacks, state), "backup", 1)
	op, j := readTxnJournal(t, state)
	wrong := int64(9999)
	for i := range j.Changes {
		j.Changes[i].BackupSize = &wrong
	}
	j.State = txnRollingBack
	gapsWriteJournal(t, op, j)
	before := txnTreeSnapshot(t, stacks)
	journalManager(stacks, state)
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if dirs := opDirs(t, state); len(dirs) != 0 {
		t.Fatalf("op dirs = %v, want none", dirs)
	}
	requireNothingRetained(t, state)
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

// With nothing counted there is nothing to undo, so a file or backup that can't
// be read moves the transaction aside instead of holding the stack.
func TestRecoveryRetainsWhenAnUnarmedFileCantBeRead(t *testing.T) {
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
			// Found again where it was retained.
			return chmodForTest(t, filepath.Join(op, "0000.bak"), 0, 0o600)
		}},
		{"the stack directory", func(t *testing.T, stacks, _ string) func() {
			gapsSkipAsRoot(t)
			return chmodForTest(t, filepath.Join(stacks, "app"), 0, 0o750)
		}},
		{"a name too long to open", func(t *testing.T, _, op string) func() {
			data, err := os.ReadFile(filepath.Join(op, txnJournalName))
			if err != nil {
				t.Fatal(err)
			}
			var j txnJournal
			if err := json.Unmarshal(data, &j); err != nil {
				t.Fatal(err)
			}
			j.Changes[0].Rel = strings.Repeat("x", 300)
			j.Changes[0].Restore = filepath.Base(j.Changes[0].Restore)
			j.Changes[0].Staged = filepath.Base(j.Changes[0].Staged)
			gapsWriteJournal(t, op, j)
			return func() {}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stacks, state := journalFixture(t)
			crashUpdate(t, journalManager(stacks, state), "backup", 1)
			before := txnTreeSnapshot(t, stacks)
			op, _ := readTxnJournal(t, state)
			mend := tc.fail(t, stacks, op)
			logs := captureSlog(t)
			cm := journalManager(stacks, state)
			if !strings.Contains(logs.String(), "can't be checked against an interrupted update's backups") {
				t.Errorf("not reported:\n%s", logs)
			}
			if dirs := opDirs(t, state); len(dirs) != 0 {
				t.Fatalf("op dirs = %v, want none\n%s", dirs, logs)
			}
			requireAdmitted(t, cm, stacks)
			mend()
			// chmod followed the backup to where it was retained.
			retained := filepath.Join(state, txnRetainedDirName, filepath.Base(op))
			if info, err := os.Stat(filepath.Join(retained, "0000.bak")); err != nil {
				t.Fatal(err)
			} else if info.Mode().Perm() == 0 {
				if err := os.Chmod(filepath.Join(retained, "0000.bak"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := backupsIn(t, retained); len(got) != 2 {
				t.Errorf("retained backups = %v, want both", got)
			}
			requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
		})
	}
}

// A backup that can't be looked up is an error, not a missing backup, which would
// let the directory be retired.
func TestUnarmedChangedReportsABackupItCantLookUp(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	writeTestFile(t, file, "x", 0o600)
	j := &txnJournal{Changes: []stackChange{{Rel: "compose.yaml", Backup: backupName(0)}}}
	if changed, err := unarmedChanged(nil, file, j); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("unarmedChanged() = %v, %v, want ENOTDIR", changed, err)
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

// Journal fields reach the log bounded and without control characters, however
// long they are on disk.
func TestRecoveryBoundsJournalFieldsInLogs(t *testing.T) {
	big := "\x1b[31m\n" + strings.Repeat("s", 1<<20)
	for _, tc := range []struct {
		name string
		set  func(j *txnJournal)
	}{
		{"state", func(j *txnJournal) { j.State = big }},
		{"stacksDir", func(j *txnJournal) { j.StacksDir = "/" + big }},
		{"rel", func(j *txnJournal) { j.Changes[0].Rel = big }},
		{"own", func(j *txnJournal) { j.Own = big }},
		{"own of a counted journal", func(j *txnJournal) { j.Own, j.Backed, j.OwnID = big, 1, &dirID{Dev: 1, Ino: 1} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stacks, state := journalFixture(t)
			abs, err := filepath.Abs(stacks)
			if err != nil {
				t.Fatal(err)
			}
			op := seedJournal(t, state, nil)
			if err := os.WriteFile(filepath.Join(op, "0000.bak"), []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			j := gapsJournal(abs, txnApplying)
			j.Changes = []stackChange{{Rel: "a.yml", Backup: "0000.bak", Staged: ".portwing-0000000000a1", Restore: ".portwing-r0000000000a1"}}
			tc.set(&j)
			gapsWriteJournal(t, op, j)
			logs := captureJSONSlog(t)
			journalManager(stacks, state)
			if logs.Len() == 0 || logs.Len() > 16<<10 {
				t.Fatalf("logged %d bytes", logs.Len())
			}
			for line := range strings.Lines(logs.String()) {
				var entry map[string]any
				if err := json.Unmarshal([]byte(line), &entry); err != nil {
					t.Fatal(err)
				}
				for key, value := range entry {
					if text, ok := value.(string); ok && strings.ContainsFunc(text, unicode.IsControl) {
						t.Errorf("a control character reached %s: %q", key, text)
					}
				}
			}
		})
	}
}

// captureJSONSlog is captureSlog with a line of JSON per entry.
func captureJSONSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(orig) })
	return &buf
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
			j.Changes = []stackChange{{Rel: "a.yml", Staged: ".portwing-0000000000a1"}, {Rel: "b.yml", Staged: ".portwing-0000000000b2"}}
			tc.set(t, &j, op)
			gapsWriteJournal(t, op, j)

			buf := captureJSONSlog(t)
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
				t.Fatalf("no %q in:\n%s", tc.message, buf)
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

// Clear-env's is the only removal planned. A damaged name on it reads as a file
// already removed, which would keep the update and give up the old compose.yaml.
func TestRecoveryRefusesADamagedRemovalName(t *testing.T) {
	stacks, state := journalFixture(t)
	req := ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n"}, ClearEnvFile: true}
	crashRequest(t, journalManager(stacks, state), req, "applied", 0)
	op, j := readTxnJournal(t, state)
	last := &j.Changes[len(j.Changes)-1]
	if last.Rel != ".env.drydock" || last.Staged != "" {
		t.Fatalf("last change = %+v, want the env file's removal", *last)
	}
	last.Rel = ".env.drydocl"
	gapsWriteJournal(t, op, j)
	requireRefused(t, stacks, state, "stages nothing")
}

func TestJournalValidateRefusesARemovalThatIsNotTheEnvFiles(t *testing.T) {
	for _, tc := range []struct {
		rel string
		ok  bool
	}{
		{".env.drydock", true},
		{"compose.yaml", false},
		{".env.drydocl", false},
		{".ENV.DRYDOCK", false},
		{"conf/.env.drydock", false},
	} {
		t.Run(tc.rel, func(t *testing.T) {
			j := txnJournal{Version: txnJournalVersion, Own: "app", Changes: []stackChange{{Rel: tc.rel}}}
			err := j.validate()
			if tc.ok && err != nil {
				t.Fatalf("validate() = %v, want accepted", err)
			}
			if !tc.ok && (err == nil || !strings.Contains(err.Error(), "stages nothing")) {
				t.Fatalf("validate() = %v, want refused", err)
			}
		})
	}
}
