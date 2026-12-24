// SPDX-License-Identifier: MIT

package docker

import (
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/sandbox"
)

// fakeELFWithLoad is fakeELF with a PT_LOAD program header ahead of the
// PT_INTERP one, so the interpreter scan has a segment to step over. extra is
// added to the interpreter's declared size, which makes the segment run past
// the end of the file.
func fakeELFWithLoad(interp string, extra uint64) []byte {
	le := binary.LittleEndian
	one := fakeELF(interp)
	hdr := append([]byte(nil), one[:64]...)
	le.PutUint16(hdr[56:], 2) // phnum
	load := make([]byte, 56)
	le.PutUint32(load[0:], 1) // PT_LOAD
	le.PutUint32(load[4:], 5)
	le.PutUint64(load[48:], 1)
	interpHdr := append([]byte(nil), one[64:64+56]...)
	le.PutUint64(interpHdr[8:], 64+112)
	size := le.Uint64(interpHdr[32:]) + extra
	le.PutUint64(interpHdr[32:], size)
	le.PutUint64(interpHdr[40:], size)
	out := append(hdr, load...)
	out = append(out, interpHdr...)
	return append(out, one[64+56:]...)
}

// The interpreter scan steps over segments that aren't PT_INTERP, and a
// PT_INTERP segment that runs past the end of the file is an error, not a
// short interpreter name.
func TestElfInspectInterpreterScan(t *testing.T) {
	dir := t.TempDir()
	withLoad := filepath.Join(dir, "with-load")
	mkfile(t, withLoad, fakeELFWithLoad("/lib64/ld.so", 0), 0o755)
	info, err := elfInspect(withLoad)
	if err != nil || info.interp != "/lib64/ld.so" {
		t.Fatalf("elfInspect = %+v, %v, want the interpreter after the PT_LOAD segment", info, err)
	}
	short := filepath.Join(dir, "short")
	mkfile(t, short, fakeELFWithLoad("/lib64/ld.so", 100), 0o755)
	if _, err := elfInspect(short); err == nil || !strings.Contains(err.Error(), "reading the interpreter") {
		t.Fatalf("err = %v, want a short-read refusal", err)
	}
}

func TestLoaderFilesEdges(t *testing.T) {
	setup := func(t *testing.T) policyEnv {
		e := newPolicyEnv(t)
		mkfile(t, e.sys("/lib/libone.so"), nil, 0o755)
		return e
	}
	inspect := func(t *testing.T, fn func(string) (elfLoaderInfo, error)) {
		t.Helper()
		old := elfInspect
		elfInspect = fn
		t.Cleanup(func() { elfInspect = old })
	}

	t.Run("the filesystem root is never granted", func(t *testing.T) {
		old := systemRoot
		systemRoot = ""
		t.Cleanup(func() { systemRoot = old })
		inspect(t, func(string) (elfLoaderInfo, error) { return elfLoaderInfo{interp: "/"}, nil })
		if _, _, err := loaderFiles([]string{"x"}); err == nil || !strings.Contains(err.Error(), "filesystem root") {
			t.Fatalf("err = %v, want the filesystem root refused", err)
		}
	})
	t.Run("a binary that can't be inspected", func(t *testing.T) {
		setup(t)
		boom := errors.New("unreadable")
		inspect(t, func(string) (elfLoaderInfo, error) { return elfLoaderInfo{}, boom })
		if _, _, err := loaderFiles([]string{"x"}); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want the inspection error", err)
		}
	})
	t.Run("a library needed twice is granted once", func(t *testing.T) {
		e := setup(t)
		inspect(t, func(p string) (elfLoaderInfo, error) {
			if p == "bin" {
				return elfLoaderInfo{needed: []string{"libone.so", "libone.so"}}, nil
			}
			return elfLoaderInfo{}, nil
		})
		exec, _, err := loaderFiles([]string{"bin"})
		if err != nil || len(exec) == 0 || len(exec) > 2 || exec[0] != e.sys("/lib/libone.so") {
			t.Fatalf("loaderFiles = %v, %v, want the one library", exec, err)
		}
	})
	t.Run("too many distinct libraries", func(t *testing.T) {
		e := setup(t)
		var names []string
		for i := range maxSandboxLibs + 1 {
			name := fmt.Sprintf("libn%d.so", i)
			mkfile(t, e.sys("/lib/"+name), nil, 0o755)
			names = append(names, name)
		}
		inspect(t, func(p string) (elfLoaderInfo, error) {
			if p == "bin" {
				return elfLoaderInfo{needed: names}, nil
			}
			return elfLoaderInfo{}, nil
		})
		if _, _, err := loaderFiles([]string{"bin"}); err == nil || !strings.Contains(err.Error(), "shared libraries needed") {
			t.Fatalf("err = %v, want the library cap", err)
		}
	})
	t.Run("a library that fails inspection", func(t *testing.T) {
		setup(t)
		boom := errors.New("bad library")
		inspect(t, func(p string) (elfLoaderInfo, error) {
			if p == "bin" {
				return elfLoaderInfo{needed: []string{"libone.so"}}, nil
			}
			return elfLoaderInfo{}, boom
		})
		if _, _, err := loaderFiles([]string{"bin"}); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want the library's inspection error", err)
		}
	})
}

func TestFindLibraryNames(t *testing.T) {
	e := newPolicyEnv(t)
	x86 := elfLoaderInfo{class: 2, machine: 62}
	arm := elfLoaderInfo{class: 2, machine: 183}
	mkfile(t, e.sys("/lib/libabs.so"), nil, 0o755)
	if err := os.MkdirAll(e.sys("/lib/adir"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := elfInspect
	t.Cleanup(func() { elfInspect = old })
	elfInspect = func(string) (elfLoaderInfo, error) { return x86, nil }

	if p, info, err := findLibrary(nil, "/lib/libabs.so", x86); err != nil || p != e.sys("/lib/libabs.so") || info.machine != x86.machine {
		t.Errorf("an absolute name = %q, %+v, %v", p, info, err)
	}
	if p, _, err := findLibrary(nil, "/lib/absent.so", x86); err != nil || p != "" {
		t.Errorf("a missing absolute name = %q, %v, want none", p, err)
	}
	if p, _, err := findLibrary(nil, "/lib/adir", x86); err != nil || p != "" {
		t.Errorf("a directory = %q, %v, want none", p, err)
	}
	if p, _, err := findLibrary(nil, "/lib/libabs.so", arm); err != nil || p != "" {
		t.Errorf("a library for another machine = %q, %v, want none", p, err)
	}
	if p, _, err := findLibrary([]string{e.sys("/lib")}, "sub/libabs.so", x86); err != nil || p != "" {
		t.Errorf("a relative name with a slash = %q, %v, want none", p, err)
	}
	boom := errors.New("bad")
	elfInspect = func(string) (elfLoaderInfo, error) { return elfLoaderInfo{}, boom }
	if _, _, err := findLibrary(nil, "/lib/libabs.so", x86); !errors.Is(err, boom) {
		t.Errorf("an absolute name that fails inspection: err = %v", err)
	}
}

func TestExistingPathsSkipsEmpty(t *testing.T) {
	dir := t.TempDir()
	got := existingPaths([]string{"", dir, filepath.Join(dir, "absent")})
	if len(got) != 1 || got[0] != dir {
		t.Fatalf("existingPaths = %v, want just %s", got, dir)
	}
}

func TestPinStackDirNeedsAResolvableStacksDir(t *testing.T) {
	loop := filepath.Join(t.TempDir(), "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	cm := &ComposeManager{stacksDir: loop}
	if _, err := cm.pinStackDir(filepath.Join(loop, "app")); err == nil || !strings.Contains(err.Error(), "resolving the stacks directory") {
		t.Fatalf("err = %v, want the resolution failure", err)
	}
}

func TestPinnedDirIsStatFailures(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := pinnedDirIs(f, filepath.Join(dir, "absent")); err == nil || !strings.Contains(err.Error(), "checking the stack directory") {
		t.Errorf("a path that is gone: err = %v", err)
	}
	_ = f.Close()
	if err := pinnedDirIs(f, dir); err == nil || !strings.Contains(err.Error(), "checking the pinned stack directory") {
		t.Errorf("a closed descriptor: err = %v", err)
	}
}

// The overlap check fails closed when either path can't be resolved.
func TestScratchOverlapUnresolvablePaths(t *testing.T) {
	loop := func(t *testing.T) string {
		p := filepath.Join(t.TempDir(), "loop")
		if err := os.Symlink(p, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	t.Run("the scratch root", func(t *testing.T) {
		base := useTmpBase(t)
		if err := os.Symlink(filepath.Join(base, composeScratchDir), filepath.Join(base, composeScratchDir)); err != nil {
			t.Fatal(err)
		}
		if err := scratchOverlapsStacks(t.TempDir()); err == nil || !strings.Contains(err.Error(), "resolving the Compose scratch root") {
			t.Fatalf("err = %v, want the scratch root failure", err)
		}
	})
	t.Run("the stacks dir", func(t *testing.T) {
		useTmpBase(t)
		if err := scratchOverlapsStacks(loop(t)); err == nil || !strings.Contains(err.Error(), "resolving the stacks directory") {
			t.Fatalf("err = %v, want the stacks dir failure", err)
		}
	})
}

func TestWriteDockerConfigScratchFailures(t *testing.T) {
	useTmpBase(t)
	newOp := func(t *testing.T) *composeOp {
		op, err := newComposeOp("")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(op.Close)
		return op
	}
	t.Run("the scratch config dir already exists", func(t *testing.T) {
		op := newOp(t)
		if err := os.Mkdir(op.dockerConfigDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := op.writeDockerConfig("", sandboxExecs{compose: "/c"}); err == nil || !strings.Contains(err.Error(), "creating the scratch docker config") {
			t.Fatalf("err = %v, want the mkdir failure", err)
		}
	})
	t.Run("plugin mode without buildx links only compose", func(t *testing.T) {
		op := newOp(t)
		if err := op.writeDockerConfig("", sandboxExecs{compose: "/c", docker: "/d"}); err != nil {
			t.Fatal(err)
		}
		plugins := filepath.Join(op.dockerConfigDir(), "cli-plugins")
		if _, err := os.Lstat(filepath.Join(plugins, "docker-compose")); err != nil {
			t.Errorf("docker-compose link: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(plugins, "docker-buildx")); !os.IsNotExist(err) {
			t.Errorf("docker-buildx link without a buildx: %v", err)
		}
	})
}

func TestEnsureScratchRootNeedsTheTempDir(t *testing.T) {
	base := useTmpBase(t)
	composeTmpBase = func() string { return filepath.Join(base, "absent") }
	if _, err := ensureScratchRoot(); err == nil || !strings.Contains(err.Error(), "creating compose scratch root") {
		t.Fatalf("err = %v, want the mkdir failure", err)
	}
}

// A stale scratch dir the sweep can't open, or can't empty, is left in place
// and doesn't stop the sweep.
func TestSweepComposeTmpDirsLeavesWhatItCannotRemove(t *testing.T) {
	skipIfRoot(t)
	base := useTmpBase(t)
	root := filepath.Join(base, composeScratchDir)
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	stale := func(name string) string {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	unreadable := stale("op-unreadable")
	stuck := stale("op-stuck")
	sub := filepath.Join(stuck, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	mkfile(t, filepath.Join(sub, "file"), []byte("x"), 0o600)
	if err := os.Chmod(sub, 0o500); err != nil { //nolint:gosec // a read-only directory is the failure under test
		t.Fatal(err)
	}
	if err := os.Chmod(unreadable, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(unreadable, 0o700) //nolint:gosec // restoring a test-owned temp dir
		_ = os.Chmod(sub, 0o700)        //nolint:gosec // restoring a test-owned temp dir
	})
	for _, p := range []string{unreadable, stuck} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if got := sweepComposeTmpDirs(time.Now()); got != 0 {
		t.Fatalf("removed %d, want none", got)
	}
	for _, p := range []string{unreadable, stuck} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s is gone: %v", p, err)
		}
	}
}

func TestRemoveTreeInRootErrors(t *testing.T) {
	skipIfRoot(t)
	dir := t.TempDir()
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

	if err := removeTreeInRoot(r, "absent", dev); err != nil {
		t.Errorf("a missing entry: %v", err)
	}
	if err := removeTreeInRoot(r, "../escape", dev); err == nil {
		t.Error("a name that leaves the root was accepted")
	}
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) //nolint:gosec // restoring a test-owned temp dir
	if err := removeTreeInRoot(r, "locked", dev); err == nil {
		t.Error("a directory that can't be opened was removed")
	}
}

func TestSandboxBuildxLookupFailures(t *testing.T) {
	t.Run("unknown plugin order", func(t *testing.T) {
		e := newPolicyEnv(t)
		mkfile(t, filepath.Join(e.cfg, "config.json"), []byte(`{"cliPluginsExtraDirs":["relative"]}`), 0o600)
		cm := &ComposeManager{composeBin: "docker"}
		if bin, err := cm.hostBuildxPlugin(); bin != "" || err != nil {
			t.Fatalf("hostBuildxPlugin = %q, %v, want no path or error", bin, err)
		}
	})
	t.Run("symlink loop", func(t *testing.T) {
		e := newPolicyEnv(t)
		cm, _, buildx := e.pluginManager(t)
		if err := os.Remove(buildx); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(buildx, buildx); err != nil {
			t.Fatal(err)
		}
		if _, err := cm.resolveSandboxExecs(nil, nil); !errors.Is(err, sandbox.ErrUnavailable) || !strings.Contains(err.Error(), "buildx plugin") {
			t.Fatalf("resolveSandboxExecs error = %v, want an unavailable buildx plugin", err)
		}
	})
	t.Run("missing docker CLI", func(t *testing.T) {
		e := newPolicyEnv(t)
		cm, _, _ := e.pluginManager(t)
		t.Setenv("PATH", t.TempDir())
		if _, err := cm.resolveSandboxExecs(nil, nil); !errors.Is(err, sandbox.ErrUnavailable) || !strings.Contains(err.Error(), "docker CLI") {
			t.Fatalf("resolveSandboxExecs error = %v, want an unavailable docker CLI", err)
		}
	})
}

func TestNewComposeOpScratchFailures(t *testing.T) {
	t.Run("scratch root cannot be created", func(t *testing.T) {
		base := useTmpBase(t)
		composeTmpBase = func() string { return filepath.Join(base, "absent") }
		if _, err := newComposeOp(""); err == nil || !strings.Contains(err.Error(), "creating compose scratch root") {
			t.Fatalf("newComposeOp error = %v, want the scratch root creation failure", err)
		}
	})
}

func TestPinStackDirFailsWhenBaseIsMissing(t *testing.T) {
	base := filepath.Join(resolved(t, t.TempDir()), "absent")
	cm := &ComposeManager{stacksDir: base}
	if f, err := cm.pinStackDir(filepath.Join(base, "app")); !errors.Is(err, os.ErrNotExist) {
		if f != nil {
			_ = f.Close()
		}
		t.Fatalf("pinStackDir error = %v, want a missing stacks directory", err)
	}
}

func TestScratchRootChangesAfterStat(t *testing.T) {
	setUID := func(t *testing.T, fn func() int) {
		t.Helper()
		old := composeTmpUID
		composeTmpUID = fn
		t.Cleanup(func() { composeTmpUID = old })
	}
	t.Run("cannot change permissions after directory removal", func(t *testing.T) {
		root := filepath.Join(useTmpBase(t), composeScratchDir)
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		setUID(t, func() int {
			if err := os.Remove(root); err != nil {
				t.Fatal(err)
			}
			return os.Getuid()
		})
		if _, err := ensureScratchRoot(); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ensureScratchRoot error = %v, want a missing directory", err)
		}
	})
	for _, replace := range []bool{false, true} {
		name := "directory vanishes"
		if replace {
			name = "directory identity changes"
		}
		t.Run(name, func(t *testing.T) {
			base := useTmpBase(t)
			root := filepath.Join(base, composeScratchDir)
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			setUID(t, func() int {
				if err := os.Rename(root, filepath.Join(base, "old")); err != nil {
					t.Fatal(err)
				}
				if replace {
					if err := os.Mkdir(root, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				return os.Getuid()
			})
			if got := sweepComposeTmpDirs(time.Now()); got != 0 {
				t.Fatalf("sweep removed %d directories, want none", got)
			}
		})
	}
}

func TestLoaderFilesHandlesDisappearingLibrary(t *testing.T) {
	e := newPolicyEnv(t)
	lib := e.sys("/lib/libdisappears.so")
	mkfile(t, lib, nil, 0o600)
	old := elfInspect
	t.Cleanup(func() { elfInspect = old })
	elfInspect = func(path string) (elfLoaderInfo, error) {
		if path == "binary" {
			return elfLoaderInfo{needed: []string{"libdisappears.so"}}, nil
		}
		if path != lib {
			t.Fatalf("unexpected library %s", path)
		}
		if err := os.Remove(lib); err != nil {
			t.Fatal(err)
		}
		return elfLoaderInfo{}, nil
	}
	if _, _, err := loaderFiles([]string{"binary"}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("loaderFiles error = %v, want missing library", err)
	}
}

func replaceScratchCall[T any](t *testing.T, target *T, fn T) {
	t.Helper()
	old := *target
	*target = fn
	t.Cleanup(func() { *target = old })
}

func TestComposeScratchFaults(t *testing.T) {
	fault := errors.New("scratch fault")
	t.Run("mkdir temp", func(t *testing.T) {
		useTmpBase(t)
		replaceScratchCall(t, &composeScratchMkdirTemp, func(string, string) (string, error) {
			return "", fault
		})
		if _, err := newComposeOp(""); !errors.Is(err, fault) {
			t.Fatalf("newComposeOp error = %v, want mkdir failure", err)
		}
	})
	for _, closed := range []bool{false, true} {
		name := "open operation directory"
		if closed {
			name = "lock operation directory"
		}
		t.Run(name, func(t *testing.T) {
			base := useTmpBase(t)
			replaceScratchCall(t, &composeScratchOpen, func(dir string) (*os.File, error) {
				if !closed {
					return nil, fault
				}
				f, err := os.Open(dir)
				if err != nil {
					t.Fatal(err)
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
				return f, nil
			})
			if op, err := newComposeOp(""); err == nil || !strings.Contains(err.Error(), "locking compose scratch dir") {
				op.Close()
				t.Fatalf("newComposeOp error = %v, want lock setup failure", err)
			}
			entries, err := os.ReadDir(filepath.Join(base, composeScratchDir))
			if err != nil || len(entries) != 0 {
				t.Fatalf("scratch entries = %v, %v, want no leaked operation directory", entries, err)
			}
		})
	}
	t.Run("stat base after mkdir", func(t *testing.T) {
		useTmpBase(t)
		replaceScratchCall(t, &composeScratchLstat, func(string) (os.FileInfo, error) {
			return nil, fault
		})
		if _, err := ensureScratchRoot(); !errors.Is(err, fault) {
			t.Fatalf("ensureScratchRoot error = %v, want stat failure", err)
		}
	})
	t.Run("stat opened base", func(t *testing.T) {
		base := useTmpBase(t)
		root := filepath.Join(base, composeScratchDir)
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		replaceScratchCall(t, &composeScratchOpenBase, func(string, int, os.FileMode) (*os.File, error) {
			f, err := os.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			return f, nil
		})
		if got := sweepComposeTmpDirs(time.Now()); got != 0 {
			t.Fatalf("sweep removed %d directories, want none", got)
		}
	})
}

func TestScratchDockerConfigFaults(t *testing.T) {
	fault := errors.New("scratch config fault")
	for _, stage := range []string{"write", "plugin dir", "link"} {
		t.Run(stage, func(t *testing.T) {
			op := &composeOp{dir: t.TempDir()}
			switch stage {
			case "write":
				replaceScratchCall(t, &composeScratchWrite, func(string, []byte, os.FileMode) error {
					return fault
				})
			case "plugin dir":
				replaceScratchCall(t, &composeScratchMkdir, func(path string, mode os.FileMode) error {
					if filepath.Base(path) == "cli-plugins" {
						return fault
					}
					return os.Mkdir(path, mode)
				})
			case "link":
				replaceScratchCall(t, &composeScratchLink, func(string, string) error {
					return fault
				})
			}
			if err := op.writeDockerConfig("", sandboxExecs{docker: "/docker", compose: "/compose"}); !errors.Is(err, fault) {
				t.Fatalf("writeDockerConfig error = %v, want %s failure", err, stage)
			}
		})
	}
}

func TestComposeScratchListingFaults(t *testing.T) {
	for _, openFails := range []bool{true, false} {
		name := "read"
		if openFails {
			name = "open"
		}
		t.Run(name, func(t *testing.T) {
			rootPath := filepath.Join(useTmpBase(t), composeScratchDir)
			sub := filepath.Join(rootPath, "op-stale")
			if err := os.MkdirAll(sub, 0o700); err != nil {
				t.Fatal(err)
			}
			mkfile(t, filepath.Join(rootPath, "file"), nil, 0o600)
			mkfile(t, filepath.Join(sub, "file"), nil, 0o600)
			root, err := os.OpenRoot(rootPath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = root.Close() })
			st, err := root.Stat(".")
			if err != nil {
				t.Fatal(err)
			}
			dev := uint64(st.Sys().(*syscall.Stat_t).Dev) // #nosec G115 -- identity only.
			replaceScratchCall(t, &composeScratchOpenEntry, func(dir *os.Root, _ string) (*os.File, error) {
				if openFails {
					return nil, os.ErrPermission
				}
				return dir.Open("file")
			})
			if _, err := readComposeScratchDir(root); err == nil {
				t.Fatal("reading the directory succeeded")
			}
			if removed := sweepComposeTmpDirs(time.Now()); removed != 0 {
				t.Fatalf("sweep removed %d directories, want none", removed)
			}
			if err := removeTreeInRoot(root, "op-stale", dev); err == nil {
				t.Fatal("removed a directory whose listing failed")
			}
			if _, err := root.Stat("op-stale/file"); err != nil {
				t.Fatalf("directory contents were changed: %v", err)
			}
		})
	}
}

func TestComposeSandboxExecutableIOFailures(t *testing.T) {
	t.Run("ELF IO failure", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "binary")
		mkfile(t, path, fakeELF(""), 0o700)
		replaceScratchCall(t, &composeSandboxELFFile, func(io.ReaderAt) (*elf.File, error) {
			return nil, syscall.EIO
		})
		if _, err := elfInspect(path); !errors.Is(err, syscall.EIO) {
			t.Fatalf("elfInspect error = %v, want the IO failure", err)
		}
	})
	t.Run("docker CLI disappears after lookup", func(t *testing.T) {
		cm, _, _ := newPolicyEnv(t).pluginManager(t)
		replaceScratchCall(t, &composeSandboxResolveDocker, func(string) (string, error) {
			return "", os.ErrNotExist
		})
		if _, err := cm.resolveSandboxExecs(nil, nil); !errors.Is(err, sandbox.ErrUnavailable) || !strings.Contains(err.Error(), "docker CLI") {
			t.Fatalf("resolveSandboxExecs error = %v, want an unavailable docker CLI", err)
		}
	})
	t.Run("buildx disappears after lookup", func(t *testing.T) {
		cm, _, _ := newPolicyEnv(t).pluginManager(t)
		replaceScratchCall(t, &composeSandboxOpenBuildx, func(string) (*composeBinary, error) {
			return nil, os.ErrNotExist
		})
		if path, err := cm.hostBuildxPlugin(); path != "" || err != nil {
			t.Fatalf("hostBuildxPlugin = %q, %v, want no path or error", path, err)
		}
	})
}

type foreignScratchDir struct{ os.FileInfo }

func (foreignScratchDir) Sys() any { return &syscall.Stat_t{Uid: uint32(os.Getuid()) ^ 1} }

func TestSweepLeavesForeignOperationDirectory(t *testing.T) {
	root := filepath.Join(useTmpBase(t), composeScratchDir)
	op := filepath.Join(root, "op-foreign")
	if err := os.MkdirAll(op, 0o700); err != nil {
		t.Fatal(err)
	}
	replaceScratchCall(t, &composeScratchEntryInfo, func(dir *os.Root, name string) (os.FileInfo, error) {
		st, err := dir.Lstat(name)
		if err != nil {
			return nil, err
		}
		return foreignScratchDir{st}, nil
	})
	if got := sweepComposeTmpDirs(time.Now().Add(24 * time.Hour)); got != 0 {
		t.Fatalf("removed %d directories, want none", got)
	}
	if _, err := os.Stat(op); err != nil {
		t.Fatalf("foreign directory changed: %v", err)
	}
}

func TestOpenHostBuildxUnknownOrder(t *testing.T) {
	e := newPolicyEnv(t)
	mkfile(t, filepath.Join(e.cfg, "config.json"), []byte(`{"cliPluginsExtraDirs":["relative"]}`), 0o600)
	cm := &ComposeManager{composeBin: "docker"}
	bin, err := cm.openHostBuildx()
	if bin != nil || err != nil {
		t.Fatalf("openHostBuildx = %v, %v, want none and no error", bin, err)
	}
}

func TestResolveSandboxExecsRefusals(t *testing.T) {
	t.Run("a buildx plugin that isn't a regular file", func(t *testing.T) {
		e := newPolicyEnv(t)
		mkfile(t, e.sys("/usr/libexec/docker/cli-plugins/docker-compose"), fakeELF(""), 0o755)
		if err := os.MkdirAll(e.sys("/usr/lib/docker/cli-plugins/docker-buildx"), 0o755); err != nil {
			t.Fatal(err)
		}
		cm := &ComposeManager{composeBin: "docker"}
		if _, err := cm.resolveSandboxExecs(nil, nil); !errors.Is(err, sandbox.ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable for the buildx plugin", err)
		}
	})
	t.Run("a decided docker under STACKS_DIR", func(t *testing.T) {
		f := newDockerTrustFixture(t)
		mkfile(t, filepath.Join(systemRoot, "/usr/libexec/docker/cli-plugins/docker-compose"), fakeELF(""), 0o755)
		cm := f.manager(t)
		inside := filepath.Join(f.stacks, "docker")
		mkfile(t, inside, fakeELF(""), 0o755)
		bin, err := openComposeBinary(inside)
		if err != nil {
			t.Fatal(err)
		}
		id := bin.id
		_ = bin.file.Close()
		if _, err := cm.resolveSandboxExecs(nil, &id); !errors.Is(err, errStackControlled) {
			t.Fatalf("err = %v, want a stack-controlled refusal", err)
		}
	})
}

func TestExistingChainAndBackingDirsErrors(t *testing.T) {
	skipIfRoot(t)
	parent := t.TempDir()
	locked := filepath.Join(parent, "locked")
	if err := os.MkdirAll(filepath.Join(locked, "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) }) //nolint:gosec // restoring a test-owned temp dir
	denied := filepath.Join(locked, "inner")
	ok := t.TempDir()

	if _, _, err := existingChain(denied); err == nil {
		t.Error("existingChain walked through a directory it can't search")
	}
	if _, err := backingDirsOverlap(denied, ok); err == nil {
		t.Error("backingDirsOverlap ignored an unreadable first path")
	}
	if _, err := backingDirsOverlap(ok, denied); err == nil {
		t.Error("backingDirsOverlap ignored an unreadable second path")
	}
}
