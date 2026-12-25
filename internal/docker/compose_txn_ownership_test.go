// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An update applies its changes in journal order, so the applied ones are a
// prefix of that order after a crash. The fixture's order is a/b/c.conf,
// compose.yaml, conf/keep.txt, then .env.drydock written and removed. The
// tests below put the stack in states the order does or doesn't explain.

// An applying journal whose applied changes skip one (files 0 and 2 applied,
// file 1 original) can't be a crash: someone wrote the stack. Nothing is
// restored, the files that break the order are named, and the journal is kept.
func TestRecoveryRetainsAnApplyingJournalWhoseAppliedFilesAreNotAPrefix(t *testing.T) {
	stacks, state := crashApplied(t)
	// compose.yaml (the second change) is original while conf/keep.txt (the
	// third) is applied. The env file, the last, is original too.
	revertTail(t, stacks)
	writeStackFile(t, stacks, "compose.yaml", "old compose\n")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	requireStackFile(t, stacks, "a/b/c.conf", "created\n")
	requireStackFile(t, stacks, ".env.drydock", "OLD=1\n")
	requireKept(t, state, logs, "nothing restored", "stack=app", "files=compose.yaml")
	if strings.Contains(logs.String(), "c.conf") || strings.Contains(logs.String(), "keep.txt") {
		t.Fatalf("a file that fits the order is listed:\n%s", logs)
	}
}

// The same stack with the first two changes applied and the rest original is
// what a crash leaves, and is restored.
func TestRecoveryRestoresAnApplyingJournalWhoseAppliedFilesAreAPrefix(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	writeStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireNoStackFile(t, stacks, "a/b/c.conf")
	requireStackFile(t, stacks, ".env.drydock", "OLD=1\n")
	requireRetired(t, state, logs)
}

// The env removal is the last change, and each file is changed once, so a file
// holding anything but its original or what the update wrote is nobody's state.
func TestRecoveryChecksThePrefixUpToTheEnvRemoval(t *testing.T) {
	t.Run("content no change wrote after the files before it are applied", func(t *testing.T) {
		stacks, state := crashApplied(t)
		writeStackFile(t, stacks, ".env.drydock", "NEW='1'\n")
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireStackFile(t, stacks, ".env.drydock", "NEW='1'\n")
		requireStackFile(t, stacks, "compose.yaml", "new compose\n")
		requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
		requireStackFile(t, stacks, "a/b/c.conf", "created\n")
		requireKept(t, state, logs, "nothing restored", "files=.env.drydock")
	})
	t.Run("content no change wrote while an earlier file is original", func(t *testing.T) {
		stacks, state := crashApplied(t)
		writeStackFile(t, stacks, ".env.drydock", "NEW='1'\n")
		writeStackFile(t, stacks, "conf/keep.txt", "old keep\n")
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireStackFile(t, stacks, ".env.drydock", "NEW='1'\n")
		requireStackFile(t, stacks, "compose.yaml", "new compose\n")
		requireStackFile(t, stacks, "a/b/c.conf", "created\n")
		requireKept(t, state, logs, "nothing restored", "files=.env.drydock")
	})
	t.Run("the removal applied while an earlier file is original", func(t *testing.T) {
		stacks, state := crashApplied(t)
		writeStackFile(t, stacks, "conf/keep.txt", "old keep\n")
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireNoStackFile(t, stacks, ".env.drydock")
		requireStackFile(t, stacks, "compose.yaml", "new compose\n")
		requireKept(t, state, logs, "nothing restored", "files=conf/keep.txt")
	})
}

// Before the first file of an applying journal is restored the journal says
// rolling_back, durably, so a recovery cut off part-way is read as the restore
// it was.
func TestRecoveryMarksTheJournalRollingBackBeforeItRestores(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	var seen []string
	setBeforeDisplace(t, func(string) {
		seen = append(seen, readTxnJournalState(t, state))
	})
	logs := captureWarnings(t)
	journalManager(stacks, state)
	if len(seen) == 0 {
		t.Fatal("recovery restored nothing")
	}
	for _, s := range seen {
		if s != txnRollingBack {
			t.Fatalf("the journal read %q while a file was being restored: %v", s, seen)
		}
	}
	requireRetired(t, state, logs)
}

// A recovery that nothing restores doesn't touch the journal's state.
func TestRecoveryLeavesAnApplyingJournalApplyingWhenItRestoresNothing(t *testing.T) {
	stacks, state := crashApplied(t)
	writeStackFile(t, stacks, "conf/keep.txt", "someone else\n")
	setRecoveryGuard(t, func() error { return nil })
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireKept(t, state, logs, "nothing restored")
	for _, op := range retainedOps(t, state) {
		data, err := os.ReadFile(filepath.Join(state, txnRetainedDirName, op, txnJournalName))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), `"state":"`+txnApplying+`"`) {
			t.Fatalf("the retained journal changed state: %s", data)
		}
	}
}

// When the rolling_back marker can't be written nothing is restored and the
// journal stays pending, applying, with every file as it was.
func TestRecoveryLeavesTheJournalPendingWhenTheRollingBackMarkerCantBeWritten(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	failRollingBackMarker(t)
	logs := captureWarnings(t)
	cm := journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "new compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	requireStackFile(t, stacks, "a/b/c.conf", "created\n")
	requireStackFile(t, stacks, ".env.drydock", "OLD=1\n")
	if left := opDirs(t, state); len(left) != 1 {
		t.Fatalf("op dirs = %v, want the pending one kept", left)
	}
	if j := readTxnJournalState(t, state); j != txnApplying {
		t.Fatalf("journal state = %q, want applying", j)
	}
	if !strings.Contains(logs.String(), "could not be marked rolling back") || !strings.Contains(logs.String(), "stays pending") {
		t.Fatalf("no pending notice:\n%s", logs)
	}
	requireOneBlockedError(t, state, logs.String(), "could not be marked rolling back")
	if err := cm.checkTxnPending(pwKey(t, cm, "app")); err == nil {
		t.Fatal("the stack takes operations while its journal is pending")
	}
	// With the write working again the retry restores.
	txnRename = os.Rename
	cm.RecoverComposeTxns()
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireNoStackFile(t, stacks, "a/b/c.conf")
}

// A rolling_back journal restores every applied file, a hole or not: a restore
// that failed one file and went on can leave one.
func TestRecoveryOfARollingBackJournalRestoresAppliedFilesAcrossAHole(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	writeStackFile(t, stacks, "compose.yaml", "old compose\n")
	journalPath := filepath.Join(state, composeTxnDirName, opDirs(t, state)[0], txnJournalName)
	data := readSealed(t, journalPath)
	if !strings.Contains(string(data), `"state":"applying"`) {
		t.Fatalf("unexpected journal: %s", data)
	}
	writeSealed(t, journalPath, []byte(strings.Replace(string(data), `"state":"applying"`, `"state":"rolling_back"`, 1)))
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireNoStackFile(t, stacks, "a/b/c.conf")
	requireRetired(t, state, logs)
}
