// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// txnFuzzMarker in a fuzzed journal is replaced with the stacks directory the
// recovery runs against, JSON-escaped. A journal for another stacks directory
// is left alone, so without it the fuzzer would have to guess a temporary path
// before any rollback code ran. txnFuzzDev and txnFuzzIno stand for the device
// and inode of the stack directory, which a journal records and recovery checks
// before it touches the stack.
const (
	txnFuzzMarker = "@STACKS@"
	txnFuzzDev    = "@DEV@"
	txnFuzzIno    = "@INO@"
	// txnFuzzOp is the operation directory's name, which recovery only opens
	// when it is sixteen lowercase hex digits.
	txnFuzzOp = "0123456789abcdef"
)

// FuzzRecoverComposeTxn writes arbitrary bytes as the journal of an
// interrupted compose transaction, with two backup files beside it, and runs
// the startup recovery over it. journal.json is read back after a crash, from a
// directory the agent trusts but whose content a crash, a full disk or a stray
// process can leave in any state, and its change list names paths to restore,
// remove and create.
//
// The layout is
//
//	world/
//	  stacks/app/...         the stacks directory, with a symlink out of it
//	  outside/               sentinel files recovery must never touch
//	  state/compose-txn/<16 hex>/  the operation directory: journal.json,
//	                         0001.bak, 0002.bak
//	  state/compose-txn-retained/  where recovery may move it
//	  state/compose-txn-retained.lock  the lock retention takes
//
// Recovery may change the stacks directory and the operation directory, and
// the retained directory an unsettled operation directory is moved to, with the
// lock file beside it, and nothing else: everything else under world/ must keep
// its names, file sizes, modes and modification times. When the operation
// directory was retained, the retained directory holds exactly it, with its
// journal, a marker and the backups as they were staged, and a second recovery
// leaves that copy as it is. A restore moves the entry it replaces aside, and
// the copy is kept only when it held none of the file's states, with a warning
// naming it: it is moved into the retained operation's displaced/ directory,
// with a sidecar that matches it, and no regular displaced file is left in the
// stack of an operation that was retained. A displaced entry that is not a
// regular file stays in the stack, with a warning naming it, and a second
// recovery leaves it as it is. Nothing may panic.
func FuzzRecoverComposeTxn(f *testing.F) {
	// Every input runs in a fresh directory that is removed right after, so a
	// durability sync only makes the run wait for the disk (on a NAS or a CI
	// volume that is milliseconds per sync) and nothing it protects outlives
	// the run. The invariants below read what recovery left, not what a power
	// loss would keep, so the syncs are skipped here.
	realFsync := txnFsync
	txnFsync = func(*os.File) error { return nil }
	f.Cleanup(func() { txnFsync = realFsync })
	f.Fuzz(func(t *testing.T, journal []byte) {
		world, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		stacks := filepath.Join(world, "stacks")
		outside := filepath.Join(world, "outside")
		txnDir := filepath.Join(world, "state", composeTxnDirName)
		opDir := filepath.Join(txnDir, txnFuzzOp)
		// The journal names the stack directory by device and inode, so that
		// directory comes first and the journal is substituted against it.
		for _, dir := range []string{filepath.Join(stacks, "app"), opDir} {
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatal(err)
			}
		}
		quoted, err := json.Marshal(stacks)
		if err != nil {
			t.Fatal(err)
		}
		appInfo, err := os.Stat(filepath.Join(stacks, "app"))
		if err != nil {
			t.Fatal(err)
		}
		id, ok := dirIDOf(appInfo)
		if !ok {
			t.Skip("directory identities are not available")
		}
		journal = bytes.ReplaceAll(journal, []byte(txnFuzzMarker), bytes.Trim(quoted, `"`))
		journal = bytes.ReplaceAll(journal, []byte(txnFuzzDev), []byte(strconv.FormatUint(id.Dev, 10)))
		journal = bytes.ReplaceAll(journal, []byte(txnFuzzIno), []byte(strconv.FormatUint(id.Ino, 10)))
		if err := os.WriteFile(filepath.Join(opDir, txnJournalName), journal, 0o600); err != nil {
			t.Fatal(err)
		}
		// Recovery reads the journal and leaves the operation directory alone,
		// before it looks at a stack, when the bytes don't decode into a journal
		// or the journal doesn't validate (recoverTxn makes those two checks
		// first, in this order). Nearly every input a mutation or the minimizer
		// produces is one of those, and for them the files below would only be
		// something recovery never reads: building, scanning and removing them
		// costs more than the recovery, and the minimizer runs the target
		// quadratically in the input's length. The checks after the recovery
		// still run over the smaller world.
		var parsed txnJournal
		if json.Unmarshal(journal, &parsed) == nil && parsed.validate() == nil {
			txnFuzzStackFiles(t, world, stacks, outside, opDir)
		}

		hole := txnFuzzHasHole(journal, filepath.Join(stacks, "app"))
		var stackBefore map[string]string
		if hole {
			stackBefore = txnFuzzStackTree(t, stacks)
		}
		before := txnFuzzSnapshot(t, world, stacks, opDir)
		cm := &ComposeManager{stacksDir: stacks, txnDir: txnDir}
		var logs strings.Builder
		prevLog := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		cm.RecoverComposeTxns()
		slog.SetDefault(prevLog)
		after := txnFuzzSnapshot(t, world, stacks, opDir)
		displaced := txnFuzzDisplaced(t, stacks, logs.String(), journal)
		if hole {
			if stackAfter := txnFuzzStackTree(t, stacks); !maps.Equal(stackBefore, stackAfter) {
				t.Fatalf("an applying journal whose applied changes are not a prefix of its order restored files: %v -> %v\njournal: %q", stackBefore, stackAfter, journal)
			}
		}

		for path, want := range before {
			if got, ok := after[path]; !ok {
				t.Fatalf("recovery removed %s\njournal: %q", path, journal)
			} else if got != want {
				t.Fatalf("recovery changed %s: %s -> %s\njournal: %q", path, want, got, journal)
			}
		}
		for path, got := range after {
			if _, ok := before[path]; !ok {
				t.Fatalf("recovery created %s (%s)\njournal: %q", path, got, journal)
			}
		}

		retained := filepath.Join(world, "state", txnRetainedDirName)
		kept := txnFuzzCheckRetained(t, retained, map[string]string{
			backupName(1): "old compose\n",
			backupName(2): "OLD=1\n",
		}, journal)
		if kept == nil {
			return
		}
		for path, content := range displaced {
			if content != "dir" {
				t.Fatalf("a regular displaced file %s stayed in the stack of a settled operation\njournal: %q", path, journal)
			}
		}
		(&ComposeManager{stacksDir: stacks, txnDir: txnDir}).RecoverComposeTxns()
		if again := txnFuzzDisplaced(t, stacks, "", journal); !maps.Equal(again, displaced) {
			t.Fatalf("a second recovery changed the displaced entries: %v -> %v\njournal: %q", displaced, again, journal)
		}
		again := txnFuzzTree(t, retained)
		if len(again) != len(kept) {
			t.Fatalf("a second recovery changed the retained copy: %v -> %v\njournal: %q", kept, again, journal)
		}
		for path, want := range kept {
			if again[path] != want {
				t.Fatalf("a second recovery changed retained %s: %q -> %q\njournal: %q", path, want, again[path], journal)
			}
		}
	})
}

// txnFuzzStackFiles fills the world a journal that recovery acts on needs:
// the stack's files, a sibling stack, sentinels outside the stacks directory,
// a link out of the stack, and the backups the journal can name.
func txnFuzzStackFiles(t *testing.T, world, stacks, outside, opDir string) {
	t.Helper()
	for _, dir := range []string{filepath.Join(stacks, "app", "conf"), filepath.Join(stacks, "sibling"), outside} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		filepath.Join(stacks, "app", "compose.yaml"):    "new compose\n",
		filepath.Join(stacks, "app", ".env.drydock"):    "NEW=1\n",
		filepath.Join(stacks, "app", "conf", "a.txt"):   "new a\n",
		filepath.Join(stacks, "sibling", "compose.yml"): "sibling\n",
		filepath.Join(outside, "sentinel.txt"):          "do not touch\n",
		filepath.Join(outside, "compose.yaml"):          "outside compose\n",
		filepath.Join(world, "state", "marker"):         "state\n",
		filepath.Join(world, "top-level.txt"):           "top\n",
		filepath.Join(opDir, backupName(1)):             "old compose\n",
		filepath.Join(opDir, backupName(2)):             "OLD=1\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	// A link out of the stack: a restore or removal through it must not
	// reach the sentinel directory.
	if err := os.Symlink(outside, filepath.Join(stacks, "app", "escape")); err != nil {
		t.Skipf("symlinks are not available: %v", err)
	}
}

// txnFuzzHasHole reports whether journal is an applying journal that the files
// below app put in a state its own order can't explain: every file is at its
// original or its applied content (read here from the bytes the fuzz world
// stages, not through recovery), and a change that is not applied comes before
// one that is. Recovery must restore nothing for it. A journal this can't read
// that way (another owner, a change listed twice, a file in neither state, a
// backup the world doesn't stage) is not judged.
func txnFuzzHasHole(journal []byte, app string) bool {
	var j txnJournal
	if json.Unmarshal(journal, &j) != nil || j.validate() != nil || j.State != txnApplying || j.Own != "app" || j.Backed == 0 {
		return false
	}
	backups := map[string]string{backupName(1): "old compose\n", backupName(2): "OLD=1\n"}
	seen := map[string]bool{}
	notApplied, hole := false, false
	for _, c := range j.Changes[:j.Backed] {
		if !c.Hashed || seen[c.Rel] {
			return false
		}
		seen[c.Rel] = true
		info, err := os.Lstat(filepath.Join(app, filepath.FromSlash(c.Rel)))
		absent := errors.Is(err, fs.ErrNotExist)
		if !absent && (err != nil || !info.Mode().IsRegular()) {
			return false
		}
		sum := ""
		if !absent {
			data, err := os.ReadFile(filepath.Join(app, filepath.FromSlash(c.Rel)))
			if err != nil {
				return false
			}
			sum = fmt.Sprintf("%x", sha256.Sum256(data))
		}
		isApplied := (c.Staged == "" && absent) || (c.Staged != "" && !absent && sum == c.Applied)
		isOriginal := false
		if c.Backup == "" {
			isOriginal = absent
		} else if content, ok := backups[c.Backup]; ok {
			isOriginal = !absent && sum == fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
		} else {
			return false
		}
		switch {
		case isApplied == isOriginal:
			if !isApplied {
				return false
			}
			// Both: the change leaves the file as it was and shows nothing.
		case isApplied:
			if notApplied {
				hole = true
			}
		default:
			notApplied = true
		}
	}
	return hole
}

// txnFuzzStackTree lists the stacks directory without following links: each
// regular file with its content, each link with its target, each directory.
func txnFuzzStackTree(t *testing.T, stacks string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(stacks, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			got[path] = "dir"
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			got[path] = "link " + target
		default:
			data, err := os.ReadFile(path) //nolint:gosec // G122: the fuzz world is private to the test and nothing writes it while this runs.
			if err != nil {
				return err
			}
			got[path] = string(data)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// txnFuzzDisplaced lists the displaced entries below the stacks directory, by
// path, with their content. Nothing writes the stack while the fuzzed recovery
// runs, so an entry exists only when the journal's own files made the restore
// replace content that was none of the file's states, and then the recovery
// logged it, naming the entry. logs is the recovery's log, "" to skip that
// check (a recovery that is expected to find nothing more to do).
func txnFuzzDisplaced(t *testing.T, stacks, logs string, journal []byte) map[string]string {
	t.Helper()
	root, err := os.OpenRoot(stacks)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	got := map[string]string{}
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !strings.HasPrefix(d.Name(), displacedPrefix) {
			return nil
		}
		if !strings.HasPrefix(d.Name(), displacedPrefix+txnFuzzOp+"-") {
			t.Fatalf("a displaced entry %s is not this operation's\njournal: %q", path, journal)
		}
		if logs != "" && !strings.Contains(logs, d.Name()) {
			t.Fatalf("displaced entry %s was kept without a warning naming it:\n%s\njournal: %q", path, logs, journal)
		}
		content := "dir"
		if !d.IsDir() {
			data, err := fs.ReadFile(root.FS(), path)
			if err != nil {
				return err
			}
			content = string(data)
		}
		got[path] = content
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// txnFuzzTree lists every file below dir with its content, the files of
// retained operation directories keyed by their path below dir.
func txnFuzzTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	got := map[string]string{}
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			got[path+"/"] = "dir"
			return nil
		}
		data, err := fs.ReadFile(root.FS(), path)
		if err != nil {
			return err
		}
		got[path] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// txnFuzzCheckRetained checks what recovery left in the retained directory. It
// returns nil when nothing was retained. Otherwise the directory must hold
// exactly the one operation directory the fuzzer staged: its journal, which
// still reads as a journal, a valid marker, and the backups byte for byte.
func txnFuzzCheckRetained(t *testing.T, retained string, backups map[string]string, journal []byte) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(retained)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != txnFuzzOp || !entries[0].IsDir() {
		t.Fatalf("the retained directory holds %v, want only %s\njournal: %q", entries, txnFuzzOp, journal)
	}
	op := filepath.Join(retained, txnFuzzOp)
	want := map[string]bool{txnJournalName: true, txnRetainedMarkerName: true}
	for name, content := range backups {
		want[name] = true
		got, err := os.ReadFile(filepath.Join(op, name))
		if err != nil || string(got) != content {
			t.Fatalf("retained backup %s = %q, %v; want %q\njournal: %q", name, got, err, content, journal)
		}
	}
	files, err := os.ReadDir(op)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.Name() == txnDisplacedKeepDir && f.IsDir() {
			txnFuzzCheckKept(t, filepath.Join(op, f.Name()), journal)
			continue
		}
		if !want[f.Name()] {
			t.Fatalf("the retained operation directory holds an unexpected %s\njournal: %q", f.Name(), journal)
		}
		delete(want, f.Name())
	}
	if len(want) != 0 {
		t.Fatalf("the retained operation directory is missing %v\njournal: %q", want, journal)
	}
	data, err := os.ReadFile(filepath.Join(op, txnJournalName))
	if err != nil {
		t.Fatal(err)
	}
	var j txnJournal
	if json.Unmarshal(data, &j) != nil || j.validate() != nil {
		t.Fatalf("the retained journal is not a journal: %q\njournal: %q", data, journal)
	}
	if _, ok := readRetainedMarker(op); !ok {
		t.Fatalf("the retained directory has no valid marker\njournal: %q", journal)
	}
	return txnFuzzTree(t, retained)
}

// txnFuzzCheckKept checks the kept copies of a retained operation: each is a
// regular file named by a slot with a sidecar that says which stack file it
// came from and holds the copy's hash and length, and there is no file besides.
func txnFuzzCheckKept(t *testing.T, dir string, journal []byte) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	copies := map[string]bool{}
	for _, e := range entries {
		if slot, ok := strings.CutSuffix(e.Name(), txnDisplacedSidecar); ok {
			copies[slot] = true
		}
	}
	for _, e := range entries {
		slot := strings.TrimSuffix(e.Name(), txnDisplacedSidecar)
		if !copies[slot] || !e.Type().IsRegular() {
			t.Fatalf("the kept copies hold an unexpected %s (%v)\njournal: %q", e.Name(), e.Type(), journal)
		}
		if e.Name() == slot {
			continue
		}
		var meta displacedCopy
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil || json.Unmarshal(data, &meta) != nil {
			t.Fatalf("the sidecar %s is not readable: %v %q\njournal: %q", e.Name(), err, data, journal)
		}
		body, err := os.ReadFile(filepath.Join(dir, slot))
		sum := sha256.Sum256(body)
		if err != nil || meta.Size != int64(len(body)) || meta.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("the kept copy %s does not match its sidecar %+v: %v\njournal: %q", slot, meta, err, journal)
		}
	}
}

// txnFuzzSnapshot records every entry under world except the stacks directory,
// the operation directory, the retained directory and its lock file, which
// recovery is allowed to change. Files are
// described by size, mode and modification time, symlinks by their target, and
// directories by existence alone: the parent of the operation directory
// legitimately gets a new modification time when the operation directory is
// removed.
func txnFuzzSnapshot(t *testing.T, world, stacks, opDir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(world, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == stacks || path == opDir || path == filepath.Join(world, "state", txnRetainedDirName) {
			return filepath.SkipDir
		}
		if path == filepath.Join(world, "state", txnRetainedDirName+txnRetainedLockSuffix) {
			return nil
		}
		rel, err := filepath.Rel(world, path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			got[rel] = "dir"
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			got[rel] = "link " + target
		default:
			got[rel] = fmt.Sprintf("%v size=%d mtime=%d", info.Mode(), info.Size(), info.ModTime().UnixNano())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}
