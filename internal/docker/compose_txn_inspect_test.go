// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// How recovery reads a stack file decides whether it may give up the journal,
// so an error it has no rule for is never read as "someone else's content".

func TestClassifyOpenError(t *testing.T) {
	for name, tc := range map[string]struct {
		err         error
		wantSum     string
		wantPresent bool
		wantErr     bool
	}{
		"absent":            {err: &fs.PathError{Op: "openat", Err: unix.ENOENT}},
		"link":              {err: &fs.PathError{Op: "openat", Err: unix.ELOOP}, wantSum: "other", wantPresent: true},
		"file as dir":       {err: &fs.PathError{Op: "openat", Err: unix.ENOTDIR}, wantSum: "other", wantPresent: true},
		"unconfirmed ENXIO": {err: &fs.PathError{Op: "openat", Err: unix.ENXIO}, wantErr: true},
		"confirmed socket":  {err: fmt.Errorf("refusing special file %q: %w", "x", errNotRegular), wantSum: "other", wantPresent: true},
		"stat failed":       {err: fmt.Errorf("statting: %w: %w", errUnconfirmed, unix.ENOENT), wantErr: true},
		"directory":         {err: &fs.PathError{Op: "openat", Err: unix.EISDIR}, wantSum: "other", wantPresent: true},
		"wrong type":        {err: errNotRegular, wantSum: "other", wantPresent: true},
		"out of memory":     {err: &fs.PathError{Op: "openat", Err: unix.ENOMEM}, wantErr: true},
		"io error":          {err: &fs.PathError{Op: "openat", Err: unix.EIO}, wantErr: true},
		"denied":            {err: &fs.PathError{Op: "openat", Err: unix.EACCES}, wantErr: true},
		"descriptors":       {err: &fs.PathError{Op: "openat", Err: unix.EMFILE}, wantErr: true},
		"interrupted":       {err: &fs.PathError{Op: "openat", Err: unix.EINTR}, wantErr: true},
		"no unknown guess":  {err: errors.New("something else"), wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			sum, present, err := classifyOpenError(tc.err)
			if (err != nil) != tc.wantErr || sum != tc.wantSum || present != tc.wantPresent {
				t.Fatalf("classifyOpenError(%v) = %q, %v, %v", tc.err, sum, present, err)
			}
		})
	}
}

// failOpenOf makes the open of rel fail with err, and leaves every other open
// alone.
func failOpenOf(t *testing.T, rel string, err error) {
	t.Helper()
	orig := txnOpenPinned
	txnOpenPinned = func(pin *os.File, r string) (*os.File, error) {
		if r == rel {
			return nil, &fs.PathError{Op: "openat", Path: r, Err: err}
		}
		return orig(pin, r)
	}
	t.Cleanup(func() { txnOpenPinned = orig })
}

// An open that fails for a reason outside the known set must not retire the
// journal, or keep it as "someone else changed this": the stack's file could be
// the update's or the original. The journal stays pending and is retried.
func TestRecoveryLeavesTheJournalPendingOnAnUnexpectedInspectionError(t *testing.T) {
	for name, errno := range map[string]error{"ENOMEM": syscall.ENOMEM, "EIO": syscall.EIO, "EINTR": syscall.EINTR} {
		t.Run(name, func(t *testing.T) {
			stacks, state := crashApplied(t)
			revertTail(t, stacks)
			orig := txnOpenPinned
			failOpenOf(t, "conf/keep.txt", errno)
			logs := captureWarnings(t)
			cm := journalManager(stacks, state)
			if ops := opDirs(t, state); len(ops) != 1 {
				t.Fatalf("op dirs = %v, want the journal pending", ops)
			}
			if ops := retainedOps(t, state); len(ops) != 0 {
				t.Fatalf("retained ops = %v, want none", ops)
			}
			// Nothing was restored or removed while the stack was unreadable.
			requireStackFile(t, stacks, "compose.yaml", "new compose\n")
			requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
			requireStackFile(t, stacks, "a/b/c.conf", "created\n")
			if got := strings.Count(logs.String(), "the journal stays pending"); got != 1 {
				t.Fatalf("logged %d pending lines, want once:\n%s", got, logs)
			}
			requireOneBlockedError(t, state, logs.String(), "reading a compose stack file before restoring it failed")
			if strings.Contains(logs.String(), "nothing restored") || strings.Contains(logs.String(), "journal retired") {
				t.Fatalf("an unreadable stack was reported as settled:\n%s", logs)
			}
			canonical, err := filepath.EvalSymlinks(stacks)
			if err != nil {
				t.Fatal(err)
			}
			if err := cm.checkTxnPending(filepath.Join(canonical, "app")); err == nil {
				t.Fatal("the stack takes operations while its journal is pending")
			}
			// The next attempt, with the stack readable, settles it as a mix.
			txnOpenPinned = orig
			cm.RecoverComposeTxns()
			requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
			requireNoStackFile(t, stacks, "a/b/c.conf")
			if ops := opDirs(t, state); len(ops) != 0 {
				t.Fatalf("op dirs after the retry = %v", ops)
			}
		})
	}
}

// A file replaced by a directory or a FIFO is positively not the update's
// content, so that is "someone else changed this", not an unreadable stack.
func TestRecoveryReadsAWrongTypeOfFileAsChanged(t *testing.T) {
	for name, replace := range map[string]func(t *testing.T, path string){
		"directory": func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o750); err != nil {
				t.Fatal(err)
			}
		},
		"fifo": func(t *testing.T, path string) {
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"symlink": func(t *testing.T, path string) {
			if err := os.Symlink("compose.yaml", path); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			stacks, state := crashApplied(t)
			path := filepath.Join(stacks, "app", "conf", "keep.txt")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			replace(t, path)
			logs := captureWarnings(t)
			journalManager(stacks, state)
			requireKept(t, state, logs, "nothing restored", "conf/keep.txt")
		})
	}
}

// countHashed records how many bytes recovery reads from each stack file it
// hashes, keyed by the file's base name.
func countHashed(t *testing.T) map[string]int64 {
	t.Helper()
	read := map[string]int64{}
	orig := txnHashRead
	txnHashRead = func(f *os.File) io.Reader {
		return countingReader{r: f, n: func(k int) { read[filepath.Base(f.Name())] += int64(k) }}
	}
	t.Cleanup(func() { txnHashRead = orig })
	return read
}

type countingReader struct {
	r io.Reader
	n func(int)
}

func (c countingReader) Read(p []byte) (int, error) {
	k, err := c.r.Read(p)
	c.n(k)
	return k, err
}

func readJournalChanges(t *testing.T, state string) []stackChange {
	t.Helper()
	data := readSealed(t, filepath.Join(state, composeTxnDirName, opDirs(t, state)[0], txnJournalName))
	var j txnJournal
	if err := json.Unmarshal(data, &j); err != nil {
		t.Fatal(err)
	}
	return j.Changes
}

// The journal records the length of what each change writes and of each backup.
func TestJournalRecordsFileSizes(t *testing.T) {
	_, state := crashApplied(t)
	// rel -> per change, in order: applied size, backup size; -1 for none. The
	// env file is written with the upload and removed by a second plan, so its
	// removal backs up what the first wrote.
	want := map[string][][2]int64{
		"compose.yaml":  {{int64(len("new compose\n")), int64(len("old compose\n"))}},
		"conf/keep.txt": {{int64(len("new keep\n")), int64(len("old keep\n"))}},
		"a/b/c.conf":    {{int64(len("created\n")), -1}},
		".env.drydock":  {{-1, int64(len("OLD=1\n"))}},
	}
	seen := map[string]int{}
	for _, c := range readJournalChanges(t, state) {
		w, ok := want[c.Rel]
		if !ok || seen[c.Rel] >= len(w) {
			t.Fatalf("unexpected change %q", c.Rel)
		}
		pair := w[seen[c.Rel]]
		seen[c.Rel]++
		for i, got := range []*int64{c.AppliedSize, c.BackupSize} {
			switch {
			case pair[i] < 0 && got != nil:
				t.Fatalf("%s has size %d at %d, want none", c.Rel, *got, i)
			case pair[i] >= 0 && (got == nil || *got != pair[i]):
				t.Fatalf("%s size[%d] is not %d (recorded: %v)", c.Rel, i, pair[i], got != nil)
			}
		}
	}
	for rel, w := range want {
		if seen[rel] != len(w) {
			t.Fatalf("saw %d changes of %s, want %d", seen[rel], rel, len(w))
		}
	}
}

// A file whose length is neither the update's nor the original's is someone
// else's, and recovery doesn't read it.
func TestRecoveryDoesNotHashAFileOfAnotherLength(t *testing.T) {
	stacks, state := crashApplied(t)
	writeStackFile(t, stacks, "compose.yaml", strings.Repeat("x", 1<<20))
	read := countHashed(t)
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireKept(t, state, logs, "nothing restored", "compose.yaml")
	if got := read["compose.yaml"]; got != 0 {
		t.Fatalf("read %d bytes of a file whose length matches nothing", got)
	}
	// The files whose lengths do match are still hashed.
	if read["keep.txt"] == 0 {
		t.Fatalf("a file of a matching length was not read: %v", read)
	}
}

// A file of the right length with other content is read, and found different.
func TestRecoveryHashesAFileOfAMatchingLength(t *testing.T) {
	stacks, state := crashApplied(t)
	writeStackFile(t, stacks, "compose.yaml", "xxx compose\n")
	read := countHashed(t)
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireKept(t, state, logs, "nothing restored", "compose.yaml")
	if got := read["compose.yaml"]; got != int64(len("xxx compose\n")) {
		t.Fatalf("read %d bytes, want the whole file", got)
	}
}

// A journal from a build that recorded no lengths is hashed as it always was.
func TestRecoveryHashesEveryFileOfAJournalWithoutSizes(t *testing.T) {
	stacks, state := crashApplied(t)
	stripJournalFields(t, state, "appliedSize", "backupSize")
	writeStackFile(t, stacks, "compose.yaml", strings.Repeat("x", 1<<20))
	read := countHashed(t)
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireKept(t, state, logs, "nothing restored", "compose.yaml")
	if got := read["compose.yaml"]; got != 1<<20 {
		t.Fatalf("read %d bytes, want all %d", got, 1<<20)
	}
}

// And such a journal still settles the cases it did before.
func TestRecoveryOfAJournalWithoutSizesStillRestoresAMix(t *testing.T) {
	stacks, state := crashApplied(t)
	stripJournalFields(t, state, "appliedSize", "backupSize")
	revertTail(t, stacks)
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireRetired(t, state, logs)
}

func TestJournalWithANegativeSizeIsNotUsed(t *testing.T) {
	bad := int64(-1)
	j := &txnJournal{Version: txnJournalVersion, Own: "app", Changes: []stackChange{{Rel: "x", Staged: ".portwing-0000000000a1", AppliedSize: &bad}}}
	if err := j.validate(); err == nil {
		t.Fatal("a negative applied size was accepted")
	}
	j.Changes[0] = stackChange{Rel: "x", Staged: ".portwing-0000000000a1", Backup: backupName(0), Restore: ".portwing-r0000000000a1", BackupSize: &bad}
	if err := j.validate(); err == nil {
		t.Fatal("a negative backup size was accepted")
	}
}

func TestPositionInTheChainOfStates(t *testing.T) {
	st := func(sum string, mode uint32, known bool) fileState {
		return fileState{present: true, sum: sum, mode: mode, modeKnown: known}
	}
	orig, applied := st("aa", 0o640, true), st("bb", 0o600, true)
	same := []fileState{st("aa", 0o640, true), st("aa", 0o600, true)}
	for name, tc := range map[string]struct {
		states []fileState
		cur    fileState
		want   int
	}{
		"applied content, any mode":      {[]fileState{orig, applied}, st("bb", 0o777, true), 1},
		"original content, any mode":     {[]fileState{orig, applied}, st("aa", 0o777, true), 0},
		"other content":                  {[]fileState{orig, applied}, st("cc", 0o600, true), -1},
		"absent is not present":          {[]fileState{orig, applied}, fileState{}, -1},
		"same bytes, the applied mode":   {same, st("aa", 0o600, true), 1},
		"same bytes, the original mode":  {same, st("aa", 0o640, true), 0},
		"same bytes, neither mode":       {same, st("aa", 0o644, true), -1},
		"same bytes, applied mode unset": {[]fileState{st("aa", 0o640, true), st("aa", 0, false)}, st("aa", 0o644, true), 1},
		"same bytes, no mode read":       {same, fileState{present: true, sum: "aa"}, 1},
		"absent twice, last wins":        {[]fileState{{}, st("bb", 0o600, true), {}}, fileState{}, 2},
		"absent at the start":            {[]fileState{{}, st("bb", 0o600, true)}, fileState{}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			if got := position(tc.states, tc.cur); got != tc.want {
				t.Fatalf("position = %d, want %d", got, tc.want)
			}
		})
	}
}

func chmodStackFile(t *testing.T, stacks, rel string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(filepath.Join(stacks, "app", rel), mode); err != nil { //nolint:gosec // G302: a test fixture's mode
		t.Fatal(err)
	}
}

func stackFileMode(t *testing.T, stacks, rel string) os.FileMode {
	t.Helper()
	info, err := os.Stat(filepath.Join(stacks, "app", rel))
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

// The journal records the permission bits each change gives its file.
func TestJournalRecordsTheAppliedMode(t *testing.T) {
	stacks, state := crashApplied(t)
	seen := 0
	for _, c := range readJournalChanges(t, state) {
		if c.Staged == "" {
			if c.AppliedMode != nil {
				t.Fatalf("%s is removed and has a mode", c.Rel)
			}
			continue
		}
		seen++
		if c.AppliedMode == nil {
			t.Fatalf("%s has no applied mode", c.Rel)
		}
		// The env file is written and then removed by a later plan.
		if c.Rel == ".env.drydock" {
			continue
		}
		if got := stackFileMode(t, stacks, c.Rel); os.FileMode(*c.AppliedMode) != got {
			t.Fatalf("%s: journaled mode %04o, file has %04o", c.Rel, *c.AppliedMode, got)
		}
	}
	if seen == 0 {
		t.Fatal("no staged change seen")
	}
}

// The permission bits are looked at only for a file whose content is both the
// original's and the update's, so a file with the update's bytes and other bits
// is still the update's: a chmod the filesystem didn't keep, or one made since,
// is not a reason to give up the journal.
func TestRecoveryIgnoresThePermissionsOfAFileOnlyOneStateHas(t *testing.T) {
	stacks, state := crashApplied(t)
	chmodStackFile(t, stacks, "conf/keep.txt", 0o660)
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireRetired(t, state, logs, "kept as they are")
	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	if got := stackFileMode(t, stacks, "conf/keep.txt"); got != 0o660 {
		t.Fatalf("mode = %04o, the file was touched", got)
	}
}

// The same for a file holding the original bytes: another mode, as a restore
// onto a fresh inode can leave, is not a change, and the rest is restored.
func TestRecoveryIgnoresThePermissionsOfAnOriginalFile(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	chmodStackFile(t, stacks, ".env.drydock", 0o644)
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireRetired(t, state, logs, "journal retired")
	if got := stackFileMode(t, stacks, ".env.drydock"); got != 0o644 {
		t.Fatalf("mode = %04o, the file was touched", got)
	}
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
}

// A journal that records no applied mode compares content alone, as it did.
func TestRecoveryOfAJournalWithoutModesComparesContentAlone(t *testing.T) {
	stacks, state := crashApplied(t)
	stripJournalFields(t, state, "appliedMode")
	chmodStackFile(t, stacks, "conf/keep.txt", 0o660)
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireRetired(t, state, logs, "kept as they are")
	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
}

func TestJournalWithAModeThatIsNotPermissionBitsIsNotUsed(t *testing.T) {
	bad := uint32(0o4755)
	j := &txnJournal{Version: txnJournalVersion, Own: "app", Changes: []stackChange{{Rel: "x", Staged: ".portwing-0000000000a1", AppliedMode: &bad}}}
	if err := j.validate(); err == nil {
		t.Fatal("a setuid applied mode was accepted")
	}
}
