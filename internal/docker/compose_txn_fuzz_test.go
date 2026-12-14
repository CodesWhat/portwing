// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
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
//
// Recovery may change the stacks directory and the operation directory, and
// the retained directory an unsettled operation directory is moved to, and
// nothing else: everything else under world/ must keep its names, file sizes,
// modes and modification times. Nothing may panic.
func FuzzRecoverComposeTxn(f *testing.F) {
	f.Fuzz(func(t *testing.T, journal []byte) {
		world, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		stacks := filepath.Join(world, "stacks")
		outside := filepath.Join(world, "outside")
		txnDir := filepath.Join(world, "state", composeTxnDirName)
		opDir := filepath.Join(txnDir, txnFuzzOp)
		for _, dir := range []string{filepath.Join(stacks, "app", "conf"), filepath.Join(stacks, "sibling"), outside, opDir} {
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

		before := txnFuzzSnapshot(t, world, stacks, opDir)
		cm := &ComposeManager{stacksDir: stacks, txnDir: txnDir}
		cm.RecoverComposeTxns()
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
	})
}

// txnFuzzSnapshot records every entry under world except the stacks directory,
// the operation directory and the retained directory, which recovery is allowed
// to change. Files are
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
