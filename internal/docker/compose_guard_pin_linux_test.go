// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// swap parks the stack and puts a benign one at its path; restore undoes it.
func (r *pinRig) swap(t *testing.T) (restore func()) {
	t.Helper()
	parked := filepath.Join(r.stacks, "app.parked")
	benign := filepath.Join(r.stacks, "app.benign")
	return func() {
		_ = os.Rename(r.app, benign)
		_ = os.Rename(parked, r.app)
	}
}

// P3-5: the stack's pathname is swapped for a benign directory while the guard
// runs and restored before the launch. The guard reads through the pinned
// descriptor, so it validates the directory that is launched and refuses its
// env_file outside the stack. A guard that read by path would pass the benign
// directory, and the restored one would run unvalidated.
func TestGuardReadsThePinnedDirectoryWhenThePathIsSwappedAndRestored(t *testing.T) {
	r := newPinRig(t)
	restore := r.swap(t)
	guardLoadHook = func() { r.doSwap(t) }
	oldGuard := guardInputs
	guardInputs = func(cm *ComposeManager, ctx context.Context, req ComposeRequest, env []string, stack *os.File, nameFor composeNameFor) (*composePlan, error) {
		plan, err := oldGuard(cm, ctx, req, env, stack, nameFor)
		restore() // before the launch's own recheck
		return plan, err
	}
	t.Cleanup(func() { guardLoadHook, guardInputs = nil, oldGuard })

	resp := r.up(t)
	if resp.Success || !strings.Contains(resp.Error, "env_file") || !strings.Contains(resp.Error, "outside the stack directory") {
		t.Fatalf("resp = %+v, want the original stack's env_file refused", resp)
	}
	if r.ran() {
		t.Fatal("Compose ran against a stack the guard never read")
	}
}

// The plan the pinned guard returns names the stack by its own path, not the
// descriptor path it read through, because Compose is run with it.
func TestPinnedGuardPlanNamesTheStackPath(t *testing.T) {
	stacks := t.TempDir()
	app := filepath.Join(stacks, "app")
	mkStack(t, app)
	mkfile(t, filepath.Join(app, ".env"), []byte("A=1\n"), 0o600)
	cm := &ComposeManager{stacksDir: stacks}
	stack, err := cm.pinStackDir(canonical(t, app))
	if err != nil {
		t.Fatal(err)
	}
	defer stack.Close()
	plan, err := cm.guardComposeInputsPinned(t.Context(), ComposeRequest{StackName: "app"}, nil, stack, func(*composeGuard, []string) (string, error) { return "app", nil })
	if err != nil {
		t.Fatal(err)
	}
	if plan.projectDir != app {
		t.Errorf("projectDir = %q, want %q", plan.projectDir, app)
	}
	for _, f := range append(append([]string{}, plan.files...), plan.envFiles...) {
		if !strings.HasPrefix(f, app+string(filepath.Separator)) {
			t.Errorf("plan path %q isn't under the stack path %q", f, app)
		}
	}
	if len(plan.files) != 1 || len(plan.envFiles) != 1 {
		t.Errorf("plan = %+v, want one compose file and the .env", plan)
	}
}

func canonical(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// inotifyOpens watches path for opens and reads and reports how many events it
// has seen when drained.
type inotifyOpens struct {
	t  *testing.T
	fd int
}

func watchOpens(t *testing.T, path string) *inotifyOpens {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Skipf("inotify is unavailable: %v", err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	if _, err := unix.InotifyAddWatch(fd, path, unix.IN_OPEN|unix.IN_ACCESS); err != nil {
		t.Skipf("can't watch %s: %v", path, err)
	}
	return &inotifyOpens{t: t, fd: fd}
}

// drain returns the number of events queued since the last drain.
func (w *inotifyOpens) drain() int {
	w.t.Helper()
	buf := make([]byte, 4096)
	n := 0
	for {
		got, err := unix.Read(w.fd, buf)
		if err != nil || got <= 0 {
			return n
		}
		for off := 0; off < got; {
			ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off])) //nolint:gosec // G103: inotify event ABI needs unsafe.Pointer
			n++
			off += unix.SizeofInotifyEvent + int(ev.Len)
		}
	}
}

// Ensure that the pinned guard leaves files outside its stack untouched.
func TestPinnedGuardNeverOpensAFileOutsideTheStack(t *testing.T) {
	stacks := t.TempDir()
	app := filepath.Join(stacks, "app")
	mkfile(t, filepath.Join(app, "compose.yaml"), []byte("include:\n  - ../outside.yaml\nservices: {}\n"), 0o600)
	outside := filepath.Join(stacks, "outside.yaml")
	mkfile(t, outside, []byte("services:\n  x:\n    image: x\n"), 0o600)
	cm := &ComposeManager{stacksDir: stacks}
	nameFor := func(*composeGuard, []string) (string, error) { return "app", nil }
	req := ComposeRequest{StackName: "app", Operation: "up"}
	watch := watchOpens(t, outside)

	stack, err := cm.pinStackDir(canonical(t, app))
	if err != nil {
		t.Fatal(err)
	}
	defer stack.Close()
	_, err = cm.guardComposeInputsPinned(t.Context(), req, nil, stack, nameFor)
	var refused *composeInputError
	if !errors.As(err, &refused) {
		t.Fatalf("pinned guard = %v, want a refusal", err)
	}
	if n := watch.drain(); n != 0 {
		t.Fatalf("the pinned guard opened or read the outside file (%d events)", n)
	}
}

func TestPinnedGuardAcceptsAbsoluteLinkUnderLexicalStackRoot(t *testing.T) {
	cm, app, _ := guardFixture(t, "services: {}\n", nil)
	alias := filepath.Join(filepath.Dir(cm.stacksDir), "stacks-alias")
	if err := os.Symlink(cm.stacksDir, alias); err != nil {
		t.Fatal(err)
	}
	cm.stacksDir = alias
	lexicalApp := filepath.Join(alias, "app")
	compose := filepath.Join(app, "compose.yaml")
	if err := os.Rename(compose, filepath.Join(app, "real.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(lexicalApp, "real.yaml"), compose); err != nil {
		t.Fatal(err)
	}
	stack, err := cm.pinStackDir(canonical(t, app))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stack.Close() })
	plan, err := cm.guardComposeInputsPinned(t.Context(), guardReq(), cm.buildEnv(), stack, func(*composeGuard, []string) (string, error) {
		return "app", nil
	})
	if err != nil || plan == nil {
		t.Fatalf("absolute link got plan %v, error %v", plan, err)
	}
	if len(plan.files) != 1 || plan.files[0] != filepath.Join(lexicalApp, "compose.yaml") {
		t.Fatalf("plan files = %v, want compose.yaml under %s", plan.files, lexicalApp)
	}
}
