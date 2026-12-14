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
// reports as a refusal because it fails closed), the Docker lookup of the
// project name, a timeout, and a sandbox COMPOSE_SANDBOX=required can't
// provide, where Execute refuses and recovery must not load the project
// without the confinement the operator asked for.
func (cm *ComposeManager) guardInterrupted(own string, pin *os.File) error {
	if err := cm.checkSandbox(); err != nil {
		return errors.New("the compose input guard could not decide: " + err.Error())
	}
	// A load the last attempt abandoned at its deadline is still running, so
	// starting another would pile up one blocked goroutine per retry. The
	// journal stays pending until it returns.
	errRunning := errors.New("the compose input guard could not decide: an earlier check of this stack is still running")
	if _, running := cm.recoveryLoads.Load(own); running {
		return errRunning
	}
	ctx, cancel := context.WithTimeout(context.Background(), recoveryGuardTimeout)
	defer cancel()
	req := ComposeRequest{StackName: own, StackDir: own, Operation: "ps"}

	env := cm.buildEnv()
	if !cm.allowSSHAgent {
		env = withoutSSHAgent(env)
	}
	if cm.sandbox.info.Active {
		op, err := newComposeOp(cm.stacksDir)
		if err != nil {
			return err
		}
		defer op.Close()
		env = op.env(env, cm.allowSSHAgent)
	}
	projectDir, err := cm.resolvePath(own, ".")
	if err != nil {
		return err
	}
	nameFor := func(files []string) (string, error) {
		return cm.projectNameForFiles(ctx, own, projectDir, files)
	}
	// The in-process loader (no sandbox) reads files through compose-go, which
	// can't be interrupted: a FIFO swapped in for a compose file after the guard
	// checked its type would hold the read, and with it the stack's locks, past
	// the deadline. The load runs in its own goroutine so the deadline holds; one
	// that never returns is abandoned, its result is dropped, and the stack's
	// entry in recoveryLoads stays until it does, so a retry waits instead of
	// starting another.
	//
	// A confined load is a child process the deadline kills (SIGTERM, then
	// SIGKILL for its group) and reaps. It is waited for before returning,
	// because the scratch directory the deferred Close removes is the child's
	// to use until then.
	if _, running := cm.recoveryLoads.LoadOrStore(own, struct{}{}); running {
		return errRunning
	}
	type outcome struct{ err error }
	done := make(chan outcome, 1)
	load := guardInputs
	go func() {
		_, err := load(cm, ctx, req, env, pin, nameFor)
		cm.recoveryLoads.Delete(own)
		done <- outcome{err}
	}()
	select {
	case res := <-done:
		err = res.err
	case <-ctx.Done():
		err = ctx.Err()
		if cm.sandbox.info.Active {
			<-done
		}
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
		return err
	}
	return nil
}
