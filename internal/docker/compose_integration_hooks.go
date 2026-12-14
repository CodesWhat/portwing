// SPDX-License-Identifier: MIT

//go:build integration

package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// This file exists only in builds with the integration tag, so a release binary
// has no way to reach these hooks. They let internal/integration prove the
// Landlock sandbox on a real kernel: the userspace guard is stepped aside so
// the kernel is what refuses a file outside the stack, and the launcher and
// Compose binary the manager runs are chosen by the test.

// DisableComposeGuardForTest makes Execute skip the input guard and let Compose
// discover its own files, as buildCommand does. The returned func restores the
// guard.
func DisableComposeGuardForTest() (restore func()) {
	old := guardInputs
	guardInputs = unguardedPlan
	return func() { guardInputs = old }
}

// UnpinnedGuardForTest makes the in-process guard read the stack by path, as it
// does where no descriptor path exists, instead of through the pinned stack
// directory (/proc/self/fd/N on Linux). A relative include that leaves the stack
// then resolves against the stack's real parent, so the agent opens the file
// before the guard refuses it: the control that shows the sandbox's own refusal
// is the kernel's. The returned func restores the default.
func UnpinnedGuardForTest() (restore func()) {
	old := guardInputs
	guardInputs = func(cm *ComposeManager, ctx context.Context, req ComposeRequest, env []string, _ *os.File, nameFor func([]string) (string, error)) (*composePlan, error) {
		return cm.guardComposeInputs(ctx, req, env, nameFor)
	}
	return func() { guardInputs = old }
}

// unguardedPlan is the plan Compose gets when the guard is off: the project
// directory and the project name, with file discovery left to Compose.
func unguardedPlan(cm *ComposeManager, ctx context.Context, req ComposeRequest, _ []string, _ *os.File, _ func([]string) (string, error)) (*composePlan, error) {
	stackDir := effectiveStackDir(req)
	projectDir, err := cm.resolvePath(stackDir, ".")
	if err != nil {
		return nil, err
	}
	name, err := cm.projectNameFor(ctx, stackDir, projectDir)
	if err != nil {
		return nil, err
	}
	return &composePlan{projectDir: projectDir, projectName: name}, nil
}

// SetComposeSandboxExecutableForTest makes the sandbox launch Compose through
// the binary at path, which must handle `compose-exec` (a built portwing), in
// place of the running test binary. The returned func restores the default.
func SetComposeSandboxExecutableForTest(path string) (restore func()) {
	old := sandboxExecutable
	sandboxExecutable = func() (string, error) { return path, nil }
	return func() { sandboxExecutable = old }
}

// NewComposeManagerForTest builds a manager that runs the program at composeBin
// as a standalone Compose, in place of the host's Compose.
func NewComposeManagerForTest(stacksDir, apiVersion, dockerSocket, composeBin string) *ComposeManager {
	return &ComposeManager{
		stacksDir:    stacksDir,
		apiVersion:   apiVersion,
		dockerSocket: dockerSocket,
		composeBin:   composeBin,
	}
}

// InterruptComposeUpdateForTest applies files to the stack through the update
// transaction and abandons it there, the way a process that died after the last
// rename and before the commit marker does: every file is at the applied
// revision and the journal still reads applying. cm needs a transaction
// directory (WithTxnDir) and must not have the stack's lock held.
func InterruptComposeUpdateForTest(cm *ComposeManager, stack string, files map[string]string) error {
	var txn stackTxn
	err := cm.writeStackFilesTxn(ComposeRequest{StackName: stack, Files: files}, &txn)
	if txn.stack != nil {
		_ = txn.stack.Close()
	}
	if txn.pin != nil {
		_ = txn.pin.Close()
	}
	if txn.lock != nil {
		_ = txn.lock.Close()
	}
	if txn.root != nil {
		_ = txn.root.Close()
	}
	return err
}

// ComposeTxnJournalStateForTest is the state of the one operation directory's
// journal under stateDir, or "" when recovery left none.
func ComposeTxnJournalStateForTest(stateDir string) (string, error) {
	base := filepath.Join(stateDir, composeTxnDirName)
	entries, err := os.ReadDir(base)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "", nil
	}
	if len(entries) != 1 {
		return "", fmt.Errorf("%d operation directories under %s, want at most one", len(entries), base)
	}
	data, err := os.ReadFile(filepath.Join(base, entries[0].Name(), txnJournalName))
	if err != nil {
		return "", err
	}
	var j txnJournal
	if err := json.Unmarshal(data, &j); err != nil {
		return "", err
	}
	return j.State, nil
}
