// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// v110PartialRollback leaves what v1.10.0 leaves when the rolling_back marker
// reached nothing and one restore failed: it goes on past the failure, so under
// an applying journal the stack holds a mix that is not the start of the
// update's order. Its journal has no "ordered" field.
//
// The state was produced by running v1.10.0 itself: a crash after the third
// change, then a recovery that could not write in conf/.
func v110PartialRollback(t *testing.T) (stacks, state string, before map[string]string) {
	t.Helper()
	stacks, state = journalFixture(t)
	before = txnTreeSnapshot(t, stacks)
	crashAtStep(t, journalManager(stacks, state), "applied", 2)
	// compose.yaml and the env file are back, conf/keep.txt is not.
	for _, name := range []string{"compose.yaml", ".env.drydock"} {
		mode := os.FileMode(0o640)
		content := "old compose\n"
		if name == ".env.drydock" {
			mode, content = 0o600, "OLD=1\n"
		}
		path := filepath.Join(stacks, "app", name)
		writeStackFile(t, stacks, name, content)
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(filepath.Join(stacks, "app", "a")); err != nil {
		t.Fatal(err)
	}
	return stacks, state, before
}

// stripOrdered rewrites the pending journal the way v1.10.0 wrote it.
func stripOrdered(t *testing.T, state string) {
	t.Helper()
	names := opDirs(t, state)
	if len(names) != 1 {
		t.Fatalf("op dirs = %v, want one", names)
	}
	path := filepath.Join(state, composeTxnDirName, names[0], txnJournalName)
	payload, err := openJournal([]byte(readText(t, path)))
	if err != nil {
		t.Fatal(err)
	}
	out := strings.Replace(string(payload), `"ordered":true,`, "", 1)
	out = strings.Replace(out, `,"ordered":true`, "", 1)
	if err := os.WriteFile(path, sealJournal([]byte(out)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryFinishesAPartialRollbackFromV110(t *testing.T) {
	stacks, state, before := v110PartialRollback(t)
	stripOrdered(t, state)
	logs := captureWarnings(t)

	journalManager(stacks, state)

	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	requireRetired(t, state, logs)
}

// The same mix under this version's journal can't have come from this version,
// which restores in reverse and stops at the first failure without a marker, so
// it is left alone.
func TestRecoveryLeavesAnOutOfOrderMixUnderItsOwnJournal(t *testing.T) {
	stacks, state, _ := v110PartialRollback(t)
	if _, j := readTxnJournal(t, state); !j.Ordered {
		t.Fatalf("this version's journal is not marked ordered: %+v", j)
	}
	mixed := txnTreeSnapshot(t, stacks)
	logs := captureWarnings(t)

	journalManager(stacks, state)

	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), mixed)
	if !strings.Contains(logs.String(), "nothing restored") {
		t.Fatalf("the mix was left without a line saying so:\n%s", logs)
	}
}
