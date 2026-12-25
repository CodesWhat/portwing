// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// recoveryGuardTimeout bounds the compose input guard a recovery runs before it
// keeps an interrupted update's files. A load that doesn't finish leaves the
// journal pending, to be retried before the stack's next operation.
var recoveryGuardTimeout = 30 * time.Second

// recoveryLoadExpiry is how long a load a guard call abandoned at its deadline
// keeps its stack from starting another. A load blocked for good (a FIFO
// opened for reading, say) would otherwise hold the stack's guard for the
// agent's life: after the expiry a retry may start a new one, at most one extra
// goroutine per expiry. A variable so tests can shorten it.
var recoveryLoadExpiry = 10 * time.Minute

// recoveryLoad is a stack's entry in the manager's recoveryLoads: when its load
// started. The load clears the entry only if it still owns it.
type recoveryLoad struct{ started time.Time }

// errLoaderNotReaped is what a guard call reports when the confined loader was
// still unreaped a grace after it was killed. It is not a refusal: the journal
// stays pending, and a later attempt decides.
var errLoaderNotReaped = errors.New("the confined compose loader is still running after it was killed, it is being reaped in the background")

// recoveryGuard is the check recovery makes before it rolls an interrupted
// update forward. It is a variable so tests can stub the guard, which loads
// the compose project, for the many recovery tests that only care about files.
var recoveryGuard = (*ComposeManager).guardInterrupted

// guardInterrupted runs the compose input guard Execute runs, over the stack
// as it is now. Execute installs a request's files and only then runs the
// guard, so a journal left applying with every file at its applied revision
// can be an update the guard refused whose rolling_back marker never reached
// the disk. The journal records no request inputs, but the guard's inputs are
// the stack's own files, its .env.drydock and the process environment, so the
// stack is loaded the way a plain operation on it would be: the default
// compose file selection, the stack's env file, no files of a request.
//
// nil means the guard accepts the stack. A *composeInputError is a refusal.
// Any other error says nothing about the files and leaves the decision for
// another attempt: a loader that failed instead of refusing (the confined
// child was killed, exited non-zero or ran out of memory, which Execute
// reports as a refusal because it fails closed), a final refusal (see
// composeInputError), a stack path that no longer reaches pin, the Docker
// lookup of the project name, a timeout, and a sandbox
// COMPOSE_SANDBOX=required can't provide, where Execute refuses and recovery
// must not load the project without the confinement the operator asked for.
func (cm *ComposeManager) guardInterrupted(own string, pin *os.File) error {
	if err := cm.checkSandbox(); err != nil {
		return errors.New("the compose input guard could not decide: " + err.Error())
	}
	// A load the last attempt abandoned at its deadline is still running, so
	// starting another would pile up one blocked goroutine per retry. The
	// journal stays pending until it returns.
	errRunning := errors.New("the compose input guard could not decide: an earlier check of this stack is still running")
	if cm.recoveryLoadRunning(own) {
		return errRunning
	}
	ctx, cancel := context.WithTimeout(context.Background(), recoveryGuardTimeout)
	defer cancel()
	req := ComposeRequest{StackName: own, StackDir: own, Operation: "ps"}

	var closeOp func()
	defer func() {
		if closeOp != nil {
			closeOp()
		}
	}()
	env := cm.buildEnv()
	if !cm.allowSSHAgent {
		env = withoutSSHAgent(env)
	}
	if cm.sandbox.info.Active {
		op, err := newComposeOp(cm.stacksDir)
		if err != nil {
			return err
		}
		// The scratch directory is the confined child's until it is reaped. It
		// goes when this returns, unless the reap is handed to the background.
		closeOp = op.Close
		env = op.env(env, cm.allowSSHAgent)
	}
	projectDir, err := cm.resolveStackRoot(own)
	if err != nil {
		return err
	}
	// pin is the directory rollbackInterrupted opened. As in Execute, the path
	// the load reads must still reach it, both before the load and after it.
	recheck := func() error {
		if pin == nil {
			return nil
		}
		if err := pinnedDirIs(pin, projectDir); err != nil {
			// Not wrapped: it is no judgement on the stack's files.
			return errors.New("the compose input guard could not decide: " + err.Error())
		}
		return nil
	}
	if err := recheck(); err != nil {
		return err
	}
	nameFor := func(guard *composeGuard, files []string) (string, error) {
		declared, err := guard.declaresName(files)
		if err != nil {
			return "", err
		}
		return cm.projectNameGiven(ctx, own, guard.real, declared)
	}
	// The in-process loader (no sandbox) reads files through compose-go, which
	// can't be interrupted: a FIFO swapped in for a compose file after the guard
	// checked its type would hold the read, and with it the stack's locks, past
	// the deadline. The load runs in its own goroutine so the deadline holds; one
	// that never returns is abandoned, its result is dropped, and the stack's
	// entry in recoveryLoads stays until it does or expires (see
	// recoveryLoadExpiry), so a retry waits instead of starting another.
	//
	// A confined load is a child process the deadline kills (SIGTERM, then
	// SIGKILL for its group) and reaps. It is waited for before returning,
	// because the scratch directory the deferred Close removes is the child's
	// to use until then.
	entry := &recoveryLoad{started: time.Now()}
	for {
		held, loaded := cm.recoveryLoads.LoadOrStore(own, entry)
		if !loaded {
			break
		}
		if h, ok := held.(*recoveryLoad); ok && time.Since(h.started) < recoveryLoadExpiry {
			return errRunning
		}
		// An expired entry is replaced; losing the race to another retry means
		// that one's load is the running one.
		if cm.recoveryLoads.CompareAndSwap(own, held, entry) {
			break
		}
	}
	type outcome struct {
		plan *composePlan
		err  error
	}
	done := make(chan outcome, 1)
	load := guardInputs
	go func() {
		plan, err := load(cm, ctx, req, env, pin, nameFor)
		cm.recoveryLoads.CompareAndDelete(own, entry)
		done <- outcome{plan, err}
	}()
	var plan *composePlan
	select {
	case res := <-done:
		plan, err = res.plan, res.err
	case <-ctx.Done():
		err = ctx.Err()
		if cm.sandbox.info.Active {
			// The child gets SIGTERM at the deadline and SIGKILL a grace later,
			// so a wait of two graces is the kill plus one. A child still not
			// reaped by then (uninterruptible I/O) is left to a goroutine that
			// removes the scratch directory once it is.
			wait := time.NewTimer(2 * composeStopGrace)
			select {
			case <-done:
				wait.Stop()
			case <-wait.C:
				if closeOp != nil {
					cleanup := closeOp
					closeOp = nil
					go func() {
						<-done
						cleanup()
					}()
				}
				err = errLoaderNotReaped
			}
		}
	}
	if rerr := recheck(); rerr != nil {
		return rerr
	}
	if err != nil {
		var refused *composeInputError
		var failed *composeLoaderError
		if errors.As(err, &failed) {
			return errors.New("the compose input guard could not decide: the compose loader failed: " + failed.cause.Error())
		}
		if !errors.As(err, &refused) {
			return fmt.Errorf("the compose input guard could not decide: %w", err)
		}
		if refused.final {
			// A final refusal is about the sandbox, the executables or the stack
			// directory, not what its files say. Not wrapped, so recovery doesn't
			// restore on it.
			return errors.New("the compose input guard could not decide: " + err.Error())
		}
		if refused.unread != nil {
			// Not wrapped either: a read that failed says nothing about the
			// files.
			return errors.New("the compose input guard could not decide: " + err.Error() + ": " + refused.unread.Error())
		}
		return err
	}
	if plan != nil && plan.unread != nil {
		return errors.New("the compose input guard could not decide: " + plan.unread.Error())
	}
	return nil
}

// recoveryLoadRunning reports whether a load abandoned by an earlier guard call
// of the stack is still running and not expired.
func (cm *ComposeManager) recoveryLoadRunning(own string) bool {
	held, ok := cm.recoveryLoads.Load(own)
	if !ok {
		return false
	}
	h, isLoad := held.(*recoveryLoad)
	return !isLoad || time.Since(h.started) < recoveryLoadExpiry
}
