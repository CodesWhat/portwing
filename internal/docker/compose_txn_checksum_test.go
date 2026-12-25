// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// requireSealedFormat checks a journal file against the format, without the
// production code: the JSON, then "sha256:" and its lowercase hex digest, each
// with a newline after it.
func requireSealedFormat(t *testing.T, file []byte) txnJournal {
	t.Helper()
	data, rest, found := bytes.Cut(file, []byte("\n"))
	sum := sha256.Sum256(data)
	if want := "sha256:" + hex.EncodeToString(sum[:]) + "\n"; !found || string(rest) != want {
		t.Fatalf("journal trailer = %q, want %q", rest, want)
	}
	var j txnJournal
	if err := json.Unmarshal(data, &j); err != nil {
		t.Fatalf("journal JSON: %v\n%s", err, data)
	}
	return j
}

// writtenStates runs fn and returns the state of every journal it put in place,
// each checked against the format before the rename.
func writtenStates(t *testing.T, fn func()) string {
	t.Helper()
	var states []string
	orig := txnRename
	defer func() { txnRename = orig }()
	txnRename = func(oldpath, newpath string) error {
		if filepath.Base(newpath) == txnJournalName {
			file, err := os.ReadFile(oldpath)
			if err != nil {
				t.Fatal(err)
			}
			states = append(states, requireSealedFormat(t, file).State)
		}
		return orig(oldpath, newpath)
	}
	fn()
	return strings.Join(states, " ")
}

func TestEveryJournalWriterSeals(t *testing.T) {
	// A file name with a newline in it, which must not reach the file raw.
	req := ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n", "two\nlines": "x"}}

	stacks, state := journalFixture(t)
	got := writtenStates(t, func() {
		var txn stackTxn
		if err := journalManager(stacks, state).updateStackTxn(req, &txn); err != nil {
			t.Fatal(err)
		}
		if err := txn.commit(); err != nil {
			t.Fatal(err)
		}
	})
	if got != "applying applying committed" {
		t.Errorf("a committed update wrote %q", got)
	}

	stacks, state = journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	got = writtenStates(t, func() {
		var txn stackTxn
		if err := journalManager(stacks, state).updateStackTxn(req, &txn); err != nil {
			t.Fatal(err)
		}
		txn.rollback()
	})
	if got != "applying applying rolling_back" {
		t.Errorf("a rolled back update wrote %q", got)
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)

	// Recovery rewrites the journal before it restores, and marks an applying
	// one rolling_back before the first file is restored.
	for start, want := range map[string]string{txnApplying: "applying rolling_back", txnRollingBack: "rolling_back"} {
		stacks, state = journalFixture(t)
		before = txnTreeSnapshot(t, stacks)
		crashMidApply(t, stacks, state)
		opDir, j := readTxnJournal(t, state)
		j.State = start
		gapsWriteJournal(t, opDir, j)
		got = writtenStates(t, func() { journalManager(stacks, state) })
		if got != want {
			t.Errorf("recovery of %s wrote %q, want %q", start, got, want)
		}
		requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
		if left := opDirs(t, state); len(left) != 0 {
			t.Errorf("recovery of %s left %v", start, left)
		}
	}
}

// damageJSON changes the JSON of a journal file and leaves what follows it, as
// damage to the file would.
func damageJSON(t *testing.T, path, old, new string) {
	t.Helper()
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(file, []byte(old)) {
		t.Fatalf("the journal has no %s: %s", old, file)
	}
	if err := os.WriteFile(path, bytes.Replace(file, []byte(old), []byte(new), 1), 0o600); err != nil {
		t.Fatal(err)
	}
}

// requireDamageRefused runs recovery over the one operation directory and
// checks that it kept the originals, touched nothing, held no stack and logged
// no field of the journal.
func requireDamageRefused(t *testing.T, stacks, state string) {
	t.Helper()
	names := opDirs(t, state)
	if len(names) != 1 {
		t.Fatalf("op dirs = %v, want one", names)
	}
	opDir := filepath.Join(state, composeTxnDirName, names[0])
	before, beforeOp := txnTreeSnapshot(t, stacks), txnTreeSnapshot(t, opDir)
	logs := captureSlog(t)
	cm := journalManager(stacks, state)

	// The backup of compose.yaml is the only copy of the original.
	kept := false
	baks, err := filepath.Glob(filepath.Join(opDir, "*.bak"))
	if err != nil {
		t.Fatal(err)
	}
	for _, bak := range baks {
		kept = kept || readText(t, bak) == "old compose\n"
	}
	if !kept {
		t.Fatalf("the originals are lost, backups left: %v\n%s", baks, logs)
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	requireSameTxnTree(t, txnTreeSnapshot(t, opDir), beforeOp)
	out := logs.String()
	for _, want := range []string{"journal is not one this version can read, left alone", "checksum doesn't match or is missing"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %q:\n%s", want, out)
		}
	}
	for _, field := range []string{"stack=", "stacksDir=", "files=", "state="} {
		if strings.Contains(out, field) {
			t.Errorf("the log names %s from a journal that failed its checksum:\n%s", field, out)
		}
	}
	cm.txnMu.Lock()
	pending, unknown := len(cm.txnPending), len(cm.txnUnknown)
	cm.txnMu.Unlock()
	if pending != 0 || unknown != 0 {
		t.Errorf("the stack is held: %d pending, %d unknown", pending, unknown)
	}
	if j, err := cm.readOwnedJournal(opDir); j != nil || err != nil {
		t.Errorf("readOwnedJournal = %v, %v; want nothing", j, err)
	}
}

// Damage that still parses and passes validate, and that recovery would act on.
func TestRecoveryRefusesDamageThatStillValidates(t *testing.T) {
	journalPath := func(t *testing.T, state string) string {
		t.Helper()
		return filepath.Join(state, composeTxnDirName, opDirs(t, state)[0], txnJournalName)
	}
	t.Run("applying read as committed", func(t *testing.T) {
		stacks, state := journalFixture(t)
		crashMidApply(t, stacks, state)
		damageJSON(t, journalPath(t, state), `"state":"applying"`, `"state":"committed"`)
		requireDamageRefused(t, stacks, state)
	})
	t.Run("rolling_back read as applying", func(t *testing.T) {
		stacks, state := crashApplied(t)
		opDir, j := readTxnJournal(t, state)
		j.State = txnRollingBack
		gapsWriteJournal(t, opDir, j)
		damageJSON(t, journalPath(t, state), `"state":"rolling_back"`, `"state":"applying"`)
		requireDamageRefused(t, stacks, state)
	})
	t.Run("a dropped change with backed lowered to match", func(t *testing.T) {
		stacks, state := journalFixture(t)
		setTxnStep(t, func(step, _ string) {
			if step == "applied" {
				panic(txnCrash{})
			}
		})
		var txn stackTxn
		func() {
			defer func() {
				if r := recover(); r != (txnCrash{}) {
					t.Fatalf("recover = %v, want the crash", r)
				}
				abandonTxn(&txn)
			}()
			// The new file sorts last, so dropping it renames no backup.
			req := ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n", "zz.conf": "created\n"}}
			_ = journalManager(stacks, state).updateStackTxn(req, &txn)
		}()
		setTxnStep(t, func(string, string) {})
		_, j := readTxnJournal(t, state)
		if len(j.Changes) != 2 || j.Changes[1].Rel != "zz.conf" {
			t.Fatalf("changes = %+v, want zz.conf last", j.Changes)
		}
		last, err := json.Marshal(j.Changes[1])
		if err != nil {
			t.Fatal(err)
		}
		damageJSON(t, journalPath(t, state), ","+string(last), "")
		damageJSON(t, journalPath(t, state), `"backed":2`, `"backed":1`)
		requireDamageRefused(t, stacks, state)
	})
}

func TestRecoveryRefusesABadOrMissingChecksum(t *testing.T) {
	// A sealed file ends with the 64 hex digits and a newline.
	const trailer = len("\nsha256:") + 64 + len("\n")
	for name, damage := range map[string]func([]byte) []byte{
		"a flipped byte in the JSON": func(f []byte) []byte {
			return bytes.Replace(f, []byte(`"own":"app"`), []byte(`"own":"apq"`), 1)
		},
		"a flipped byte in the hash": func(f []byte) []byte {
			if f[len(f)-2] == '0' {
				f[len(f)-2] = '1'
			} else {
				f[len(f)-2] = '0'
			}
			return f
		},
		"a flipped byte in the prefix": func(f []byte) []byte {
			return bytes.Replace(f, []byte("\nsha256:"), []byte("\nsha257:"), 1)
		},
		"no trailer":               func(f []byte) []byte { return f[:len(f)-trailer] },
		"only the first newline":   func(f []byte) []byte { return f[:len(f)-trailer+1] },
		"a byte after the trailer": func(f []byte) []byte { return append(f, 'x') },
		"a second newline":         func(f []byte) []byte { return append(f, '\n') },
		"a second trailer":         func(f []byte) []byte { return append(f, f[len(f)-trailer+1:]...) },
		"the last byte cut off":    func(f []byte) []byte { return f[:len(f)-1] },
		"cut in half":              func(f []byte) []byte { return f[:len(f)/2] },
		"empty":                    func([]byte) []byte { return nil },
		"uppercase hex": func(f []byte) []byte {
			hexAt := len(f) - 65
			copy(f[hexAt:], bytes.ToUpper(f[hexAt:]))
			return f
		},
	} {
		t.Run(name, func(t *testing.T) {
			stacks, state := journalFixture(t)
			crashMidApply(t, stacks, state)
			path := filepath.Join(state, composeTxnDirName, opDirs(t, state)[0], txnJournalName)
			file, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			damaged := damage(bytes.Clone(file))
			if bytes.Equal(damaged, file) {
				t.Fatalf("the damage changed nothing: %s", file)
			}
			if err := os.WriteFile(path, damaged, 0o600); err != nil {
				t.Fatal(err)
			}
			requireDamageRefused(t, stacks, state)
		})
	}
}

func TestOpenJournalLeavesTheFileAlone(t *testing.T) {
	file := []byte("{}\nnot a checksum, and longer than one so that sealing would fit over it, padding")
	want := bytes.Clone(file)
	if _, err := openJournal(file); err == nil {
		t.Fatal("a journal without a checksum opened")
	}
	if !bytes.Equal(file, want) {
		t.Fatalf("openJournal wrote over its input: %q", file)
	}
}

// The limit is on the whole file, checksum included.
func TestJournalLimitCoversTheChecksum(t *testing.T) {
	txn := &stackTxn{stacksDir: "/stacks", own: "app"}
	file, err := txn.encodeJournal(txnApplying)
	if err != nil {
		t.Fatal(err)
	}
	requireSealedFormat(t, file)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, txnJournalName), file, 0o600); err != nil {
		t.Fatal(err)
	}

	setInt64(t, &txnMaxJournal, int64(len(file)))
	if _, err := txn.encodeJournal(txnApplying); err != nil {
		t.Fatalf("a journal at the limit was refused: %v", err)
	}
	read, err := readJournal(dir)
	if err != nil {
		t.Fatalf("a journal at the limit was not read: %v", err)
	}
	if _, err := openJournal(read); err != nil {
		t.Fatal(err)
	}

	txnMaxJournal--
	if _, err := txn.encodeJournal(txnApplying); err == nil {
		t.Fatal("a journal a byte over the limit was encoded")
	}
	if _, err := readJournal(dir); err == nil {
		t.Fatal("a journal a byte over the limit was read")
	}
}

// Retaining kept copies names the stack from the journal only when the journal
// passes its checksum.
func TestRetainingKeptCopiesIgnoresADamagedJournal(t *testing.T) {
	stacks, state := journalFixture(t)
	opDir := keptOpDir(t, stacks, state, txnJournal{Own: "app", State: txnCommitted}, "a save\n")
	damageJSON(t, filepath.Join(opDir, txnJournalName), `"own":"app"`, `"own":"apq"`)
	logs := captureSlog(t)
	retained, err := retireOpDir(opDir)
	if err != nil || !retained {
		t.Fatalf("retireOpDir = %v, %v; want retained", retained, err)
	}
	if out := logs.String(); !strings.Contains(out, `stack=""`) {
		t.Fatalf("the log names a stack from a damaged journal:\n%s", out)
	}
}

// A journal that couldn't be read at startup holds every stack. When it can be
// read later and is refused, the hold is lifted, and the log has to say why.
func TestRefusalAfterAnUnreadableJournalIsLogged(t *testing.T) {
	for _, tc := range []struct{ name, file, want string }{
		{"bad checksum", "{}\n", "can read, left alone"},
		{"not a journal", string(sealJournal([]byte("[]"))), "can read, left alone"},
		{"not valid", string(sealJournal([]byte("{}"))), "can use, left alone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stacks, state := journalFixture(t)
			crashMidApply(t, stacks, state)
			path := filepath.Join(state, composeTxnDirName, filepath.Base(opDirs(t, state)[0]), txnJournalName)
			writeTestFile(t, path, tc.file, 0o600)

			orig := txnReadJournal
			t.Cleanup(func() { txnReadJournal = orig })
			txnReadJournal = func(string) ([]byte, error) { return nil, syscall.EIO }
			cm := journalManager(stacks, state)
			cm.RecoverComposeTxns()
			txnReadJournal = orig

			logs := captureJSONSlog(t)
			unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "app"))
			if err != nil {
				t.Fatal(err)
			}
			unlock()
			if got := logs.String(); !strings.Contains(got, tc.want) {
				t.Fatalf("log = %q, want a line with %q", got, tc.want)
			}
			if len(opDirs(t, state)) != 1 {
				t.Fatal("the refused operation directory is gone")
			}
		})
	}
}
