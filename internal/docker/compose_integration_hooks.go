// SPDX-License-Identifier: MIT

//go:build integration

package docker

import (
	"context"
	"os"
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
