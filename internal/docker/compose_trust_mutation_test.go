// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// symlinkedStacksCwd makes the working directory hold a "stacks" symlink to a
// real "data" directory, so the relative stacks dir "stacks" has three
// spellings: as written, absolute through the link, and fully resolved.
func symlinkedStacksCwd(t *testing.T) (cwd string) {
	t.Helper()
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(cwd, "data"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(cwd, "data"), filepath.Join(cwd, "stacks")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	if wd, err := os.Getwd(); err != nil || wd != cwd {
		t.Skipf("the working directory is %q, not %q: %v", wd, cwd, err)
	}
	return cwd
}

func TestStacksRootsIncludeTheAbsoluteAndResolvedSpellings(t *testing.T) {
	cwd := symlinkedStacksCwd(t)
	cm := &ComposeManager{stacksDir: "stacks"}
	for name, path := range map[string]string{
		"absolute": filepath.Join(cwd, "stacks", "x"),
		"resolved": filepath.Join(cwd, "data", "x"),
	} {
		if !underStacksRoots("stacks", path) {
			t.Errorf("underStacksRoots: %s path %s was not inside the relative stacks dir", name, path)
		}
		if !cm.underStacksDir(path) {
			t.Errorf("underStacksDir: %s path %s was not inside the relative stacks dir", name, path)
		}
	}
	if underStacksRoots("stacks", filepath.Join(cwd, "elsewhere")) {
		t.Error("a path beside the stacks dir counted as inside it")
	}
}

func TestStackControlledMakesARelativePathAbsolute(t *testing.T) {
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(cwd, "stacks"), 0o750); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	cm := &ComposeManager{stacksDir: filepath.Join(cwd, "stacks")}
	if !cm.stackControlled(filepath.Join("stacks", "x")) {
		t.Fatal("a relative path into the stacks dir was not stack-controlled")
	}
	if cm.stackControlled("other") {
		t.Fatal("a relative path outside the stacks dir was stack-controlled")
	}
}

// A chain of exactly maxTrustLinkHops links is followed, one more is refused.
func TestStackTouchedChainHopLimit(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stacks := filepath.Join(base, "stacks")
	if err := os.Mkdir(stacks, 0o750); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	chain := func(dir string, n int) string {
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		for i := range n {
			to := target
			if i < n-1 {
				to = filepath.Join(dir, fmt.Sprintf("l%d", i+1))
			}
			if err := os.Symlink(to, filepath.Join(dir, fmt.Sprintf("l%d", i))); err != nil {
				t.Fatal(err)
			}
		}
		return filepath.Join(dir, "l0")
	}
	if got := stackTouchedChain(stacks, chain(filepath.Join(base, "at"), maxTrustLinkHops)); got != "" {
		t.Fatalf("a chain of %d links was refused at %s", maxTrustLinkHops, got)
	}
	if got := stackTouchedChain(stacks, chain(filepath.Join(base, "over"), maxTrustLinkHops+1)); got == "" {
		t.Fatalf("a chain of %d links was followed to the end", maxTrustLinkHops+1)
	}
}

// refreshDocker resolves PATH each time, so the pin follows a trusted docker
// that PATH now names even though the old file is unchanged.
func TestRefreshDockerFollowsPATHToAnotherTrustedDocker(t *testing.T) {
	f := newDockerTrustFixture(t)
	cm := f.manager(t)
	pinned := cm.trust.docker

	other := newDockerTrustFixture(t)
	t.Setenv("PATH", other.bin)
	_, want, err := resolveDockerCLI()
	if err != nil {
		t.Fatal(err)
	}
	if want == pinned {
		t.Fatal("both fixtures name the same docker")
	}
	got, err := cm.refreshDocker()
	if err != nil {
		t.Fatal(err)
	}
	if got != want || cm.trust.docker != want {
		t.Fatalf("refreshDocker = %+v with pin %+v, want both to be %+v", got, cm.trust.docker, want)
	}
}

// A re-pin is logged only when the pin really moves.
func TestRefreshDockerLogsARepinOnlyWhenThePinMoves(t *testing.T) {
	const marker = "docker CLI changed; re-pinned"

	t.Run("a replaced file", func(t *testing.T) {
		f := newDockerTrustFixture(t)
		cm := f.manager(t)
		f.writeDocker(t, "replaced")
		buf := captureSlog(t)
		if _, err := cm.refreshDocker(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(buf.String(), marker) {
			t.Fatalf("log = %q, want the re-pin logged", buf.String())
		}
	})

	t.Run("a pin that had failed, resolving to the same file", func(t *testing.T) {
		f := newDockerTrustFixture(t)
		cm := f.manager(t)
		cm.trust.dockerErr = context.DeadlineExceeded
		buf := captureSlog(t)
		id, err := cm.refreshDocker()
		if err != nil {
			t.Fatal(err)
		}
		if id != cm.trust.docker || cm.trust.dockerErr != nil {
			t.Fatalf("pin = %+v, %v", cm.trust.docker, cm.trust.dockerErr)
		}
		if !strings.Contains(buf.String(), marker) {
			t.Fatalf("log = %q, want the recovery from a failed pin logged", buf.String())
		}
	})

	t.Run("an unchanged file", func(t *testing.T) {
		f := newDockerTrustFixture(t)
		cm := f.manager(t)
		buf := captureSlog(t)
		if _, err := cm.refreshDocker(); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(buf.String(), marker) {
			t.Fatalf("log = %q, want no re-pin for an unchanged docker", buf.String())
		}
	})
}
