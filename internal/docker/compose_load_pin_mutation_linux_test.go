// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"os"
	"path/filepath"
	"testing"
)

// The loader's plan is checked against the pinned directory, not against
// whatever sits at the stack's path afterwards. Here a different directory is
// put there, whose compose.yaml links outside it.
func TestValidateLoadPlanReadsThePinnedDirectory(t *testing.T) {
	stacks := canonical(t, t.TempDir())
	app := filepath.Join(stacks, "app")
	mkStack(t, app)
	pinned, err := (&ComposeManager{stacksDir: stacks}).pinStackDir(app)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pinned.Close() })
	if pinnedLoadDir(pinned) == "" {
		t.Skip("procfs doesn't name the pinned directory here")
	}
	if err := os.Rename(app, app+".parked"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(app, 0o750); err != nil {
		t.Fatal(err)
	}
	compose := filepath.Join(app, "compose.yaml")
	if err := os.Symlink("/etc/hostname", compose); err != nil {
		t.Fatal(err)
	}
	p := &ComposeLoadPlan{ProjectDir: app, Files: []string{compose}}
	if _, err := validateLoadPlan(p, app, app, "app", false, pinned); err != nil {
		t.Fatalf("validateLoadPlan = %v, want the pinned directory's file accepted", err)
	}
}
