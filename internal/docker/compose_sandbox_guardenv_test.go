// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The environment the guard loads the project with is the one the child runs
// with, so ${TMPDIR:-.} means the same thing to both.
func TestExecuteSandboxGuardAndChildShareOneEnvironment(t *testing.T) {
	r := newSandboxRig(t)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/agent.sock")

	var guardEnv []string
	orig := guardInputs
	guardInputs = func(cm *ComposeManager, ctx context.Context, req ComposeRequest, env []string, stack *os.File, nameFor func([]string) (string, error)) (*composePlan, error) {
		guardEnv = slices.Clone(env)
		return orig(cm, ctx, req, env, stack, nameFor)
	}
	t.Cleanup(func() { guardInputs = orig })

	if resp := r.up(t); !resp.Success {
		t.Fatalf("Execute failed: %s", resp.Error)
	}
	tmp, _ := r.read(t, "self-tmpdir")
	for _, want := range []string{"TMPDIR=" + tmp, "BUILDX_CONFIG=" + filepath.Join(tmp, "buildx"), "DOCKER_CONFIG=" + filepath.Join(tmp, "docker-config")} {
		if !slices.Contains(guardEnv, want) {
			t.Errorf("guard env lacks %q", want)
		}
	}
	for _, e := range guardEnv {
		if strings.HasPrefix(e, "SSH_AUTH_SOCK=") {
			t.Errorf("guard env has %q though the child gets none", e)
		}
	}
}
