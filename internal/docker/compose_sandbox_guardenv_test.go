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
	guardInputs = func(cm *ComposeManager, ctx context.Context, req ComposeRequest, env []string, nameFor func(string, []string) (string, error)) (*composePlan, error) {
		guardEnv = slices.Clone(env)
		return orig(cm, ctx, req, env, nameFor)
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

func TestPinValidatedStackRefusesInvalidOrChangedPath(t *testing.T) {
	r := newSandboxRig(t)
	key := stackKey(t, r.stacks, "app")
	mkStack(t, filepath.Join(r.stacks, "other"))
	for _, tc := range []struct{ dir, want string }{
		{"../outside", "escapes stacks directory"},
		{"other", "stack directory changed"},
	} {
		stack, err := r.cm.pinValidatedStack(tc.dir, key)
		if stack != nil {
			_ = stack.Close()
			t.Fatalf("pinned %q using the key for app", tc.dir)
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("pin %q: got %v, want %q", tc.dir, err, tc.want)
		}
	}
}

func TestExecuteSandboxScratchFailure(t *testing.T) {
	r := newSandboxRig(t)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")
	orig := composeScratchMkdirTemp
	t.Cleanup(func() { composeScratchMkdirTemp = orig })
	composeScratchMkdirTemp = func(string, string) (string, error) { return "", os.ErrPermission }
	if resp := r.up(t); resp.Success || !strings.Contains(resp.Error, "creating compose scratch dir") {
		t.Fatalf("expected scratch creation failure, got %+v", resp)
	}
	if _, ran := r.read(t, "self-args"); ran {
		t.Error("launcher ran without scratch space")
	}
}
