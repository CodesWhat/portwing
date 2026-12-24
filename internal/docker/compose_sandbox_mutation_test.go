// SPDX-License-Identifier: MIT

package docker

import (
	"debug/elf"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// A Docker config dir inside STACKS_DIR refuses the sandbox launch before any
// binary is resolved.
func TestResolveSandboxExecsRefusesAStackControlledConfigDir(t *testing.T) {
	stacks, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cm := &ComposeManager{stacksDir: stacks}
	cm.trust.configDir = filepath.Join(stacks, "cfg")
	if _, err := cm.resolveSandboxExecs(nil, nil); !errors.Is(err, errStackControlled) {
		t.Fatalf("resolveSandboxExecs = %v, want a stack-controlled refusal", err)
	}
}

// The first failure inside a directory is the one reported, not the follow-on
// "directory not empty" it causes.
func TestRemoveTreeInRootReportsTheFirstChildFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a mode 0 directory")
	}
	dir := t.TempDir()
	locked := filepath.Join(dir, "top", "a")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "top", "b"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) //nolint:gosec // restoring a test-owned temp dir
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	st, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	dev := uint64(st.Sys().(*syscall.Stat_t).Dev) // #nosec G115 -- identity only.
	err = removeTreeInRoot(r, "top", dev)
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("removeTreeInRoot = %v, want the permission error of the locked child", err)
	}
}

// The DT_NEEDED walk allows maxSandboxLibs distinct libraries and refuses one
// more.
func TestLoaderFilesLibraryLimit(t *testing.T) {
	walk := func(t *testing.T, libs int) error {
		t.Helper()
		root := t.TempDir()
		libdir := filepath.Join(root, "usr", "lib")
		if err := os.MkdirAll(libdir, 0o755); err != nil { //nolint:gosec // test fixture directory
			t.Fatal(err)
		}
		bin := filepath.Join(root, "agent")
		if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil { //nolint:gosec // test fixture executable
			t.Fatal(err)
		}
		needed := make([]string, libs)
		for i := range needed {
			needed[i] = fmt.Sprintf("lib%03d.so.1", i)
			if err := os.WriteFile(filepath.Join(libdir, needed[i]), []byte("x"), 0o755); err != nil { //nolint:gosec // test fixture library
				t.Fatal(err)
			}
		}
		oldRoot, oldInspect := systemRoot, elfInspect
		systemRoot = root
		elfInspect = func(path string) (elfLoaderInfo, error) {
			info := elfLoaderInfo{class: elf.ELFCLASS64, machine: elf.EM_X86_64}
			if path == bin {
				info.needed = needed
			}
			return info, nil
		}
		t.Cleanup(func() { systemRoot, elfInspect = oldRoot, oldInspect })
		_, _, err := loaderFiles([]string{bin})
		return err
	}
	if err := walk(t, maxSandboxLibs); err != nil {
		t.Fatalf("%d libraries: %v", maxSandboxLibs, err)
	}
	if err := walk(t, maxSandboxLibs+1); err == nil || !strings.Contains(err.Error(), "more than 256 shared libraries") {
		t.Fatalf("%d libraries: %v, want the limit named", maxSandboxLibs+1, err)
	}
}

// The loader may execute the agent through the link it was started by and the
// file the link resolves to, and nothing extra when the path is not a link.
func TestLoadSandboxPolicyGrantsBothSpellingsOfALinkedExecutable(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(dir, "agent")
	if err := os.WriteFile(real, []byte("x"), 0o755); err != nil { //nolint:gosec // test fixture executable
		t.Fatal(err)
	}
	link := filepath.Join(dir, "agent-link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	oldInspect := elfInspect
	elfInspect = func(string) (elfLoaderInfo, error) { return elfLoaderInfo{}, nil }
	t.Cleanup(func() { elfInspect = oldInspect })

	grants := func(self string) []string {
		t.Helper()
		cm := &ComposeManager{}
		cm.sandbox.self = self
		pol, err := cm.loadSandboxPolicy(composeSandboxStackFD)
		if err != nil {
			t.Fatal(err)
		}
		return pol.ReadExec
	}
	if got := grants(link); !slices.Contains(got, link) || !slices.Contains(got, real) {
		t.Fatalf("ReadExec for a linked executable = %v, want both %s and %s", got, link, real)
	}
	if got := grants(real); len(got) != 1 || got[0] != real {
		t.Fatalf("ReadExec for a plain executable = %v, want only %s", got, real)
	}
}

// A scratch dir that can't be locked, because another descriptor holds the
// lock, leaves no descriptor open.
func TestNewComposeOpClosesTheDirectoryItCannotLock(t *testing.T) {
	useTmpBase(t)
	var opened *os.File
	replaceScratchCall(t, &composeScratchOpen, func(dir string) (*os.File, error) {
		holder, err := os.Open(dir)
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = holder.Close() })
		if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			return nil, err
		}
		opened, err = os.Open(dir)
		return opened, err
	})
	op, err := newComposeOp("")
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		op.Close()
		t.Fatalf("newComposeOp error = %v, want the held lock", err)
	}
	if err := opened.Close(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("closing the scratch dir again = %v, want it already closed", err)
	}
}
