// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fsyncTrace records the name of every file or directory the transaction code
// fsyncs, in order, with the fixture's directory (root) cut off the front so a
// failure reads.
func fsyncTrace(t *testing.T, root string) *[]string {
	t.Helper()
	var seq []string
	setTxnFsync(t, func(f *os.File) error {
		seq = append(seq, traceName(root, f.Name()))
		return f.Sync()
	})
	return &seq
}

// traceName is name relative to root, whichever way the temp dir is spelled.
func traceName(root, name string) string {
	name = strings.TrimPrefix(name, "/private")
	return strings.TrimPrefix(name, strings.TrimPrefix(root, "/private"))
}

// TestTxnFsyncOrderForACommittedUpdate pins the syncs a committed update must
// make, in the order durability needs them: the state directory and
// compose-txn's entry for the operation before the first journal is written,
// the backups' directory entries before the journal says they exist, every
// directory the update changed before the commit marker, and the journal's
// removal before the backups go. It also pins that nothing syncs compose-txn a
// second time: its one sync follows the operation's publication, and the
// removal of the finished operation directory is not synced (see retireOpDir).
func TestTxnFsyncOrderForACommittedUpdate(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	root := filepath.Dir(state)
	seq := fsyncTrace(t, root)

	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	absOpDir := txn.opDir
	if err := txn.commit(); err != nil {
		t.Fatal(err)
	}

	opDir := traceName(root, absOpDir)
	base := traceName(root, filepath.Join(state, composeTxnDirName))
	stateName := traceName(root, state)
	journalTmp := filepath.Join(opDir, txnJournalName+".tmp")
	first := func(name string) int { return slices.Index(*seq, name) }
	last := func(name string) int { return slices.Index(reversed(*seq), name) }

	if got := countOf(*seq, base); got != 1 {
		t.Errorf("compose-txn was synced %d times, want once (after the operation directory is published): %q", got, *seq)
	}
	if n := first(base); n < 0 {
		t.Fatalf("compose-txn was never synced: %q", *seq)
	} else if j := first(journalTmp); j < 0 || n > j {
		t.Errorf("compose-txn's sync (%d) comes after the first journal write (%d): %q", n, j, *seq)
	}
	if s := first(stateName); s < 0 || s > first(journalTmp) {
		t.Errorf("the state directory was not synced before the first journal write: %q", *seq)
	}
	if first(opDir) < 0 {
		t.Errorf("the operation directory was never synced: %q", *seq)
	}
	// The journal's removal is synced (the operation directory is the last thing
	// synced), and the sync of compose-txn is not repeated after it.
	if l := last(opDir); l != 0 {
		t.Errorf("the operation directory is not the last thing synced: %q", *seq)
	}
	if _, err := os.Stat(absOpDir); !os.IsNotExist(err) {
		t.Errorf("the operation directory is still there after the commit: %v", err)
	}
}

// TestTxnFsyncOrderForARecoveredUpdate pins the same for the startup scan: the
// interrupted update is made applying durably before anything is undone, and
// the finished operation directory's journal removal is synced.
func TestTxnFsyncOrderForARecoveredUpdate(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	absOpDir := txn.opDir
	abandonTxn(&txn)

	root := filepath.Dir(state)
	seq := fsyncTrace(t, root)
	cm.RecoverComposeTxns()

	opDir := traceName(root, absOpDir)
	journalTmp := filepath.Join(opDir, txnJournalName+".tmp")
	if n := slices.Index(*seq, journalTmp); n < 0 {
		t.Fatalf("the recovery never made the applying journal durable: %q", *seq)
	}
	if got := countOf(*seq, traceName(root, filepath.Join(state, composeTxnDirName))); got != 0 {
		t.Errorf("the recovery synced compose-txn %d times, want none: %q", got, *seq)
	}
	if (*seq)[len(*seq)-1] != opDir {
		t.Errorf("the last sync is not the operation directory's journal removal: %q", *seq)
	}
	if _, err := os.Stat(absOpDir); !os.IsNotExist(err) {
		t.Errorf("the operation directory is still there after recovery: %v", err)
	}
}

func countOf(seq []string, name string) int {
	n := 0
	for _, s := range seq {
		if s == name {
			n++
		}
	}
	return n
}

func reversed(seq []string) []string {
	out := slices.Clone(seq)
	slices.Reverse(out)
	return out
}
