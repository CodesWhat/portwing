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
	"maps"
	"os"
	"path/filepath"
	"slices"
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
	// txnFuzzLeftovers ends the journal in a fuzz input. What follows it is a
	// list of what a v1.11 agent leaves behind (see txnFuzzV111Leftovers), so
	// an input without it is a plain journal and the corpus written before the
	// list existed still runs.
	txnFuzzLeftovers = "\n@LEFTOVERS@\n"
	// txnFuzzMaxLeftovers bounds the list.
	txnFuzzMaxLeftovers = 8
	// txnFuzzRaw starts an input whose journal is written as it stands. Every
	// other journal gets its checksum added, so mutations of it reach recovery.
	txnFuzzRaw = "@RAW@\n"
)

// FuzzRecoverComposeTxn writes arbitrary bytes as the journal of an
// interrupted compose transaction, with two backup files beside it, and runs
// the startup recovery over it. journal.json is read back after a crash, from a
// directory the agent trusts but whose content a crash, a full disk or a stray
// process can leave in any state, and its change list names paths to restore,
// remove and create.
//
// The journal is sealed with its checksum before it is written, unless the
// input starts with txnFuzzRaw, which is how unsealed and badly sealed files
// are covered. A file that fails its checksum must leave the stacks directory
// and the operation directory exactly as they were.
//
// The layout is
//
//	world/
//	  stacks/app/...         the stacks directory, with a symlink out of it
//	  outside/               sentinel files recovery must never touch
//	  state/compose-txn/<16 hex>/  the operation directory: journal.json and
//	                         the backups it names (see txnFuzzBackups)
//	  state/compose-txn-retained/  where recovery may move it
//	  state/compose-txn-retained.lock  the lock retention takes
//
// Recovery may change the stacks directory and the operation directory, and
// the retained directory an unsettled operation directory is moved to, with the
// lock file beside it, and nothing else: everything else under world/ must keep
// its names, file sizes, modes and modification times. When the operation
// directory was retained, the retained directory holds exactly it, with its
// journal, a marker, the backups as they were staged and the copies a v1.11
// undo kept in displaced/, and a second recovery leaves that copy as it is.
// A file present before recovery that the journal only replaces or removes is
// still there afterwards. The content of a backup is still in the stack, the
// operation directory or the retained directory afterwards, unless recovery
// legitimately finished with it (see txnFuzzMayDiscard). Nothing may panic.
//
// After the journal an input can list what a v1.11 agent leaves behind when it
// is downgraded to this version: .portwing-displaced-<operation>-<n> entries in
// the stack's directories (a regular file, a link, a directory), a restore
// that was cut off between the move aside and the link, and the copies of a
// workload's saves in displaced/ of the operation directory (see
// txnFuzzV111Leftovers). A byte sequence that existed only in one of those
// entries before the recovery must exist somewhere afterwards: in the stacks
// directory, in the operation directory or in the retained directory.
func FuzzRecoverComposeTxn(f *testing.F) {
	// Every input runs in a fresh directory that is removed right after, so a
	// durability sync only makes the run wait for the disk (on a NAS or a CI
	// volume that is milliseconds per sync) and nothing it protects outlives
	// the run. The invariants below read what recovery left, not what a power
	// loss would keep, so the syncs are skipped here.
	realFsync := txnFsync
	txnFsync = func(*os.File) error { return nil }
	f.Cleanup(func() { txnFsync = realFsync })
	f.Fuzz(func(t *testing.T, input []byte) {
		journal, leftovers, _ := bytes.Cut(input, []byte(txnFuzzLeftovers))
		journal, raw := bytes.CutPrefix(journal, []byte(txnFuzzRaw))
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
		// file is what goes to disk and journal the JSON in it.
		file := journal
		if raw {
			journal, _, _ = bytes.Cut(journal, []byte("\n"))
		} else {
			file = sealJournal(slices.Clip(journal))
		}
		sealed := txnFuzzSealed(file)
		if err := os.WriteFile(filepath.Join(opDir, txnJournalName), file, 0o600); err != nil {
			t.Fatal(err)
		}
		// Recovery reads the journal and leaves the operation directory alone,
		// before it looks at a stack, when the checksum fails, the bytes don't
		// decode into a journal or the journal doesn't validate (recoverTxn makes
		// those checks first, in this order). Nearly every input a mutation or the minimizer
		// produces is one of those, and for them the files below would only be
		// something recovery never reads: building, scanning and removing them
		// costs more than the recovery, and the minimizer runs the target
		// quadratically in the input's length. The checks after the recovery
		// still run over the smaller world.
		var parsed txnJournal
		var keptCopies, backups map[string]string
		if json.Unmarshal(journal, &parsed) == nil && parsed.validate() == nil {
			backups = txnFuzzBackups(journal, parsed)
			txnFuzzStackFiles(t, world, stacks, outside, opDir, backups)
			keptCopies = txnFuzzV111Leftovers(t, filepath.Join(stacks, "app"), opDir, parsed, leftovers)
		}

		before := txnFuzzSnapshot(t, world, stacks, opDir)
		onlyCopies := txnFuzzOnlyCopies(t, stacks, opDir, parsed)
		live := txnFuzzBackedFiles(stacks, parsed)
		var untouchedStacks, untouchedOp map[string]string
		if !sealed {
			untouchedStacks, untouchedOp = txnFuzzSnapshot(t, stacks, "", ""), txnFuzzSnapshot(t, opDir, "", "")
		}
		cm := &ComposeManager{stacksDir: stacks, txnDir: txnDir}
		cm.RecoverComposeTxns()
		if !sealed {
			if got := txnFuzzSnapshot(t, stacks, "", ""); !maps.Equal(got, untouchedStacks) {
				t.Fatalf("recovery acted on a journal that fails its checksum: %v -> %v\njournal: %q", untouchedStacks, got, file)
			}
			if got := txnFuzzSnapshot(t, opDir, "", ""); !maps.Equal(got, untouchedOp) {
				t.Fatalf("recovery changed the operation directory of a journal that fails its checksum: %v -> %v\njournal: %q", untouchedOp, got, file)
			}
		}
		for _, path := range live {
			if _, err := os.Lstat(path); err != nil {
				t.Fatalf("recovery lost the stack file %s: %v\njournal: %q", path, err, journal)
			}
		}
		after := txnFuzzSnapshot(t, world, stacks, opDir)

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
		txnFuzzCheckModes(t, stacks, parsed, journal)
		txnFuzzRequireCopies(t, onlyCopies, stacks, opDir, retained, input)
		txnFuzzRequireBackups(t, backups, stacks, opDir, retained, parsed, journal)
		kept := txnFuzzCheckRetained(t, retained, backups, keptCopies, journal)
		if kept == nil {
			return
		}
		(&ComposeManager{stacksDir: stacks, txnDir: txnDir}).RecoverComposeTxns()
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

// txnFuzzSealed reports whether file is JSON followed by its checksum line, as
// the format has it, without the production code.
func txnFuzzSealed(file []byte) bool {
	data, rest, found := bytes.Cut(file, []byte("\n"))
	sum := sha256.Sum256(data)
	return found && string(rest) == "sha256:"+hex.EncodeToString(sum[:])+"\n"
}

// txnFuzzBackedFiles lists the files present before recovery that the journal
// only ever replaces or removes: every change of them has a backup. Undoing
// those puts a file there and never takes one away. Names a v1.11 agent's
// displaced entries use are left out, since recovery moves those.
func txnFuzzBackedFiles(stacks string, j txnJournal) []string {
	created := map[string]bool{}
	for _, c := range j.Changes {
		if c.Backup == "" {
			created[foldStackKey(c.Rel)] = true
		}
	}
	var live []string
	for _, c := range j.Changes {
		if c.Backup == "" || created[foldStackKey(c.Rel)] || strings.HasPrefix(filepath.Base(c.Rel), compatDisplacedPrefix) {
			continue
		}
		path := filepath.Join(stacks, j.Own, c.Rel)
		if info, err := os.Lstat(path); err == nil && !info.IsDir() {
			live = append(live, path)
		}
	}
	return live
}

// txnFuzzStackFiles fills the world a journal that recovery acts on needs:
// the stack's files, a sibling stack, sentinels outside the stacks directory,
// a link out of the stack, and the backups.
func txnFuzzStackFiles(t *testing.T, world, stacks, outside, opDir string, backups map[string]string) {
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
	} {
		if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range backups {
		if err := os.WriteFile(filepath.Join(opDir, name), []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	// A link out of the stack: a restore or removal through it must not
	// reach the sentinel directory.
	if err := os.Symlink(outside, filepath.Join(stacks, "app", "escape")); err != nil {
		t.Skipf("symlinks are not available: %v", err)
	}
}

// txnFuzzBackups is the backups an input's operation directory starts with:
// those of the first two changes that name one, as a writer leaves them, and,
// whatever the journal names, the first "fuzzBackups" of the two, a field only
// this harness reads. The latter is how a journal that lost a name is seeded.
func txnFuzzBackups(journal []byte, j txnJournal) map[string]string {
	var extra struct {
		FuzzBackups int `json:"fuzzBackups"`
	}
	_ = json.Unmarshal(journal, &extra)
	got := map[string]string{}
	for i, content := range []string{"old compose\n", "OLD=1\n"} {
		if i < extra.FuzzBackups || (i < len(j.Changes) && j.Changes[i].Backup != "") {
			got[backupName(i)] = content
		}
	}
	return got
}

// txnFuzzMayDiscard reports whether recovery may give up the backup of change
// n: the journal names it, and either the update was committed or it stands,
// every change armed and every file as the update left it. Otherwise the file is
// restored or untouched, and so still in the stack.
func txnFuzzMayDiscard(stacks string, j txnJournal, n int) bool {
	if n >= len(j.Changes) || j.Changes[n].Backup != backupName(n) {
		return false
	}
	if j.State == txnCommitted {
		return true
	}
	if j.State != txnApplying || j.Backed != len(j.Changes) {
		return false
	}
	last := map[string]stackChange{}
	for _, c := range j.Changes {
		last[c.Rel] = c
	}
	for rel, c := range last {
		data, err := os.ReadFile(filepath.Join(stacks, j.Own, rel))
		if c.Staged == "" {
			// Only clear-env removes a file, so only that one stands as gone.
			if rel != ".env.drydock" || !errors.Is(err, fs.ErrNotExist) {
				return false
			}
			continue
		}
		sum := sha256.Sum256(data)
		if err != nil || hex.EncodeToString(sum[:]) != c.Applied {
			return false
		}
	}
	return true
}

// txnFuzzRequireBackups fails when the content of a backup the operation
// directory started with is nowhere after recovery, and recovery had no right
// to give it up.
func txnFuzzRequireBackups(t *testing.T, backups map[string]string, stacks, opDir, retained string, j txnJournal, journal []byte) {
	t.Helper()
	var held []string
	for _, root := range []string{stacks, opDir, retained} {
		copies, others := txnFuzzFingerprints(t, root, false)
		held = append(held, copies...)
		held = append(held, others...)
	}
	for n := range 2 {
		content, ok := backups[backupName(n)]
		if ok && !slices.Contains(held, "file "+content) && !txnFuzzMayDiscard(stacks, j, n) {
			t.Fatalf("recovery lost the content of backup %s, %q\njournal: %q", backupName(n), content, journal)
		}
	}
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
// still reads as a journal, a valid marker, the backups byte for byte, and the
// copies a v1.11 undo kept, keyed by their path below the operation directory.
func txnFuzzCheckRetained(t *testing.T, retained string, backups, keptCopies map[string]string, journal []byte) map[string]string {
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
	if len(keptCopies) > 0 {
		want[compatKeptDir] = true
	}
	files, err := os.ReadDir(op)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if !want[f.Name()] {
			t.Fatalf("the retained operation directory holds an unexpected %s\njournal: %q", f.Name(), journal)
		}
		delete(want, f.Name())
	}
	for rel, content := range keptCopies {
		got, err := os.ReadFile(filepath.Join(op, rel))
		if err != nil || string(got) != content {
			t.Fatalf("retained kept copy %s = %q, %v; want %q\njournal: %q", rel, got, err, content, journal)
		}
	}
	if len(keptCopies) > 0 {
		inKept, err := os.ReadDir(filepath.Join(op, compatKeptDir))
		if err != nil {
			t.Fatal(err)
		}
		if len(inKept) != len(keptCopies) {
			t.Fatalf("the retained displaced directory holds %d entries, want %d\njournal: %q", len(inKept), len(keptCopies), journal)
		}
	}
	if len(want) != 0 {
		t.Fatalf("the retained operation directory is missing %v\njournal: %q", want, journal)
	}
	data, err := os.ReadFile(filepath.Join(op, txnJournalName))
	if err != nil {
		t.Fatal(err)
	}
	body, err := openJournal(data)
	var j txnJournal
	if err != nil || json.Unmarshal(body, &j) != nil || j.validate() != nil {
		t.Fatalf("the retained journal is not a journal: %q\njournal: %q", data, journal)
	}
	if _, ok := readRetainedMarker(op); !ok {
		t.Fatalf("the retained directory has no valid marker\njournal: %q", journal)
	}
	return txnFuzzTree(t, retained)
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

// txnFuzzV111Leftovers makes what a v1.11 agent leaves when it is downgraded to
// this version, from the list that follows the journal in a fuzz input. Each
// record is four bytes: kind, change, slot and content.
//
//	kind&3 == 0  a displaced entry in the stack: a regular file
//	kind&3 == 1  a link (content picks the target, one reaches the sentinel
//	             outside the stacks directory)
//	kind&3 == 2  a directory with a file in it
//	kind&3 == 3  a copy a v1.11 undo kept in displaced/ of the operation
//	             directory, with its sidecar
//	kind&4       the entry is the change's live file moved aside: the file is
//	             renamed to it, so the name is absent
//	kind&8       the change's restore temp file exists, holding its backup
//	kind&0x40    the slot of a kept copy is "<n>-1", not "<n>"
//	kind&0x80    the entry is another operation's
//
// The entry is number change%4 plus slot%3 times the stride, so records collide
// on a change's name and, with a change past the journal's, on none. A kept
// copy is only made under a journal that is applying or rolling back: a v1.11
// agent keeps copies only while it undoes an update, and never touches a
// committed one. It returns the files made in displaced/, by their path below
// the operation directory.
func txnFuzzV111Leftovers(t *testing.T, app, opDir string, j txnJournal, spec []byte) map[string]string {
	t.Helper()
	kept := map[string]string{}
	for r := 0; r+4 <= len(spec) && r/4 < txnFuzzMaxLeftovers; r += 4 {
		kind, idx, slot, sel := spec[r], int(spec[r+1]%4), int(spec[r+2]%3), spec[r+3]
		n := idx + slot*compatDisplacedStride
		var c *stackChange
		dir := "."
		if idx < len(j.Changes) {
			c = &j.Changes[idx]
			dir = filepath.Dir(c.Rel)
		}
		content := []byte(txnFuzzLeftoverContent(sel, r))
		if kind&3 == 3 {
			if j.State != txnApplying && j.State != txnRollingBack {
				continue
			}
			name := strconv.Itoa(n)
			if kind&0x40 != 0 {
				name += "-1"
			}
			rel := "compose.yaml"
			if c != nil {
				rel = c.Rel
			}
			// The sidecar v1.11 writes next to a kept copy; this version only
			// carries it.
			side, err := json.Marshal(map[string]any{"rel": rel, "aside": compatDisplacedPrefix + txnFuzzOp + "-" + strconv.Itoa(n), "mode": 0o600, "size": len(content), "sha256": "00"})
			if err != nil {
				t.Fatal(err)
			}
			keptDir := filepath.Join(opDir, compatKeptDir)
			if err := os.MkdirAll(keptDir, 0o700); err != nil {
				t.Fatal(err)
			}
			for file, data := range map[string][]byte{name: content, name + ".json": side} {
				if err := os.WriteFile(filepath.Join(keptDir, file), data, 0o600); err != nil {
					t.Fatal(err)
				}
				kept[filepath.Join(compatKeptDir, file)] = string(data)
			}
			continue
		}
		parent, ok := txnFuzzPlainDir(app, dir)
		if !ok {
			continue
		}
		op := txnFuzzOp
		if kind&0x80 != 0 {
			op = "fedcba9876543210"
		}
		aside := filepath.Join(parent, compatDisplacedPrefix+op+"-"+strconv.Itoa(n))
		if _, err := os.Lstat(aside); err == nil {
			continue
		}
		made := false
		if kind&4 != 0 && kind&3 == 0 && c != nil {
			if live, ok := txnFuzzPlainDir(app, filepath.Dir(c.Rel)); ok {
				made = os.Rename(filepath.Join(live, filepath.Base(c.Rel)), aside) == nil
			}
		}
		if !made {
			switch kind & 3 {
			case 0:
				made = os.WriteFile(aside, content, 0o640) == nil
			case 1:
				targets := []string{"../../outside/sentinel.txt", "compose.yaml", "nowhere"}
				made = os.Symlink(targets[int(sel)%len(targets)], aside) == nil
			case 2:
				made = os.Mkdir(aside, 0o750) == nil && os.WriteFile(filepath.Join(aside, "inner"), content, 0o640) == nil
			}
		}
		if made && kind&8 != 0 && c != nil && c.Backup != "" && c.Restore != "" {
			if restore, ok := txnFuzzPlainDir(app, filepath.Dir(c.Restore)); ok {
				if backup, err := os.ReadFile(filepath.Join(opDir, c.Backup)); err == nil {
					_ = os.WriteFile(filepath.Join(restore, filepath.Base(c.Restore)), backup, 0o600)
				}
			}
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

// txnFuzzLeftoverContent is what a leftover holds: bytes of its own, or bytes
// another file of the world holds too (the backups and the applied files), so a
// copy is sometimes the only one and sometimes not.
func txnFuzzLeftoverContent(sel byte, record int) string {
	switch sel % 4 {
	case 0:
		return fmt.Sprintf("save %d\n", record)
	case 1:
		return "old compose\n"
	case 2:
		return "new compose\n"
	}
	return "dup\n"
}

// txnFuzzPlainDir returns app/rel, made if it isn't there, when no component of
// it is a link, a file or a path out of app.
func txnFuzzPlainDir(app, rel string) (string, bool) {
	if !filepath.IsLocal(rel) {
		return "", false
	}
	dir := app
	if rel != "." {
		for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
			dir = filepath.Join(dir, part)
			info, err := os.Lstat(dir)
			if os.IsNotExist(err) {
				if os.Mkdir(dir, 0o750) != nil {
					return "", false
				}
				continue
			}
			if err != nil || !info.IsDir() {
				return "", false
			}
		}
	}
	return dir, true
}

// txnFuzzFingerprints lists what is below root: for every regular file and link,
// its bytes or its target, and whether it is an entry a v1.11 agent left (a
// displaced entry, or a file below one, or a kept copy in displaced/ of an
// operation directory). A root that is not there has none.
func txnFuzzFingerprints(t *testing.T, dir string, keptDir bool) (copies, others []string) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		var fp string
		switch {
		case d.IsDir():
			return nil
		case d.Type()&fs.ModeSymlink != 0:
			target, err := root.Readlink(rel)
			if err != nil {
				return err
			}
			fp = "link " + target
		default:
			data, err := txnFuzzReadFile(root, rel)
			if err != nil {
				return err
			}
			fp = "file " + string(data)
		}
		copy := false
		for _, part := range strings.Split(rel, "/") {
			copy = copy || strings.HasPrefix(part, compatDisplacedPrefix)
		}
		if keptDir {
			copy = strings.HasPrefix(rel, compatKeptDir+"/") && !strings.HasSuffix(rel, ".json")
		}
		if copy {
			copies = append(copies, fp)
		} else {
			others = append(others, fp)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return copies, others
}

// txnFuzzReadFile reads a file below root whatever its permission bits are. A
// restore puts the previous file back with the mode the journal recorded for
// it, and a journal can record a mode the reader has no read bit in (0 is what
// a missing "mode" decodes to), so a file recovery restored correctly can be
// one the harness, running as a plain user, can't open. The read bit is added
// for the read and the mode put back, so nothing the check looks at changes.
func txnFuzzReadFile(root *os.Root, rel string) ([]byte, error) {
	data, err := root.ReadFile(rel)
	if !errors.Is(err, fs.ErrPermission) {
		return data, err
	}
	info, statErr := root.Lstat(rel)
	if statErr != nil {
		return nil, err
	}
	perm := info.Mode().Perm()
	if chmodErr := root.Chmod(rel, perm|0o400); chmodErr != nil {
		return nil, err
	}
	defer func() { _ = root.Chmod(rel, perm) }()
	return root.ReadFile(rel)
}

// txnFuzzCheckModes checks the permission bits of what recovery left in the
// stacks directory that its owner can't read. Reading such a file is not the
// check: recovery restores the mode a journal records, so the only unreadable
// files it may leave are ones a recorded mode (a change's Mode for the file it
// replaced, its AppliedMode for the one it wrote) makes unreadable. Any other
// file without a read bit was given the wrong mode.
func txnFuzzCheckModes(t *testing.T, stacks string, j txnJournal, journal []byte) {
	t.Helper()
	recorded := map[fs.FileMode]bool{}
	for _, c := range j.Changes {
		if c.Backup != "" {
			recorded[fs.FileMode(c.Mode)&fs.ModePerm] = true
		}
		if c.AppliedMode != nil {
			recorded[fs.FileMode(*c.AppliedMode)&fs.ModePerm] = true
		}
	}
	err := filepath.WalkDir(stacks, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o400 != 0 {
			return nil
		}
		if !recorded[info.Mode().Perm()] {
			t.Errorf("recovery left %s with mode %v, which no change of the journal records\njournal: %q", path, info.Mode().Perm(), journal)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// txnFuzzOnlyCopies returns the bytes and link targets that are held only by a
// displaced entry or a kept copy before the recovery. What the update itself
// wrote (the journal records its hash) is not a save of anyone's: undoing the
// update replaces it, as a v1.11 undo does when it settles the entry.
func txnFuzzOnlyCopies(t *testing.T, stacks, opDir string, j txnJournal) []string {
	t.Helper()
	applied := map[string]bool{}
	for _, c := range j.Changes {
		if c.Applied != "" {
			applied[c.Applied] = true
		}
	}
	copies, others := txnFuzzFingerprints(t, stacks, false)
	keptCopies, keptOthers := txnFuzzFingerprints(t, opDir, true)
	copies = append(copies, keptCopies...)
	others = append(others, keptOthers...)
	var only []string
	seen := map[string]bool{}
	for _, fp := range copies {
		if data, ok := strings.CutPrefix(fp, "file "); ok {
			sum := sha256.Sum256([]byte(data))
			if applied[hex.EncodeToString(sum[:])] {
				continue
			}
		}
		if !slices.Contains(others, fp) && !seen[fp] {
			seen[fp] = true
			only = append(only, fp)
		}
	}
	return only
}

// txnFuzzRequireCopies fails when something that only a displaced entry or a
// kept copy held is gone from the stacks directory, the operation directory
// (still in the transaction directory) and the retained directory.
func txnFuzzRequireCopies(t *testing.T, only []string, stacks, opDir, retained string, input []byte) {
	t.Helper()
	if len(only) == 0 {
		return
	}
	var held []string
	for _, root := range []string{stacks, opDir, retained} {
		copies, others := txnFuzzFingerprints(t, root, false)
		held = append(held, copies...)
		held = append(held, others...)
	}
	for _, fp := range only {
		if !slices.Contains(held, fp) {
			t.Fatalf("recovery lost the only copy of %q\ninput: %q", fp, input)
		}
	}
}
