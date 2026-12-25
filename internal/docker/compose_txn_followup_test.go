// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/sandbox"
)

// These tests swap the txn hooks, so none of them runs in parallel.

// crashFreshStack runs a request that creates the stack "fresh" and panics at
// the named step, leaving the transaction the way a killed process does.
func crashFreshStack(t *testing.T, stacks, state, step string) {
	t.Helper()
	cm := journalManager(stacks, state)
	setTxnStep(t, func(s, _ string) {
		if s == step {
			panic(txnCrash{})
		}
	})
	var txn stackTxn
	func() {
		defer func() {
			if _, ok := recover().(txnCrash); !ok {
				t.Fatalf("no crash at %q", step)
			}
			abandonTxn(&txn)
		}()
		_ = cm.writeStackFilesTxn(ComposeRequest{StackName: "fresh", Files: map[string]string{"compose.yaml": "x\n"}}, &txn)
	}()
	setTxnStep(t, func(string, string) {})
}

// L1: a FIFO where an unarmed transaction's stack directory was made is not a
// directory to sync, and recovery neither blocks on it nor fails.
func TestRecoveryDoesNotBlockOnAFIFOAtAnUnarmedOwnPath(t *testing.T) {
	for _, step := range []string{"journal", "pinned"} {
		t.Run(step, func(t *testing.T) {
			stacks, state := journalFixture(t)
			crashFreshStack(t, stacks, state, step)
			fresh := filepath.Join(stacks, "fresh")
			if step == "pinned" {
				// The directory exists and its identity is journaled.
				if err := os.Rename(fresh, fresh+".moved"); err != nil {
					t.Fatal(err)
				}
			}
			if err := syscall.Mkfifo(fresh, 0o600); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				journalManager(stacks, state)
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				// Let the blocked open go, so the goroutine and the test end.
				if fd, err := syscall.Open(fresh, syscall.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
					_ = syscall.Close(fd)
				}
				<-done
				t.Fatal("recovery blocked opening the FIFO at the stack's path")
			}
			info, err := os.Lstat(fresh)
			if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
				t.Fatalf("the FIFO was touched: %v, %v", info, err)
			}
			if left := opDirs(t, state); len(left) != 0 {
				t.Fatalf("op dirs = %v, want the journal finished", left)
			}
		})
	}
}

// L1: every directory the sync helpers open is opened as a directory, so a
// FIFO is an error and never a wait.
func TestSyncHelpersRefuseAFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	done := make(chan error, 2)
	go func() { done <- syncDirPath(fifo) }()
	go func() { done <- syncRootDir(root, "fifo") }()
	for range 2 {
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("a FIFO was synced as a directory")
			}
		case <-time.After(10 * time.Second):
			if fd, err := syscall.Open(fifo, syscall.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
				_ = syscall.Close(fd)
			}
			t.Fatal("a sync helper blocked on a FIFO")
		}
	}
}

// L2: before a recovery writes anything into the stack, the journal is
// rewritten as applying and the directory holding it is synced.
func TestRecoveryMakesTheApplyingMarkerDurableBeforeItsFirstWrite(t *testing.T) {
	stacks, state := journalFixture(t)
	// Past the created file, so a replaced one is already applied and has to be
	// written back.
	crashAtStep(t, journalManager(stacks, state), "applied", 1)

	var log []string
	opParent := filepath.Join(state, composeTxnDirName)
	setTxnRename(t, func(oldpath, newpath string) error {
		if filepath.Base(newpath) == txnJournalName {
			log = append(log, "journal-rename")
		}
		return os.Rename(oldpath, newpath)
	})
	setTxnFsync(t, func(f *os.File) error {
		switch {
		case strings.Contains(f.Name(), ".portwing-r"):
			log = append(log, "restore-write")
		case isDirFile(f) && filepath.Dir(f.Name()) == opParent:
			log = append(log, "opdir-sync")
		}
		return f.Sync()
	})
	journalManager(stacks, state)

	renamed := indexOfEvent(log, 0, func(e string) bool { return e == "journal-rename" })
	synced := indexOfEvent(log, renamed+1, func(e string) bool { return e == "opdir-sync" })
	restored := indexOfEvent(log, 0, func(e string) bool { return e == "restore-write" })
	if renamed < 0 || synced < 0 || restored < 0 || renamed >= synced || synced >= restored {
		t.Fatalf("the journal rename, the directory sync and the first restore are out of order: %v", log)
	}
}

// L2: a recovery that can't make the applying marker durable writes nothing
// into the stack and stays unresolved.
func TestRecoveryThatCantMakeTheMarkerDurableLeavesTheStackAlone(t *testing.T) {
	stacks, state := journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	crashMidApply(t, stacks, state)
	applied := txnTreeSnapshot(t, stacks)

	failOpDirSync(t, syscall.EIO)
	cm := journalManager(stacks, state)
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), applied)
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the journal kept", opDirs(t, state))
	}
	if unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "app")); !errors.Is(err, errTxnUnresolved) {
		if err == nil {
			unlock()
		}
		t.Fatalf("err = %v, want the stack held while the marker can't be made durable", err)
	}

	setTxnFsync(t, nil)
	unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "app"))
	if err != nil {
		t.Fatalf("admission after the sync works again: %v", err)
	}
	unlock()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if len(opDirs(t, state)) != 0 {
		t.Fatalf("op dirs = %v", opDirs(t, state))
	}
}

// L3: an operation directory a live holder has locked and that has no journal
// yet stays unknown, holding every stack, until the holder is gone.
func TestBusyOpDirWithoutAJournalStaysUnknown(t *testing.T) {
	t.Run("a published directory", func(t *testing.T) {
		stacks, state := journalFixture(t)
		op := filepath.Join(state, composeTxnDirName, "00000000000000bb")
		if err := os.MkdirAll(op, 0o700); err != nil {
			t.Fatal(err)
		}
		lock, err := lockOpDir(op)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Close() }()
		cm := journalManager(stacks, state)

		for _, rel := range []string{"app", "sibling"} {
			if unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, rel)); !errors.Is(err, errTxnUnresolved) {
				if err == nil {
					unlock()
				}
				t.Fatalf("%s: err = %v, want the refusal while the holder may still write a journal", rel, err)
			}
		}
		_ = lock.Close()
		unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "app"))
		if err != nil {
			t.Fatalf("admission after the holder left: %v", err)
		}
		unlock()
		if _, err := os.Stat(op); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the abandoned directory with no journal was not removed: %v", err)
		}
	})

	t.Run("a temporary directory published after the scan", func(t *testing.T) {
		stacks, state := journalFixture(t)
		parent := filepath.Join(state, composeTxnDirName)
		tmp := filepath.Join(parent, "tmp-00000000000000cc")
		published := filepath.Join(parent, "00000000000000cc")
		if err := os.MkdirAll(tmp, 0o700); err != nil {
			t.Fatal(err)
		}
		lock, err := lockOpDir(tmp)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Close() }()
		cm := journalManager(stacks, state)
		if err := os.Rename(tmp, published); err != nil {
			t.Fatal(err)
		}

		if unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "app")); !errors.Is(err, errTxnUnresolved) {
			if err == nil {
				unlock()
			}
			t.Fatalf("err = %v, want the refusal while the published directory is held", err)
		}
		_ = lock.Close()
		unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "app"))
		if err != nil {
			t.Fatalf("admission after the holder left: %v", err)
		}
		unlock()
		for _, p := range []string{tmp, published} {
			if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s survived: %v", p, err)
			}
		}
	})
}

// L3: the scan that finds a temporary name gone follows it to the published
// one.
func TestScanFollowsATemporaryNameToItsPublishedOne(t *testing.T) {
	stacks, state := journalFixture(t)
	parent := filepath.Join(state, composeTxnDirName)
	published := filepath.Join(parent, "00000000000000dd")
	if err := os.MkdirAll(published, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := lockOpDir(published)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	cm := journalManager(stacks, state)
	cm.recoverTxn(filepath.Join(parent, "tmp-00000000000000dd")) // the listing was stale

	if unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "sibling")); !errors.Is(err, errTxnUnresolved) {
		if err == nil {
			unlock()
		}
		t.Fatalf("err = %v, want the published directory held", err)
	}
}

// L4: a configured state directory that can't be made durable refuses the
// update. The backups don't go to a temporary directory.
func TestConfiguredStateDirectoryThatCantBeMadeDurableRefusesTheUpdate(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	before := txnTreeSnapshot(t, stacks)
	failOpDirSync(t, syscall.EIO)

	var txn stackTxn
	err := applyJournalRequest(cm, &txn)
	if err == nil || !strings.Contains(err.Error(), "is not usable") || !errors.Is(err, syscall.EIO) {
		t.Fatalf("err = %v, want the unusable state directory refused", err)
	}
	if txn.opDir != "" {
		t.Fatalf("opDir = %q, the backups went somewhere else", txn.opDir)
	}
	txn.rollback()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
}

// L5: a directory an earlier attempt made and couldn't sync is synced again by
// the next one, although it is already there.
func TestSetupRetrySyncsDirectoriesAnEarlierAttemptLeftVisible(t *testing.T) {
	t.Run("the stacks and state directories", func(t *testing.T) {
		base := t.TempDir()
		stacks := filepath.Join(base, "made", "stacks")
		cm := journalManager(stacks, filepath.Join(base, "state"))
		req := ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "x\n"}}

		setTxnFsync(t, func(f *os.File) error {
			if isDirFile(f) {
				return syscall.EIO
			}
			return f.Sync()
		})
		var first stackTxn
		if err := cm.writeStackFilesTxn(req, &first); !errors.Is(err, syscall.EIO) {
			t.Fatalf("first attempt = %v, want the sync failure", err)
		}
		first.rollback()
		if _, err := os.Stat(stacks); err != nil {
			t.Fatalf("the failed attempt left no directory behind to retry: %v", err)
		}

		log := recordTxnEvents(t)
		var second stackTxn
		if err := cm.writeStackFilesTxn(req, &second); err != nil {
			t.Fatal(err)
		}
		defer second.rollback()
		got := syncedPaths(*log)
		for _, dir := range []string{base, filepath.Join(base, "made")} {
			if !got[dir] {
				t.Errorf("%s holds an entry the first attempt created and wasn't synced again:\n%s", dir, strings.Join(*log, "\n"))
			}
		}
	})

	t.Run("a new stack's path", func(t *testing.T) {
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		req := ComposeRequest{StackName: "x/y/z", Files: map[string]string{"compose.yaml": "x\n"}}

		setTxnFsync(t, func(f *os.File) error {
			if isDirFile(f) && strings.HasPrefix(f.Name(), stacks+string(filepath.Separator)) {
				return syscall.EIO
			}
			return f.Sync()
		})
		var first stackTxn
		if err := cm.writeStackFilesTxn(req, &first); !errors.Is(err, syscall.EIO) {
			t.Fatalf("first attempt = %v, want the sync failure", err)
		}
		first.rollback()

		log := recordTxnEvents(t)
		var second stackTxn
		if err := cm.writeStackFilesTxn(req, &second); err != nil {
			t.Fatal(err)
		}
		defer second.rollback()
		got := syncedPaths(*log)
		for _, dir := range []string{stacks, filepath.Join(stacks, "x"), filepath.Join(stacks, "x", "y")} {
			if !got[dir] {
				t.Errorf("%s holds an entry the first attempt created and wasn't synced again:\n%s", dir, strings.Join(*log, "\n"))
			}
		}
	})
}

// L6: a startup scan that could not list the transaction directory holds every
// stack until a scan has, and the retry then finishes what it finds.
func TestIncompleteStartupScanBlocksAdmissionUntilItCompletes(t *testing.T) {
	failures := map[string]func(calls *int) func(*os.File, int) ([]os.DirEntry, error){
		"the listing fails": func(*int) func(*os.File, int) ([]os.DirEntry, error) {
			return func(*os.File, int) ([]os.DirEntry, error) { return nil, syscall.EIO }
		},
		"the listing fails after a batch": func(calls *int) func(*os.File, int) ([]os.DirEntry, error) {
			return func(d *os.File, n int) ([]os.DirEntry, error) {
				*calls++
				if *calls > 1 {
					return nil, syscall.EIO
				}
				entries, err := d.ReadDir(n)
				if err == io.EOF {
					err = nil
				}
				return entries, err
			}
		},
	}
	for name, hook := range failures {
		t.Run(name, func(t *testing.T) {
			stacks, state := journalFixture(t)
			before := txnTreeSnapshot(t, stacks)
			crashMidApply(t, stacks, state)

			calls := 0
			orig := txnReadDirBatch
			txnReadDirBatch = hook(&calls)
			t.Cleanup(func() { txnReadDirBatch = orig })
			cm := journalManager(stacks, state)

			for _, rel := range []string{"app", "sibling"} {
				if unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, rel)); !errors.Is(err, errTxnScanIncomplete) {
					if err == nil {
						unlock()
					}
					t.Fatalf("%s: err = %v, want the refusal while the directory can't be listed", rel, err)
				}
			}

			txnReadDirBatch = orig
			unlock, err := cm.lockStackAdmitted(t.Context(), pwKey(t, cm, "sibling"))
			if err != nil {
				t.Fatalf("admission after the directory could be listed: %v", err)
			}
			unlock()
			requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
			if len(opDirs(t, state)) != 0 {
				t.Fatalf("op dirs = %v, want what the rescan found finished", opDirs(t, state))
			}
		})
	}
}

func TestWriteFileDurablyRefusesAnExternalTempLink(t *testing.T) {
	target := filepath.Join(t.TempDir(), "untouched")
	writeTestFile(t, target, "untouched", 0o600)
	path := filepath.Join(t.TempDir(), txnJournalName)
	if err := os.Symlink(target, path+".tmp"); err != nil {
		t.Fatal(err)
	}
	if renamed, err := writeFileDurably(path, []byte("journal"), 0o600); err == nil || renamed {
		t.Fatalf("renamed = %v, err = %v, want the escaped temp file refused", renamed, err)
	}
	if got := readText(t, target); got != "untouched" {
		t.Fatalf("temp link target was changed to %q", got)
	}
}

func TestUnresolvedTransactionDirectoryBlocksAdmissionUntilItRecovers(t *testing.T) {
	stacks, state := journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	crashMidApply(t, stacks, state)

	txnDir := filepath.Join(state, composeTxnDirName)
	saved := txnDir + ".saved"
	if err := os.Rename(txnDir, saved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(txnDir+".missing", txnDir); err != nil {
		t.Fatal(err)
	}
	cm := journalManager(stacks, state)
	key := pwKey(t, cm, "sibling")
	if unlock, err := cm.lockStackAdmitted(t.Context(), key); !errors.Is(err, errTxnScanIncomplete) {
		if err == nil {
			unlock()
		}
		t.Fatalf("admission while transaction directory cannot be resolved = %v", err)
	}

	if err := os.Remove(txnDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(saved, txnDir); err != nil {
		t.Fatal(err)
	}
	unlock, err := cm.lockStackAdmitted(t.Context(), key)
	if err != nil {
		t.Fatalf("admission after transaction directory was restored: %v", err)
	}
	unlock()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if dirs := opDirs(t, state); len(dirs) != 0 {
		t.Fatalf("unfinished operation directories: %v", dirs)
	}
}

// L7: a missing stack's journal is kept whenever an armed change has a backup,
// whatever the journal says about who made the directory.
func TestMissingStackKeepsTheJournalWhenAnArmedChangeHasABackup(t *testing.T) {
	seed := func(t *testing.T, stacks, state, backup string) string {
		t.Helper()
		abs, err := filepath.Abs(stacks)
		if err != nil {
			t.Fatal(err)
		}
		restore := ""
		if backup != "" {
			restore = ".portwing-r0000000000a1"
		}
		return seedJournal(t, state, map[string]any{
			"version": 2, "stacksDir": abs, "own": "ghost", "ownId": map[string]any{"dev": 1, "ino": 2},
			"ownCreated": true, "state": "applying", "backed": 1,
			"changes": []any{map[string]any{"rel": "compose.yaml", "backup": backup, "restore": restore, "staged": ".portwing-0000000000a1"}},
			"dirs":    []any{},
		})
	}
	t.Run("a backup keeps it", func(t *testing.T) {
		stacks, state := journalFixture(t)
		op := seed(t, stacks, state, "0000.bak")
		journalManager(stacks, state)
		if _, err := os.Stat(filepath.Join(op, txnJournalName)); err != nil {
			t.Fatalf("the journal was dropped although a backup is in it: %v", err)
		}
	})
	t.Run("no backup retires it", func(t *testing.T) {
		stacks, state := journalFixture(t)
		op := seed(t, stacks, state, "")
		journalManager(stacks, state)
		if _, err := os.Stat(op); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the journal of a stack that never held a replaced file was kept: %v", err)
		}
	})
}

// L7: a stack directory that appeared between the plan and the mkdir is not
// one the transaction created, and a rollback leaves it.
func TestStackDirectoryThatAppearedFirstIsNotRecordedAsCreated(t *testing.T) {
	run := func(t *testing.T, race bool) (created bool, stacks string) {
		t.Helper()
		stacks, state := journalFixture(t)
		cm := journalManager(stacks, state)
		setTxnStep(t, func(step, _ string) {
			if step == "journal" && race {
				if err := os.Mkdir(filepath.Join(stacks, "raced"), 0o750); err != nil {
					t.Error(err)
				}
			}
		})
		var txn stackTxn
		if err := cm.writeStackFilesTxn(ComposeRequest{StackName: "raced", Files: map[string]string{"compose.yaml": "x\n"}}, &txn); err != nil {
			t.Fatal(err)
		}
		_, j := readTxnJournal(t, state)
		txn.rollback()
		return j.OwnCreated, stacks
	}
	t.Run("made by the transaction", func(t *testing.T) {
		if created, _ := run(t, false); !created {
			t.Fatal("the journal doesn't say the transaction made the directory")
		}
	})
	t.Run("made by someone else first", func(t *testing.T) {
		created, stacks := run(t, true)
		if created {
			t.Fatal("the journal says the transaction made a directory it found there")
		}
		if _, err := os.Stat(filepath.Join(stacks, "raced")); err != nil {
			t.Fatalf("the rollback removed a directory it didn't create: %v", err)
		}
	})
}

// onePlanRequest replaces and creates files and clears the env file in one
// plan, the way Execute applies a request.
var onePlanRequest = ComposeRequest{
	StackName:    "app",
	Files:        map[string]string{"compose.yaml": "new compose\n", "conf/keep.txt": "new keep\n", "a/b/c.conf": "created\n"},
	ClearEnvFile: true,
}

// rollbackExtra is how many bytes longer the rolling_back record is than the
// applying one it replaces.
const rollbackExtra = int64(len(txnRollingBack) - len(txnApplying))

// L10: the record that commits the update is checked against the journal limit
// before the first file is staged, not when it is written after the launch.
func TestCommittedRecordSizeIsCheckedBeforeStaging(t *testing.T) {
	// The applying record at the point the backups are in place is shorter than
	// the committed one, and that one than the rolling_back one.
	var applying int64
	probeStacks, probeState := journalFixture(t)
	setTxnStep(t, func(step, opDir string) {
		if step == "armed" {
			info, err := os.Stat(filepath.Join(opDir, txnJournalName))
			if err != nil {
				t.Error(err)
				return
			}
			applying = info.Size()
		}
	})
	var probe stackTxn
	if err := journalManager(probeStacks, probeState).updateStackTxn(onePlanRequest, &probe); err != nil {
		t.Fatal(err)
	}
	probe.rollback()
	setTxnStep(t, func(string, string) {})
	if applying == 0 {
		t.Fatal("no armed step seen")
	}

	orig := txnMaxJournal
	txnMaxJournal = applying
	t.Cleanup(func() { txnMaxJournal = orig })

	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	before := txnTreeSnapshot(t, stacks)
	var applied bool
	setTxnStep(t, func(step, _ string) {
		if step == "applied" {
			applied = true
		}
	})
	var txn stackTxn
	err := cm.updateStackTxn(onePlanRequest, &txn)
	if err == nil || !strings.Contains(err.Error(), "too many files") {
		t.Fatalf("err = %v, want the update refused for the size of its committed record", err)
	}
	if applied {
		t.Fatal("a file was applied before the committed record was known to fit")
	}
	txn.rollback()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)

	// Room for the longest record, the rollback's, and the same update goes
	// through.
	txnMaxJournal = applying + rollbackExtra
	stacks, state = journalFixture(t)
	var ok stackTxn
	if err := journalManager(stacks, state).updateStackTxn(onePlanRequest, &ok); err != nil {
		t.Fatalf("an update whose committed record fits was refused: %v", err)
	}
	if err := ok.commit(); err != nil {
		t.Fatal(err)
	}
}

// L11: the env file a request clears is a file target, so an upload that needs
// it to be a directory is refused whether or not the file exists.
func TestClearedEnvFileJoinsTheFileVersusDirectoryCheck(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	req := ComposeRequest{StackName: "sibling", ClearEnvFile: true, Files: map[string]string{".env.drydock/extra": "x\n"}}

	if _, err := cm.prepareStackWrites(req); err == nil || !strings.Contains(err.Error(), "needs it to be a directory") {
		t.Fatalf("err = %v, want the clear target to conflict with the upload", err)
	}
	var txn stackTxn
	if err := cm.updateStackTxn(req, &txn); err == nil {
		t.Fatal("the update went ahead")
	}
	txn.rollback()
	if _, err := os.Lstat(filepath.Join(stacks, "sibling", ".env.drydock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused update created the directory: %v", err)
	}

	req.ClearEnvFile = false
	if _, err := cm.prepareStackWrites(req); err != nil {
		t.Fatalf("without the clear the same upload is fine: %v", err)
	}
}

// L9: a process that returned success is not a started update when the run was
// cancelled before the launcher's exec was confirmed. The request reports the
// cancellation, and the update is rolled back, never reported as a success.
func TestSandboxCancelAfterTheProcessReturnedIsNotASuccess(t *testing.T) {
	r := newSandboxRig(t)
	state := t.TempDir()
	mkfile(t, r.self, []byte("#!/bin/sh\n"+
		"cat <&3 > '"+r.rec+"/policy.json'\n"+
		fakeLauncherExecs+
		"exit 0\n"), 0o755)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")
	r.cm.WithTxnDir(state)
	before := txnTreeSnapshot(t, filepath.Join(r.stacks, "app"))

	reached, release := make(chan struct{}), make(chan struct{})
	orig := statusConfirmHook
	statusConfirmHook = func() {
		close(reached)
		<-release
	}
	t.Cleanup(func() { statusConfirmHook = orig })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type result struct {
		resp *ComposeResponse
		err  error
	}
	out := make(chan result, 1)
	go func() {
		resp, err := r.cm.Execute(ctx, ComposeRequest{StackName: "app", Operation: "up", Files: map[string]string{"added.txt": "new\n"}})
		out <- result{resp, err}
	}()

	// The status pipe reached its end, which is when the launcher exited with
	// success; the cancellation lands after that.
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the status pipe never reached its end")
	}
	// Give the run time to reap the exited launcher, so the cancellation lands
	// on a process that has already returned success and not on a live one.
	time.Sleep(300 * time.Millisecond)
	cancel()
	close(release)
	res := <-out
	if res.err != nil {
		t.Fatal(res.err)
	}
	if res.resp.Success || !res.resp.Cancelled || !strings.Contains(res.resp.Error, "confirmed") {
		t.Fatalf("resp = %+v, want a cancelled failure that says the start wasn't confirmed", res.resp)
	}
	requireSameTxnTree(t, txnTreeSnapshot(t, filepath.Join(r.stacks, "app")), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs = %v", left)
	}
}

// L9: a status pipe that doesn't close within the deadline is not a
// confirmation either, and the started hook doesn't run.
func TestLauncherStatusDeadlineIsNotAConfirmation(t *testing.T) {
	sr, sw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sr.Close(); _ = sw.Close() }()
	if err := sr.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	started := false
	out := make(chan launcherStatus, 1)
	readLauncherStatus(sr, composeLaunch{started: func() { started = true }}, out)
	if res := <-out; res.confirmed || res.message != "" || started {
		t.Fatalf("result = %+v, started = %v, want neither a failure message nor a confirmation", res, started)
	}

	// The marker and then a clean close is a confirmation and runs the hook once.
	sr2, sw2, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sr2.Close() }()
	if _, err := sw2.WriteString(sandbox.ExecMarker); err != nil {
		t.Fatal(err)
	}
	_ = sw2.Close()
	readLauncherStatus(sr2, composeLaunch{started: func() { started = true }}, out)
	if res := <-out; !res.confirmed || !started {
		t.Fatalf("result = %+v, started = %v, want a confirmed start", res, started)
	}
}

// The rolling_back record is longer than the committed one, and a rollback
// writes it before it restores a file. An update whose committed record fits
// but whose rolling_back record doesn't is refused before the first file is
// staged, instead of being applied and then unable to roll back.
func TestRollingBackRecordSizeIsCheckedBeforeStaging(t *testing.T) {
	if len(txnRollingBack) < len(txnCommitted) || len(txnRollingBack) < len(txnApplying) {
		t.Fatal("rolling_back is no longer the longest state, so the preflight checks the wrong record")
	}
	var applying int64
	probeStacks, probeState := journalFixture(t)
	setTxnStep(t, func(step, opDir string) {
		if step == "armed" {
			info, err := os.Stat(filepath.Join(opDir, txnJournalName))
			if err != nil {
				t.Error(err)
				return
			}
			applying = info.Size()
		}
	})
	var probe stackTxn
	if err := journalManager(probeStacks, probeState).updateStackTxn(onePlanRequest, &probe); err != nil {
		t.Fatal(err)
	}
	probe.rollback()
	setTxnStep(t, func(string, string) {})
	if applying == 0 {
		t.Fatal("no armed step seen")
	}
	committedExtra := int64(len(txnCommitted) - len(txnApplying))

	orig := txnMaxJournal
	t.Cleanup(func() { txnMaxJournal = orig })

	// The committed record fits exactly, the rolling_back one doesn't.
	txnMaxJournal = applying + committedExtra
	stacks, state := journalFixture(t)
	before := txnTreeSnapshot(t, stacks)
	var applied bool
	setTxnStep(t, func(step, _ string) {
		if step == "applied" {
			applied = true
		}
	})
	var refused stackTxn
	err := journalManager(stacks, state).updateStackTxn(onePlanRequest, &refused)
	if err == nil || !strings.Contains(err.Error(), "too many files") {
		t.Fatalf("err = %v, want the update refused for the size of its rolling_back record", err)
	}
	if applied {
		t.Fatal("a file was applied before the rolling_back record was known to fit")
	}
	refused.rollback()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)

	// The rolling_back record fits exactly: the update goes through and its
	// rollback can record itself, restore the files and drop the journal.
	txnMaxJournal = applying + rollbackExtra
	setTxnStep(t, func(string, string) {})
	stacks, state = journalFixture(t)
	before = txnTreeSnapshot(t, stacks)
	var txn stackTxn
	if err := journalManager(stacks, state).updateStackTxn(onePlanRequest, &txn); err != nil {
		t.Fatalf("an update whose longest record fits was refused: %v", err)
	}
	txn.rollback()
	requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("the rollback could not record itself and left %v", left)
	}
}
