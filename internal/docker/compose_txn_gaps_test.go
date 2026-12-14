// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// These tests cover the branches of the compose transaction journal that the
// other compose_txn tests leave: refusals for paths that can't be resolved,
// failed durability steps, and recovery that can't finish. They swap the txn
// hooks, so none of them runs in parallel. Unless a test is about durability
// it makes the fsync hook a no-op, which keeps each one fast.

func gapsNoSync(t *testing.T) {
	t.Helper()
	setTxnFsync(t, func(*os.File) error { return nil })
}

// gapsFailSync is a no-op fsync that fails the files fail picks.
func gapsFailSync(t *testing.T, fail func(f *os.File) bool) {
	t.Helper()
	setTxnFsync(t, func(f *os.File) error {
		if fail(f) {
			return syscall.EIO
		}
		return nil
	})
}

func gapsSkipAsRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission bits don't bind root")
	}
}

// gapsBlocker is a regular file, so a path below it can't be resolved.
func gapsBlocker(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// gapsTxn opens a transaction on the stack at own, the way a request does.
func gapsTxn(t *testing.T, cm *ComposeManager, own string) *stackTxn {
	t.Helper()
	txn := &stackTxn{}
	if _, err := txn.open(cm); err != nil {
		t.Fatal(err)
	}
	if err := txn.setOwn(own); err != nil {
		t.Fatal(err)
	}
	return txn
}

func gapsWriteJournal(t *testing.T, dir string, j txnJournal) {
	t.Helper()
	data, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, txnJournalName), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func gapsJournal(stacks, state string) txnJournal {
	return txnJournal{Version: txnJournalVersion, StacksDir: stacks, Own: "app", State: state, Changes: []stackChange{}, Dirs: []string{}}
}

// gapsOpDir makes an empty operation directory under the manager's
// transaction directory.
func gapsOpDir(t *testing.T, cm *ComposeManager, name string) string {
	t.Helper()
	dir := filepath.Join(cm.txnDir, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func gapsPinned(t *testing.T, dir string) *os.File {
	t.Helper()
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

type statlessInfo struct{ fs.FileInfo }

func (statlessInfo) Sys() any { return nil }

func TestDirIDOfNeedsAStatT(t *testing.T) {
	if _, ok := dirIDOf(statlessInfo{}); ok {
		t.Fatal("a FileInfo with no Stat_t has no identity")
	}
}

func TestJournalValidateRefusesACountOutOfRangeAndTooManyEntries(t *testing.T) {
	good := txnJournal{Version: txnJournalVersion, Own: "app", Changes: []stackChange{{Rel: "a"}, {Rel: "b"}}, Dirs: []string{}}
	if err := good.validate(); err != nil {
		t.Fatalf("baseline journal: %v", err)
	}
	bad := good
	bad.Backed = 3
	if err := bad.validate(); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Fatalf("Backed past the changes: %v", err)
	}
	orig := txnMaxChanges
	txnMaxChanges = 1
	t.Cleanup(func() { txnMaxChanges = orig })
	if err := good.validate(); err == nil || !strings.Contains(err.Error(), "more entries") {
		t.Fatalf("more changes than a transaction makes: %v", err)
	}
}

func TestPhysicalOwnRefusals(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	root, err := os.OpenRoot(stacks)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	unresolvable := &ComposeManager{stacksDir: filepath.Join(gapsBlocker(t), "stacks")}
	if _, err := unresolvable.physicalOwn(root, "app"); err == nil || !strings.Contains(err.Error(), "resolving the stacks directory") {
		t.Fatalf("unresolvable stacks directory: %v", err)
	}

	if err := os.WriteFile(filepath.Join(stacks, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cm.physicalOwn(root, "file/x"); err == nil || !strings.Contains(err.Error(), "resolving the stack directory") {
		t.Fatalf("a path below a file: %v", err)
	}

	if err := os.Symlink(".", filepath.Join(stacks, "self")); err != nil {
		t.Fatal(err)
	}
	if _, err := cm.physicalOwn(root, "self"); err == nil || !strings.Contains(err.Error(), "not inside the stacks directory") {
		t.Fatalf("a link back at the stacks directory: %v", err)
	}
}

func TestSetOwnRefusals(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	txn := gapsTxn(t, cm, "app")
	t.Cleanup(txn.rollback)

	if err := os.WriteFile(filepath.Join(stacks, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	txn.own = ""
	if err := txn.setOwn("file/x"); err == nil {
		t.Fatal("a path below a file was accepted")
	}
	txn.own = "sibling"
	if err := txn.setOwn("app"); err == nil || !strings.Contains(err.Error(), "changed during the update") {
		t.Fatalf("a different stack directory: %v", err)
	}
}

func TestOpenPinnedStackRefusals(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	root, err := os.OpenRoot(stacks)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	unresolvable := &ComposeManager{stacksDir: filepath.Join(gapsBlocker(t), "stacks")}
	if _, _, err := unresolvable.openPinnedStack(root, "app"); err == nil || !strings.Contains(err.Error(), "resolving the stacks directory") {
		t.Fatalf("unresolvable stacks directory: %v", err)
	}

	// The root names another directory than the manager's stacks directory.
	other := t.TempDir()
	otherRoot, err := os.OpenRoot(other)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = otherRoot.Close() })
	if _, _, err := cm.openPinnedStack(otherRoot, "app"); err == nil {
		t.Fatal("a root with no such stack directory was accepted")
	}
	if err := os.Mkdir(filepath.Join(other, "app"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cm.openPinnedStack(otherRoot, "app"); err == nil || !strings.Contains(err.Error(), "changed while it was being opened") {
		t.Fatalf("a root on another directory of the same name: %v", err)
	}
}

func TestOverlapChecksRefuseWhatTheyCannotResolve(t *testing.T) {
	stacks, _ := journalFixture(t)
	unresolvable := filepath.Join(gapsBlocker(t), "stacks")

	if err := checkTxnOverlap(t.TempDir(), ""); err != nil {
		t.Fatalf("no stacks directory: %v", err)
	}
	if err := checkTxnOverlap(t.TempDir(), unresolvable); err == nil || !strings.Contains(err.Error(), "resolving the stacks directory") {
		t.Fatalf("unresolvable stacks directory: %v", err)
	}
	if err := checkTempInsideStacks(""); err != nil {
		t.Fatalf("no stacks directory: %v", err)
	}
	if err := checkTempInsideStacks(unresolvable); err == nil || !strings.Contains(err.Error(), "resolving the stacks directory") {
		t.Fatalf("unresolvable stacks directory: %v", err)
	}
	t.Setenv("TMPDIR", unresolvable)
	if err := checkTempInsideStacks(stacks); err == nil || !strings.Contains(err.Error(), "resolving the temporary directory") {
		t.Fatalf("unresolvable temporary directory: %v", err)
	}
}

func TestEnsureOpDirNeedsAUsableTemporaryDirectory(t *testing.T) {
	stacks, _ := journalFixture(t)
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	txn := &stackTxn{stacksDir: stacks}
	if err := txn.ensureOpDir(); err == nil || !strings.Contains(err.Error(), "creating backup directory") {
		t.Fatalf("a temporary directory that doesn't exist: %v", err)
	}
	if txn.opDir != "" {
		t.Fatalf("opDir = %q after a failure", txn.opDir)
	}
}

func TestMkdirAllDurableSyncsADirectoryAnEarlierAttemptMadeAgain(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "made")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	noteUnsynced(dir)
	t.Cleanup(func() { clearUnsynced(dir) })
	gapsFailSync(t, isDirFile)
	if err := mkdirAllDurable(dir, 0o700); !errors.Is(err, syscall.EIO) {
		t.Fatalf("err = %v, want the failed sync", err)
	}
	gapsNoSync(t)
	if err := mkdirAllDurable(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := unsyncedWithin(dir); len(got) != 0 {
		t.Fatalf("still unsynced after a good sync: %v", got)
	}
}

func TestMakeOpDirRefusals(t *testing.T) {
	gapsNoSync(t)

	t.Run("the transaction directory can't be made", func(t *testing.T) {
		if _, _, err := makeOpDir(filepath.Join(gapsBlocker(t), "compose-txn"), ""); err == nil {
			t.Fatal("made a directory below a file")
		}
	})

	t.Run("the state directory can't be synced", func(t *testing.T) {
		base := filepath.Join(t.TempDir(), "compose-txn")
		if err := os.Mkdir(base, 0o700); err != nil {
			t.Fatal(err)
		}
		gapsFailSync(t, isDirFile)
		if _, _, err := makeOpDir(base, ""); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v, want the failed sync", err)
		}
	})

	t.Run("the publishing rename fails", func(t *testing.T) {
		base := filepath.Join(t.TempDir(), "compose-txn")
		setTxnRename(t, func(string, string) error { return syscall.EIO })
		if _, _, err := makeOpDir(base, ""); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v, want the failed rename", err)
		}
		if names := opDirsIn(t, base); len(names) != 0 {
			t.Fatalf("left %v behind", names)
		}
	})

	t.Run("the directory can't be created", func(t *testing.T) {
		gapsSkipAsRoot(t)
		base := filepath.Join(t.TempDir(), "compose-txn")
		if err := os.Mkdir(base, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(base, 0o500); err != nil { // #nosec G302 -- the test needs a directory mode that denies access.
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(base, 0o700) }) // #nosec G302 -- the test needs a directory mode that denies access.
		if _, _, err := makeOpDir(base, ""); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("err = %v, want a permission error", err)
		}
	})

	t.Run("the new directory can't be locked", func(t *testing.T) {
		gapsSkipAsRoot(t)
		base := filepath.Join(t.TempDir(), "compose-txn")
		if err := os.Mkdir(base, 0o700); err != nil {
			t.Fatal(err)
		}
		// With this umask the directory is created write-only, so opening it
		// to lock it is refused. The sequential tests run before any parallel
		// one resumes, so nothing else creates a file in this window.
		prev := syscall.Umask(0o500)
		_, _, err := makeOpDir(base, "")
		syscall.Umask(prev)
		if !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("err = %v, want a permission error", err)
		}
		if names := opDirsIn(t, base); len(names) != 0 {
			t.Fatalf("left %v behind", names)
		}
	})
}

func opDirsIn(t *testing.T, base string) []string {
	t.Helper()
	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestSyncRootDirOfAMissingDirectoryIsNothingToSync(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	if err := syncRootDir(root, "gone"); err != nil {
		t.Fatal(err)
	}
}

func TestJournalOfAnEmptyTransactionListsNothing(t *testing.T) {
	j := (&stackTxn{}).journal(txnApplying)
	if j.Changes == nil || j.Dirs == nil {
		t.Fatalf("nil lists would encode as null: %+v", j)
	}
	data, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"changes":[]`) || !strings.Contains(string(data), `"dirs":[]`) {
		t.Fatalf("journal = %s", data)
	}
}

func TestWriteFileDurablyRefusesAnUnwritableDirectory(t *testing.T) {
	renamed, err := writeFileDurably(filepath.Join(t.TempDir(), "gone", "journal.json"), []byte("x"), 0o600)
	if err == nil || renamed {
		t.Fatalf("renamed = %v, err = %v", renamed, err)
	}
}

func TestBeginRefusesWhatItCannotPlan(t *testing.T) {
	gapsNoSync(t)
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	txn := gapsTxn(t, cm, "app")
	t.Cleanup(txn.rollback)

	t.Run("nothing to change", func(t *testing.T) {
		first, err := txn.begin([]txnFile{{rel: "no-such-file.txt"}})
		if err != nil || first != 0 || len(txn.changes) != 0 || txn.opDir != "" {
			t.Fatalf("first = %d, err = %v, changes = %d, opDir = %q", first, err, len(txn.changes), txn.opDir)
		}
	})

	t.Run("a directory in place of a file", func(t *testing.T) {
		if _, err := txn.begin([]txnFile{{rel: "conf", staged: true}}); err == nil || !strings.Contains(err.Error(), "is a directory") {
			t.Fatalf("err = %v", err)
		}
		if len(txn.changes) != 0 {
			t.Fatalf("changes = %v after a refused plan", txn.changes)
		}
	})

	t.Run("a path below a file", func(t *testing.T) {
		if _, err := txn.begin([]txnFile{{rel: "compose.yaml/x", staged: true}}); err == nil || !strings.Contains(err.Error(), "checking") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("a temp name that can't be checked", func(t *testing.T) {
		orig := stagingSuffix
		stagingSuffix = func() string { return strings.Repeat("x", 300) }
		t.Cleanup(func() { stagingSuffix = orig })
		// A file that exists names its restore temp first, a new one its staged temp.
		for _, rel := range []string{"compose.yaml", "brand-new.txt"} {
			if _, err := txn.begin([]txnFile{{rel: rel, staged: true}}); err == nil || !strings.Contains(err.Error(), "checking a temp file") {
				t.Fatalf("%s: err = %v", rel, err)
			}
		}
	})

	t.Run("no free temp name", func(t *testing.T) {
		orig := stagingSuffix
		stagingSuffix = func() string { return "taken" }
		t.Cleanup(func() { stagingSuffix = orig })
		if err := os.WriteFile(filepath.Join(stacks, "app", ".portwing-taken"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := txn.begin([]txnFile{{rel: "brand-new.txt", staged: true}}); err == nil || !strings.Contains(err.Error(), "unique temp file") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestArmRefusesWhenADurabilityStepFails(t *testing.T) {
	file := []txnFile{{rel: "compose.yaml", staged: true}}

	t.Run("the operation directory can't be synced", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		var failDir string
		setTxnStep(t, func(step, opDir string) {
			if step == "backup" {
				failDir = opDir
			}
		})
		gapsFailSync(t, func(f *os.File) bool { return failDir != "" && f.Name() == failDir })
		txn := gapsTxn(t, cm, "app")
		if _, err := txn.begin(file); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v, want the failed sync", err)
		}
		gapsNoSync(t)
		txn.rollback()
	})

	t.Run("the journal can't be rewritten", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		writes := 0
		gapsFailSync(t, func(f *os.File) bool {
			if strings.HasSuffix(f.Name(), txnJournalName+".tmp") {
				writes++
				return writes == 2
			}
			return false
		})
		txn := gapsTxn(t, cm, "app")
		if _, err := txn.begin(file); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v, want the failed sync", err)
		}
		if txn.backed != 0 {
			t.Fatalf("backed = %d after a refused arm", txn.backed)
		}
		gapsNoSync(t)
		txn.rollback()
	})

	t.Run("the stack's journal can't be rewritten once it exists", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		writes := 0
		gapsFailSync(t, func(f *os.File) bool {
			if strings.HasSuffix(f.Name(), txnJournalName+".tmp") {
				writes++
				return writes == 2
			}
			return false
		})
		txn := gapsTxn(t, cm, "fresh")
		if _, err := txn.begin(file); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v, want the failed sync", err)
		}
		gapsNoSync(t)
		txn.rollback()
		if _, err := os.Lstat(filepath.Join(stacks, "fresh")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the stack directory the transaction made is still there: %v", err)
		}
	})

	t.Run("a directory an earlier attempt couldn't sync fails to sync again", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		abs := filepath.Join(stacks, "app")
		noteUnsynced(abs)
		t.Cleanup(func() { clearUnsynced(abs) })
		armed := false
		setTxnStep(t, func(step, _ string) {
			if step == "journal" {
				armed = true
			}
		})
		gapsFailSync(t, func(f *os.File) bool { return armed && isDirFile(f) })
		txn := gapsTxn(t, cm, "app")
		if _, err := txn.begin(file); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v, want the failed sync", err)
		}
		gapsNoSync(t)
		txn.rollback()
	})

	t.Run("an unsynced directory above the stacks directory is skipped", func(t *testing.T) {
		gapsNoSync(t)
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		// The stacks directory itself has no path below it to sync.
		noteUnsynced(stacks)
		t.Cleanup(func() { clearUnsynced(stacks) })
		txn := gapsTxn(t, cm, "app")
		if _, err := txn.begin(file); err != nil {
			t.Fatal(err)
		}
		txn.rollback()
	})

	t.Run("the stack directory is swapped for a link", func(t *testing.T) {
		gapsNoSync(t)
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		app := filepath.Join(stacks, "app")
		setTxnStep(t, func(step, _ string) {
			if step != "journal" {
				return
			}
			if err := os.Rename(app, app+".moved"); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(app+".moved", app); err != nil {
				t.Error(err)
			}
		})
		txn := gapsTxn(t, cm, "app")
		if _, err := txn.begin(file); err == nil || !strings.Contains(err.Error(), "opening the stack directory") {
			t.Fatalf("err = %v", err)
		}
		txn.rollback()
	})
}

func TestCreateStackRefusesALinkOnTheWay(t *testing.T) {
	gapsNoSync(t)
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	if err := os.Symlink("app", filepath.Join(stacks, "link")); err != nil {
		t.Fatal(err)
	}
	txn := gapsTxn(t, cm, "app")
	t.Cleanup(txn.rollback)
	txn.own = "link/fresh"
	if err := txn.createStack(); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("err = %v", err)
	}
	if txn.ownCreated {
		t.Fatal("ownCreated after a refused mkdir")
	}
}

func TestSaveBackupRefusesWhenItCannotMakeTheCopyDurable(t *testing.T) {
	file := []txnFile{{rel: "compose.yaml", staged: true}}

	t.Run("the copy can't be synced", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		gapsFailSync(t, func(f *os.File) bool { return strings.HasSuffix(f.Name(), ".bak.tmp") })
		txn := gapsTxn(t, cm, "app")
		if _, err := txn.begin(file); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v, want the failed sync", err)
		}
		gapsNoSync(t)
		txn.rollback()
	})

	t.Run("the copy can't be renamed into place", func(t *testing.T) {
		gapsNoSync(t)
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		setTxnRename(t, func(oldpath, newpath string) error {
			if strings.HasSuffix(newpath, ".bak") {
				return syscall.EIO
			}
			return os.Rename(oldpath, newpath)
		})
		txn := gapsTxn(t, cm, "app")
		if _, err := txn.begin(file); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v, want the failed rename", err)
		}
		setTxnRename(t, nil)
		txn.rollback()
	})
}

func TestOpenPinnedFileWalksDeepPathsAndRefusesMissingOnes(t *testing.T) {
	stacks, _ := journalFixture(t)
	app := filepath.Join(stacks, "app")
	if err := os.MkdirAll(filepath.Join(app, "a", "b"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "a", "b", "c.txt"), []byte("deep"), 0o600); err != nil {
		t.Fatal(err)
	}
	pin := gapsPinned(t, app)

	f, err := openPinnedFile(pin, "a/b/c.txt")
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := openPinnedFile(pin, "gone/x.txt"); err == nil || !strings.Contains(err.Error(), "opening") {
		t.Fatalf("a missing directory: %v", err)
	}
}

func TestStageFileAndUnlinkRefuseWhatTheStackCannotTake(t *testing.T) {
	gapsNoSync(t)
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	app := filepath.Join(stacks, "app")
	if err := os.Symlink("conf", filepath.Join(app, "link")); err != nil {
		t.Fatal(err)
	}
	txn := gapsTxn(t, cm, "app")
	if _, err := txn.begin([]txnFile{{rel: "compose.yaml", staged: true}}); err != nil {
		t.Fatal(err)
	}
	if err := txn.stageFile(stackChange{Staged: "link/.portwing-x"}, []byte("x"), 0o600); err == nil {
		t.Fatal("staged a file below a link")
	}
	if err := txn.unlink(stackChange{Rel: "missing.txt"}); err == nil {
		t.Fatal("unlinked a file that isn't there")
	}
	txn.rollback()
}

func TestFinishersOfATransactionThatNeverOpenedDoNothing(t *testing.T) {
	var txn stackTxn
	txn.abandon(errors.New("never opened"))
	txn.discard()
	txn.rollback()
	if err := txn.commit(); err != nil {
		t.Fatal(err)
	}
}

func TestDiscardBeforeTheMarkLeavesTheDirectory(t *testing.T) {
	gapsNoSync(t)
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	logs := captureWarnings(t)
	txn := gapsTxn(t, cm, "app")
	if _, err := txn.begin([]txnFile{{rel: "compose.yaml", staged: true}}); err != nil {
		t.Fatal(err)
	}
	opDir := txn.opDir
	txn.discard()
	if !strings.Contains(logs.String(), "discarded before it was marked committed") {
		t.Fatalf("no warning:\n%s", logs)
	}
	if _, err := os.Stat(filepath.Join(opDir, txnJournalName)); err != nil {
		t.Fatalf("the journal of an unmarked transaction is gone: %v", err)
	}
}

func TestDiscardLogsAnOperationDirectoryItCannotRemove(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	logs := captureWarnings(t)
	failing := false
	gapsFailSync(t, func(f *os.File) bool { return failing && isDirFile(f) })
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	if err := txn.mark(); err != nil {
		t.Fatal(err)
	}
	failing = true
	txn.discard()
	if !strings.Contains(logs.String(), "could not remove a committed compose transaction's directory") {
		t.Fatalf("no error logged:\n%s", logs)
	}
}

func TestRetireOpDirRefusesAJournalItCannotRemove(t *testing.T) {
	gapsNoSync(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, txnJournalName, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := retireOpDir(dir); err == nil {
		t.Fatal("removed a journal that is a directory with something in it")
	}
}

func TestRollbackOfAMarkedTransactionTakesTheMarkBack(t *testing.T) {
	gapsNoSync(t)
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	before := txnTreeSnapshot(t, stacks)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	if err := txn.mark(); err != nil {
		t.Fatal(err)
	}
	txn.rollback()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if names := opDirs(t, state); len(names) != 0 {
		t.Fatalf("operation directories left: %v", names)
	}
}

func TestRollbackThatCannotRemoveItsDirectoryLeavesItForRecovery(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	logs := captureWarnings(t)
	before := txnTreeSnapshot(t, stacks)
	var failDir string
	setTxnStep(t, func(step, opDir string) {
		if step == "restored" {
			failDir = opDir
		}
	})
	gapsFailSync(t, func(f *os.File) bool { return failDir != "" && f.Name() == failDir })
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	txn.rollback()
	if !strings.Contains(logs.String(), "could not remove a rolled back compose transaction's directory") {
		t.Fatalf("no error logged:\n%s", logs)
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if overlapping, _ := cm.unresolvedFor("app"); len(overlapping) != 1 {
		t.Fatalf("pending = %v, want the transaction held for retry", overlapping)
	}

	// Its journal went before the sync failed, so recovery only has to discard it.
	failDir = ""
	names := opDirs(t, state)
	if len(names) != 1 {
		t.Fatalf("op dirs = %v, want one", names)
	}
	if !cm.recoverTxn(filepath.Join(state, composeTxnDirName, names[0])) {
		t.Fatal("recovery didn't finish a directory with no journal")
	}
}

func TestUndoReportsADirectoryItCannotRemove(t *testing.T) {
	gapsSkipAsRoot(t)
	gapsNoSync(t)
	stacks, _ := journalFixture(t)
	app := filepath.Join(stacks, "app")
	if err := os.MkdirAll(filepath.Join(app, "a", "b"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(app, "a"), 0o500); err != nil { // #nosec G302 -- the test needs a directory mode that denies access.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(app, "a"), 0o750) }) // #nosec G302 -- the test needs a directory mode that denies access.
	logs := captureWarnings(t)
	j := &txnJournal{Version: txnJournalVersion, Own: "app", Changes: []stackChange{}, Dirs: []string{"a/b"}}
	if undoTxn(gapsPinned(t, app), t.TempDir(), j, false) {
		t.Fatal("undo reported success with a directory it couldn't remove")
	}
	if !strings.Contains(logs.String(), "removing a compose stack directory failed") {
		t.Fatalf("no error logged:\n%s", logs)
	}
}

func TestRestoreBackupRefusals(t *testing.T) {
	gapsNoSync(t)
	newCase := func(t *testing.T) (pin *os.File, opDir, app string) {
		stacks, _ := journalFixture(t)
		app = filepath.Join(stacks, "app")
		opDir = t.TempDir()
		if err := os.WriteFile(filepath.Join(opDir, "0000.bak"), []byte("old\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return gapsPinned(t, app), opDir, app
	}
	change := stackChange{Rel: "compose.yaml", Backup: "0000.bak", Restore: ".portwing-r1", Mode: 0o640}

	t.Run("a leftover restore file that is a directory", func(t *testing.T) {
		pin, opDir, app := newCase(t)
		if err := os.MkdirAll(filepath.Join(app, ".portwing-r1", "x"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := restoreBackup(pin, opDir, change); err == nil {
			t.Fatal("restored over a directory")
		}
	})

	t.Run("the restore file can't be created", func(t *testing.T) {
		gapsSkipAsRoot(t)
		pin, opDir, app := newCase(t)
		if err := os.Chmod(app, 0o500); err != nil { // #nosec G302 -- the test needs a directory mode that denies access.
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(app, 0o750) }) // #nosec G302 -- the test needs a directory mode that denies access.
		if err := restoreBackup(pin, opDir, change); err == nil {
			t.Fatal("restored into a directory that can't be written")
		}
	})

	t.Run("the backup can't be read", func(t *testing.T) {
		pin, opDir, app := newCase(t)
		if err := os.Remove(filepath.Join(opDir, "0000.bak")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(opDir, "0000.bak"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := restoreBackup(pin, opDir, change); err == nil {
			t.Fatal("restored from a backup that is a directory")
		}
		if _, err := os.Lstat(filepath.Join(app, ".portwing-r1")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the half-made restore file stayed: %v", err)
		}
	})
}

func TestProbeTxnDirRefusals(t *testing.T) {
	t.Run("the state directory can't be synced", func(t *testing.T) {
		state := t.TempDir()
		if err := os.Mkdir(filepath.Join(state, composeTxnDirName), 0o700); err != nil {
			t.Fatal(err)
		}
		gapsFailSync(t, isDirFile)
		if err := ProbeTxnDir(state); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v, want the failed sync", err)
		}
	})

	t.Run("an operation directory can't be made", func(t *testing.T) {
		gapsSkipAsRoot(t)
		gapsNoSync(t)
		state := t.TempDir()
		base := filepath.Join(state, composeTxnDirName)
		if err := os.Mkdir(base, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(base, 0o500); err != nil { // #nosec G302 -- the test needs a directory mode that denies access.
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(base, 0o700) }) // #nosec G302 -- the test needs a directory mode that denies access.
		if err := ProbeTxnDir(state); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("err = %v, want a permission error", err)
		}
	})
}

func TestPendingChecksOfAPathOutsideTheStacksDirectory(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	ctx := context.Background()

	// Neither a key above the stacks directory nor one that can't be resolved
	// names a stack, so no transaction can overlap it.
	for _, c := range []*ComposeManager{cm, {stacksDir: filepath.Join(gapsBlocker(t), "stacks")}} {
		if own, ok := c.ownOf(filepath.Dir(stacks)); ok {
			t.Fatalf("ownOf = %q, want none", own)
		}
		if err := c.checkTxnPending(filepath.Dir(stacks)); err != nil {
			t.Fatal(err)
		}
		if err := c.retryTxns(ctx, filepath.Dir(stacks)); err != nil {
			t.Fatal(err)
		}
	}

	cm.setScanIncomplete(true)
	if err := cm.checkTxnPending(pwKey(t, cm, "app")); !errors.Is(err, errTxnScanIncomplete) {
		t.Fatalf("err = %v, want the incomplete scan", err)
	}
}

func TestRetryTxnsStopsWhenTheStackCannotBeLocked(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	key := pwKey(t, cm, "app")

	t.Run("a transaction whose stack is known", func(t *testing.T) {
		cm.markTxnPending("app", filepath.Join(cm.txnDir, "00000000000000a1"))
		t.Cleanup(func() { cm.clearTxn(filepath.Join(cm.txnDir, "00000000000000a1")) })
		if err := cm.retryTxns(cancelled, key); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want the cancelled wait", err)
		}
	})

	t.Run("a transaction whose stack is read from its journal", func(t *testing.T) {
		opDir := gapsOpDir(t, cm, "00000000000000a2")
		gapsWriteJournal(t, opDir, gapsJournal(stacks, txnApplying))
		cm.markTxnUnknown(opDir)
		t.Cleanup(func() { cm.clearTxn(opDir) })
		if err := cm.retryTxns(cancelled, key); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want the cancelled wait", err)
		}
	})
}

func TestRecoverOwnedEdges(t *testing.T) {
	gapsNoSync(t)
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	ctx := context.Background()

	t.Run("a journal that is not this agent's is dropped", func(t *testing.T) {
		opDir := gapsOpDir(t, cm, "00000000000000b1")
		if err := os.WriteFile(filepath.Join(opDir, txnJournalName), []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		cm.markTxnUnknown(opDir)
		if err := cm.recoverOwned(ctx, opDir, ""); err != nil {
			t.Fatal(err)
		}
		if _, unknown := cm.unresolvedFor("app"); len(unknown) != 0 {
			t.Fatalf("still unknown: %v", unknown)
		}
	})

	t.Run("a journal that turns up while it is being settled is read", func(t *testing.T) {
		opDir := gapsOpDir(t, cm, "00000000000000b2")
		gapsWriteJournal(t, opDir, gapsJournal(stacks, txnApplying))
		calls := 0
		orig := txnReadJournal
		txnReadJournal = func(dir string) ([]byte, error) {
			calls++
			if calls == 1 {
				return nil, fs.ErrNotExist
			}
			return orig(dir)
		}
		t.Cleanup(func() { txnReadJournal = orig })
		if err := cm.recoverOwned(ctx, opDir, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(opDir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the interrupted transaction wasn't finished: %v", err)
		}
	})

	t.Run("a stacks directory that can't be resolved leaves it", func(t *testing.T) {
		unresolvable := &ComposeManager{stacksDir: filepath.Join(gapsBlocker(t), "stacks")}
		if err := unresolvable.recoverOwned(ctx, filepath.Join(state, "x"), "app"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a stack that can't be locked", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if err := cm.recoverOwned(cancelled, filepath.Join(state, "x"), "app"); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want the cancelled wait", err)
		}
	})
}

func TestScanOfAnUnreadableTransactionDirectoryIsIncomplete(t *testing.T) {
	gapsSkipAsRoot(t)
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	logs := captureWarnings(t)
	if err := os.MkdirAll(cm.txnDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cm.txnDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cm.txnDir, 0o700) }) // #nosec G302 -- the test needs a directory mode that denies access.
	cm.RecoverComposeTxns()
	if !cm.scanIncomplete() {
		t.Fatal("a scan that could not open the directory counted as complete")
	}
	if !strings.Contains(logs.String(), "reading the compose transaction directory") {
		t.Fatalf("no error logged:\n%s", logs)
	}
}

func TestRecoverComposeTxnsWithoutADirectoryHasNothingToScan(t *testing.T) {
	stacks, _ := journalFixture(t)
	none := &ComposeManager{stacksDir: stacks}
	none.RecoverComposeTxns()
	if none.scanIncomplete() {
		t.Fatal("a manager with no transaction directory has an incomplete scan")
	}
}

func TestReadJournalOfADirectoryFails(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, txnJournalName), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := readJournal(dir); err == nil {
		t.Fatal("read a journal that is a directory")
	}
}

func TestRecoverTxnEdges(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)

	t.Run("a directory that is already gone", func(t *testing.T) {
		if !cm.recoverTxn(filepath.Join(cm.txnDir, "00000000000000c1")) {
			t.Fatal("a vanished directory wasn't taken as finished")
		}
	})

	t.Run("an operation directory that can't be locked", func(t *testing.T) {
		logs := captureWarnings(t)
		path := filepath.Join(cm.txnDir, "00000000000000c2")
		if err := os.MkdirAll(cm.txnDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if cm.recoverTxn(path) {
			t.Fatal("finished something that isn't a directory")
		}
		if _, unknown := cm.unresolvedFor("app"); !slices.Contains(unknown, path) {
			t.Fatalf("unknown = %v, want %s", unknown, path)
		}
		if !strings.Contains(logs.String(), "can't be locked") {
			t.Fatalf("no error logged:\n%s", logs)
		}
		cm.clearTxn(path)
	})

	t.Run("no journal and the directory can't be removed", func(t *testing.T) {
		logs := captureWarnings(t)
		gapsFailSync(t, isDirFile)
		opDir := gapsOpDir(t, cm, "00000000000000c3")
		if cm.recoverTxn(opDir) {
			t.Fatal("finished a directory it couldn't remove")
		}
		if !strings.Contains(logs.String(), "had no journal and could not be discarded") {
			t.Fatalf("no error logged:\n%s", logs)
		}
		cm.clearTxn(opDir)
	})

	t.Run("committed and the backups can't be removed", func(t *testing.T) {
		logs := captureWarnings(t)
		gapsFailSync(t, isDirFile)
		opDir := gapsOpDir(t, cm, "00000000000000c4")
		gapsWriteJournal(t, opDir, gapsJournal(stacks, txnCommitted))
		if cm.recoverTxn(opDir) {
			t.Fatal("finished a committed transaction it couldn't remove")
		}
		if !strings.Contains(logs.String(), "was committed but its backups could not be removed") {
			t.Fatalf("no error logged:\n%s", logs)
		}
	})
}

func TestPublishedOpDirOnlyFollowsATemporaryName(t *testing.T) {
	if got, ok := publishedOpDir("/state/compose-txn/0123456789abcdef"); ok {
		t.Fatalf("a published name has a published name: %q", got)
	}
	if got, ok := publishedOpDir("/state/compose-txn/tmp-0123456789abcdef"); !ok || got != "/state/compose-txn/0123456789abcdef" {
		t.Fatalf("got %q, %v", got, ok)
	}
}

func TestSettleJournallessEdges(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)

	t.Run("a directory that is gone and was never a temporary name", func(t *testing.T) {
		if !cm.settleJournalless(filepath.Join(cm.txnDir, "00000000000000d1")) {
			t.Fatal("a vanished directory wasn't settled")
		}
	})

	t.Run("a journal that turned up", func(t *testing.T) {
		opDir := gapsOpDir(t, cm, "00000000000000d2")
		gapsWriteJournal(t, opDir, gapsJournal(stacks, txnApplying))
		if cm.settleJournalless(opDir) {
			t.Fatal("settled a directory that has a journal")
		}
	})

	t.Run("a journal that can't be read", func(t *testing.T) {
		opDir := gapsOpDir(t, cm, "00000000000000d3")
		if err := os.Mkdir(filepath.Join(opDir, txnJournalName), 0o700); err != nil {
			t.Fatal(err)
		}
		if !cm.settleJournalless(opDir) {
			t.Fatal("a journal that can't be read isn't one to wait for")
		}
	})

	t.Run("a directory that can't be removed", func(t *testing.T) {
		logs := captureWarnings(t)
		gapsFailSync(t, isDirFile)
		opDir := gapsOpDir(t, cm, "00000000000000d4")
		if !cm.settleJournalless(opDir) {
			t.Fatal("not settled")
		}
		if !strings.Contains(logs.String(), "had no journal and could not be discarded") {
			t.Fatalf("no error logged:\n%s", logs)
		}
	})
}

func TestRollbackInterruptedRefusals(t *testing.T) {
	t.Run("the stacks directory can't be opened", func(t *testing.T) {
		missing := &ComposeManager{stacksDir: filepath.Join(t.TempDir(), "missing")}
		j := gapsJournal(missing.stacksDir, txnApplying)
		if missing.rollbackInterrupted(t.TempDir(), "op", &j) {
			t.Fatal("rolled back into a stacks directory that isn't there")
		}
	})

	t.Run("the directory can't be removed once the stack is restored", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		opDir := gapsOpDir(t, cm, "00000000000000e1")
		j := gapsJournal(stacks, txnApplying)
		gapsWriteJournal(t, opDir, j)
		syncs := 0
		gapsFailSync(t, func(f *os.File) bool {
			if f.Name() == opDir {
				syncs++
				return syncs == 2
			}
			return false
		})
		if cm.rollbackInterrupted(opDir, "op", &j) {
			t.Fatal("finished a rollback whose directory stayed")
		}
	})

	t.Run("a stack directory the transaction made is gone and its directory can't be removed", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		opDir := gapsOpDir(t, cm, "00000000000000e2")
		j := gapsJournal(stacks, txnApplying)
		j.Own = "gone"
		j.OwnCreated = true
		j.Backed = 1
		j.OwnID = &dirID{Dev: 1, Ino: 2}
		j.Changes = []stackChange{{Rel: "compose.yaml", Staged: ".portwing-s1"}}
		gapsWriteJournal(t, opDir, j)
		gapsFailSync(t, isDirFile)
		if cm.rollbackInterrupted(opDir, "op", &j) {
			t.Fatal("finished a rollback whose directory stayed")
		}
	})
}

func TestSyncPinnedDirRefusesALinkOnTheWay(t *testing.T) {
	gapsNoSync(t)
	stacks, _ := journalFixture(t)
	app := filepath.Join(stacks, "app")
	if err := os.Symlink("conf", filepath.Join(app, "link")); err != nil {
		t.Fatal(err)
	}
	if err := syncPinnedDir(gapsPinned(t, app), "link/x"); err == nil {
		t.Fatal("walked through a link")
	}
}

func TestSyncOwnEntryEdges(t *testing.T) {
	stacks, _ := journalFixture(t)

	t.Run("a parent that is gone is not ours", func(t *testing.T) {
		gapsNoSync(t)
		if err := syncOwnEntry(stacks, "gone/x", nil); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a directory on the way that can't be searched", func(t *testing.T) {
		gapsSkipAsRoot(t)
		gapsNoSync(t)
		locked := filepath.Join(stacks, "locked")
		if err := os.MkdirAll(filepath.Join(locked, "inner"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o750) }) // #nosec G302 -- the test needs a directory mode that denies access.
		if err := syncOwnEntry(stacks, "locked/inner/x", nil); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("err = %v, want a permission error", err)
		}
	})

	t.Run("the entry can't be synced without a descriptor for it", func(t *testing.T) {
		own := filepath.Join(stacks, "app")
		gapsFailSync(t, func(f *os.File) bool { return f.Name() == own })
		if err := syncOwnEntry(stacks, "app", nil); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v, want the failed sync", err)
		}
	})
}

func TestPinBelowRefusals(t *testing.T) {
	stacks, _ := journalFixture(t)
	if _, err := pinBelow(filepath.Join(gapsBlocker(t), "stacks"), "x"); err == nil || !strings.Contains(err.Error(), "resolving the stacks directory") {
		t.Fatalf("unresolvable stacks directory: %v", err)
	}
	if _, err := pinBelow(gapsBlocker(t), "x"); err == nil || !strings.Contains(err.Error(), "opening the stacks directory") {
		t.Fatalf("a stacks directory that is a file: %v", err)
	}
	if _, err := pinBelow(stacks, "missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a missing component: %v", err)
	}
}

func TestRemoveOwnedDirEdges(t *testing.T) {
	stacks, _ := journalFixture(t)
	id := &dirID{Dev: 1, Ino: 2}

	if err := removeOwnedDir(stacks, "gone/x", id); err != nil {
		t.Fatalf("a parent that is gone: %v", err)
	}
	if err := removeOwnedDir(filepath.Join(gapsBlocker(t), "stacks"), "x", id); err == nil {
		t.Fatal("removed below a stacks directory that can't be resolved")
	}
	if err := removeOwnedDir(stacks, "nope", id); err != nil {
		t.Fatalf("a directory that is gone: %v", err)
	}

	t.Run("the directory vanishes before it is removed", func(t *testing.T) {
		own := filepath.Join(stacks, "vanishing")
		if err := os.Mkdir(own, 0o750); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(own)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := dirIDOf(info)
		orig := ownedDirBeforeRemove
		ownedDirBeforeRemove = func() { _ = os.Remove(own) }
		t.Cleanup(func() { ownedDirBeforeRemove = orig })
		if err := removeOwnedDir(stacks, "vanishing", &got); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("the directory can't be unlinked", func(t *testing.T) {
		gapsSkipAsRoot(t)
		parent := filepath.Join(stacks, "parent")
		own := filepath.Join(parent, "own")
		if err := os.MkdirAll(own, 0o750); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(own)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := dirIDOf(info)
		if err := os.Chmod(parent, 0o500); err != nil { // #nosec G302 -- the test needs a directory mode that denies access.
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(parent, 0o750) }) // #nosec G302 -- the test needs a directory mode that denies access.
		if err := removeOwnedDir(stacks, "parent/own", &got); err == nil {
			t.Fatal("removed a directory out of one that can't be written")
		}
	})
}

// An unsynced directory is found by any spelling the stack lock treats as the
// same, so a request that aliases a directory another spelling made still syncs
// its entry. Nothing here asks the filesystem which spelling is stored.
func TestUnsyncedDirectoryIsFoundByAliasedSpelling(t *testing.T) {
	root := t.TempDir()
	made := filepath.Join(root, "App")
	if err := os.Mkdir(made, 0o700); err != nil {
		t.Fatal(err)
	}
	noteUnsynced(made)
	t.Cleanup(func() { clearUnsynced(made) })

	alias := filepath.Join(root, "app")
	if got := unsyncedWithin(filepath.Join(alias, "sub")); !slices.Equal(got, []string{made}) {
		t.Fatalf("unsyncedWithin(alias) = %v, want [%s]", got, made)
	}

	var syncedDirs int
	setTxnFsync(t, func(f *os.File) error {
		if isDirFile(f) {
			syncedDirs++
		}
		return nil
	})
	if err := mkdirAllDurable(alias, 0o700); err != nil {
		t.Fatal(err)
	}
	if syncedDirs == 0 {
		t.Fatal("the alias request never synced the parent")
	}
	if got := unsyncedWithin(made); len(got) != 0 {
		t.Fatalf("still unsynced after the alias request synced it: %v", got)
	}
}
