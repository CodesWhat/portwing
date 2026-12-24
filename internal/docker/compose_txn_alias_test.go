// SPDX-License-Identifier: MIT

package docker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// A rollback unlinks every staged and restore path of its journal. One that
// names a changed file, in any spelling the volume folds onto it, would take
// the stack's own file with it, so such a journal is not used.
func TestJournalTempNamedAsAChangedFile(t *testing.T) {
	change := func(rel, staged, restore string) stackChange {
		return stackChange{Rel: rel, Staged: staged, Restore: restore}
	}
	// Real temp names, and uploads that happen to be called the same.
	const (
		s1, r1 = ".portwing-0000000000a1", ".portwing-r0000000000a1"
		s2, r2 = ".portwing-0000000000b2", ".portwing-r0000000000b2"
		upper  = ".PORTWING-0000000000A1"
	)
	env := change(".env.drydock", s2, r2)
	for _, tc := range []struct {
		name    string
		changes []stackChange
		ok      bool
	}{
		{"temps of their own", []stackChange{change("compose.yaml", s1, r1), env}, true},
		{"the same file changed twice", []stackChange{change("compose.yaml", s1, ""), change("compose.yaml", s2, r2)}, false},
		{"files that differ only in case", []stackChange{change("a.yml", s1, r1), change("A.yml", s2, r2)}, true},
		{"an upload named like a temp file", []stackChange{change(s1, s2, r2)}, true},
		{"staged is its own file", []stackChange{change(s1, s1, r1), env}, false},
		{"restore is its own file", []stackChange{change(r1, s1, r1), env}, false},
		{"staged is another file", []stackChange{change("compose.yaml", s1, r1), change(s1, "", "")}, false},
		{"restore is another file", []stackChange{change("compose.yaml", "", r1), change(r1, "", "")}, false},
		{"staged is an earlier file", []stackChange{change(s1, "", ""), change("compose.yaml", s1, "")}, false},
		{"staged differs only in case", []stackChange{change(upper, s1, "")}, false},
		{"restore differs only in directory case", []stackChange{change("Conf/"+r1, "", ""), change("conf/x", "", "conf/"+r1)}, false},
		{"staged differs only in directory normalization", []stackChange{change("e\u0301/"+s1, "", ""), change("\u00e9/x", "\u00e9/"+s1, "")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Only the env file's removal stages nothing, so every other change
			// stages something and the case is judged on what it names.
			for i, c := range tc.changes {
				if c.Staged == "" && c.Rel != ".env.drydock" {
					tc.changes[i].Staged = filepath.Join(filepath.Dir(c.Rel), fmt.Sprintf(".portwing-%012x", 0xf0+i))
				}
			}
			j := &txnJournal{Version: txnJournalVersion, Own: "app", Changes: numbered(tc.changes)}
			if err := j.validate(); (err == nil) != tc.ok {
				t.Fatalf("validate() = %v, want accepted %v", err, tc.ok)
			}
		})
	}
}

// Every journal a transaction writes has to pass, files that share a directory
// or differ only in case included, or recovery would leave the update applied.
func TestJournalsATransactionWritesAreValid(t *testing.T) {
	cm, dir := txnFixture(t)
	cm.WithTxnDir(t.TempDir())
	for name, text := range map[string]string{"compose.yaml": "old\n", ".env.drydock": "OLD=1\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	checked := 0
	real := txnStep
	t.Cleanup(func() { txnStep = real })
	txnStep = func(step, opDir string) {
		data, err := os.ReadFile(filepath.Join(opDir, txnJournalName))
		if err != nil {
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
		checked++
	}
	var txn stackTxn
	req := ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n", "conf/a.yml": "a\n", "conf/A.yml": "A\n"}, ClearEnvFile: true}
	if err := cm.updateStackTxn(req, &txn); err != nil {
		t.Fatal(err)
	}
	txn.rollback()
	if checked == 0 {
		t.Fatal("no journal was read")
	}
}

func TestRecoveryKeepsTheFileATempNameAliases(t *testing.T) {
	const oldText, newText = "old compose\n", "new compose\n"
	const upload, other = ".portwing-0000000000a1", ".portwing-r0000000000a1"
	for name, tc := range map[string]struct{ rel, staged, restore string }{
		"staged":       {upload, upload, other},
		"restore":      {other, upload, other},
		"case variant": {".PORTWING-0000000000A1", upload, other},
	} {
		t.Run(name, func(t *testing.T) {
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
			sum := sha256.Sum256([]byte(newText))
			journal, err := json.Marshal(txnJournal{
				Version: txnJournalVersion, StacksDir: stacks, Own: "app", OwnID: &id,
				State: txnRollingBack, Backed: 1, Dirs: []string{},
				Changes: []stackChange{{
					Rel: tc.rel, Backup: backupName(0), Mode: 0o600,
					Staged: tc.staged, Restore: tc.restore,
					Hashed: true, Applied: hex.EncodeToString(sum[:]),
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			for path, content := range map[string][]byte{
				filepath.Join(app, tc.rel):           []byte(newText),
				filepath.Join(opDir, backupName(0)):  []byte(oldText),
				filepath.Join(opDir, txnJournalName): sealJournal(journal),
			} {
				if err := os.WriteFile(path, content, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			journalManager(stacks, state).RecoverComposeTxns()

			requireStackFile(t, stacks, tc.rel, newText)
			for _, kept := range []string{txnJournalName, backupName(0)} {
				if _, err := os.Stat(filepath.Join(opDir, kept)); err != nil {
					t.Fatalf("the refused transaction lost %s: %v", kept, err)
				}
			}
		})
	}
}
