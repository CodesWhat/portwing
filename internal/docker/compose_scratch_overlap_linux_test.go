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

// P3-6: a bind mount of STACKS_DIR at the temp dir has a different path and no
// link to follow, so only the backing directory gives it away. Skipped where
// the test can't mount.
func TestScratchOverlapSeesABindAlias(t *testing.T) {
	stacks := t.TempDir()
	alias := t.TempDir()
	if err := unix.Mount(stacks, alias, "", unix.MS_BIND, ""); err != nil {
		t.Skipf("bind mounts aren't permitted here: %v", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(alias, 0) })
	if _, err := os.Stat(filepath.Join(alias, ".")); err != nil {
		t.Fatal(err)
	}
	setTmpBase(t, alias)
	if err := scratchOverlapsStacks(stacks); !errors.Is(err, errScratchOverlap) {
		t.Fatalf("scratchOverlapsStacks = %v, want an overlap through the bind alias", err)
	}

	// The reverse: STACKS_DIR reached through a bind of a directory that holds
	// the scratch root.
	tmp := t.TempDir()
	stackAlias := filepath.Join(tmp, "stacks-alias")
	if err := os.Mkdir(stackAlias, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount(tmp, stackAlias, "", unix.MS_BIND, ""); err != nil {
		t.Skipf("bind mounts aren't permitted here: %v", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(stackAlias, 0) })
	setTmpBase(t, tmp)
	if err := scratchOverlapsStacks(stackAlias); !errors.Is(err, errScratchOverlap) {
		t.Fatalf("scratchOverlapsStacks(stacks = bind of the temp dir) = %v, want an overlap", err)
	}
}
