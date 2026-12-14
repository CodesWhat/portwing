// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// These tests swap the txn hooks and the recovery guard, so none of them runs
// in parallel.

// dirSyncedBetween reports whether events[from:to] holds a sync of dir, a
// directory below the pinned stack directory pin (named by pinName).
func dirSyncedBetween(events []string, from, to int, pinName, dir string) bool {
	// The fixture's directory can be spelled with or without /private.
	norm := func(p string) string { return strings.Replace(p, "/private/var/", "/var/", 1) }
	want := "sync:" + norm(filepath.Join(pinName, dir))
	for _, e := range events[from:to] {
		if norm(e) == want {
			return true
		}
	}
	return false
}

// An update applies its renames in order, and the order has to reach the disk
// in that order: before a change in another directory is applied, the
// directory of the one before it is synced. Otherwise a power loss could keep
// a later rename and lose an earlier one in another directory, a hole that
// nothing but the crash explains.
func TestApplySyncsTheLastDirectoryBeforeAChangeInAnother(t *testing.T) {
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
	var applied []int
	for i, e := range events {
		if e == "applied" {
			applied = append(applied, i)
		}
	}
	if len(applied) != len(txn.changes) {
		t.Fatalf("%d changes, %d applied steps", len(txn.changes), len(applied))
	}
	switches := 0
	for k := 1; k < len(applied); k++ {
		prev, dir := filepath.Dir(txn.changes[k-1].Rel), filepath.Dir(txn.changes[k].Rel)
		if prev == dir {
			continue
		}
		switches++
		if !dirSyncedBetween(events, applied[k-1], applied[k], pinName, prev) {
			t.Errorf("%s was applied after %s with no sync of %q between them:\n%s", txn.changes[k].Rel, txn.changes[k-1].Rel, prev, strings.Join(events, "\n"))
		}
	}
	if switches == 0 {
		t.Fatal("the request never changed directory")
	}
	if err := txn.commit(); err != nil {
		t.Fatal(err)
	}
}

// Changes in one directory share one sync: the run is synced when the update
// moves on or reaches its end, not after each rename.
func TestApplySyncsOncePerDirectorySwitch(t *testing.T) {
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
	first, last := -1, -1
	for i, e := range events {
		if e == "applied" {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	syncs := map[string]int{}
	for _, e := range events[first:last] {
		if strings.HasPrefix(e, "sync:"+pinName) {
			syncs[e]++
		}
	}
	for name, n := range syncs {
		if n > 1 {
			t.Errorf("%s was synced %d times between the first and last change", name, n)
		}
	}
	if err := txn.commit(); err != nil {
		t.Fatal(err)
	}
}

// The restore applies in reverse order and needs the same property.
func TestRecoveryRestoreSyncsTheLastDirectoryBeforeARestoreInAnother(t *testing.T) {
	stacks, state := crashApplied(t)
	revertTail(t, stacks)
	var events []string
	setBeforeDisplace(t, func(rel string) { events = append(events, "restore:"+rel) })
	setTxnFsync(t, func(f *os.File) error {
		events = append(events, "sync:"+f.Name())
		return f.Sync()
	})
	journalManager(stacks, state)

	var restored []int
	var rels []string
	for i, e := range events {
		if rel, ok := strings.CutPrefix(e, "restore:"); ok {
			restored = append(restored, i)
			rels = append(rels, rel)
		}
	}
	pinName := filepath.Join(stacks, "app")
	switches := 0
	for k := 1; k < len(rels); k++ {
		prev, dir := filepath.Dir(rels[k-1]), filepath.Dir(rels[k])
		if prev == dir {
			continue
		}
		switches++
		if !dirSyncedBetween(events, restored[k-1], restored[k], pinName, prev) {
			t.Errorf("%s was restored after %s with no sync of %q between them:\n%s", rels[k], rels[k-1], prev, strings.Join(events, "\n"))
		}
	}
	if switches == 0 {
		t.Fatalf("the restore never changed directory: %v", rels)
	}
}

// A recovery load that outlives the guard's deadline is not started again by
// the next attempt: the journal stays pending until the first one returns.
func TestRecoveryGuardStartsNoSecondLoadWhileAnAbandonedOneRuns(t *testing.T) {
	cm, _, _ := guardFixture(t, guardNewCompose, nil)
	release := make(chan struct{})
	var loads atomic.Int32
	origTimeout, origInputs := recoveryGuardTimeout, guardInputs
	recoveryGuardTimeout = 30 * time.Millisecond
	guardInputs = func(_ *ComposeManager, _ context.Context, _ ComposeRequest, _ []string, _ *os.File, _ func([]string) (string, error)) (*composePlan, error) {
		loads.Add(1)
		<-release
		return nil, nil
	}
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
		recoveryGuardTimeout, guardInputs = origTimeout, origInputs
	})

	for attempt := range 4 {
		err := cm.guardInterrupted("app", nil)
		var refused *composeInputError
		if err == nil || errors.As(err, &refused) {
			t.Fatalf("attempt %d: err = %v, want a failure that leaves the journal pending", attempt, err)
		}
	}
	if n := loads.Load(); n != 1 {
		t.Fatalf("%d loads started over 4 attempts, want 1", n)
	}

	close(release)
	released = true
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, running := cm.recoveryLoads.Load("app"); !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the abandoned load never cleared its flag")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := cm.guardInterrupted("app", nil); err != nil {
		t.Fatalf("after the abandoned load returned: %v", err)
	}
	if n := loads.Load(); n != 2 {
		t.Fatalf("%d loads, want a new one once the first returned", n)
	}
}

// A confined load that is still running at the deadline is killed and reaped
// before guardInterrupted returns and its scratch directory is removed.
func TestRecoveryGuardReapsTheConfinedLoaderBeforeItReturns(t *testing.T) {
	r := newLoadRig(t)
	pidFile := filepath.Join(r.rec, "loader-pid")
	// The loader ignores SIGTERM, so only the group SIGKILL after the grace
	// period ends it.
	r.loader(t, "trap '' TERM\necho $$ > '"+pidFile+"'\nsleep 600")
	origTimeout, origGrace := recoveryGuardTimeout, composeStopGrace
	recoveryGuardTimeout, composeStopGrace = 300*time.Millisecond, 400*time.Millisecond
	t.Cleanup(func() { recoveryGuardTimeout, composeStopGrace = origTimeout, origGrace })

	err := r.cm.guardInterrupted("app", r.pin(t, "app"))
	var refused *composeInputError
	if err == nil || errors.As(err, &refused) {
		t.Fatalf("err = %v, want a failure that leaves the journal pending", err)
	}
	raw, rerr := os.ReadFile(pidFile)
	if rerr != nil {
		t.Fatalf("the loader never started: %v", rerr)
	}
	pid, perr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if perr != nil {
		t.Fatalf("pid file = %q", raw)
	}
	if kerr := syscall.Kill(pid, 0); !errors.Is(kerr, syscall.ESRCH) {
		t.Fatalf("the loader (pid %d) is still alive when guardInterrupted returned: %v", pid, kerr)
	}
}

// A refusal quoting a long name still fits the limit the agent reads, so it
// arrives as a refusal and not as a loader failure.
func TestConfinedRefusalWithAnOversizedNameStillParsesAsARefusal(t *testing.T) {
	r := newLoadRig(t)
	name := strings.Repeat("s", 500)
	mkfile(t, r.composeFile(), []byte("services:\n  "+name+":\n    provider:\n      type: whatever\n"), 0o600)

	resp, err := RunComposeLoad(t.Context(), loadRequestJSON(t, ComposeLoadRequest{StacksDir: r.stacks, StackDir: "app", ProjectName: "app-0123456789"}), []string{"PATH=/usr/bin"})
	if err != nil || resp.Plan != nil {
		t.Fatalf("resp = %+v, %v", resp, err)
	}
	if len(resp.Refusal) > composeLoadMaxRefusal || !strings.HasPrefix(resp.Refusal, refusalPrefix) || !strings.HasSuffix(resp.Refusal, "...") {
		t.Fatalf("refusal (%d bytes) = %q", len(resp.Refusal), resp.Refusal)
	}

	// The child writes the response the way `portwing compose-load` does, and
	// the parent reads it back through the real confined path.
	var out bytes.Buffer
	if err := json.NewEncoder(&out).Encode(resp); err != nil {
		t.Fatal(err)
	}
	wire := filepath.Join(r.rec, "response.json")
	mkfile(t, wire, out.Bytes(), 0o600)
	r.loader(t, "cat '"+wire+"'")

	_, gerr := r.guard(t, t.Context())
	var refused *composeInputError
	var failed *composeLoaderError
	if !errors.As(gerr, &refused) || errors.As(gerr, &failed) {
		t.Fatalf("err = %v, want a guard refusal and not a loader failure", gerr)
	}
	if refused.msg != resp.Refusal {
		t.Fatalf("refusal = %q, want the child's %q", refused.msg, resp.Refusal)
	}
}

// Messages that aren't the guard's own refusals pass through untouched, and
// the guard's own are cut on a character boundary under the limit.
func TestBoundRefusal(t *testing.T) {
	if got := boundRefusal("checking for existing deployment: " + strings.Repeat("x", 600)); len(got) != 34+600 {
		t.Errorf("a name lookup failure was changed: %d bytes", len(got))
	}
	short := refusalPrefix + "service \"web\" uses a provider"
	if got := boundRefusal(short); got != short {
		t.Errorf("short refusal = %q", got)
	}
	for name, msg := range map[string]string{
		"long ascii":     refusalPrefix + strings.Repeat("a", 2000),
		"long multibyte": refusalPrefix + strings.Repeat("é", 2000),
		"invalid utf-8":  refusalPrefix + strings.Repeat("\xff", 2000),
		"control":        refusalPrefix + "a\nb\r\x00c" + strings.Repeat("d", 2000),
	} {
		got := boundRefusal(msg)
		if len(got) > composeLoadMaxRefusal || !strings.HasPrefix(got, refusalPrefix) || strings.ContainsAny(got, "\n\r\x00") {
			t.Errorf("%s: %d bytes %q", name, len(got), got)
		}
		b, err := json.Marshal(ComposeLoadResponse{Refusal: got})
		if err != nil {
			t.Fatal(err)
		}
		back, err := parseComposeLoadResponse(b)
		if err != nil || len(back.Refusal) > composeLoadMaxRefusal {
			t.Errorf("%s: round trip %d bytes, %v", name, len(back.Refusal), err)
		}
		if lerr := loadRefusal(back.Refusal, nil); !isGuardRefusal(lerr) {
			t.Errorf("%s: read back as %v", name, lerr)
		}
	}
}

func isGuardRefusal(err error) bool {
	var failed *composeLoaderError
	var refused *composeInputError
	return errors.As(err, &refused) && !errors.As(err, &failed)
}

// The restore temp file the recovery reads as "put in place" can be gone
// because the workload removed it before the install. With the file's name
// absent, the displaced entry is the only applied copy, and settling must not
// delete it.
func TestSettleKeepsADisplacedEntryWhoseFileIsAbsent(t *testing.T) {
	stacks, state := crashApplied(t)
	opDir, j := readTxnJournal(t, state)
	app := filepath.Join(stacks, "app")
	idx := -1
	for i, c := range j.Changes {
		if c.Rel == "conf/keep.txt" {
			idx = i
		}
	}
	if idx < 0 || j.Changes[idx].Backup == "" {
		t.Fatalf("no replaced conf/keep.txt in the journal: %+v", j.Changes)
	}
	// The restore moved the applied file aside, and then lost the install: the
	// name is absent, the restore temp file is gone.
	aside := filepath.Join(app, "conf", displacedName(filepath.Base(opDir), idx))
	if err := os.Rename(filepath.Join(app, "conf", "keep.txt"), aside); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(app, j.Changes[idx].Restore)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the restore temp file exists: %v", err)
	}
	logs := captureWarnings(t)
	journalManager(stacks, state)

	requireNoStackFile(t, stacks, "conf/keep.txt")
	got, err := os.ReadFile(aside)
	if err != nil || string(got) != "new keep\n" {
		t.Fatalf("the displaced applied copy = %q, %v; want it kept", got, err)
	}
	if !strings.Contains(logs.String(), "displaced copy was kept") {
		t.Fatalf("no notice that the copy was kept:\n%s", logs)
	}
	// The journal and its backups stay with the operator: the original is in
	// the retained directory.
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs = %v, want the operation moved to the retained directory", left)
	}
	retained, rerr := os.ReadDir(filepath.Join(state, txnRetainedDirName))
	if rerr != nil || len(retained) == 0 {
		t.Fatalf("nothing retained: %v %v", retained, rerr)
	}
}
