// SPDX-License-Identifier: MIT

package docker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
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

// A retained operation whose journal fails its checksum is not read: it doesn't
// count as one of the stack it names, so that stack's churn can't evict it, and
// nothing in it is logged or rewritten.
func TestPruneRetainedLeavesAJournalThatFailsItsChecksumAlone(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	bad := seedStackRetained(t, state, opName(0), 1, 1, "app")
	broken := strings.Replace(stackJournal("app"), `"state":"applying"`, `"state":"planted-marker"`, 1)
	if broken == stackJournal("app") {
		t.Fatal("the journal was not changed")
	}
	if err := os.WriteFile(filepath.Join(bad, txnJournalName), []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		seedStackRetained(t, state, opName(i), uint64(i+1), 1, "app")
	}
	old := txnMaxRetained
	txnMaxRetained = 2
	t.Cleanup(func() { txnMaxRetained = old })
	logs := captureWarnings(t)

	pruneRetained(retained, "")

	got := retainedSet(t, state)
	if len(got) != 2 || !got[opName(0)] || !got[opName(3)] {
		t.Fatalf("retained = %v, want the unreadable one and the stack's newest", got)
	}
	if data, err := os.ReadFile(filepath.Join(bad, txnJournalName)); err != nil || string(data) != broken {
		t.Fatalf("the refused journal changed: %q, %v", data, err)
	}
	if strings.Contains(logs.String(), "planted-marker") {
		t.Fatalf("the refused journal was logged:\n%s", logs)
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

func TestRetainedStackIgnoresAJournalThatIsNotAPlainFile(t *testing.T) {
	retained := t.TempDir()
	if err := os.MkdirAll(filepath.Join(retained, "op", txnJournalName), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, refused := retainedStack(retained, "op"); got != "" || refused {
		t.Fatalf("retainedStack = %q, want none", got)
	}
}

func TestPruneRetainedKeepsAnOperationItCouldNotRename(t *testing.T) {
	_, state := journalFixture(t)
	for _, name := range []string{"00000000000000a1", "00000000000000a2", "00000000000000a3"} {
		seedRetained(t, state, name, uint64(name[len(name)-1]-'0'), 10)
	}
	setInt(t, &txnMaxRetained, 1)
	orig := txnRename
	txnRename = func(string, string) error { return unix.EIO }
	t.Cleanup(func() { txnRename = orig })
	pruneRetained(filepath.Join(state, txnRetainedDirName), "")
	if got := len(retainedOps(t, state)); got != 3 {
		t.Fatalf("%d operations left, want all 3 after the failed removals", got)
	}
}
