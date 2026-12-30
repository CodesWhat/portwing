// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func mutationTestRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

// A guard that reads by path opens the stack through the stacks directory, so a
// stack that links out of it is refused.
func TestGuardByPathRefusesAStackLinkedOutOfTheStacksDir(t *testing.T) {
	cm, stack, outside := guardFixture(t, "services: {}\n", nil)
	mkStack(t, filepath.Join(outside, "app"))
	if err := os.RemoveAll(stack); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "app"), stack); err != nil {
		t.Fatal(err)
	}
	if _, err := runGuard(t, cm, guardReq(), "app"); err == nil || !strings.Contains(err.Error(), "outside the stacks directory") {
		t.Fatalf("guard = %v, want the linked stack refused", err)
	}
}

// Forty links resolve, one more is refused.
func TestGuardResolveFollowsFortyLinksAndNoMore(t *testing.T) {
	dir := t.TempDir()
	mkfile(t, filepath.Join(dir, "l0"), []byte("x"), 0o600)
	for i := 1; i <= 41; i++ {
		if err := os.Symlink("l"+strconv.Itoa(i-1), filepath.Join(dir, "l"+strconv.Itoa(i))); err != nil {
			t.Fatal(err)
		}
	}
	g := &composeGuard{projectDir: dir, root: dir, stack: mutationTestRoot(t, dir)}
	links := 0
	if got, err := g.resolve(".", "l40", false, &links); err != nil || got != "l0" {
		t.Fatalf("resolve through 40 links = %q, %v, want l0", got, err)
	}
	links = 0
	if _, err := g.resolve(".", "l41", false, &links); !errors.Is(err, errOutsideComposeStack) {
		t.Fatalf("resolve through 41 links = %v, want it refused", err)
	}
}

// Read by path, a stack directory that is itself a link is reported as a link.
func TestGuardLstatOfALinkedStackDirectoryReportsTheLink(t *testing.T) {
	stacks, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(stacks, "real")
	mkStack(t, target)
	stack := filepath.Join(stacks, "app")
	if err := os.Symlink("real", stack); err != nil {
		t.Fatal(err)
	}
	g := &composeGuard{
		projectDir: stack, real: stack, root: target, stack: mutationTestRoot(t, target),
		stacksDir: stacks, physicalStacks: stacks, stacks: mutationTestRoot(t, stacks),
	}
	info, err := g.lstat(stack)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("lstat of the linked stack = %v, %v, want the link", info, err)
	}
}

// A guard that reads through another spelling of the stack, as a pinned
// descriptor path is, tries a reference that climbs out against the stack's own
// path. It's allowed when nothing is there and refused when something is.
func TestGuardOpenedFilesRebaseAClimbingReferenceOnTheStackPath(t *testing.T) {
	stacks, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stack := filepath.Join(stacks, "app")
	mkStack(t, stack)
	mkfile(t, filepath.Join(stacks, "present.yaml"), []byte("services: {}\n"), 0o600)
	// Stands in for /proc/self/fd/N. Nothing is read through it here.
	pinned := filepath.Join(t.TempDir(), "fd", "9")
	g := &composeGuard{
		projectDir: pinned, real: stack, root: stack, stack: mutationTestRoot(t, stack),
		stacksDir: stacks, physicalStacks: stacks, stacks: mutationTestRoot(t, stacks),
	}
	g.refs = []guardRef{{kind: refExtendsFile, value: "../missing.yaml"}}
	if err := g.checkOpenedFiles(); err != nil {
		t.Fatalf("a climbing reference to nothing = %v, want it allowed", err)
	}
	g.refs = []guardRef{{kind: refExtendsFile, value: "../present.yaml"}}
	if err := g.checkOpenedFiles(); err == nil || !strings.Contains(err.Error(), "outside the stack directory") {
		t.Fatalf("a climbing reference to a file = %v, want it refused", err)
	}
}

// A stacks directory reached through a symlink is bounded by where it really
// is, so a reference spelled with the real path of the stack is accepted.
func TestGuardAcceptsTheRealPathOfAStackUnderALinkedStacksDir(t *testing.T) {
	cm, stack, _ := guardFixture(t, "services: {}\n", map[string]string{"web.env": "A=1\n"})
	physical, err := filepath.EvalSymlinks(stack)
	if err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(t.TempDir(), "stacks")
	if err := os.Symlink(cm.stacksDir, linked); err != nil {
		t.Fatal(err)
	}
	cm.stacksDir = linked
	compose := "services:\n  web:\n    image: x\n    env_file: " + filepath.Join(physical, "web.env") + "\n"
	mkfile(t, filepath.Join(physical, "compose.yaml"), []byte(compose), 0o600)
	if _, err := runGuard(t, cm, guardReq(), "app"); err != nil {
		t.Fatalf("guard = %v, want the stack's own file accepted by its real path", err)
	}
}
