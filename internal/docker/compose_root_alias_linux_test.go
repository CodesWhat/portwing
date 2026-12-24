// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// COMPOSE-GUARD-FOLLOWUP: a bind mount of STACKS_DIR inside STACKS_DIR resolves
// to a path of its own, so the path comparison against the root misses it, and
// an operation through it would run on the root while holding no lock any other
// stack shares. Landlock can't close it: the kernel judges the directory, and
// this one is the stacks directory. Skipped where the test can't mount.
func TestStackThatIsABindMountOfTheStacksDirIsRefused(t *testing.T) {
	stacks := t.TempDir()
	mkStack(t, filepath.Join(stacks, "app"))
	self := filepath.Join(stacks, "self")
	if err := os.Mkdir(self, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount(stacks, self, "", unix.MS_BIND, ""); err != nil {
		t.Skipf("bind mounts aren't permitted here: %v", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(self, unix.MNT_DETACH) })

	cm := &ComposeManager{stacksDir: stacks}
	for _, dir := range []string{"self", "./self"} {
		if _, err := cm.validateRequest(ComposeRequest{Operation: "up", StackName: "s", StackDir: dir}); !errors.Is(err, errStackIsStacksDir) {
			t.Errorf("validateRequest(%q) = %v, want the stacks directory refused", dir, err)
		}
	}
	// A real stack beside it is untouched.
	if _, err := cm.validateRequest(ComposeRequest{Operation: "up", StackName: "s", StackDir: "app"}); err != nil {
		t.Errorf("validateRequest(app) = %v", err)
	}
}
