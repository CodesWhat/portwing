// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Recovery runs the compose input guard the way Execute does, so a stack that
// COMPOSE_SANDBOX=required can't confine is not loaded at all: Execute refuses
// it, and recovery can't decide, so the journal stays pending.
func TestRecoveryDoesNotLoadUnconfinedWhenTheSandboxIsRequiredButUnavailable(t *testing.T) {
	_, stacks, state := crashAppliedCompose(t, guardNewCompose, false)
	loaded := 0
	orig := guardInputs
	guardInputs = func(_ *ComposeManager, _ context.Context, _ ComposeRequest, _ []string, _ *os.File, _ composeNameFor) (*composePlan, error) {
		loaded++
		return nil, refuse("an unconfined load saw something")
	}
	t.Cleanup(func() { guardInputs = orig })
	useRealRecoveryGuard(t)
	logs := captureWarnings(t)

	cm := &ComposeManager{stacksDir: stacks, composeBin: "docker", isV2: true}
	cm.sandbox = composeSandbox{configured: true, info: ComposeSandboxInfo{Mode: ComposeSandboxRequired}}
	cm.WithTxnDir(state)

	if loaded != 0 {
		t.Fatalf("recovery loaded the project %d times with the sandbox required but unavailable", loaded)
	}
	requireStackFile(t, stacks, "compose.yaml", guardNewCompose)
	requireStackFile(t, stacks, "conf/extra.txt", "created\n")
	if left := opDirs(t, state); len(left) != 1 {
		t.Fatalf("op dirs = %v, want the pending one kept", left)
	}
	if !strings.Contains(logs.String(), "stays pending") || !strings.Contains(logs.String(), "required but unavailable") {
		t.Fatalf("no pending notice naming the sandbox:\n%s", logs)
	}
	if err := cm.checkTxnPending(pwKey(t, cm, "app")); err == nil {
		t.Fatal("the stack takes operations while its journal is pending")
	}
}

// crashedUnderSandbox leaves an applying journal whose stack is at a valid new
// revision, on a manager whose Compose sandbox is active and whose confined
// loader is the fake launcher running body.
func crashedUnderSandbox(t *testing.T, body string) (r *loadRig, state string) {
	t.Helper()
	r = newLoadRig(t)
	r.loader(t, body)
	state = t.TempDir()
	r.cm.WithTxnDir(state)
	var txn stackTxn
	if err := r.cm.writeStackFilesTxn(ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": guardNewCompose}}, &txn); err != nil {
		t.Fatal(err)
	}
	abandonTxn(&txn)
	if j := readTxnJournalState(t, state); j != txnApplying {
		t.Fatalf("journal state = %q, want applying", j)
	}
	return r, state
}

// A confined loader that fails without refusing anything (killed, a signal,
// an exit status with no refusal, output that isn't a response, a "refusal"
// that isn't the guard's own) has not judged the files. Execute fails closed
// on it, and recovery leaves the journal pending instead of restoring.
func TestRecoveryLeavesTheJournalPendingWhenTheConfinedLoaderFails(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"killed", `kill -9 $$`},
		{"terminated", `kill -TERM $$`},
		{"non-zero exit", `echo oom-killer >&2; exit 137`},
		{"not a response", `printf '%s' 'not json'`},
		{"a refusal that is not the guard's", `printf '%s' '{"refusal":"something else broke"}'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, state := crashedUnderSandbox(t, tc.body)
			useRealRecoveryGuard(t)
			logs := captureWarnings(t)
			r.cm.RecoverComposeTxns()

			requireStackFile(t, r.stacks, "compose.yaml", guardNewCompose)
			if left := opDirs(t, state); len(left) != 1 {
				t.Fatalf("op dirs = %v, want the pending one kept", left)
			}
			if j := readTxnJournalState(t, state); j != txnApplying {
				t.Fatalf("journal state = %q, want applying", j)
			}
			if !strings.Contains(logs.String(), "stays pending") {
				t.Fatalf("no pending notice:\n%s", logs)
			}
			if strings.Contains(logs.String(), "refused by the compose input guard") {
				t.Fatalf("a loader failure was reported as a guard refusal:\n%s", logs)
			}
		})
	}
}

// The same failures stay refusals for Execute, which fails closed.
func TestExecuteStillRefusesWhenTheConfinedLoaderFails(t *testing.T) {
	for _, body := range []string{`kill -9 $$`, `exit 1`, `printf '%s' 'not json'`, `printf '%s' '{"refusal":"something else broke"}'`} {
		r := newLoadRig(t)
		r.loader(t, body)
		_, err := r.guard(t, t.Context())
		var refused *composeInputError
		if !errors.As(err, &refused) || refused.msg != refusalPrefix+composeLoadFailed {
			t.Fatalf("loader %q: err = %v, want the load-failed refusal", body, err)
		}
	}
}

// A loader that does refuse is still a refusal in recovery, which restores.
func TestRecoveryRestoresWhenTheConfinedLoaderRefuses(t *testing.T) {
	r, state := crashedUnderSandbox(t, `printf '%s' '{"refusal":"refusing compose input: env_file leaves the stack","undecided":false}'`)
	useRealRecoveryGuard(t)
	logs := captureWarnings(t)
	r.cm.RecoverComposeTxns()
	requireStackFile(t, r.stacks, "compose.yaml", "services: {}\n")
	requireRetired(t, state, logs, "refused by the compose input guard")
}

// mkfifoForTest makes a FIFO nothing writes to, which blocks a plain open.
func mkfifoForTest(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("FIFOs are not available: %v", err)
	}
}

// returnsWithin runs fn and fails the test if it hasn't returned in d. A FIFO
// it is stuck on is opened for writing afterwards so the goroutine ends.
func returnsWithin(t *testing.T, d time.Duration, fifo string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}
		t.Fatalf("the call was still blocked on %s after %s", fifo, d)
	}
}

// The project-name scan reads each selected compose file. One that is a FIFO
// by then must be refused at once, not waited on.
func TestProjectNameScanDoesNotBlockOnAFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "compose.yaml")
	mkfifoForTest(t, fifo)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	returnsWithin(t, 5*time.Second, fifo, func() {
		if _, err := declaresNameInFiles(dir, dir, []string{fifo}); err == nil {
			t.Error("a FIFO was read as a compose file")
		}
	})
	returnsWithin(t, 5*time.Second, fifo, func() {
		if _, err := readCappedFile(root, "compose.yaml", 10); err == nil {
			t.Error("a FIFO was read as a regular file")
		}
	})
}

// A load that can't be interrupted (compose-go blocked on a file) still ends
// at the recovery's deadline, as a pending journal.
func TestRecoveryGuardDeadlineHoldsWhenTheLoadIgnoresItsContext(t *testing.T) {
	_, stacks, state := crashAppliedCompose(t, guardNewCompose, false)
	release := make(chan struct{})
	origTimeout, origInputs := recoveryGuardTimeout, guardInputs
	recoveryGuardTimeout = 50 * time.Millisecond
	guardInputs = func(_ *ComposeManager, _ context.Context, _ ComposeRequest, _ []string, _ *os.File, _ composeNameFor) (*composePlan, error) {
		<-release
		return nil, nil
	}
	t.Cleanup(func() { close(release); recoveryGuardTimeout, guardInputs = origTimeout, origInputs })
	useRealRecoveryGuard(t)
	returnsWithin(t, 5*time.Second, "the guard", func() { recoverGuardStacks(stacks, state) })
	requireStackFile(t, stacks, "compose.yaml", guardNewCompose)
	if left := opDirs(t, state); len(left) != 1 {
		t.Fatalf("op dirs = %v, want the pending one kept", left)
	}
}
