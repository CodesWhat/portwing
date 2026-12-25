// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setTmpBase(t *testing.T, base string) {
	t.Helper()
	old := composeTmpBase
	composeTmpBase = func() string { return base }
	t.Cleanup(func() { composeTmpBase = old })
}

// P3-6: the overlap check sees a scratch root that reaches STACKS_DIR through
// a symlink alias.
func TestScratchOverlapSeesASymlinkAlias(t *testing.T) {
	stacks := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(stacks, alias); err != nil {
		t.Fatal(err)
	}
	setTmpBase(t, alias)
	if err := scratchOverlapsStacks(stacks); !errors.Is(err, errScratchOverlap) {
		t.Fatalf("scratchOverlapsStacks = %v, want an overlap", err)
	}
}

// P3-6: a component of the scratch root path that lies in STACKS_DIR is refused
// even when the root resolves elsewhere: a stack's upload can replace a link
// there.
func TestScratchOverlapRefusesAStackWritableComponent(t *testing.T) {
	stacks := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(stacks, "tmplink")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	setTmpBase(t, link)
	err := scratchOverlapsStacks(stacks)
	if !errors.Is(err, errScratchOverlap) || !strings.Contains(err.Error(), "which a stack can write") {
		t.Fatalf("scratchOverlapsStacks = %v, want the stack-writable component named", err)
	}

	setTmpBase(t, outside)
	if err := scratchOverlapsStacks(stacks); err != nil {
		t.Fatalf("an unrelated temp dir was refused: %v", err)
	}
}

func TestBackingDirsOverlap(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "a")
	b := filepath.Join(root, "b")
	child := filepath.Join(a, "child")
	for _, d := range []string{a, b, child} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	resolvedRoot := resolved(t, root)
	for _, tc := range []struct {
		name string
		x, y string
		want bool
	}{
		{"same directory", resolved(t, a), resolved(t, a), true},
		{"child under parent", resolved(t, child), resolved(t, a), true},
		{"parent over child", resolved(t, a), resolved(t, child), true},
		{"siblings", resolved(t, a), resolved(t, b), false},
		{"a missing path under the other", filepath.Join(resolvedRoot, "a", "missing", "deeper"), resolved(t, a), true},
		{"a missing path beside the other", filepath.Join(resolvedRoot, "missing"), resolved(t, a), false},
	} {
		got, err := backingDirsOverlap(tc.x, tc.y)
		if err != nil || got != tc.want {
			t.Errorf("%s: backingDirsOverlap = %v, %v, want %v", tc.name, got, err, tc.want)
		}
	}
}

// P3-6: a registry request's temp config goes under the verified scratch root
// in every mode, here with the sandbox never configured.
func TestRegistryConfigLivesUnderTheVerifiedScratchRoot(t *testing.T) {
	f := newDockerTrustFixture(t)
	appStack(t, f)
	base := useTmpBase(t)
	cm := f.manager(t)
	resp, err := cm.Execute(t.Context(), ComposeRequest{
		StackName: "app", Operation: "up",
		RegistryAuth: &RegistryAuth{Server: "reg.example.com", Username: "alice", Password: "pw"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Success {
		t.Fatalf("resp = %+v", resp)
	}
	b, err := os.ReadFile(filepath.Join(f.rec, "config"))
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, composeScratchDir) + string(filepath.Separator)
	if !strings.HasPrefix(string(b), root) {
		t.Fatalf("request DOCKER_CONFIG = %q, want a dir under %s", b, root)
	}
	if entries, _ := os.ReadDir(filepath.Join(base, composeScratchDir)); len(entries) != 0 {
		t.Errorf("request config left behind: %v", entries)
	}
}

// P3-6: with the scratch root inside STACKS_DIR a registry request is refused
// before docker starts, whether or not the sandbox is on.
func TestRegistryRequestRefusedWhenScratchOverlapsStacks(t *testing.T) {
	f := newDockerTrustFixture(t)
	appStack(t, f)
	setTmpBase(t, filepath.Join(f.stacks, "tmp"))
	cm := f.manager(t)
	resp, err := cm.Execute(t.Context(), ComposeRequest{
		StackName: "app", Operation: "up",
		RegistryAuth: &RegistryAuth{Server: "reg.example.com", Username: "alice", Password: "pw"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || !strings.Contains(resp.Error, "overlap") {
		t.Fatalf("resp = %+v, want an overlap refusal", resp)
	}
	if got := f.calls(t); got != "" {
		t.Fatalf("docker ran: %q", got)
	}
	if _, err := os.Lstat(filepath.Join(f.stacks, "tmp")); !os.IsNotExist(err) {
		t.Errorf("a scratch dir was created inside STACKS_DIR: %v", err)
	}
}

func TestScratchBackingCheckRefusesAliasAndStatError(t *testing.T) {
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	if err := scratchBackingCheck(alias, root); !errors.Is(err, errScratchOverlap) {
		t.Errorf("scratchBackingCheck with an alias = %v, want an overlap", err)
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := scratchBackingCheck(filepath.Join(file, "child"), root); err == nil || !strings.Contains(err.Error(), "checking the Compose scratch root") {
		t.Errorf("scratchBackingCheck through a regular file = %v, want a wrapped stat error", err)
	}
}

type noDirectoryIdentity struct{ os.FileInfo }

func (noDirectoryIdentity) Sys() any { return nil }

func TestExistingChainRejectsMissingIdentity(t *testing.T) {
	dir := t.TempDir()
	_, _, err := existingChainWithStat(dir, func(path string) (os.FileInfo, error) {
		info, err := os.Stat(path)
		return noDirectoryIdentity{info}, err
	})
	if err == nil || !strings.Contains(err.Error(), "no device and inode") {
		t.Errorf("existingChain with foreign metadata = %v, want an identity error", err)
	}
}
