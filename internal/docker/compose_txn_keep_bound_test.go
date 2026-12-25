// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A workload that can write its stack directory learns the operation id from
// the first aside and can plant any number of names that look like this
// operation's. settle only acts on the names the undo could have made.

func keepBoundDisplacer(t *testing.T) (*displacer, string, string) {
	t.Helper()
	changes := []stackChange{
		{Rel: "conf/a.txt", Hashed: true},
		{Rel: "conf/b.txt", Hashed: true},
	}
	d, dir, opDir := covDisplacer(t, changes, len(changes))
	if err := os.MkdirAll(filepath.Join(dir, "conf"), 0o750); err != nil {
		t.Fatal(err)
	}
	return d, dir, opDir
}

func keepBoundKept(t *testing.T, opDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(opDir, txnDisplacedKeepDir))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), txnDisplacedSidecar) {
			names = append(names, e.Name())
		}
	}
	return names
}

func TestSettleLeavesAsidesTheOperationNeverMade(t *testing.T) {
	d, dir, opDir := keepBoundDisplacer(t)
	inRange := []int{0, 1 + displacedStride, 0 + (displacedSlots-1)*displacedStride}
	foreign := []int{
		0 + displacedSlots*displacedStride,       // the first slot the writer never uses
		1 + 500*displacedStride,                  // a huge slot
		2,                                        // a change the journal doesn't have
		len(d.j.Changes) + displacedStride,       // the same, in a later slot
		999_999_999,                              // the largest name parseDisplaced reads
		displacedStride - 1 + displacedStride*40, // an index far past the journal, in range of the slots
	}
	for _, n := range inRange {
		covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, n)), "planted "+strconv.Itoa(n))
	}
	for _, n := range foreign {
		covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, n)), "planted "+strconv.Itoa(n))
	}
	logs := captureWarnings(t)
	if !d.settle(true) {
		t.Fatalf("settle reported failure with planted names around:\n%s", logs)
	}
	for _, n := range foreign {
		p := filepath.Join(dir, "conf", displacedName(d.opID, n))
		got, err := os.ReadFile(p)
		if err != nil || string(got) != "planted "+strconv.Itoa(n) {
			t.Fatalf("the planted name %d was touched: %q, %v", n, got, err)
		}
	}
	if kept := keepBoundKept(t, opDir); len(kept) != len(inRange) {
		t.Fatalf("kept %v, want %d copies, one for each aside the undo could have made", kept, len(inRange))
	}
	for _, n := range inRange {
		if _, err := os.Lstat(filepath.Join(dir, "conf", displacedName(d.opID, n))); !os.IsNotExist(err) {
			t.Fatalf("the in-range aside %d is still in the stack: %v", n, err)
		}
		if _, err := os.Lstat(filepath.Join(opDir, txnDisplacedKeepDir, strconv.Itoa(n))); err != nil {
			t.Fatalf("the in-range aside %d was not kept: %v", n, err)
		}
	}
	if want := "skipped=" + strconv.Itoa(len(foreign)); !strings.Contains(logs.String(), want) {
		t.Fatalf("the log has no %q:\n%s", want, logs)
	}
	if got := strings.Count(logs.String(), "were not made by the undo"); got != 1 {
		t.Fatalf("the skipped names were logged %d times, want once:\n%s", got, logs)
	}
}

func TestListDisplacedSkipsNamesOutsideWhatTheUndoMakes(t *testing.T) {
	d, dir, _ := keepBoundDisplacer(t)
	good := displacedName(d.opID, 1+3*displacedStride)
	covWrite(t, filepath.Join(dir, "conf", good), "x")
	covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, 1+displacedSlots*displacedStride)), "x")
	covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, 7)), "x")
	names, skipped, err := d.listDisplaced("conf")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0] != good || skipped != 2 {
		t.Fatalf("names = %v, skipped = %d", names, skipped)
	}
}

// Recovery puts back the newest copy of a file's name. A planted high slot must
// not be taken for it.
func TestRestoreStrandedIgnoresAPlantedHighSlot(t *testing.T) {
	d, dir, _ := keepBoundDisplacer(t)
	covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, 0)), "real")
	covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, 0+displacedSlots*displacedStride)), "planted")
	names, _, err := d.listDisplaced("conf")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0] != displacedName(d.opID, 0) {
		t.Fatalf("names = %v", names)
	}
}

func TestSettleKeepsAtMostTheCopyCountPerOperation(t *testing.T) {
	prev := txnMaxKeptCopies
	txnMaxKeptCopies = 2
	t.Cleanup(func() { txnMaxKeptCopies = prev })
	d, dir, opDir := keepBoundDisplacer(t)
	for k := range 5 {
		covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, k*displacedStride)), "planted "+strconv.Itoa(k))
	}
	logs := captureWarnings(t)
	if !d.settle(true) {
		t.Fatalf("settle wedged on the cap:\n%s", logs)
	}
	if kept := keepBoundKept(t, opDir); len(kept) != 2 {
		t.Fatalf("kept %v, want 2", kept)
	}
	left := 0
	for k := range 5 {
		if _, err := os.Lstat(filepath.Join(dir, "conf", displacedName(d.opID, k*displacedStride))); err == nil {
			left++
		}
	}
	if left != 3 {
		t.Fatalf("%d asides stayed in the stack, want 3", left)
	}
	if !strings.Contains(logs.String(), "over_budget=3") {
		t.Fatalf("the log has no over_budget=3:\n%s", logs)
	}
	// A second pass over what is left finds the cap already used, keeps nothing
	// more and still finishes.
	if !d.settle(true) {
		t.Fatal("the second settle wedged")
	}
	if kept := keepBoundKept(t, opDir); len(kept) != 2 {
		t.Fatalf("after the second pass kept %v, want 2", kept)
	}
}

func TestSettleKeepsAtMostTheByteBudgetPerOperation(t *testing.T) {
	prev := txnMaxKeptBytes
	txnMaxKeptBytes = 20
	t.Cleanup(func() { txnMaxKeptBytes = prev })
	d, dir, opDir := keepBoundDisplacer(t)
	for k := range 3 {
		covWrite(t, filepath.Join(dir, "conf", displacedName(d.opID, k*displacedStride)), strings.Repeat("x", 8)+strconv.Itoa(k))
	}
	if !d.settle(true) {
		t.Fatal("settle wedged on the byte budget")
	}
	if kept := keepBoundKept(t, opDir); len(kept) != 2 {
		t.Fatalf("kept %v, want 2 of 9 bytes under 20", kept)
	}
}

// A copy a crashed pass already made is not refused by a cap that is full: it
// holds no new bytes, only the unlink is left.
func TestSettleFinishesACopyThatWasAlreadyKeptUnderAFullCap(t *testing.T) {
	prev := txnMaxKeptCopies
	txnMaxKeptCopies = 1
	t.Cleanup(func() { txnMaxKeptCopies = prev })
	d, dir, opDir := keepBoundDisplacer(t)
	name := displacedName(d.opID, 0)
	covWrite(t, filepath.Join(dir, "conf", name), "same")
	if !d.settle(true) {
		t.Fatal("first settle failed")
	}
	covWrite(t, filepath.Join(dir, "conf", name), "same")
	d2 := newDisplacer(d.pin, opDir, d.j)
	d2.retainable = true
	if !d2.settle(true) {
		t.Fatal("second settle failed")
	}
	if _, err := os.Lstat(filepath.Join(dir, "conf", name)); !os.IsNotExist(err) {
		t.Fatalf("the aside with an identical kept copy stayed: %v", err)
	}
}
