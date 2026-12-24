// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/sandbox"
)

// vanishedCwd moves the process into a directory and removes it, so anything
// made absolute against the working directory fails. It skips where the
// platform still reports a working directory.
func vanishedCwd(t *testing.T) {
	t.Helper()
	gone := t.TempDir()
	t.Chdir(gone)
	if err := os.Remove(gone); err != nil {
		t.Skipf("can't remove the working directory: %v", err)
	}
	if _, err := os.Getwd(); err == nil {
		t.Skip("this platform still resolves a removed working directory")
	}
}

func TestDockerConfigDirNeedsAWorkingDirectoryForARelativeValue(t *testing.T) {
	vanishedCwd(t)
	t.Setenv("DOCKER_CONFIG", "relative-config")
	if _, err := trustedDockerConfigDir(); err == nil || !strings.Contains(err.Error(), "can't be made absolute") {
		t.Fatalf("err = %v, want the absolute-path failure", err)
	}
	if got := operatorDockerConfigDir(); got != "" {
		t.Fatalf("operatorDockerConfigDir = %q, want none", got)
	}
}

func TestResolveDockerCLIRefusals(t *testing.T) {
	t.Run("a relative PATH entry", func(t *testing.T) {
		work := t.TempDir()
		mkfile(t, filepath.Join(work, "rel", "docker"), []byte("#!/bin/sh\n"), 0o755)
		t.Chdir(work)
		t.Setenv("PATH", "rel")
		if _, _, err := resolveDockerCLI(); err == nil || !strings.Contains(err.Error(), "relative PATH entry") {
			t.Fatalf("err = %v, want the relative PATH refusal", err)
		}
	})
	t.Run("a relative PATH entry with execerrdot disabled", func(t *testing.T) {
		work := t.TempDir()
		mkfile(t, filepath.Join(work, "rel", "docker"), []byte("#!/bin/sh\n"), 0o755)
		t.Chdir(work)
		t.Setenv("PATH", "rel")
		t.Setenv("GODEBUG", "execerrdot=0")
		if _, _, err := resolveDockerCLI(); err == nil || !strings.Contains(err.Error(), "relative PATH entry") {
			t.Fatalf("err = %v, want the relative PATH refusal", err)
		}
	})
	t.Run("a docker whose path disappears during resolution", func(t *testing.T) {
		f := newDockerTrustFixture(t)
		replaceScratchCall(t, &resolveDockerSymlinks, func(string) (string, error) {
			return "", os.ErrNotExist
		})
		t.Setenv("PATH", f.bin)
		if _, _, err := resolveDockerCLI(); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "can't be resolved") {
			t.Fatalf("err = %v, want the path resolution failure", err)
		}
	})
	t.Run("a docker that can't be opened", func(t *testing.T) {
		skipIfRoot(t)
		bin := t.TempDir()
		mkfile(t, filepath.Join(bin, "docker"), []byte("#!/bin/sh\n"), 0o111)
		t.Setenv("PATH", bin)
		if _, _, err := resolveDockerCLI(); err == nil || !strings.Contains(err.Error(), "the docker CLI") {
			t.Fatalf("err = %v, want the open failure", err)
		}
	})
}

func TestDockerPathProblem(t *testing.T) {
	f := newDockerTrustFixture(t)
	cm := f.manager(t)
	inside := filepath.Join(f.stacks, "docker")
	mkfile(t, inside, nil, 0o755)
	outside := filepath.Join(f.bin, "docker")

	if got := cm.dockerPathProblem("docker", composeBinaryID{path: outside}); !strings.Contains(got, "not an absolute path") {
		t.Errorf("a relative written path: %q", got)
	}
	if got := cm.dockerPathProblem(outside, composeBinaryID{path: "relative"}); !strings.Contains(got, "not an absolute path") {
		t.Errorf("a relative resolved path: %q", got)
	}
	if got := cm.dockerPathProblem(outside, composeBinaryID{path: inside}); !strings.Contains(got, "resolves under STACKS_DIR") {
		t.Errorf("a resolved path in STACKS_DIR: %q", got)
	}
	// A link outside STACKS_DIR that goes through one a stack can write, to a
	// file that is itself outside it.
	hop := filepath.Join(f.stacks, "hop")
	if err := os.Symlink(f.bin, hop); err != nil {
		t.Fatal(err)
	}
	front := filepath.Join(t.TempDir(), "front")
	if err := os.Symlink(hop, front); err != nil {
		t.Fatal(err)
	}
	written := filepath.Join(front, "docker")
	if got := cm.dockerPathProblem(written, composeBinaryID{path: outside}); got == "" {
		t.Errorf("a chain through STACKS_DIR was accepted")
	}
	if got := cm.dockerPathProblem(outside, composeBinaryID{path: outside}); got != "" {
		t.Errorf("a clean docker: %q", got)
	}
}

func TestDescribeIDOfNothing(t *testing.T) {
	if got := describeID(composeBinaryID{}); got != "none" {
		t.Fatalf("describeID = %q, want none", got)
	}
}

// A manager that never pinned docker has nothing to refresh, and a pin whose
// file is gone and can't be found again is an error, not a guess.
func TestRefreshDockerWithoutAPinOrAReplacement(t *testing.T) {
	zero, err := (&ComposeManager{}).refreshDocker()
	if err != nil || zero != (composeBinaryID{}) {
		t.Fatalf("refreshDocker = %+v, %v, want the zero identity", zero, err)
	}
	f := newDockerTrustFixture(t)
	cm := f.manager(t)
	f.writeDocker(t, "replaced")
	t.Setenv("PATH", t.TempDir())
	if _, err := cm.refreshDocker(); err == nil || !strings.Contains(err.Error(), "can't be found") {
		t.Fatalf("err = %v, want docker not found", err)
	}
}

func TestVerifyDockerIDOfAMissingFile(t *testing.T) {
	err := verifyDockerID(composeBinaryID{path: filepath.Join(t.TempDir(), "absent")})
	if err == nil || !strings.Contains(err.Error(), "can't be verified") {
		t.Fatalf("err = %v, want the verification failure", err)
	}
}

func TestDockerLaunchPathFailures(t *testing.T) {
	f := newDockerTrustFixture(t)
	cm := f.manager(t)
	f.writeDocker(t, "replaced")
	t.Setenv("PATH", t.TempDir())
	path, pinned, err := cm.dockerLaunchPath()
	if err == nil || !pinned || path != "" {
		t.Fatalf("dockerLaunchPath = %q, %v, %v, want a pinned failure", path, pinned, err)
	}
}

func TestDockerLaunchPathVerificationFailure(t *testing.T) {
	f := newDockerTrustFixture(t)
	cm := f.manager(t)
	replaceScratchCall(t, &openDockerForVerify, func(string) (*composeBinary, error) {
		return nil, os.ErrNotExist
	})
	path, pinned, err := cm.dockerLaunchPath()
	if path != "" || !pinned || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dockerLaunchPath = %q, %v, %v, want a pinned verification failure", path, pinned, err)
	}
}

func TestOpenTrustedDocker(t *testing.T) {
	t.Run("a pinned manager gets the refreshed pin", func(t *testing.T) {
		f := newDockerTrustFixture(t)
		cm := f.manager(t)
		bin, err := cm.openTrustedDocker(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = bin.file.Close() }()
		if bin.id != cm.trust.docker {
			t.Fatalf("id = %+v, want the pin %+v", bin.id, cm.trust.docker)
		}
	})
	t.Run("a replacement that can't be found is unavailable", func(t *testing.T) {
		f := newDockerTrustFixture(t)
		cm := f.manager(t)
		f.writeDocker(t, "replaced")
		t.Setenv("PATH", t.TempDir())
		if _, err := cm.openTrustedDocker(nil); !errors.Is(err, sandbox.ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})
	t.Run("a replacement linked into STACKS_DIR is a stack-controlled refusal", func(t *testing.T) {
		f := newDockerTrustFixture(t)
		cm := f.manager(t)
		f.linkDockerIntoStacks(t)
		if _, err := cm.openTrustedDocker(nil); !errors.Is(err, errStackControlled) || errors.Is(err, sandbox.ErrUnavailable) {
			t.Fatalf("err = %v, want errStackControlled alone", err)
		}
	})
	t.Run("the decided docker is gone", func(t *testing.T) {
		f := newDockerTrustFixture(t)
		cm := f.manager(t)
		want := composeBinaryID{path: filepath.Join(f.bin, "absent")}
		if _, err := cm.openTrustedDocker(&want); !errors.Is(err, sandbox.ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})
	t.Run("an unpinned manager", func(t *testing.T) {
		f := newDockerTrustFixture(t)
		cm := &ComposeManager{stacksDir: f.stacks}
		t.Run("no docker on PATH", func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			if _, err := cm.openTrustedDocker(nil); !errors.Is(err, sandbox.ErrUnavailable) {
				t.Fatalf("err = %v, want ErrUnavailable", err)
			}
		})
		t.Run("a docker that can't be opened", func(t *testing.T) {
			skipIfRoot(t)
			bin := t.TempDir()
			mkfile(t, filepath.Join(bin, "docker"), []byte("#!/bin/sh\n"), 0o111)
			t.Setenv("PATH", bin)
			if _, err := cm.openTrustedDocker(nil); !errors.Is(err, sandbox.ErrUnavailable) {
				t.Fatalf("err = %v, want ErrUnavailable", err)
			}
		})
	})
}

func TestStackTouchedChainEdges(t *testing.T) {
	stacks := t.TempDir()
	if got := stackTouchedChain("", "/x"); got != "" {
		t.Errorf("no stacks dir: %q", got)
	}
	if got := stackTouchedChain(stacks, ""); got != "" {
		t.Errorf("no path: %q", got)
	}
	if underStacksRoots("", "/x") {
		t.Error("an empty stacks dir contains something")
	}

	t.Run("a link target that steps up", func(t *testing.T) {
		base := t.TempDir()
		if err := os.MkdirAll(filepath.Join(base, "a", "b"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../b", filepath.Join(base, "a", "up")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(base, "b"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := stackTouchedChain(stacks, filepath.Join(base, "a", "up", "docker")); got != "" {
			t.Errorf("a clean chain = %q", got)
		}
		if got := stackTouchedChain(filepath.Join(base, "b"), filepath.Join(base, "a", "up", "docker")); got == "" {
			t.Error("a link whose relative target lands in the stacks dir was missed")
		}
	})
	t.Run("a component that can't be searched", func(t *testing.T) {
		skipIfRoot(t)
		base := t.TempDir()
		locked := filepath.Join(base, "locked")
		if err := os.Mkdir(locked, 0o755); err != nil {
			t.Fatal(err)
		}
		lockDir(t, locked, 0o000)
		if got := stackTouchedChain(stacks, filepath.Join(locked, "docker")); !strings.HasSuffix(got, filepath.Join("locked", "docker")) {
			t.Errorf("chain = %q, want it to stop at the unsearchable component", got)
		}
	})
	t.Run("the working directory disappears", func(t *testing.T) {
		vanishedCwd(t)
		if got := stackTouchedChain(stacks, "docker"); got != "docker" {
			t.Errorf("chain = %q, want the unresolved path", got)
		}
	})
	t.Run("a link disappears during the walk", func(t *testing.T) {
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(base, "docker")
		if err := os.Symlink(filepath.Join(base, "target"), link); err != nil {
			t.Fatal(err)
		}
		replaceScratchCall(t, &readDockerTrustLink, func(path string) (string, error) {
			if path == link {
				return "", os.ErrNotExist
			}
			return os.Readlink(path)
		})
		if got := stackTouchedChain(stacks, link); got != link {
			t.Errorf("chain = %q, want it to stop at %q", got, link)
		}
	})
	t.Run("a link loop", func(t *testing.T) {
		base := t.TempDir()
		loop := filepath.Join(base, "loop")
		if err := os.Symlink(loop, loop); err != nil {
			t.Fatal(err)
		}
		if got := stackTouchedChain(stacks, filepath.Join(loop, "docker")); got == "" {
			t.Error("a link loop was followed as if it led somewhere")
		}
	})
}

func TestStackControlledEmptyPath(t *testing.T) {
	cm := &ComposeManager{stacksDir: t.TempDir()}
	if cm.stackControlled("") {
		t.Fatal("an empty path is stack-controlled")
	}
}

// With no Docker config dir to resolve, a pinned manager refuses and an
// unpinned one has nothing to check.
func TestConfigTrustProblemWithoutAConfigDir(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", "")
	_ = os.Unsetenv("DOCKER_CONFIG")
	origHome, origUser := userHomeDir, currentUser
	userHomeDir = func() (string, error) { return "relative/home", nil }
	currentUser = func() (*user.User, error) { return nil, errors.New("no account") }
	t.Cleanup(func() { userHomeDir, currentUser = origHome, origUser })

	if got := (&ComposeManager{}).configTrustProblem(); got != "" {
		t.Errorf("an unpinned manager: %q, want no problem", got)
	}
	pinned := &ComposeManager{}
	pinned.trust.init = true
	if got := pinned.configTrustProblem(); !strings.Contains(got, "can't be resolved") {
		t.Errorf("a pinned manager: %q, want the unresolvable refusal", got)
	}
}
