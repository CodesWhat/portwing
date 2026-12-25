// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A copy whose bytes bring the kept total to exactly the budget still fits.
func TestSettleKeepsACopyThatExactlyFillsTheByteBudget(t *testing.T) {
	prev := txnMaxKeptBytes
	txnMaxKeptBytes = 18
	t.Cleanup(func() { txnMaxKeptBytes = prev })
	d, dir, opDir := keepBoundDisplacer(t)
	for k := range 3 {
		covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, k*displacedStride)), strings.Repeat("x", 8)+strconv.Itoa(k))
	}
	if !d.settle(true) {
		t.Fatal("settle wedged on the byte budget")
	}
	if kept := keepBoundKept(t, opDir); len(kept) != 2 {
		t.Fatalf("kept %v, want 2 of 9 bytes that fill a budget of 18", kept)
	}
}

// A later pass of the same operation counts the copies an earlier pass kept, so
// the cap holds across passes and not only inside one.
func TestSettleCountsTheCopiesAnEarlierPassKept(t *testing.T) {
	prev := txnMaxKeptCopies
	txnMaxKeptCopies = 2
	t.Cleanup(func() { txnMaxKeptCopies = prev })
	d, dir, opDir := keepBoundDisplacer(t)
	for k := range 5 {
		covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, k*displacedStride)), "planted "+strconv.Itoa(k))
	}
	if !d.settle(true) {
		t.Fatal("first settle wedged on the cap")
	}
	d2 := newDisplacer(d.pin, opDir, d.j)
	d2.retainable = true
	if !d2.settle(true) {
		t.Fatal("second settle wedged on the cap")
	}
	if kept := keepBoundKept(t, opDir); len(kept) != 2 {
		t.Fatalf("after a pass with a fresh displacer kept %v, want 2", kept)
	}
	if d2.keptCount != 2 {
		t.Fatalf("keptCount = %d, want the 2 copies already in the directory", d2.keptCount)
	}
}

// A journal of exactly txnMaxJournal bytes is read whole, one byte over is not.
func TestRetainedStackReadsAJournalOfExactlyTheLimit(t *testing.T) {
	journal := stackJournal("a")
	retained := t.TempDir()
	if err := os.MkdirAll(filepath.Join(retained, "op"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(retained, "op", txnJournalName), []byte(journal), 0o600); err != nil {
		t.Fatal(err)
	}
	setInt64(t, &txnMaxJournal, int64(len(journal)))
	got, refused := retainedStack(retained, "op")
	if want := foldStackKey("a"); got != want || refused {
		t.Fatalf("a journal of exactly the limit: retainedStack = %q, want %q", got, want)
	}
	setInt64(t, &txnMaxJournal, int64(len(journal))-1)
	if got, refused := retainedStack(retained, "op"); got != "" || refused {
		t.Fatalf("a journal one byte over the limit: retainedStack = %q, want none", got)
	}
}

// When the first candidate already has a surplus, a later candidate with one
// too doesn't replace it: the oldest of the surplus goes.
func TestNextPruneTakesTheFirstOfSeveralStacksWithASurplus(t *testing.T) {
	ops := []retainedOp{{name: "o0"}, {name: "o1"}, {name: "o2"}, {name: "o3"}}
	stacks := []string{"x", "x", "y", "y"}
	state := make([]int, len(ops))
	if got := nextPrune(ops, stacks, state, ""); got != 0 {
		t.Fatalf("nextPrune = %d, want 0", got)
	}
}
