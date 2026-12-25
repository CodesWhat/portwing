// SPDX-License-Identifier: MIT

package docker

import (
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// stackJournal is the smallest journal that names a stack, sealed.
func stackJournal(own string) string {
	return stackJournalIn("/stacks", own)
}

// stackJournalIn is stackJournal for a stack of the stacks directory given.
func stackJournalIn(stacksDir, own string) string {
	return sealed(fmt.Sprintf(`{"version":%d,"stacksDir":%q,"own":%q,"state":"applying","changes":[],"dirs":[]}`, txnJournalVersion, stacksDir, own))
}

func sealed(journal string) string { return string(sealJournal([]byte(journal))) }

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

// A directory holding nothing but its marker has nothing to protect: it goes
// before any stack's newest, whatever its age.
func TestPruneRetainedPrunesAMarkerOnlyDirectoryFirst(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	setInt(t, &txnMaxRetained, 2)
	seedStackRetained(t, state, opName(1), 1, 10, "b")
	empty := seedRetained(t, state, opName(2), 2, 10)
	removeJournal(t, empty)
	if err := os.Remove(filepath.Join(empty, "0001.bak")); err != nil {
		t.Fatal(err)
	}
	seedStackRetained(t, state, opName(3), 3, 10, "a") // just retained
	pruneRetained(retained, opName(3))
	requireRetainedSet(t, state, 1, 3)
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
	got := retainedStack(retained, "op")
	if want := (retainedKey{stacksDir: "/stacks", own: foldStackKey("a")}); got != want {
		t.Fatalf("a journal of exactly the limit: retainedStack = %+v, want %+v", got, want)
	}
	setInt64(t, &txnMaxJournal, int64(len(journal))-1)
	if got := retainedStack(retained, "op"); got != (retainedKey{op: "op"}) {
		t.Fatalf("a journal one byte over the limit: retainedStack = %+v, want unknown", got)
	}
}

// Neither two stacks nor a stack and an unknown directory share a key, whatever
// the journal puts in the two names.
func TestRetainedStackKeysDoNotCollide(t *testing.T) {
	retained := t.TempDir()
	seen := map[retainedKey]string{}
	for name, journal := range map[string]string{
		"one":     stackJournalIn("/a\x00b", "c"),
		"two":     sealed(fmt.Sprintf(`{"version":%d,"stacksDir":"/a","own":"b\u0000c"}`, txnJournalVersion)),
		"three":   stackJournalIn("/a", "b/c"),
		"four":    stackJournalIn("/a/b", "c"),
		"unknown": sealed("not json"),
		"five":    stackJournalIn("/", "unknown"),
	} {
		if err := os.MkdirAll(filepath.Join(retained, name), 0o700); err != nil {
			t.Fatal(err)
		}
		writeJournalFile(t, filepath.Join(retained, name), journal)
		key := retainedStack(retained, name)
		if key == (retainedKey{}) {
			t.Fatalf("%s: no key", name)
		}
		if other, ok := seen[key]; ok {
			t.Fatalf("%s and %s share the key %+v", name, other, key)
		}
		seen[key] = name
	}
}

// When the first candidate already has a surplus, a later candidate with one
// too doesn't replace it: the oldest of the surplus goes.
func TestNextPruneTakesTheFirstOfSeveralStacksWithASurplus(t *testing.T) {
	ops := []retainedOp{{name: "o0"}, {name: "o1"}, {name: "o2"}, {name: "o3"}}
	x, y := retainedKey{own: "x"}, retainedKey{own: "y"}
	stacks := []retainedKey{x, x, y, y}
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
	if got := retainedStack(retained, "op"); got != (retainedKey{op: "op"}) {
		t.Fatalf("retainedStack = %+v, want unknown", got)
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

// writeJournalFile replaces the journal of a seeded retained directory.
func writeJournalFile(t *testing.T, dir, journal string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, txnJournalName), []byte(journal), 0o600); err != nil {
		t.Fatal(err)
	}
}

func removeJournal(t *testing.T, dir string) {
	t.Helper()
	if err := os.Remove(filepath.Join(dir, txnJournalName)); err != nil {
		t.Fatal(err)
	}
}

// skipAsRoot skips a test that needs a permission to be refused.
func skipAsRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root is not refused by file permissions")
	}
}

// requireRetainedSet fails unless exactly the named operations are retained.
func requireRetainedSet(t *testing.T, state string, ids ...int) {
	t.Helper()
	want := map[string]bool{}
	for _, i := range ids {
		want[opName(i)] = true
	}
	if got := retainedSet(t, state); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("retained = %v, want %v", got, want)
	}
}

// A directory whose stack can't be determined may be that stack's only copy. It
// counts as a stack of its own, so another stack's older directory goes first.
func TestPruneRetainedProtectsADirectoryWhoseStackIsUnknown(t *testing.T) {
	// failStat makes the stat of the unknown directory's journal fail.
	failStat := func(t *testing.T, dir string, stat func(*os.File) (fs.FileInfo, error)) {
		t.Helper()
		orig := txnFstat
		txnFstat = func(f *os.File) (fs.FileInfo, error) {
			if f.Name() == filepath.Join(dir, txnJournalName) {
				return stat(f)
			}
			return orig(f)
		}
		t.Cleanup(func() { txnFstat = orig })
	}
	// journal replaces the unknown directory's journal with a sealed one.
	journal := func(body string) func(*testing.T, string) {
		return func(t *testing.T, dir string) { writeJournalFile(t, dir, sealed(body)) }
	}
	for name, damage := range map[string]func(t *testing.T, dir string){
		"the journal can't be opened": func(t *testing.T, dir string) {
			skipAsRoot(t)
			if err := os.Chmod(filepath.Join(dir, txnJournalName), 0); err != nil {
				t.Fatal(err)
			}
		},
		"the journal can't be stat'ed": func(t *testing.T, dir string) {
			failStat(t, dir, func(*os.File) (fs.FileInfo, error) { return nil, unix.EIO })
		},
		"the journal can't be read": func(t *testing.T, dir string) {
			// A directory that the stat calls a plain file fails at the read.
			plain, err := os.Stat(filepath.Join(dir, "0001.bak"))
			if err != nil {
				t.Fatal(err)
			}
			removeJournal(t, dir)
			if err := os.Mkdir(filepath.Join(dir, txnJournalName), 0o700); err != nil {
				t.Fatal(err)
			}
			failStat(t, dir, func(*os.File) (fs.FileInfo, error) { return plain, nil })
		},
		"no journal beside a backup": removeJournal,
		"a link to a journal": func(t *testing.T, dir string) {
			target := filepath.Join(t.TempDir(), txnJournalName)
			if err := os.WriteFile(target, []byte(stackJournal("a")), 0o600); err != nil {
				t.Fatal(err)
			}
			removeJournal(t, dir)
			if err := os.Symlink(target, filepath.Join(dir, txnJournalName)); err != nil {
				t.Fatal(err)
			}
		},
		"a dangling link": func(t *testing.T, dir string) {
			removeJournal(t, dir)
			if err := os.Symlink(filepath.Join(dir, "nowhere"), filepath.Join(dir, txnJournalName)); err != nil {
				t.Fatal(err)
			}
		},
		"a FIFO": func(t *testing.T, dir string) {
			removeJournal(t, dir)
			if err := unix.Mkfifo(filepath.Join(dir, txnJournalName), 0o600); err != nil {
				t.Skipf("no FIFO here: %v", err)
			}
		},
		"a directory": func(t *testing.T, dir string) {
			removeJournal(t, dir)
			if err := os.Mkdir(filepath.Join(dir, txnJournalName), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"over the size limit": func(t *testing.T, dir string) {
			setInt64(t, &txnMaxJournal, 200)
			writeJournalFile(t, dir, stackJournal(strings.Repeat("x", 200)))
		},
		"a failed checksum": func(t *testing.T, dir string) {
			writeJournalFile(t, dir, "{}\nsha256:00\n")
		},
		"a sealed journal that is not JSON": func(t *testing.T, dir string) {
			writeJournalFile(t, dir, sealed("not json"))
		},
		"an empty object":             journal("{}"),
		"null":                        journal("null"),
		"another version":             journal(`{"version":99,"stacksDir":"/stacks","own":"b"}`),
		"an own that leaves":          journal(fmt.Sprintf(`{"version":%d,"stacksDir":"/stacks","own":"../escape"}`, txnJournalVersion)),
		"an empty own":                journal(fmt.Sprintf(`{"version":%d,"stacksDir":"/stacks","own":""}`, txnJournalVersion)),
		"an own that is not a string": journal(fmt.Sprintf(`{"version":%d,"stacksDir":"/stacks","own":5}`, txnJournalVersion)),
		"no stacks directory": func(t *testing.T, dir string) {
			writeJournalFile(t, dir, sealed(fmt.Sprintf(`{"version":%d,"own":"a"}`, txnJournalVersion)))
		},
		"a relative stacks directory": func(t *testing.T, dir string) {
			writeJournalFile(t, dir, stackJournalIn("stacks", "a"))
		},
		"a stacks directory that is not a string": func(t *testing.T, dir string) {
			writeJournalFile(t, dir, sealed(fmt.Sprintf(`{"version":%d,"own":"a","stacksDir":5}`, txnJournalVersion)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			state := t.TempDir()
			retained := filepath.Join(state, txnRetainedDirName)
			setInt(t, &txnMaxRetained, 2)
			damage(t, seedStackRetained(t, state, opName(1), 1, 10, "b"))
			seedStackRetained(t, state, opName(2), 2, 10, "a")
			seedStackRetained(t, state, opName(3), 3, 10, "a")
			pruneRetained(retained, opName(3))
			requireRetainedSet(t, state, 1, 3)
		})
	}
}

// A directory that can't be listed is not known to be empty.
func TestPruneRetainedProtectsADirectoryItCannotList(t *testing.T) {
	skipAsRoot(t)
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	setInt(t, &txnMaxRetained, 2)
	locked := seedStackRetained(t, state, opName(1), 1, 10, "b")
	removeJournal(t, locked)
	if err := os.Chmod(locked, 0o300); err != nil { // #nosec G302 -- a directory that can be entered and not listed.
		t.Fatal(err)
	}
	// Both names, so the temp directory can be removed after a failure too.
	t.Cleanup(func() {
		_ = os.Chmod(locked, 0o700)                                              // #nosec G302 -- a directory.
		_ = os.Chmod(filepath.Join(retained, txnPruningPrefix+opName(1)), 0o700) // #nosec G302 -- a directory.
	})
	seedStackRetained(t, state, opName(2), 2, 10, "a")
	seedStackRetained(t, state, opName(3), 3, 10, "a")
	pruneRetained(retained, opName(3))
	requireRetainedSet(t, state, 1, 3)
}

// The same when the listing itself fails after the directory opened.
func TestPruneRetainedProtectsADirectoryWhoseListingFails(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	setInt(t, &txnMaxRetained, 2)
	failing := seedStackRetained(t, state, opName(1), 1, 10, "b")
	removeJournal(t, failing)
	orig := txnReadRetained
	txnReadRetained = func(d *os.File, n int) ([]os.DirEntry, error) {
		if d.Name() == failing {
			return nil, unix.EIO
		}
		return orig(d, n)
	}
	t.Cleanup(func() { txnReadRetained = orig })
	seedStackRetained(t, state, opName(2), 2, 10, "a")
	seedStackRetained(t, state, opName(3), 3, 10, "a")
	pruneRetained(retained, opName(3))
	requireRetainedSet(t, state, 1, 3)
}

// The same stack name under two stacks directories is two stacks.
func TestPruneRetainedKeepsSameNamedStacksOfTwoStacksDirectoriesApart(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	setInt(t, &txnMaxRetained, 2)
	writeJournalFile(t, seedRetained(t, state, opName(1), 1, 10), stackJournalIn("/one", "app"))
	writeJournalFile(t, seedRetained(t, state, opName(2), 2, 10), stackJournalIn("/two", "app"))
	writeJournalFile(t, seedRetained(t, state, opName(3), 3, 10), stackJournalIn("/two", "app"))
	pruneRetained(retained, opName(3))
	requireRetainedSet(t, state, 1, 3)
}

// Spellings of one stacks directory that clean to the same path are one.
func TestPruneRetainedCleansTheStacksDirectory(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	setInt(t, &txnMaxRetained, 2)
	seedStackRetained(t, state, opName(1), 1, 10, "b")
	for i, dir := range []string{"/stacks/", "/stacks", "/x/../stacks/."} {
		writeJournalFile(t, seedRetained(t, state, opName(i+2), uint64(i+2), 10), stackJournalIn(dir, "a"))
	}
	pruneRetained(retained, opName(4))
	requireRetainedSet(t, state, 1, 4)
}

// A removal that failed leaves its directory present, but it doesn't make a
// newer one of its stack surplus: another stack's older directory goes.
func TestPruneRetainedKeepsAStacksNewestAfterAFailedRemoval(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	setInt(t, &txnMaxRetained, 3)
	seedStackRetained(t, state, opName(1), 1, 10, "a")
	seedStackRetained(t, state, opName(2), 2, 10, "a")
	seedStackRetained(t, state, opName(3), 3, 10, "b")
	seedStackRetained(t, state, opName(4), 4, 10, "b")
	orig := txnRename
	txnRename = func(from, to string) error {
		if filepath.Base(from) == opName(1) {
			return unix.EIO
		}
		return orig(from, to)
	}
	t.Cleanup(func() { txnRename = orig })
	pruneRetained(retained, opName(4))
	requireRetainedSet(t, state, 1, 2, 4)
}

// The warning says what can be left over the byte budget, which is not the
// newest of each stack.
func TestPruneRetainedOverBudgetWarningSaysWhatIsLeft(t *testing.T) {
	state := t.TempDir()
	seedStackRetained(t, state, opName(1), 1, 400, "a")
	seedStackRetained(t, state, opName(2), 2, 400, "b")
	setInt64(t, &txnMaxRetainedBytes, 10)
	logs := captureWarnings(t)
	pruneRetained(filepath.Join(state, txnRetainedDirName), opName(2))
	requireRetainedSet(t, state, 2)
	out := logs.String()
	if !strings.Contains(out, "over their size bound") || !strings.Contains(out, "only the one just retained and any that could not be removed are left") {
		t.Fatalf("warning:\n%s", out)
	}
}

// modelNextPrune is the pruning rule written out plainly: of the directories
// that may go, the oldest with nothing to protect, else the oldest with a later
// directory of its stack still present, else the oldest.
func modelNextPrune(ops []retainedOp, stacks []retainedKey, state []int, keep string) int {
	var mayGo []int
	for i := range ops {
		if state[i] == pruneHeld && ops[i].name != keep {
			mayGo = append(mayGo, i)
		}
	}
	for _, i := range mayGo {
		if stacks[i] == (retainedKey{}) {
			return i
		}
	}
	for _, i := range mayGo {
		for later := i + 1; later < len(ops); later++ {
			if state[later] != pruneGone && stacks[later] == stacks[i] {
				return i
			}
		}
	}
	if len(mayGo) > 0 {
		return mayGo[0]
	}
	return -1
}

// nextPrune agrees with the model through whole pruning passes with removals
// that fail. keep is the newest or nothing in production; every position is
// tried, which covers those.
func TestNextPruneAgreesWithTheModel(t *testing.T) {
	// Nothing to protect, stacks that differ in one part and unknown ones.
	kinds := []retainedKey{{}, {stacksDir: "/one", own: "a"}, {stacksDir: "/two", own: "a"}, {stacksDir: "/one", own: "b"}, {op: "a"}}
	r := rand.New(rand.NewPCG(1, 2)) // #nosec G404 -- a repeatable test sequence.
	for run := range 20000 {
		n := r.IntN(10)
		ops := make([]retainedOp, n)
		stacks := make([]retainedKey, n)
		state := make([]int, n)
		for i := range ops {
			ops[i].name = fmt.Sprintf("o%d", i)
			stacks[i] = kinds[r.IntN(1+r.IntN(len(kinds)))]
		}
		keep := ""
		if k := r.IntN(n + 1); k < n {
			keep = ops[k].name
		}
		for {
			got, want := nextPrune(ops, stacks, state, keep), modelNextPrune(ops, stacks, state, keep)
			if got != want {
				t.Fatalf("run %d: nextPrune = %d, want %d (stacks %+v, state %v, keep %q)", run, got, want, stacks, state, keep)
			}
			if got < 0 {
				break
			}
			state[got] = pruneGone
			if r.IntN(3) == 0 {
				state[got] = pruneFailed
			}
		}
		for i := range ops {
			if state[i] == pruneHeld && ops[i].name != keep {
				t.Fatalf("run %d: %s was left a candidate (stacks %+v, state %v)", run, ops[i].name, stacks, state)
			}
		}
	}
}
