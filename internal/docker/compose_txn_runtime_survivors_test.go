// SPDX-License-Identifier: MIT

package docker

import (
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
