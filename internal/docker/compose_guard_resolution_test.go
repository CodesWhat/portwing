// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGuardDeclaresNameRefusesUnresolvedFiles(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	guard := composeGuard{projectDir: dir, root: dir, stack: root}

	for _, tc := range []struct{ name, path string }{
		{"outside stack", filepath.Join(filepath.Dir(dir), "compose.yaml")},
		{"missing inside stack", filepath.Join(dir, "missing.yaml")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			named, err := guard.declaresName([]string{tc.path})
			if named || err == nil || !strings.Contains(err.Error(), "could not be resolved to find the project name") {
				t.Fatalf("declaresName = %t, %v, want project name lookup refused", named, err)
			}
		})
	}
}

func TestGuardLstatRefusesProjectOutsideStacksRoot(t *testing.T) {
	base := t.TempDir()
	stacks, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stacks.Close() })

	project := t.TempDir()
	guard := composeGuard{
		projectDir:     project,
		root:           filepath.Join(base, "app"),
		stacksDir:      base,
		physicalStacks: base,
		stacks:         stacks,
	}
	if _, err := guard.lstat(project); !errors.Is(err, errOutsideComposeStack) {
		t.Fatalf("lstat = %v, want %v", err, errOutsideComposeStack)
	}
}

func TestConfinedGuardResolvesNestedIncludeProjectDirectory(t *testing.T) {
	cm, _, _ := guardFixture(t, "include:\n  - sub/entry.yaml\n", map[string]string{
		"sub/entry.yaml":  "include:\n  - path: nested.yaml\n    project_directory: ../work\n",
		"sub/nested.yaml": "services:\n  app:\n    image: x\n",
		"work/.keep":      "",
	})
	plan, err := cm.guardLoad(t.Context(), "app", "", cm.buildEnv(), nil, true, func(*composeGuard, []string) (string, error) {
		return "app", nil
	})
	if err != nil || plan == nil {
		t.Fatalf("guardLoad = %v, %v, want plan for in-stack project directory", plan, err)
	}
}
