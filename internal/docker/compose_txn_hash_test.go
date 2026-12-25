package docker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// crashApplied leaves a transaction whose files are all applied and whose
// journal still says applying, the way a process killed before the launch does.
// It returns the stacks and state directories, without recovery having run.
func crashApplied(t *testing.T) (stacks, state string) {
	t.Helper()
	stacks, state = journalFixture(t)
	crashAtStep(t, journalManager(stacks, state), "synced", 0)
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want one", opDirs(t, state))
	}
	return stacks, state
}

func readStackFile(t *testing.T, stacks, rel string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(stacks, "app", rel))
	if os.IsNotExist(err) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b), true
}

func requireStackFile(t *testing.T, stacks, rel, want string) {
	t.Helper()
	got, ok := readStackFile(t, stacks, rel)
	if !ok || got != want {
		t.Fatalf("%s = %q (present %v), want %q", rel, got, ok, want)
	}
}

func requireNoStackFile(t *testing.T, stacks, rel string) {
	t.Helper()
	if got, ok := readStackFile(t, stacks, rel); ok {
		t.Fatalf("%s = %q, want it absent", rel, got)
	}
}

// revertTail puts the env file back as the fixture had it, the last file the
// update changes, so a stack whose files were all applied becomes a mix of
// original and applied files that is a prefix of the update's order, which is
// what a crash between renames leaves.
func revertTail(t *testing.T, stacks string) {
	t.Helper()
	writeStackFile(t, stacks, ".env.drydock", "OLD=1\n")
}

func writeStackFile(t *testing.T, stacks, rel, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(stacks, "app", rel), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The recovery rule is decided for the whole stack: any file in neither state
// restores nothing, every file applied rolls forward, a mix restores.

func requireRetired(t *testing.T, state string, logs fmt.Stringer, want ...string) {
	t.Helper()
	out := logs.String()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Fatalf("log missing %q:\n%s", w, out)
		}
	}
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("the journal counts as resolved, op dirs = %v", left)
	}
}

func requireAllApplied(t *testing.T, stacks string) {
	t.Helper()
	requireStackFile(t, stacks, "compose.yaml", "new compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	requireStackFile(t, stacks, "a/b/c.conf", "created\n")
	requireNoStackFile(t, stacks, ".env.drydock")
}

// Rule 3: a crash in the middle of the renames, a mix of original and applied
// files, restores every file still at its applied state.
func TestRecoveryRestoresAMixOfOriginalAndAppliedFiles(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	// Removed by the transaction and still gone: put back.
	requireStackFile(t, stacks, ".env.drydock", "OLD=1\n")
	// Created by the transaction and still its content: removed.
	requireNoStackFile(t, stacks, "a/b/c.conf")
	if strings.Contains(logs.String(), "changed after an interrupted update") {
		t.Fatalf("unexpected changed-file warning:\n%s", logs)
	}
	requireRetired(t, state, logs)
}

// Rule 2: every file at its applied state means the file phase completed, in
// the original process or by another writer deploying the same revision.
func TestRecoveryKeepsAStackWhoseFilesAreAllApplied(t *testing.T) {
	stacks, state := crashApplied(t)
	requireAllApplied(t, stacks)
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireAllApplied(t, stacks)
	requireRetired(t, state, logs, "kept as they are", "stack=app", "redeploy")
}

// v1.10 killed mid-update, rolled back to v1.9, and v1.9 redeploys the same
// revision: every file equals what the journal applied, and the next start
// must not restore the originals over it.
func TestRecoveryAfterTheSameRevisionWasRedeployedRestoresNothing(t *testing.T) {
	stacks, state := crashApplied(t)
	// Another writer first put the originals back, then deployed the same
	// revision again.
	writeStackFile(t, stacks, "compose.yaml", "old compose\n")
	writeStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	writeStackFile(t, stacks, "compose.yaml", "new compose\n")
	writeStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireAllApplied(t, stacks)
	requireRetired(t, state, logs, "kept as they are")
}

// Rule 1: one file changed by another writer restores nothing, whatever state
// the others are in, and the warning names it.
func TestRecoveryWithAPartlyChangedStackRestoresNothing(t *testing.T) {
	for name, prep := range map[string]func(t *testing.T, stacks string){
		"others applied": func(t *testing.T, stacks string) {},
		"others original": func(t *testing.T, stacks string) {
			writeStackFile(t, stacks, "compose.yaml", "old compose\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			stacks, state := crashApplied(t)
			prep(t, stacks)
			writeStackFile(t, stacks, "conf/keep.txt", "someone else\n")
			wantCompose, _ := readStackFile(t, stacks, "compose.yaml")
			logs := captureWarnings(t)
			journalManager(stacks, state)
			requireStackFile(t, stacks, "conf/keep.txt", "someone else\n")
			requireStackFile(t, stacks, "compose.yaml", wantCompose)
			requireStackFile(t, stacks, "a/b/c.conf", "created\n")
			requireNoStackFile(t, stacks, ".env.drydock")
			requireKept(t, state, logs, "nothing restored", "stack=app", "conf/keep.txt")
			if strings.Contains(logs.String(), "compose.yaml") {
				t.Fatalf("an unchanged file is not listed:\n%s", logs)
			}
		})
	}
}

func TestRecoveryLeavesFilesWrittenAfterTheInterruptedUpdate(t *testing.T) {
	stacks, state := crashApplied(t)
	// Another version deployed newer revisions after the crash.
	writeStackFile(t, stacks, "compose.yaml", "newer compose\n")
	writeStackFile(t, stacks, ".env.drydock", "NEWER=1\n")
	writeStackFile(t, stacks, "a/b/c.conf", "newer created\n")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "newer compose\n")
	requireStackFile(t, stacks, ".env.drydock", "NEWER=1\n")
	requireStackFile(t, stacks, "a/b/c.conf", "newer created\n")
	// Restoring nothing includes the file nobody touched.
	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	requireKept(t, state, logs, "nothing restored", "stack=app", "compose.yaml", ".env.drydock", "a/b/c.conf")
}

func TestRecoveryHandlesCreatedAndRemovedFilesInEachState(t *testing.T) {
	t.Run("created file already gone while later files are applied restores nothing", func(t *testing.T) {
		// The created file is the update's first change: it can't be missing
		// while the files after it are applied unless someone removed it.
		stacks, state := crashApplied(t)
		if err := os.Remove(filepath.Join(stacks, "app", "a", "b", "c.conf")); err != nil {
			t.Fatal(err)
		}
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireNoStackFile(t, stacks, "a/b/c.conf")
		requireStackFile(t, stacks, "compose.yaml", "new compose\n")
		requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
		requireNoStackFile(t, stacks, ".env.drydock")
		requireKept(t, state, logs, "nothing restored", "stack=app", "a/b/c.conf")
	})
	t.Run("created file already gone is original, the rest restore", func(t *testing.T) {
		// Nothing after the created file was applied: the order explains it.
		stacks, state := crashApplied(t)
		revertTail(t, stacks)
		writeStackFile(t, stacks, "conf/keep.txt", "old keep\n")
		writeStackFile(t, stacks, "compose.yaml", "old compose\n")
		if err := os.Remove(filepath.Join(stacks, "app", "a", "b", "c.conf")); err != nil {
			t.Fatal(err)
		}
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireNoStackFile(t, stacks, "a/b/c.conf")
		requireStackFile(t, stacks, "compose.yaml", "old compose\n")
		requireStackFile(t, stacks, ".env.drydock", "OLD=1\n")
		if strings.Contains(logs.String(), "c.conf") {
			t.Fatalf("nothing to warn about:\n%s", logs)
		}
		requireRetired(t, state, logs)
	})
	t.Run("created file holding other content restores nothing", func(t *testing.T) {
		stacks, state := crashApplied(t)
		writeStackFile(t, stacks, "a/b/c.conf", "other\n")
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireStackFile(t, stacks, "a/b/c.conf", "other\n")
		requireStackFile(t, stacks, "compose.yaml", "new compose\n")
		requireKept(t, state, logs, "a/b/c.conf")
	})
	t.Run("replaced file deleted since is in neither state", func(t *testing.T) {
		stacks, state := crashApplied(t)
		if err := os.Remove(filepath.Join(stacks, "app", "conf", "keep.txt")); err != nil {
			t.Fatal(err)
		}
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireNoStackFile(t, stacks, "conf/keep.txt")
		requireStackFile(t, stacks, "compose.yaml", "new compose\n")
		requireKept(t, state, logs, "conf/keep.txt")
	})
	t.Run("removed file rewritten with the original is original", func(t *testing.T) {
		stacks, state := crashApplied(t)
		writeStackFile(t, stacks, ".env.drydock", "OLD=1\n")
		journalManager(stacks, state)
		requireStackFile(t, stacks, ".env.drydock", "OLD=1\n")
		requireStackFile(t, stacks, "compose.yaml", "old compose\n")
		requireNoStackFile(t, stacks, "a/b/c.conf")
	})
	t.Run("removed file rewritten with other content restores nothing", func(t *testing.T) {
		stacks, state := crashApplied(t)
		writeStackFile(t, stacks, ".env.drydock", "OTHER=1\n")
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireStackFile(t, stacks, ".env.drydock", "OTHER=1\n")
		requireStackFile(t, stacks, "compose.yaml", "new compose\n")
		requireKept(t, state, logs, ".env.drydock")
	})
}

// A file over the hashing limit can't be told from content someone else wrote,
// so it is in neither state and the stack restores nothing. The limit is the
// backup limit (64 MiB). It is reachable only for content the update writes: a
// replaced file over it is refused at backup time, but nothing in this package
// caps an uploaded file below it (the only bounds are 2048 files and a 4 MiB
// journal), so a larger upload can be journaled.
func TestRecoveryTreatsAnOversizeFileAsChanged(t *testing.T) {
	stacks, state := crashApplied(t)
	// The limit is the longest backup (12 bytes), so only the stack file, grown
	// past it, is over: a backup over the limit is a short hash and stays pending.
	setInt64(t, &txnMaxBackupFile, 12)
	writeStackFile(t, stacks, "compose.yaml", "new compose, grown past the limit\n")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "new compose, grown past the limit\n")
	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	requireKept(t, state, logs, "nothing restored", "compose.yaml")
}

func TestRecoveryOfAJournalWithoutHashesRestoresNothing(t *testing.T) {
	stacks, state := crashApplied(t)
	stripJournalFields(t, state, "hashed", "applied")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "new compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	requireStackFile(t, stacks, "a/b/c.conf", "created\n")
	requireNoStackFile(t, stacks, ".env.drydock")
	if !strings.Contains(logs.String(), "records no hash") {
		t.Fatalf("no warning for the old journal:\n%s", logs)
	}
	// Nothing can be checked, so the backups are kept, not deleted.
	requireKept(t, state, logs)
}

// failedRollback applies two replaced files and runs a live rollback whose
// restores fail from the failAfter-th restore on, so the journal is left
// unresolved in the rolling_back state.
func failedRollback(t *testing.T, failAfter int) (stacks, state string) {
	t.Helper()
	stacks, state = journalFixture(t)
	cm := journalManager(stacks, state)
	var txn stackTxn
	req := ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new compose\n", "conf/keep.txt": "new keep\n"}}
	if err := cm.writeStackFilesTxn(req, &txn); err != nil {
		t.Fatal(err)
	}
	restores := 0
	setTxnFsync(t, func(f *os.File) error {
		if strings.Contains(f.Name(), ".portwing-r") {
			restores++
			if restores > failAfter {
				return syscall.EIO
			}
		}
		return f.Sync()
	})
	txn.rollback()
	setTxnFsync(t, nil)
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the unresolved one kept", opDirs(t, state))
	}
	if got := readTxnJournalState(t, state); got != txnRollingBack {
		t.Fatalf("journal state = %q, want %q", got, txnRollingBack)
	}
	return stacks, state
}

// A live rollback that fails before restoring anything leaves every file
// applied. The journal says rolling_back, so recovery finishes the rollback
// instead of keeping the update.
func TestRecoveryFinishesARollbackThatRestoredNothing(t *testing.T) {
	stacks, state := failedRollback(t, 0)
	requireStackFile(t, stacks, "compose.yaml", "new compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireRetired(t, state, logs)
	if strings.Contains(logs.String(), "kept as they are") {
		t.Fatalf("a rollback in progress must not roll forward:\n%s", logs)
	}
}

// A rollback that restored some files and then stopped is finished too.
func TestRecoveryFinishesARollbackThatRestoredSomeFiles(t *testing.T) {
	stacks, state := failedRollback(t, 1)
	// Newest first: keep.txt was restored, compose.yaml was not.
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireStackFile(t, stacks, "compose.yaml", "new compose\n")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireRetired(t, state, logs)
}

// A rolling_back journal still yields to another writer: a file in neither
// state restores nothing and is named in the warning.
func TestRecoveryOfARollbackLeavesAStackAnotherWriterChanged(t *testing.T) {
	stacks, state := failedRollback(t, 0)
	writeStackFile(t, stacks, "conf/keep.txt", "someone else\n")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "conf/keep.txt", "someone else\n")
	requireStackFile(t, stacks, "compose.yaml", "new compose\n")
	requireKept(t, state, logs, "nothing restored", "stack=app", "conf/keep.txt")
}
