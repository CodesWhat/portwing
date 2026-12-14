// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These tests swap the txn hooks, so none of them runs in parallel.

// A live rollback restores the original of a replaced file, and the workload
// deletes it before the displaced applied copy is settled. The copy then is
// the only file left, and the backups are the other evidence of the original:
// the operation directory is retained, as recovery does, not retired.
func TestLiveRollbackRetainsTheOpDirWhenADisplacedCopyIsKept(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	opDirName := filepath.Base(txn.opDir)
	keepPath := filepath.Join(stacks, "app", "conf", "keep.txt")
	orig := txnLinkat
	setLinkat(t, func(od int, op string, nd int, np string, flags int) error {
		err := orig(od, op, nd, np, flags)
		if err == nil && np == "keep.txt" {
			// The workload deletes the restored original.
			if rerr := os.Remove(keepPath); rerr != nil {
				t.Error(rerr)
			}
		}
		return err
	})
	logs := captureWarnings(t)

	txn.rollback()

	requireNoStackFile(t, stacks, "conf/keep.txt")
	var aside string
	for rel, data := range displacedIn(t, filepath.Join(stacks, "app")) {
		if filepath.Dir(rel) == "conf" {
			aside = data
		}
	}
	if aside != "new keep\n" {
		t.Fatalf("the displaced applied copy = %q, want it kept", aside)
	}
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs = %v, want the operation moved to the retained directory", left)
	}
	retained := filepath.Join(state, txnRetainedDirName, opDirName)
	if _, err := os.Stat(filepath.Join(retained, txnJournalName)); err != nil {
		t.Fatalf("the retained operation directory has no journal: %v", err)
	}
	entries, err := os.ReadDir(retained)
	if err != nil {
		t.Fatalf("the operation directory was not retained: %v", err)
	}
	found := false
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".bak") {
			continue
		}
		if data, rerr := os.ReadFile(filepath.Join(retained, e.Name())); rerr == nil && string(data) == "old keep\n" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the retained directory holds no backup of the original: %v", entries)
	}
	if !strings.Contains(logs.String(), "retained") {
		t.Fatalf("no notice that the directory was retained:\n%s", logs)
	}
}

// A directory the update made has its own entry in its parent. Syncing the
// directory a change was applied in doesn't make that entry durable, so at the
// switch to another directory the parents of the created directories are synced
// too, up to the stack's own, or a power loss could lose the directory and the
// earlier change in it while a later change in another directory persists.
func TestApplySyncsTheParentsOfCreatedDirectoriesAtASwitch(t *testing.T) {
	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	var events []string
	setTxnStep(t, func(step, _ string) {
		if step == "applied" {
			events = append(events, "applied")
		}
	})
	setTxnFsync(t, func(f *os.File) error {
		events = append(events, "sync:"+f.Name())
		return f.Sync()
	})
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatal(err)
	}
	pinName := txn.pin.Name()
	if len(txn.dirs) == 0 {
		t.Fatal("the request created no directory")
	}
	var applied []int
	for i, e := range events {
		if e == "applied" {
			applied = append(applied, i)
		}
	}
	if len(applied) != len(txn.changes) {
		t.Fatalf("%d changes, %d applied steps", len(txn.changes), len(applied))
	}
	created := map[string]bool{}
	for _, d := range txn.dirs {
		created[d] = true
	}
	checked := 0
	for k := 1; k < len(applied); k++ {
		prev := filepath.Dir(txn.changes[k-1].Rel)
		if prev == filepath.Dir(txn.changes[k].Rel) || !created[prev] {
			continue
		}
		checked++
		for _, d := range txn.dirs {
			// A parent that is the next change's own directory is synced when
			// the update moves on from it.
			if parent := filepath.Dir(d); parent != filepath.Dir(txn.changes[k].Rel) && !dirSyncedBetween(events, applied[k-1], applied[k], pinName, parent) {
				t.Errorf("%s was applied after %s, in the created %q, with no sync of %q (the parent of the created %q) between them:\n%s",
					txn.changes[k].Rel, txn.changes[k-1].Rel, prev, parent, d, strings.Join(events, "\n"))
			}
		}
	}
	if checked == 0 {
		t.Fatal("no change in a created directory was followed by a change in another directory")
	}
	if err := txn.commit(); err != nil {
		t.Fatal(err)
	}
}

// A load blocked for good must not hold its stack's guard for the agent's
// life: after the expiry a retry starts a new load and owns the entry, and the
// old load, when it finally returns, leaves the new one's entry alone.
func TestRecoveryLoadExpiresAndTheOldLoadLeavesTheNewEntryAlone(t *testing.T) {
	cm, _, _ := guardFixture(t, guardNewCompose, nil)
	var mu sync.Mutex
	var releases []chan struct{}
	var loads atomic.Int32
	origTimeout, origInputs, origExpiry := recoveryGuardTimeout, guardInputs, recoveryLoadExpiry
	recoveryGuardTimeout = 30 * time.Millisecond
	recoveryLoadExpiry = time.Hour
	guardInputs = func(_ *ComposeManager, _ context.Context, _ ComposeRequest, _ []string, _ *os.File, _ func([]string) (string, error)) (*composePlan, error) {
		release := make(chan struct{})
		mu.Lock()
		releases = append(releases, release)
		mu.Unlock()
		loads.Add(1)
		<-release
		return nil, nil
	}
	t.Cleanup(func() {
		mu.Lock()
		for _, r := range releases {
			select {
			case <-r:
			default:
				close(r)
			}
		}
		mu.Unlock()
		recoveryGuardTimeout, guardInputs, recoveryLoadExpiry = origTimeout, origInputs, origExpiry
	})
	guard := func() {
		err := cm.guardInterrupted("app", nil)
		var refused *composeInputError
		if err == nil || errors.As(err, &refused) {
			t.Fatalf("err = %v, want a failure that leaves the journal pending", err)
		}
	}

	guard()
	guard()
	if n := loads.Load(); n != 1 {
		t.Fatalf("%d loads before the expiry, want 1", n)
	}
	first, _ := cm.recoveryLoads.Load("app")

	// The entry's age passes the expiry: the next attempt starts a new load.
	recoveryLoadExpiry = time.Millisecond
	time.Sleep(5 * time.Millisecond)
	guard()
	if n := loads.Load(); n != 2 {
		t.Fatalf("%d loads after the expiry, want a new one", n)
	}
	second, _ := cm.recoveryLoads.Load("app")
	if second == nil || second == first {
		t.Fatal("the new load did not replace the expired entry")
	}

	// The first load returns late. It must not clear the second's entry.
	mu.Lock()
	close(releases[0])
	mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	if got, ok := cm.recoveryLoads.Load("app"); !ok || got != second {
		t.Fatalf("the old load cleared or replaced the new load's entry: %v %v", got, ok)
	}
	// With the entry live again, no third load starts.
	recoveryLoadExpiry = time.Hour
	guard()
	if n := loads.Load(); n != 2 {
		t.Fatalf("%d loads, want no third while the second runs", n)
	}
}

// scratchOps lists the operation scratch directories in the scratch root.
func scratchOps(t *testing.T) []string {
	t.Helper()
	root, err := ensureScratchRoot()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var ops []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), composeOpPrefix) {
			ops = append(ops, e.Name())
		}
	}
	return ops
}

// A confined load whose child is still not reaped a grace after the kill (stuck
// in uninterruptible I/O) can't hold the guard call forever: the call returns
// a failure that is not a refusal, the scratch directory stays for the child
// until it is reaped, and a background goroutine removes it then.
func TestRecoveryGuardBoundsTheConfinedWaitAndReapsInTheBackground(t *testing.T) {
	r := newLoadRig(t)
	release := make(chan struct{})
	origTimeout, origGrace, origInputs := recoveryGuardTimeout, composeStopGrace, guardInputs
	recoveryGuardTimeout, composeStopGrace = 50*time.Millisecond, 100*time.Millisecond
	// The load never returns on its own, as a launcher in the kernel does not.
	guardInputs = func(_ *ComposeManager, _ context.Context, _ ComposeRequest, _ []string, _ *os.File, _ func([]string) (string, error)) (*composePlan, error) {
		<-release
		return nil, nil
	}
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
		recoveryGuardTimeout, composeStopGrace, guardInputs = origTimeout, origGrace, origInputs
	})
	before := len(scratchOps(t))

	start := time.Now()
	err := r.cm.guardInterrupted("app", r.pin(t, "app"))
	elapsed := time.Since(start)

	var refused *composeInputError
	if err == nil || errors.As(err, &refused) || !errors.Is(err, errLoaderNotReaped) {
		t.Fatalf("err = %v, want the pending failure and not a refusal", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("the guard call took %v, want it bound by the stop grace", elapsed)
	}
	if got := len(scratchOps(t)); got != before+1 {
		t.Fatalf("%d scratch directories, want the child's kept (%d before)", got, before)
	}

	close(release)
	released = true
	deadline := time.Now().Add(5 * time.Second)
	for len(scratchOps(t)) != before {
		if time.Now().After(deadline) {
			t.Fatal("the scratch directory was never removed after the child was reaped")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
