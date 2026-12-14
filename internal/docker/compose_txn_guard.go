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
// Any other error (a loader failure, the Docker lookup of the project name, a
// timeout) says nothing about the files and leaves the decision for another
// attempt.
func (cm *ComposeManager) guardInterrupted(own string, pin *os.File) error {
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
	_, err = guardInputs(cm, ctx, req, env, pin, nameFor)
	if err != nil {
		var refused *composeInputError
		if !errors.As(err, &refused) {
			return fmt.Errorf("the compose input guard could not decide: %w", err)
		}
		return err
	}
	return nil
}
