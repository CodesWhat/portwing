// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setBeforeUnlinkInspected(t *testing.T, fn func(rel string)) {
	t.Helper()
	orig := txnBeforeUnlinkInspected
	txnBeforeUnlinkInspected = fn
	t.Cleanup(func() { txnBeforeUnlinkInspected = orig })
}

// swapIn puts a new file at path the way a workload's save does: written
// beside it and renamed over the name.
func swapIn(t *testing.T, path, content string) {
	t.Helper()
	tmp := path + ".swap"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		t.Error(err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Error(err)
	}
}

// An unchanged displaced entry is hashed through a descriptor and then
// removed by name. A file swapped in between is not the one that was hashed,
// so it stays, and the journal still settles.
func TestSettleLeavesAnUnchangedAsideSwappedAfterTheHash(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	app := filepath.Join(stacks, "app")
	swapped := ""
	setBeforeUnlinkInspected(t, func(rel string) {
		if swapped == "" && strings.Contains(rel, displacedPrefix) {
			swapped = rel
			swapIn(t, filepath.Join(app, rel), "swapped in\n")
		}
	})
	logs := captureWarnings(t)

	journalManager(stacks, state)

	if swapped == "" {
		t.Fatal("no displaced entry was removed, the test swapped nothing")
	}
	if got, err := os.ReadFile(filepath.Join(app, swapped)); err != nil || string(got) != "swapped in\n" {
		t.Fatalf("the swapped-in entry = %q, %v, want it left in place", got, err)
	}
	if left := displacedIn(t, app); len(left) != 1 {
		t.Fatalf("displaced entries = %v, want only the swapped-in one", left)
	}
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	if ops := opDirs(t, state); len(ops) != 0 {
		t.Fatalf("op dirs = %v, want the journal settled", ops)
	}
	if got := strings.Count(logs.String(), "was replaced after it was checked"); got != 1 {
		t.Fatalf("logged the swap %d times, want once:\n%s", got, logs)
	}
}

// A changed displaced entry is copied into the operation directory and then
// removed by name. A file swapped in after the copy stays, the copy holds the
// bytes that were hashed, and the journal settles.
func TestKeepAsideLeavesAnAsideSwappedAfterTheCopy(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	app := filepath.Join(stacks, "app")
	workloadSaves(t, app, map[string]string{"conf/keep.txt": "workload save\n"})
	swapped := ""
	setTxnStep(t, func(step, _ string) {
		if step == "kept-copied" {
			for rel := range displacedIn(t, app) {
				swapped = rel
				swapIn(t, filepath.Join(app, rel), "swapped in\n")
			}
		}
	})
	logs := captureWarnings(t)

	journalManager(stacks, state)

	if swapped == "" {
		t.Fatal("nothing was displaced at the copy, the test swapped nothing")
	}
	if got, err := os.ReadFile(filepath.Join(app, swapped)); err != nil || string(got) != "swapped in\n" {
		t.Fatalf("the swapped-in entry = %q, %v, want it left in place", got, err)
	}
	requireKeptCopies(t, state, map[string]string{"conf/keep.txt": "workload save\n"})
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	if ops := opDirs(t, state); len(ops) != 0 {
		t.Fatalf("op dirs = %v, want the journal settled", ops)
	}
	if got := strings.Count(logs.String(), "was replaced after its copy was made"); got != 1 {
		t.Fatalf("logged the swap %d times, want once:\n%s", got, logs)
	}
}

// Putting a displaced entry back links it under its name and removes the aside.
// An entry swapped in at the aside name after the link is not the one that was
// put back and stays.
func TestUndisplaceLeavesAnAsideSwappedAfterTheLink(t *testing.T) {
	dir := t.TempDir()
	pin := gapsPinned(t, dir)
	covWrite(t, filepath.Join(dir, "aside"), "original\n")
	setBeforeUnlinkInspected(t, func(rel string) {
		swapIn(t, filepath.Join(dir, rel), "swapped in\n")
	})
	logs := captureWarnings(t)

	if err := undisplace(dirRef{fd: int(pin.Fd())}, "aside", "live"); err != nil {
		t.Fatal(err)
	}

	if got, err := os.ReadFile(filepath.Join(dir, "live")); err != nil || string(got) != "original\n" {
		t.Fatalf("live = %q, %v, want the entry that was put back", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "aside")); err != nil || string(got) != "swapped in\n" {
		t.Fatalf("aside = %q, %v, want the swapped-in entry left", got, err)
	}
	if got := strings.Count(logs.String(), "was replaced while it was put back"); got != 1 {
		t.Fatalf("logged the swap %d times, want once:\n%s", got, logs)
	}
}
