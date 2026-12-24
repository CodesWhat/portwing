// SPDX-License-Identifier: MIT

package docker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// numbered gives each change with a restore file the backup a writer would.
func numbered(changes []stackChange) []stackChange {
	out := slices.Clone(changes)
	for i := range out {
		if out[i].Restore != "" {
			out[i].Backup = backupName(i)
		}
	}
	return out
}

func backedBy(c stackChange, backup string) stackChange {
	c.Backup = backup
	return c
}

// A corrupt journal must not cost the stack a file: recovery refuses it and
// keeps the journal and backups.
func TestRecoveryRefusesAJournalThatWouldLoseStackFiles(t *testing.T) {
	sum := func(s string) string {
		h := sha256.Sum256([]byte(s))
		return hex.EncodeToString(h[:])
	}
	size := func(s string) *int64 {
		n := int64(len(s))
		return &n
	}
	change := func(rel, staged, restore string) stackChange {
		return stackChange{
			Rel: rel, Backup: backupName(0), Mode: 0o600, Staged: staged, Restore: restore,
			Hashed: true, Applied: sum("new\n"), AppliedSize: size("new\n"), BackupSize: size("old\n"),
		}
	}
	compose := change("compose.yaml", ".portwing-0000000000a1", ".portwing-r0000000000a1")
	second := backedBy(change("b.yaml", ".portwing-0000000000b2", ".portwing-r0000000000b2"), backupName(1))
	blank := compose
	blank.Backup = ""
	blankBoth := blank
	blankBoth.Restore = ""
	type refusal struct {
		name    string
		state   string
		changes []stackChange
		files   map[string]string
		backups map[string]string
	}
	cases := []refusal{
		{
			name:    "a temp name is a live file the update never touched",
			state:   txnApplying,
			changes: []stackChange{change("compose.yaml", "data.db", ".portwing-r0000000000a1")},
			files:   map[string]string{"compose.yaml": "old\n", "data.db": "live"},
			backups: map[string]string{backupName(0): "old\n"},
		},
		{
			name:    "two changes share a backup of the same size",
			state:   txnRollingBack,
			changes: []stackChange{compose, change("b.yaml", ".portwing-0000000000b2", ".portwing-r0000000000b2")},
			files:   map[string]string{"compose.yaml": "new\n", "b.yaml": "new\n"},
			backups: map[string]string{backupName(0): "old\n", backupName(1): "OLD\n"},
		},
		{
			name:  "two changes name each other's backup",
			state: txnRollingBack,
			changes: []stackChange{
				backedBy(compose, backupName(1)),
				backedBy(change("b.yaml", ".portwing-0000000000b2", ".portwing-r0000000000b2"), backupName(0)),
			},
			files:   map[string]string{"compose.yaml": "new\n", "b.yaml": "new\n"},
			backups: map[string]string{backupName(0): "old\n", backupName(1): "OLD\n"},
		},
	}
	// A journal that lost a backup's name, or the change that named it.
	both := map[string]string{backupName(0): "old\n", backupName(1): "OLD\n"}
	mixed := map[string]string{"compose.yaml": "new\n", "b.yaml": "OLD\n"}
	applied := map[string]string{"compose.yaml": "new\n", "b.yaml": "new\n"}
	for _, state := range []string{txnApplying, txnRollingBack} {
		cases = append(cases,
			refusal{"a blank backup, " + state, state, []stackChange{blank, second}, mixed, both},
			refusal{"a blank backup and restore, " + state, state, []stackChange{blankBoth, second}, mixed, both},
			refusal{"a dropped change, " + state, state, []stackChange{compose}, applied, both},
		)
	}
	cases = append(cases, refusal{"a dropped change, " + txnCommitted, txnCommitted, []stackChange{compose}, applied, both})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stacks, state := t.TempDir(), t.TempDir()
			app := filepath.Join(stacks, "app")
			opDir := filepath.Join(state, composeTxnDirName, "0123456789abcdef")
			for _, d := range []string{app, opDir} {
				if err := os.MkdirAll(d, 0o750); err != nil {
					t.Fatal(err)
				}
			}
			info, err := os.Stat(app)
			if err != nil {
				t.Fatal(err)
			}
			id, ok := dirIDOf(info)
			if !ok {
				t.Skip("directory identities are not available")
			}
			journal, err := json.Marshal(txnJournal{
				Version: txnJournalVersion, StacksDir: stacks, Own: "app", OwnID: &id,
				State: tc.state, Backed: len(tc.changes), Changes: tc.changes, Dirs: []string{},
			})
			if err != nil {
				t.Fatal(err)
			}
			for name, content := range tc.files {
				writeTestFile(t, filepath.Join(app, name), content, 0o600)
			}
			for name, content := range tc.backups {
				writeTestFile(t, filepath.Join(opDir, name), content, 0o600)
			}
			sealed := string(sealJournal(journal))
			writeTestFile(t, filepath.Join(opDir, txnJournalName), sealed, 0o600)

			journalManager(stacks, state).RecoverComposeTxns()

			for name, content := range tc.files {
				requireStackFile(t, stacks, name, content)
			}
			for name, content := range tc.backups {
				if got := readText(t, filepath.Join(opDir, name)); got != content {
					t.Fatalf("backup %s = %q, want %q", name, got, content)
				}
			}
			if got := readText(t, filepath.Join(opDir, txnJournalName)); got != sealed {
				t.Fatalf("the refused journal was rewritten: %s", got)
			}
		})
	}
}

func TestJournalTempAndBackupNames(t *testing.T) {
	const (
		s1, r1 = ".portwing-0123456789ab", ".portwing-r0123456789ab"
		s2, r2 = ".portwing-abcdef012345", ".portwing-rabcdef012345"
	)
	change := func(rel, staged, restore string) stackChange {
		return stackChange{Rel: rel, Staged: staged, Restore: restore}
	}
	backed := func(rel, backup, restore string) stackChange {
		return stackChange{Rel: rel, Backup: backup, Restore: restore}
	}
	one := func(staged, restore string) []stackChange {
		return numbered([]stackChange{change("conf/a.yml", staged, restore)})
	}
	for _, tc := range []struct {
		name    string
		changes []stackChange
		ok      bool
	}{
		{"temps beside their file", one("conf/"+s1, "conf/"+r1), true},
		{"no temps", numbered([]stackChange{change(".env.drydock", "", "")}), true},
		{"backups of their own", []stackChange{backed("a", backupName(0), r1), backed("b", backupName(1), r2)}, true},
		{"no backup twice", []stackChange{change("a", s1, ""), change("b", s2, "")}, true},
		{"staged is any name", one("conf/data.db", ""), false},
		{"restore is any name", one("", "conf/data.db"), false},
		{"staged in the stack directory", one(s1, ""), false},
		{"restore in a lower directory", one("", "conf/sub/"+r1), false},
		{"staged in a directory spelled differently", one("Conf/"+s1, ""), false},
		{"staged not a clean path", one("conf//"+s1, ""), false},
		{"staged with the restore kind", one("conf/"+r1, ""), false},
		{"restore with the staged kind", one("", "conf/"+s1), false},
		{"suffix too short", one("conf/.portwing-0123456789a", ""), false},
		{"suffix too long", one("conf/.portwing-0123456789abc", ""), false},
		{"suffix not hex", one("conf/.portwing-0123456789ag", ""), false},
		{"suffix in upper case", one("conf/.portwing-0123456789AB", ""), false},
		{"text before the prefix", one("conf/x.portwing-0123456789ab", ""), false},
		{"text after the suffix", one("", "conf/"+r1+".bak"), false},
		{"prefix is the directory", one("conf/.portwing-/0123456789ab", ""), false},
		{"a displaced entry", one("conf/.portwing-displaced-0123456789abcdef-0", ""), false},
		{"staged named twice", []stackChange{change("a", s1, ""), change("b", s1, "")}, false},
		{"restore named twice", numbered([]stackChange{change("a", "", r1), change("b", "", r1)}), false},
		{"temp named twice across directory case", []stackChange{change("conf/a", "conf/"+s1, ""), change("Conf/b", "Conf/"+s1, "")}, false},
		{"backup after a change without one", []stackChange{change("a", s1, ""), backed("b", backupName(1), r2)}, true},
		{"backups swapped", []stackChange{backed("a", backupName(1), r1), backed("b", backupName(0), r2)}, false},
		{"backups numbered from one", []stackChange{backed("a", backupName(1), r1)}, false},
		{"backup outside the operation directory", []stackChange{backed("a", "../"+backupName(0), r1)}, false},
		{"backup without a restore file", []stackChange{backed("a", backupName(0), "")}, false},
		{"restore without a backup", []stackChange{change("a", "", r1)}, false},
		{"two changes share a backup", []stackChange{backed("a", backupName(0), r1), backed("b", backupName(0), r2)}, false},
		{"one file listed twice", []stackChange{backed("a", backupName(0), r1), backed("a", backupName(1), r2)}, false},
		{"one file's two listings share a backup", []stackChange{backed("a", backupName(0), r1), backed("a", backupName(0), r2)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Only the env file's removal stages nothing, so every other case
			// stages something and is judged on what it names.
			for i, c := range tc.changes {
				if c.Staged == "" && c.Rel != ".env.drydock" {
					tc.changes[i].Staged = filepath.Join(filepath.Dir(c.Rel), fmt.Sprintf(".portwing-%012x", i+1))
				}
			}
			j := &txnJournal{Version: txnJournalVersion, Own: "app", Changes: tc.changes}
			if err := j.validate(); (err == nil) != tc.ok {
				t.Fatalf("validate() = %v, want accepted %v", err, tc.ok)
			}
		})
	}
}

// Every journal of every kind of update has to pass, at every step, or recovery
// would leave the update applied.
func TestJournalsOfEveryUpdateShapeAreValid(t *testing.T) {
	long := strings.Repeat("n", 251) + ".yml"
	nested := "conf/" + strings.Repeat("d", 255) + "/" + long
	like := map[string]string{
		".portwing-0123456789ab": "s\n", ".portwing-r0123456789ab": "r\n",
		"conf/.portwing-0123456789ab": "c\n",
	}
	files := func(names ...string) map[string]string {
		m := map[string]string{}
		for _, n := range names {
			m[n] = "new\n"
		}
		return m
	}
	for _, tc := range []struct {
		name  string
		stack string
		old   map[string]string
		req   ComposeRequest
	}{
		{name: "first deploy", stack: "fresh", req: ComposeRequest{Files: files("compose.yaml", "conf/a.yml"), EnvVars: map[string]string{"N": "1"}}},
		{name: "replace and create", old: files("compose.yaml", ".env.drydock"), req: ComposeRequest{Files: files("compose.yaml", "new.yml"), EnvVars: map[string]string{"N": "1"}}},
		{name: "subdirectories", old: files("conf/a.yml"), req: ComposeRequest{Files: files("conf/a.yml", "conf/b.yml", "deep/er/c.yml")}},
		{name: "names near the limit", old: files(long), req: ComposeRequest{Files: files(long, nested)}},
		{name: "uploads named like temp files", old: like, req: ComposeRequest{Files: like}},
		{name: "clear env only", old: files(".env.drydock"), req: ComposeRequest{ClearEnvFile: true}},
		{name: "clear env with uploads", old: files("compose.yaml", ".env.drydock"), req: ComposeRequest{Files: files("compose.yaml"), ClearEnvFile: true}},
	} {
		for _, end := range []string{"commit", "rollback"} {
			t.Run(tc.name+" then "+end, func(t *testing.T) {
				cm, dir := txnFixture(t)
				cm.WithTxnDir(t.TempDir())
				for name, content := range tc.old {
					writeTestFile(t, filepath.Join(dir, name), content, 0o600)
				}
				states := map[string]int{}
				real := txnStep
				t.Cleanup(func() { txnStep = real })
				txnStep = func(step, opDir string) {
					data, err := os.ReadFile(filepath.Join(opDir, txnJournalName))
					if err != nil {
						t.Errorf("journal at %s: %v", step, err)
						return
					}
					var j txnJournal
					if body, err := openJournal(data); err != nil {
						t.Errorf("journal at %s: %v", step, err)
					} else if err := json.Unmarshal(body, &j); err != nil {
						t.Errorf("journal at %s: %v", step, err)
					} else if err := j.validate(); err != nil {
						t.Errorf("journal at %s: %v\n%s", step, err, data)
					}
					states[j.State]++
				}
				req := tc.req
				req.StackName = "app"
				if tc.stack != "" {
					req.StackName = tc.stack
				}
				var txn stackTxn
				if err := cm.updateStackTxn(req, &txn); err != nil {
					t.Fatal(err)
				}
				want := txnCommitted
				if end == "commit" {
					if err := txn.commit(); err != nil {
						t.Fatal(err)
					}
				} else {
					txn.rollback()
					want = txnRollingBack
				}
				if states[txnApplying] == 0 || states[want] == 0 {
					t.Fatalf("journals read by state = %v, want applying and %s", states, want)
				}
			})
		}
	}
}

// A listing that fails says nothing about the backups: the transaction is held,
// and finished once the directory can be listed.
func TestRecoveryWaitsForTheOperationDirectoryListing(t *testing.T) {
	stacks, state := journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	crashMidApply(t, stacks, state)
	orig := txnReadDirBatch
	t.Cleanup(func() { txnReadDirBatch = orig })
	txnReadDirBatch = func(d *os.File, n int) ([]os.DirEntry, error) {
		if txnOpNameRe.MatchString(filepath.Base(d.Name())) {
			return nil, syscall.EIO
		}
		return orig(d, n)
	}
	cm := journalManager(stacks, state)
	key := pwKey(t, cm, "app")
	if unlock, err := cm.lockStackAdmitted(t.Context(), key); err == nil {
		unlock()
		t.Fatal("the stack was admitted while its backups could not be listed")
	}
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the transaction kept", opDirs(t, state))
	}

	txnReadDirBatch = orig
	unlock, err := cm.lockStackAdmitted(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if dirs := opDirs(t, state); len(dirs) != 0 {
		t.Fatalf("op dirs = %v, want none", dirs)
	}
}

// A committed update has nothing left to undo, so a listing that fails must not
// hold its stack, and its backups are cleaned up on a later pass.
func TestRecoveryOfACommittedUpdateDoesNotHoldTheStack(t *testing.T) {
	stacks, state := journalFixture(t)
	crashMidApply(t, stacks, state)
	dirs := opDirs(t, state)
	if len(dirs) != 1 {
		t.Fatalf("op dirs = %v, want one", dirs)
	}
	path := filepath.Join(state, composeTxnDirName, filepath.Base(dirs[0]), txnJournalName)
	var j txnJournal
	if err := json.Unmarshal(readSealed(t, path), &j); err != nil {
		t.Fatal(err)
	}
	j.State = txnCommitted
	data, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	writeSealed(t, path, data)
	before := txnTreeSnapshot(t, stacks)

	orig := txnReadDirBatch
	t.Cleanup(func() { txnReadDirBatch = orig })
	txnReadDirBatch = func(d *os.File, n int) ([]os.DirEntry, error) {
		if txnOpNameRe.MatchString(filepath.Base(d.Name())) {
			return nil, syscall.EIO
		}
		return orig(d, n)
	}
	cm := journalManager(stacks, state)
	cm.RecoverComposeTxns()
	unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "app"))
	if err != nil {
		t.Fatalf("a committed update holds its stack: %v", err)
	}
	unlock()
	if len(opDirs(t, state)) != 1 {
		t.Fatal("the backups were removed without checking them")
	}

	txnReadDirBatch = orig
	cm.RecoverComposeTxns()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if dirs := opDirs(t, state); len(dirs) != 0 {
		t.Fatalf("op dirs = %v, want none", dirs)
	}
}

// Every point a real update can be interrupted at has to recover: the backups
// on disk there are all named, whether or not the journal has armed them yet.
func TestRecoveryAcceptsEveryInterruptedUpdate(t *testing.T) {
	update := func(req ComposeRequest) func(*ComposeManager, *stackTxn) error {
		return func(cm *ComposeManager, txn *stackTxn) error { return cm.updateStackTxn(req, txn) }
	}
	replace := ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n", "conf/keep.txt": "new\n", "a/b/c.conf": "x\n"}, EnvVars: map[string]string{"N": "1"}}
	shapes := []struct {
		name  string
		apply func(*ComposeManager, *stackTxn) error
		// armFails is set when the second backup is over the limit.
		armFails bool
	}{
		{name: "the journal request", apply: applyJournalRequest},
		{name: "replaced and created files", apply: update(replace)},
		{name: "only created files", apply: update(ComposeRequest{StackName: "fresh", Files: map[string]string{"compose.yaml": "new\n", "conf/a.yml": "a\n"}})},
		{name: "clear env only", apply: update(ComposeRequest{StackName: "app", ClearEnvFile: true})},
		{name: "clear env with uploads", apply: update(ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n", "new.yml": "n\n"}, ClearEnvFile: true})},
		{name: "a backup that fails", apply: update(replace), armFails: true},
	}
	// The stack's files, without the directories a rollback leaves behind.
	files := func(t *testing.T, stacks string) map[string]string {
		got := txnTreeSnapshot(t, stacks)
		for path := range got {
			if strings.HasSuffix(path, "/") {
				delete(got, path)
			}
		}
		return got
	}
	unarmed := map[string]int{}
	for _, shape := range shapes {
		ends := []string{"commit", "rollback"}
		if shape.armFails {
			ends = []string{"rollback"}
		}
		for _, end := range ends {
			t.Run(shape.name+" then "+end, func(t *testing.T) {
				if shape.armFails {
					limit := txnMaxBackupTotal
					txnMaxBackupTotal = 13
					t.Cleanup(func() { txnMaxBackupTotal = limit })
				}
				// run crashes at step number crash, and reports the steps seen.
				run := func(stacks, state, end string, crash int) (steps []string) {
					cm := journalManager(stacks, state)
					setTxnStep(t, func(step, opDir string) {
						steps = append(steps, step)
						if len(steps)-1 != crash {
							return
						}
						data := readSealed(t, filepath.Join(opDir, txnJournalName))
						var j txnJournal
						if err := json.Unmarshal(data, &j); err != nil {
							t.Fatal(err)
						}
						for i := j.Backed; i < len(j.Changes); i++ {
							if _, err := os.Stat(filepath.Join(opDir, backupName(i))); err == nil {
								unarmed[j.State]++
							}
						}
						panic(txnCrash{})
					})
					var txn stackTxn
					defer func() {
						if r := recover(); r != nil {
							if _, ok := r.(txnCrash); !ok {
								panic(r)
							}
						}
						abandonTxn(&txn)
						setTxnStep(t, func(string, string) {})
					}()
					err := shape.apply(cm, &txn)
					if (err != nil) != shape.armFails {
						t.Fatalf("apply: %v", err)
					}
					if end == "rollback" {
						txn.rollback()
					} else if err := txn.commit(); err != nil {
						t.Fatalf("commit: %v", err)
					}
					return steps
				}
				stacks, state := journalFixture(t)
				before := files(t, stacks)
				steps := run(stacks, state, end, -1)
				// The revision a crash late enough rolls forward to.
				after := before
				if !shape.armFails {
					other, otherState := journalFixture(t)
					run(other, otherState, "commit", -1)
					after = files(t, other)
				}
				if len(steps) == 0 {
					t.Fatal("the update reported no steps")
				}
				for i, step := range steps {
					stacks, state := journalFixture(t)
					run(stacks, state, end, i)
					journalManager(stacks, state)
					if dirs := opDirs(t, state); len(dirs) != 0 {
						t.Fatalf("crash at %s (%d): recovery left %v", step, i, dirs)
					}
					if _, err := os.Stat(filepath.Join(state, txnRetainedDirName)); !os.IsNotExist(err) {
						t.Fatalf("crash at %s (%d): recovery retained the transaction: %v", step, i, err)
					}
					if got := files(t, stacks); !maps.Equal(got, before) && !maps.Equal(got, after) {
						t.Fatalf("crash at %s (%d): the stack is neither revision: %v", step, i, got)
					}
				}
			})
		}
	}
	// Both states do hold backups past the armed count.
	if unarmed[txnApplying] == 0 || unarmed[txnRollingBack] == 0 {
		t.Fatalf("crashes with a backup not armed, by state = %v, want both", unarmed)
	}
}
