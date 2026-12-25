// SPDX-License-Identifier: MIT

package docker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stackJournal is the smallest journal that names a stack, sealed.
func stackJournal(own string) string {
	return string(sealJournal(fmt.Appendf(nil, `{"version":%d,"own":%q,"state":"applying","changes":[],"dirs":[]}`, txnJournalVersion, own)))
}

// seedStackRetained is seedRetained with a journal that names its stack.
func seedStackRetained(t *testing.T, state, name string, seq uint64, payload int, own string) string {
	t.Helper()
	dir := seedRetained(t, state, name, seq, payload)
	if err := os.WriteFile(filepath.Join(dir, txnJournalName), []byte(stackJournal(own)), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func retainedSet(t *testing.T, state string) map[string]bool {
	t.Helper()
	got := map[string]bool{}
	for _, n := range retainedOps(t, state) {
		got[n] = true
	}
	return got
}

func opName(i int) string { return fmt.Sprintf("00000000000000a%x", i) }

// One stack's failing updates can't push another stack's only retained
// operation out: they evict their own older ones, whatever the bound that was
// passed.
func TestPruneRetainedKeepsAnotherStacksOnlyOpWhenOneStackChurns(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	setInt(t, &txnMaxRetained, 3)
	seedStackRetained(t, state, opName(1), 1, 10, "b") // the only copy of b's files
	for i := 2; i <= 6; i++ {
		seedStackRetained(t, state, opName(i), uint64(i), 10, "a")
	}
	pruneRetained(retained, opName(6))
	got := retainedSet(t, state)
	want := map[string]bool{opName(1): true, opName(5): true, opName(6): true}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("retained = %v, want b's op and a's two newest %v", got, want)
	}
}

// The same through the real retain path: 40 operations of stack a retained one
// after another leave stack b's single operation in place.
func TestRetainOpDirNeverEvictsAnotherStacksOnlyOp(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	txnDir := filepath.Join(state, "compose-txn")
	if err := os.MkdirAll(txnDir, 0o700); err != nil {
		t.Fatal(err)
	}
	retain := func(i int, own string) {
		t.Helper()
		opDir := filepath.Join(txnDir, fmt.Sprintf("%016x", i))
		if err := os.Mkdir(opDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(opDir, txnJournalName), []byte(stackJournal(own)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(opDir, "0001.bak"), []byte("backup"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := retainOpDir(opDir, retained); err != nil {
			t.Fatal(err)
		}
	}
	retain(1, "b")
	for i := 2; i <= 40; i++ {
		retain(i, "a")
	}
	got := retainedSet(t, state)
	if !got[fmt.Sprintf("%016x", 1)] {
		t.Fatalf("stack b's only retained operation was evicted: %v", got)
	}
	if len(got) != txnMaxRetained {
		t.Fatalf("retained = %d operations, want the bound %d: %v", len(got), txnMaxRetained, got)
	}
	if !got[fmt.Sprintf("%016x", 40)] {
		t.Fatalf("the operation just retained is gone: %v", got)
	}
}

// The byte bound protects a stack's only operation the same way.
func TestPruneRetainedByteBoundKeepsAnotherStacksOnlyOp(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	b := seedStackRetained(t, state, opName(1), 1, 400, "b")
	size := dirBytes(b)
	for i := 2; i <= 6; i++ {
		seedStackRetained(t, state, opName(i), uint64(i), 400, "a")
	}
	setInt64(t, &txnMaxRetainedBytes, 3*size+1)
	pruneRetained(retained, opName(6))
	got := retainedSet(t, state)
	if !got[opName(1)] || !got[opName(6)] || len(got) != 3 {
		t.Fatalf("retained = %v, want b's op, a's newest and one more", got)
	}
}

// With every stack down to one operation the global bound still holds, oldest
// first, so the disk stays bounded.
func TestPruneRetainedGlobalBoundHoldsWhenEveryStackHasOne(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	setInt(t, &txnMaxRetained, 3)
	for i := 1; i <= 6; i++ {
		seedStackRetained(t, state, opName(i), uint64(i), 10, fmt.Sprintf("stack%d", i))
	}
	pruneRetained(retained, opName(6))
	got := retainedSet(t, state)
	if len(got) != 3 || !got[opName(4)] || !got[opName(5)] || !got[opName(6)] {
		t.Fatalf("retained = %v, want the three newest", got)
	}
}

// Stacks with more than one operation give up the older ones before a stack's
// newest goes, and once they are down to one the oldest of those goes.
func TestPruneRetainedEvictsSurplusBeforeAnyStacksNewest(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	setInt(t, &txnMaxRetained, 2)
	seedStackRetained(t, state, opName(1), 1, 10, "b")
	seedStackRetained(t, state, opName(2), 2, 10, "a")
	seedStackRetained(t, state, opName(3), 3, 10, "a")
	seedStackRetained(t, state, opName(4), 4, 10, "c")
	pruneRetained(retained, opName(4))
	got := retainedSet(t, state)
	// a's older op goes first (count 4 to 3), then every stack is at one and b's,
	// the oldest, goes.
	if len(got) != 2 || !got[opName(3)] || !got[opName(4)] {
		t.Fatalf("retained = %v, want a's newest and c", got)
	}
}

// The operation just retained survives however the stacks stand, even alone
// over the byte bound and with the lowest sequence.
func TestPruneRetainedKeepsTheJustRetainedOpAcrossStacks(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	seedStackRetained(t, state, opName(1), 1, 400, "a") // just retained
	seedStackRetained(t, state, opName(2), 2, 400, "b")
	seedStackRetained(t, state, opName(3), 3, 400, "a")
	setInt64(t, &txnMaxRetainedBytes, 10)
	pruneRetained(retained, opName(1))
	if got := retainedOps(t, state); len(got) != 1 || got[0] != opName(1) {
		t.Fatalf("retained = %v, want only the one just retained", got)
	}
}

// A directory whose journal is missing, unreadable, too large, a link or names
// no valid stack has no stack to protect: it goes before any stack's newest,
// whatever its age.
func TestPruneRetainedPrunesStacklessDirectoriesFirst(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	setInt(t, &txnMaxRetained, 2)
	seedStackRetained(t, state, opName(1), 1, 10, "b")
	for i, journal := range []string{
		"{}",
		"not json",
		fmt.Sprintf(`{"version":%d,"own":"../escape"}`, txnJournalVersion),
		fmt.Sprintf(`{"version":%d,"own":""}`, txnJournalVersion),
		`{"version":99,"own":"b"}`,
	} {
		dir := seedRetained(t, state, opName(i+2), uint64(i+2), 10)
		if err := os.WriteFile(filepath.Join(dir, txnJournalName), sealJournal([]byte(journal)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	noJournal := seedRetained(t, state, opName(7), 7, 10)
	if err := os.Remove(filepath.Join(noJournal, txnJournalName)); err != nil {
		t.Fatal(err)
	}
	linked := seedRetained(t, state, opName(8), 8, 10)
	target := filepath.Join(t.TempDir(), "journal.json")
	if err := os.WriteFile(target, []byte(stackJournal("b")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(linked, txnJournalName)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(linked, txnJournalName)); err != nil {
		t.Fatal(err)
	}
	big := seedRetained(t, state, opName(9), 9, 10)
	if err := os.WriteFile(filepath.Join(big, txnJournalName), []byte(stackJournal(strings.Repeat("x", 200))), 0o600); err != nil {
		t.Fatal(err)
	}
	setInt64(t, &txnMaxJournal, 200)
	seedStackRetained(t, state, opName(10), 10, 10, "a") // just retained
	pruneRetained(retained, opName(10))
	got := retainedSet(t, state)
	if len(got) != 2 || !got[opName(1)] || !got[opName(10)] {
		t.Fatalf("retained = %v, want b's op and the one just retained", got)
	}
}

// Stack names that are one directory on a case-insensitive volume are one
// stack, so the case can't be used to look like several.
func TestPruneRetainedCountsCaseVariantsAsOneStack(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	setInt(t, &txnMaxRetained, 2)
	seedStackRetained(t, state, opName(1), 1, 10, "b")
	seedStackRetained(t, state, opName(2), 2, 10, "App")
	seedStackRetained(t, state, opName(3), 3, 10, "app")
	seedStackRetained(t, state, opName(4), 4, 10, "APP")
	pruneRetained(retained, opName(4))
	got := retainedSet(t, state)
	if len(got) != 2 || !got[opName(1)] || !got[opName(4)] {
		t.Fatalf("retained = %v, want b's op and the newest of app", got)
	}
}
