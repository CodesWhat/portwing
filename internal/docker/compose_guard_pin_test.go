// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pinRig is an in-process guard run (the sandbox isn't configured) over one
// stack whose compose file declares an env_file outside the stack: the guard
// refuses it when it reads that stack, and passes the benign stack that can be
// swapped in at the same path.
type pinRig struct {
	cm     *ComposeManager
	stacks string
	app    string
	rec    string
}

func newPinRig(t *testing.T) *pinRig {
	t.Helper()
	stacks := t.TempDir()
	rec := t.TempDir()
	app := filepath.Join(stacks, "app")
	mkfile(t, filepath.Join(app, "compose.yaml"), []byte("services:\n  web:\n    image: x\n    env_file: /etc/hostname\n"), 0o600)
	script := "#!/bin/sh\nprintf 'ran' > '" + rec + "/ran'\n"
	bin := filepath.Join(rec, "compose.sh")
	mkfile(t, bin, []byte(script), 0o755)
	return &pinRig{cm: &ComposeManager{stacksDir: stacks, composeBin: bin}, stacks: stacks, app: app, rec: rec}
}

func (r *pinRig) ran() bool {
	_, err := os.Stat(filepath.Join(r.rec, "ran"))
	return err == nil
}

func (r *pinRig) doSwap(t *testing.T) {
	t.Helper()
	if err := os.Rename(r.app, filepath.Join(r.stacks, "app.parked")); err != nil {
		t.Fatal(err)
	}
	mkStack(t, r.app)
}

func (r *pinRig) up(t *testing.T) *ComposeResponse {
	t.Helper()
	resp, err := r.cm.Execute(context.Background(), ComposeRequest{StackName: "app", Operation: "up"})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// P3-5: a stack path swapped for another directory while the guard runs and
// left there is refused after the guard, on every OS: the path no longer
// reaches the directory that was pinned.
func TestGuardRefusesAStackPathSwappedDuringTheGuard(t *testing.T) {
	r := newPinRig(t)
	// The original is benign here so the guard passes whichever directory it
	// reads: only the pinned-directory recheck can refuse.
	if err := os.WriteFile(filepath.Join(r.app, "compose.yaml"), []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	guardLoadHook = func() { r.doSwap(t) }
	t.Cleanup(func() { guardLoadHook = nil })

	resp := r.up(t)
	if resp.Success || !strings.Contains(resp.Error, "stack directory changed") {
		t.Fatalf("resp = %+v, want a changed-directory refusal", resp)
	}
	if r.ran() {
		t.Fatal("Compose ran after the stack path was swapped")
	}
}

func TestRebaseMovesAPathBetweenRoots(t *testing.T) {
	for _, tc := range []struct{ p, from, to, want string }{
		{"/stacks/app/compose.yaml", "/stacks/app", "/proc/self/fd/9", "/proc/self/fd/9/compose.yaml"},
		{"/stacks/app", "/stacks/app", "/proc/self/fd/9", "/proc/self/fd/9"},
		{"/etc/hostname", "/stacks/app", "/proc/self/fd/9", "/etc/hostname"},
		{"/stacks/app-other/x", "/stacks/app", "/proc/self/fd/9", "/stacks/app-other/x"},
		{"rel/path", "/stacks/app", "/proc/self/fd/9", "rel/path"},
		{"/stacks/app/x", "", "/proc/self/fd/9", "/stacks/app/x"},
		{"", "/stacks/app", "/proc/self/fd/9", ""},
		{"/stacks/app/x", "/stacks/app", "/stacks/app", "/stacks/app/x"},
	} {
		if got := rebase(tc.p, tc.from, tc.to); got != tc.want {
			t.Errorf("rebase(%q, %q, %q) = %q, want %q", tc.p, tc.from, tc.to, got, tc.want)
		}
	}
}
