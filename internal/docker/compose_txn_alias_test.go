// SPDX-License-Identifier: MIT

package docker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	env := change(".env.drydock", ".portwing-b", ".portwing-rb")
	for _, tc := range []struct {
		name    string
		changes []stackChange
		ok      bool
	}{
		{"temps of their own", []stackChange{change("compose.yaml", ".portwing-a", ".portwing-ra"), env}, true},
		{"the same file changed twice", []stackChange{change("compose.yaml", ".portwing-a", ""), change("compose.yaml", ".portwing-b", ".portwing-rb")}, true},
		{"files that differ only in case", []stackChange{change("a.yml", ".portwing-a", ".portwing-ra"), change("A.yml", ".portwing-b", ".portwing-rb")}, true},
		{"staged is its own file", []stackChange{change("compose.yaml", "compose.yaml", ".portwing-ra"), env}, false},
		{"restore is its own file", []stackChange{change("compose.yaml", ".portwing-a", "compose.yaml"), env}, false},
		{"staged is another file", []stackChange{change("compose.yaml", ".env.drydock", ".portwing-ra"), env}, false},
		{"restore is another file", []stackChange{change("compose.yaml", ".portwing-a", ".env.drydock"), env}, false},
		{"staged is an earlier file", []stackChange{env, change("compose.yaml", ".env.drydock", "")}, false},
		{"staged differs only in case", []stackChange{change("compose.yaml", "Compose.YAML", "")}, false},
		{"restore differs only in case", []stackChange{change("conf/\u00e9.txt", "", "Conf/\u00c9.txt")}, false},
		{"staged differs only in normalization", []stackChange{change("\u00e9.yml", "e\u0301.yml", "")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := &txnJournal{Version: txnJournalVersion, Own: "app", Changes: tc.changes}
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
		if err := json.Unmarshal(data, &j); err != nil {
			t.Errorf("journal at %s: %v", step, err)
		} else if err := j.validate(); err != nil {
			t.Errorf("journal at %s: %v\n%s", step, err, data)
		}
		checked++
	}
	var txn stackTxn
	req := ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n", "conf/a.yml": "a\n", "conf/A.yml": "A\n"}, EnvVars: map[string]string{"N": "1"}}
	if err := cm.writeStackFilesTxn(req, &txn); err != nil {
		t.Fatal(err)
	}
	if err := cm.removeEnvFileTxn(ComposeRequest{StackName: "app"}, &txn); err != nil {
		t.Fatal(err)
	}
	txn.rollback()
	if checked == 0 {
		t.Fatal("no journal was read")
	}
}

func TestRecoveryKeepsTheFileATempNameAliases(t *testing.T) {
	const oldText, newText = "old compose\n", "new compose\n"
	for name, temps := range map[string]struct{ staged, restore string }{
		"staged":       {"compose.yaml", ".portwing-r"},
		"restore":      {".portwing-s", "compose.yaml"},
		"case variant": {"Compose.yaml", ".portwing-r"},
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
					Rel: "compose.yaml", Backup: backupName(0), Mode: 0o600,
					Staged: temps.staged, Restore: temps.restore,
					Hashed: true, Applied: hex.EncodeToString(sum[:]),
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			for path, content := range map[string][]byte{
				filepath.Join(app, "compose.yaml"):   []byte(newText),
				filepath.Join(opDir, backupName(0)):  []byte(oldText),
				filepath.Join(opDir, txnJournalName): journal,
			} {
				if err := os.WriteFile(path, content, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			journalManager(stacks, state).RecoverComposeTxns()

			requireStackFile(t, stacks, "compose.yaml", newText)
			for _, kept := range []string{txnJournalName, backupName(0)} {
				if _, err := os.Stat(filepath.Join(opDir, kept)); err != nil {
					t.Fatalf("the refused transaction lost %s: %v", kept, err)
				}
			}
		})
	}
}
