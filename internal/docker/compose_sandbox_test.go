// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/sandbox"
)

// fakeELF returns a minimal ELF64 header followed by a PT_INTERP segment naming
// interp, or no program headers at all when interp is empty (a static binary).
func fakeELF(interp string) []byte {
	le := binary.LittleEndian
	hdr := make([]byte, 64)
	copy(hdr, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	le.PutUint16(hdr[16:], 2)  // ET_EXEC
	le.PutUint16(hdr[18:], 62) // EM_X86_64
	le.PutUint32(hdr[20:], 1)
	le.PutUint16(hdr[52:], 64) // ehsize
	le.PutUint16(hdr[54:], 56) // phentsize
	le.PutUint16(hdr[58:], 64) // shentsize
	if interp == "" {
		return hdr
	}
	le.PutUint64(hdr[32:], 64) // phoff
	le.PutUint16(hdr[56:], 1)  // phnum
	str := append([]byte(interp), 0)
	ph := make([]byte, 56)
	le.PutUint32(ph[0:], 3) // PT_INTERP
	le.PutUint32(ph[4:], 4)
	le.PutUint64(ph[8:], 64+56)
	le.PutUint64(ph[32:], uint64(len(str)))
	le.PutUint64(ph[40:], uint64(len(str)))
	le.PutUint64(ph[48:], 1)
	return append(append(hdr, ph...), str...)
}

func mkfile(t *testing.T, path string, content []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, mode); err != nil {
		t.Fatal(err)
	}
}

// policyEnv points the system root at a fresh fake root, DOCKER_CONFIG at an
// empty dir with no plugins, and PATH at a dir holding a fake docker CLI.
type policyEnv struct {
	root, cfg, bin string
}

func newPolicyEnv(t *testing.T) policyEnv {
	t.Helper()
	e := policyEnv{root: t.TempDir(), cfg: t.TempDir(), bin: t.TempDir()}
	old := systemRoot
	systemRoot = e.root
	t.Cleanup(func() { systemRoot = old })
	t.Setenv("DOCKER_CONFIG", e.cfg)
	mkfile(t, filepath.Join(e.bin, "docker"), fakeELF(""), 0o755)
	t.Setenv("PATH", e.bin)
	return e
}

func (e policyEnv) sys(p string) string { return filepath.Join(e.root, p) }

// pluginManager returns a manager in plugin mode with the compose and buildx plugins in the fake system dirs.
func (e policyEnv) pluginManager(t *testing.T) (*ComposeManager, string, string) {
	t.Helper()
	compose := e.sys("/usr/libexec/docker/cli-plugins/docker-compose")
	buildx := e.sys("/usr/lib/docker/cli-plugins/docker-buildx")
	mkfile(t, compose, fakeELF(""), 0o755)
	mkfile(t, buildx, fakeELF(""), 0o755)
	return &ComposeManager{composeBin: "docker"}, resolved(t, compose), resolved(t, buildx)
}

func TestSandboxPolicyModes(t *testing.T) {
	t.Run("plugin mode grants the resolved executables as files", func(t *testing.T) {
		e := newPolicyEnv(t)
		cm, compose, buildx := e.pluginManager(t)
		for _, p := range []string{"/etc/ssl/certs", "/etc/pki/tls/certs", "/usr/share/zoneinfo"} {
			if err := os.MkdirAll(e.sys(p), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for _, p := range []string{"/etc/resolv.conf", "/etc/hosts", "/etc/localtime"} {
			mkfile(t, e.sys(p), nil, 0o644)
		}
		tmp := t.TempDir()
		pol, execs, err := cm.sandboxPolicy(sandboxPolicyArgs{scratch: tmp, stackFD: composeSandboxStackFD})
		if err != nil {
			t.Fatal(err)
		}
		dockerBin := resolved(t, filepath.Join(e.bin, "docker"))
		if execs.compose != compose || execs.docker != dockerBin || execs.buildx != buildx || execs.program() != dockerBin {
			t.Fatalf("execs = %+v", execs)
		}
		if !slices.Equal(pol.ReadExec, []string{compose, dockerBin, buildx}) {
			t.Errorf("ReadExec = %v, want exactly the three executables", pol.ReadExec)
		}
		for _, dir := range []string{e.sys("/usr/libexec/docker/cli-plugins"), e.sys("/usr/lib/docker/cli-plugins"), e.cfg} {
			for _, group := range [][]string{pol.ReadExec, pol.Read, pol.ReadWrite} {
				if slices.Contains(group, dir) {
					t.Errorf("plugin or config dir %q granted: %v", dir, group)
				}
			}
		}
		for _, p := range []string{e.sys("/etc/ssl/certs"), e.sys("/etc/pki/tls/certs"), e.sys("/etc/resolv.conf"), e.sys("/etc/hosts"), e.sys("/etc/localtime"), e.sys("/usr/share/zoneinfo")} {
			if !slices.Contains(pol.Read, p) {
				t.Errorf("Read missing %q: %v", p, pol.Read)
			}
		}
		for _, p := range []string{e.sys("/etc/ssl"), e.sys("/etc/pki"), e.sys("/etc/ssl/private"), e.sys("/etc/pki/tls/private")} {
			if slices.Contains(pol.Read, p) {
				t.Errorf("Read grants %q, which holds private keys or a wider tree", p)
			}
		}
		if !slices.Equal(pol.ReadWriteFDs, []int{composeSandboxStackFD}) {
			t.Errorf("ReadWriteFDs = %v, want the stack descriptor", pol.ReadWriteFDs)
		}
		if len(pol.ReadFDs) != 0 {
			t.Errorf("ReadFDs = %v, the stack descriptor is read-write", pol.ReadFDs)
		}
		if !slices.Equal(pol.ReadWrite, []string{"/dev/null", tmp}) {
			t.Errorf("ReadWrite = %v", pol.ReadWrite)
		}
		assertNoProcSys(t, pol)
	})

	t.Run("standalone mode, /usr/bin/docker-compose", func(t *testing.T) {
		e := newPolicyEnv(t)
		bin := e.sys("/usr/bin/docker-compose")
		mkfile(t, bin, fakeELF(""), 0o755)
		t.Setenv("PATH", filepath.Dir(bin))
		mkfile(t, e.sys("/usr/libexec/docker/cli-plugins/docker-compose"), fakeELF(""), 0o755)
		cm := &ComposeManager{composeBin: "docker-compose"}
		pol, execs, err := cm.sandboxPolicy(sandboxPolicyArgs{scratch: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(pol.ReadExec, []string{resolved(t, bin)}) || execs.program() != resolved(t, bin) {
			t.Fatalf("standalone ReadExec = %v, program %q, want only the binary", pol.ReadExec, execs.program())
		}
		if len(pol.ReadFDs) != 0 || len(pol.ReadWriteFDs) != 0 {
			t.Errorf("ReadFDs = %v, ReadWriteFDs = %v without a stack descriptor", pol.ReadFDs, pol.ReadWriteFDs)
		}
		assertNoProcSys(t, pol)
	})

	t.Run("unresolvable binary", func(t *testing.T) {
		newPolicyEnv(t)
		for _, bin := range []string{"docker", "docker-compose-does-not-exist"} {
			cm := &ComposeManager{composeBin: bin}
			if _, _, err := cm.sandboxPolicy(sandboxPolicyArgs{scratch: t.TempDir()}); !errors.Is(err, sandbox.ErrUnavailable) {
				t.Errorf("%s: err = %v, want ErrUnavailable", bin, err)
			}
		}
	})

	t.Run("sockets are granted only when they exist", func(t *testing.T) {
		e := newPolicyEnv(t)
		cm, _, _ := e.pluginManager(t)
		sock := filepath.Join(t.TempDir(), "docker.sock")
		mkfile(t, sock, nil, 0o600)
		pol, _, err := cm.sandboxPolicy(sandboxPolicyArgs{sockets: []string{sock, filepath.Join(t.TempDir(), "missing.sock"), sock}})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(pol.UnixSockets, []string{sock}) {
			t.Errorf("UnixSockets = %v, want only the existing socket once", pol.UnixSockets)
		}
	})
}

// docker, Compose and Buildx are granted by file, so one that resolves inside
// STACKS_DIR (which the request file API writes) makes the sandbox unavailable
// rather than grant an upload execute.
func TestSandboxPolicyRefusesExecutablesUnderStacksDir(t *testing.T) {
	// A stack-controlled executable is refused outright: it is not the
	// "unavailable" that lets auto mode run Compose without the sandbox.
	refused := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, errStackControlled) || errors.Is(err, sandbox.ErrUnavailable) || !strings.Contains(err.Error(), "STACKS_DIR") {
			t.Fatalf("err = %v, want a stack-controlled refusal naming STACKS_DIR, not ErrUnavailable", err)
		}
	}
	t.Run("plugin in a config dir under STACKS_DIR", func(t *testing.T) {
		e := newPolicyEnv(t)
		stacks := t.TempDir()
		cfg := filepath.Join(stacks, "cfg")
		t.Setenv("DOCKER_CONFIG", cfg)
		mkfile(t, filepath.Join(cfg, "cli-plugins", "docker-compose"), fakeELF(""), 0o755)
		mkfile(t, e.sys("/usr/libexec/docker/cli-plugins/docker-compose"), fakeELF(""), 0o755)
		cm := &ComposeManager{composeBin: "docker", stacksDir: stacks}
		_, _, err := cm.sandboxPolicy(sandboxPolicyArgs{})
		refused(t, err)
	})
	t.Run("docker on PATH under STACKS_DIR", func(t *testing.T) {
		e := newPolicyEnv(t)
		stacks := t.TempDir()
		bin := filepath.Join(stacks, "bin")
		mkfile(t, filepath.Join(bin, "docker"), fakeELF(""), 0o755)
		t.Setenv("PATH", bin)
		mkfile(t, e.sys("/usr/libexec/docker/cli-plugins/docker-compose"), fakeELF(""), 0o755)
		cm := &ComposeManager{composeBin: "docker", stacksDir: stacks}
		_, _, err := cm.sandboxPolicy(sandboxPolicyArgs{})
		refused(t, err)
	})
	t.Run("a symlink into STACKS_DIR counts by its target", func(t *testing.T) {
		e := newPolicyEnv(t)
		stacks := t.TempDir()
		target := filepath.Join(stacks, "real-compose")
		mkfile(t, target, fakeELF(""), 0o755)
		if err := os.MkdirAll(e.sys("/usr/libexec/docker/cli-plugins"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, e.sys("/usr/libexec/docker/cli-plugins/docker-compose")); err != nil {
			t.Fatal(err)
		}
		cm := &ComposeManager{composeBin: "docker", stacksDir: stacks}
		_, _, err := cm.sandboxPolicy(sandboxPolicyArgs{})
		refused(t, err)
	})
	t.Run("outside STACKS_DIR is fine", func(t *testing.T) {
		e := newPolicyEnv(t)
		cm, _, _ := e.pluginManager(t)
		cm.stacksDir = t.TempDir()
		if _, _, err := cm.sandboxPolicy(sandboxPolicyArgs{}); err != nil {
			t.Fatal(err)
		}
	})
}

// P2-2: buildx discovery never turns a workload-selected file into a grant.
func TestHostBuildxPluginTrust(t *testing.T) {
	t.Run("a candidate path under STACKS_DIR is refused before its link is followed", func(t *testing.T) {
		e := newPolicyEnv(t)
		stacks := t.TempDir()
		cfg := filepath.Join(stacks, "cfg")
		t.Setenv("DOCKER_CONFIG", cfg)
		// The link points at a harmless file outside STACKS_DIR: only the
		// unresolved path gives it away.
		outside := filepath.Join(t.TempDir(), "outside-data")
		mkfile(t, outside, []byte("not a plugin"), 0o644)
		if err := os.MkdirAll(filepath.Join(cfg, "cli-plugins"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(cfg, "cli-plugins", "docker-buildx")); err != nil {
			t.Fatal(err)
		}
		mkfile(t, e.sys("/usr/libexec/docker/cli-plugins/docker-compose"), fakeELF(""), 0o755)
		cm := &ComposeManager{composeBin: "docker", stacksDir: stacks}
		got, err := cm.hostBuildxPlugin()
		if !errors.Is(err, errStackControlled) || got != "" {
			t.Fatalf("hostBuildxPlugin = %q, %v, want a stack-controlled refusal", got, err)
		}
	})
	t.Run("a candidate resolving into STACKS_DIR is refused", func(t *testing.T) {
		e := newPolicyEnv(t)
		stacks := t.TempDir()
		target := filepath.Join(stacks, "buildx")
		mkfile(t, target, fakeELF(""), 0o755)
		if err := os.MkdirAll(e.sys("/usr/lib/docker/cli-plugins"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, e.sys("/usr/lib/docker/cli-plugins/docker-buildx")); err != nil {
			t.Fatal(err)
		}
		cm := &ComposeManager{composeBin: "docker", stacksDir: stacks}
		if _, err := cm.hostBuildxPlugin(); !errors.Is(err, errStackControlled) {
			t.Fatalf("err = %v, want a stack-controlled refusal", err)
		}
	})
	t.Run("a data file is not an executable plugin", func(t *testing.T) {
		e := newPolicyEnv(t)
		mkfile(t, e.sys("/usr/lib/docker/cli-plugins/docker-buildx"), []byte("data"), 0o644)
		cm := &ComposeManager{composeBin: "docker", stacksDir: t.TempDir()}
		got, err := cm.hostBuildxPlugin()
		if !errors.Is(err, sandbox.ErrUnavailable) || got != "" {
			t.Fatalf("hostBuildxPlugin = %q, %v, want unavailable for a non-executable candidate", got, err)
		}
	})
	t.Run("a FIFO is refused without blocking", func(t *testing.T) {
		e := newPolicyEnv(t)
		dir := e.sys("/usr/lib/docker/cli-plugins")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(dir, "docker-buildx"), 0o755); err != nil {
			t.Skipf("no FIFOs here: %v", err)
		}
		cm := &ComposeManager{composeBin: "docker", stacksDir: t.TempDir()}
		done := make(chan error, 1)
		go func() { _, err := cm.hostBuildxPlugin(); done <- err }()
		select {
		case err := <-done:
			if !errors.Is(err, sandbox.ErrUnavailable) {
				t.Fatalf("err = %v, want unavailable", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("hostBuildxPlugin blocked on a FIFO")
		}
	})
	t.Run("an absent candidate is skipped and the first executable wins", func(t *testing.T) {
		e := newPolicyEnv(t)
		want := e.sys("/usr/lib/docker/cli-plugins/docker-buildx")
		mkfile(t, want, fakeELF(""), 0o755)
		cm := &ComposeManager{composeBin: "docker", stacksDir: t.TempDir()}
		got, err := cm.hostBuildxPlugin()
		if err != nil || got != resolved(t, want) {
			t.Fatalf("hostBuildxPlugin = %q, %v, want %q", got, err, resolved(t, want))
		}
	})
	t.Run("a config dir under STACKS_DIR is refused even with no buildx", func(t *testing.T) {
		e := newPolicyEnv(t)
		stacks := t.TempDir()
		cfg := filepath.Join(stacks, "cfg")
		t.Setenv("DOCKER_CONFIG", cfg)
		if err := os.MkdirAll(cfg, 0o755); err != nil {
			t.Fatal(err)
		}
		mkfile(t, e.sys("/usr/libexec/docker/cli-plugins/docker-compose"), fakeELF(""), 0o755)
		cm := &ComposeManager{composeBin: "docker", stacksDir: stacks}
		_, _, err := cm.sandboxPolicy(sandboxPolicyArgs{})
		if !errors.Is(err, errStackControlled) {
			t.Fatalf("err = %v, want the config dir refused", err)
		}
	})
}

// P2-5: the policy resolves the Compose the version check approved.
func TestSandboxPolicyRefusesAChangedCompose(t *testing.T) {
	e := newPolicyEnv(t)
	cm, compose, _ := e.pluginManager(t)
	cm.stacksDir = t.TempDir()
	bin := cm.selectComposeBinary()
	id := bin.id
	_ = bin.file.Close()

	if _, execs, err := cm.sandboxPolicy(sandboxPolicyArgs{compose: &id}); err != nil || execs.compose != compose {
		t.Fatalf("unchanged: %+v, %v", execs, err)
	}
	next := compose + ".new"
	mkfile(t, next, append(fakeELF(""), "upgrade"...), 0o755)
	if err := os.Rename(next, compose); err != nil {
		t.Fatal(err)
	}
	_, _, err := cm.sandboxPolicy(sandboxPolicyArgs{compose: &id})
	if err == nil || errors.Is(err, sandbox.ErrUnavailable) || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("err = %v, want a changed-executable refusal (not unavailable)", err)
	}
}

// stubELF replaces elfInspect with a table keyed by path.
func stubELF(t *testing.T, table map[string]elfLoaderInfo) {
	t.Helper()
	old := elfInspect
	elfInspect = func(path string) (elfLoaderInfo, error) {
		if info, ok := table[path]; ok {
			return info, nil
		}
		return elfLoaderInfo{}, nil
	}
	t.Cleanup(func() { elfInspect = old })
}

func TestSandboxPolicyLoaderFiles(t *testing.T) {
	setup := func(t *testing.T) (policyEnv, *ComposeManager, string) {
		e := newPolicyEnv(t)
		bin := e.sys("/usr/bin/docker-compose")
		mkfile(t, bin, fakeELF(""), 0o755)
		t.Setenv("PATH", filepath.Dir(bin))
		mkfile(t, e.sys("/usr/lib/x86_64-linux-gnu/ld-linux-x86-64.so.2"), nil, 0o755)
		if err := os.MkdirAll(e.sys("/lib64"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(e.sys("/usr/lib/x86_64-linux-gnu/ld-linux-x86-64.so.2"), e.sys("/lib64/ld-linux-x86-64.so.2")); err != nil {
			t.Fatal(err)
		}
		mkfile(t, e.sys("/usr/lib/x86_64-linux-gnu/libc.so.6"), nil, 0o755)
		mkfile(t, e.sys("/lib/libresolv.so.2"), nil, 0o755)
		mkfile(t, e.sys("/etc/ld.so.cache"), nil, 0o644)
		return e, &ComposeManager{composeBin: "docker-compose"}, resolved(t, bin)
	}

	t.Run("static binary gets no loader files", func(t *testing.T) {
		e, cm, _ := setup(t)
		pol, _, err := cm.sandboxPolicy(sandboxPolicyArgs{})
		if err != nil {
			t.Fatal(err)
		}
		if len(pol.ReadExec) != 1 || slices.Contains(pol.Read, e.sys("/etc/ld.so.cache")) {
			t.Errorf("static binary policy: ReadExec %v Read %v", pol.ReadExec, pol.Read)
		}
	})

	t.Run("dynamic binary gets the interpreter and the libraries as files, never directories", func(t *testing.T) {
		e, cm, bin := setup(t)
		stubELF(t, map[string]elfLoaderInfo{
			bin: {interp: "/lib64/ld-linux-x86-64.so.2", needed: []string{"libc.so.6", "libresolv.so.2"}},
			// libc needs the loader again: the walk must not loop.
			e.sys("/usr/lib/x86_64-linux-gnu/libc.so.6"): {needed: []string{"ld-linux-x86-64.so.2"}},
		})
		pol, _, err := cm.sandboxPolicy(sandboxPolicyArgs{})
		if err != nil {
			t.Fatal(err)
		}
		realLD := resolved(t, e.sys("/usr/lib/x86_64-linux-gnu/ld-linux-x86-64.so.2"))
		for _, p := range []string{bin, e.sys("/lib64/ld-linux-x86-64.so.2"), realLD, e.sys("/usr/lib/x86_64-linux-gnu/libc.so.6"), e.sys("/lib/libresolv.so.2")} {
			if !slices.Contains(pol.ReadExec, p) {
				t.Errorf("ReadExec missing %q: %v", p, pol.ReadExec)
			}
		}
		for _, group := range [][]string{pol.ReadExec, pol.Read, pol.ReadWrite} {
			for _, p := range group {
				if st, err := os.Stat(p); err == nil && st.IsDir() && p != "/dev" {
					t.Errorf("policy grants the directory %q", p)
				}
			}
		}
		if !slices.Contains(pol.Read, e.sys("/etc/ld.so.cache")) {
			t.Errorf("Read missing ld.so.cache: %v", pol.Read)
		}
		for _, p := range pol.Read {
			if strings.HasSuffix(p, "ld.so.conf") || strings.HasSuffix(p, "ld.so.conf.d") {
				t.Errorf("Read has loader config %q beyond the cache", p)
			}
		}
		assertNoProcSys(t, pol)
	})

	t.Run("a library that can't be found makes the sandbox unavailable", func(t *testing.T) {
		_, cm, bin := setup(t)
		stubELF(t, map[string]elfLoaderInfo{bin: {interp: "/lib64/ld-linux-x86-64.so.2", needed: []string{"libmissing.so.1"}}})
		_, _, err := cm.sandboxPolicy(sandboxPolicyArgs{})
		if !errors.Is(err, sandbox.ErrUnavailable) || !strings.Contains(err.Error(), "libmissing.so.1") {
			t.Fatalf("err = %v, want unavailable naming the library", err)
		}
	})

	t.Run("an interpreter that is a directory or the root is refused", func(t *testing.T) {
		_, cm, bin := setup(t)
		for _, interp := range []string{"/", "/lib64", "/nonexistent-loader"} {
			stubELF(t, map[string]elfLoaderInfo{bin: {interp: interp}})
			if _, _, err := cm.sandboxPolicy(sandboxPolicyArgs{}); !errors.Is(err, sandbox.ErrUnavailable) {
				t.Errorf("interp %q: err = %v, want ErrUnavailable", interp, err)
			}
		}
	})
}

// P2-11: a library is the file of that name built for the binary's own ELF
// class and machine.
func TestLoaderFilesMatchELFClassAndMachine(t *testing.T) {
	x86 := elfLoaderInfo{class: elf.ELFCLASS64, machine: elf.EM_X86_64}
	arm := elfLoaderInfo{class: elf.ELFCLASS64, machine: elf.EM_AARCH64}
	setup := func(t *testing.T) (policyEnv, string) {
		e := newPolicyEnv(t)
		bin := e.sys("/usr/bin/compose")
		mkfile(t, bin, fakeELF(""), 0o755)
		return e, bin
	}

	t.Run("a foreign-architecture copy that sorts first is skipped", func(t *testing.T) {
		e, bin := setup(t)
		foreign := e.sys("/lib/aarch64-linux-gnu/libc.so.6")
		native := e.sys("/lib/x86_64-linux-gnu/libc.so.6")
		mkfile(t, foreign, []byte("arm"), 0o755)
		mkfile(t, native, []byte("x86"), 0o755)
		libx := x86
		libx.needed = nil
		stubELF(t, map[string]elfLoaderInfo{
			bin:     {needed: []string{"libc.so.6"}, class: x86.class, machine: x86.machine},
			foreign: arm,
			native:  libx,
		})
		execPaths, _, err := loaderFiles([]string{bin})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(execPaths, native) || slices.Contains(execPaths, foreign) {
			t.Fatalf("execPaths = %v, want the native libc and not the foreign one", execPaths)
		}
	})

	t.Run("only a foreign copy means the library can't be found", func(t *testing.T) {
		e, bin := setup(t)
		foreign := e.sys("/lib/aarch64-linux-gnu/libc.so.6")
		mkfile(t, foreign, []byte("arm"), 0o755)
		stubELF(t, map[string]elfLoaderInfo{
			bin:     {needed: []string{"libc.so.6"}, class: x86.class, machine: x86.machine},
			foreign: arm,
		})
		if _, _, err := loaderFiles([]string{bin}); err == nil || !strings.Contains(err.Error(), "can't be found") {
			t.Fatalf("err = %v, want the library reported missing", err)
		}
	})

	t.Run("two different matching files are ambiguous", func(t *testing.T) {
		e, bin := setup(t)
		a, b := e.sys("/lib/x86_64-linux-gnu/libz.so.1"), e.sys("/usr/lib/libz.so.1")
		mkfile(t, a, []byte("one"), 0o755)
		mkfile(t, b, []byte("two"), 0o755)
		stubELF(t, map[string]elfLoaderInfo{
			bin: {needed: []string{"libz.so.1"}, class: x86.class, machine: x86.machine},
			a:   x86,
			b:   x86,
		})
		if _, _, err := loaderFiles([]string{bin}); err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Fatalf("err = %v, want an ambiguity refusal", err)
		}
	})

	t.Run("the same file reached through two directories counts once", func(t *testing.T) {
		e, bin := setup(t)
		real := e.sys("/usr/lib/x86_64-linux-gnu/libz.so.1")
		mkfile(t, real, []byte("one"), 0o755)
		if err := os.MkdirAll(e.sys("/lib/x86_64-linux-gnu"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, e.sys("/lib/x86_64-linux-gnu/libz.so.1")); err != nil {
			t.Fatal(err)
		}
		stubELF(t, map[string]elfLoaderInfo{
			bin:                                      {needed: []string{"libz.so.1"}, class: x86.class, machine: x86.machine},
			real:                                     x86,
			e.sys("/lib/x86_64-linux-gnu/libz.so.1"): x86,
		})
		if _, _, err := loaderFiles([]string{bin}); err != nil {
			t.Fatalf("a merged-/usr duplicate was refused: %v", err)
		}
	})

	t.Run("a library's own dependencies match the library, not the binary", func(t *testing.T) {
		e, bin := setup(t)
		lib := e.sys("/lib/x86_64-linux-gnu/libfoo.so.1")
		dep32 := e.sys("/lib/i386-linux-gnu/libbar.so.1")
		dep64 := e.sys("/lib/x86_64-linux-gnu/libbar.so.1")
		for _, p := range []string{lib, dep32, dep64} {
			mkfile(t, p, []byte(p), 0o755)
		}
		stubELF(t, map[string]elfLoaderInfo{
			bin:   {needed: []string{"libfoo.so.1"}, class: x86.class, machine: x86.machine},
			lib:   {needed: []string{"libbar.so.1"}, class: x86.class, machine: x86.machine},
			dep32: {class: elf.ELFCLASS32, machine: elf.EM_386},
			dep64: x86,
		})
		execPaths, _, err := loaderFiles([]string{bin})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(execPaths, dep64) || slices.Contains(execPaths, dep32) {
			t.Fatalf("execPaths = %v", execPaths)
		}
	})

	t.Run("an error inspecting a candidate makes the sandbox unavailable", func(t *testing.T) {
		e, bin := setup(t)
		lib := e.sys("/lib/x86_64-linux-gnu/libc.so.6")
		mkfile(t, lib, []byte("x"), 0o755)
		old := elfInspect
		elfInspect = func(path string) (elfLoaderInfo, error) {
			if path == lib {
				return elfLoaderInfo{}, errors.New("unreadable dynamic section")
			}
			return elfLoaderInfo{needed: []string{"libc.so.6"}}, nil
		}
		t.Cleanup(func() { elfInspect = old })
		cm := &ComposeManager{composeBin: "compose"}
		t.Setenv("PATH", filepath.Dir(bin))
		_, _, err := cm.sandboxPolicy(sandboxPolicyArgs{})
		if !errors.Is(err, sandbox.ErrUnavailable) || !strings.Contains(err.Error(), "unreadable dynamic section") {
			t.Fatalf("err = %v, want unavailable carrying the inspection error", err)
		}
	})
}

// fakeELFBadDynamic is a minimal ELF64 with a .dynamic section whose string
// table link is out of range, so debug/elf can't list its libraries.
func fakeELFBadDynamic() []byte {
	le := binary.LittleEndian
	out := fakeELF("")
	strtab := []byte("\x00.dynamic\x00")
	strOff := uint64(len(out))
	out = append(out, strtab...)
	dynOff := uint64(len(out))
	out = append(out, make([]byte, 16)...)
	for len(out)%8 != 0 {
		out = append(out, 0)
	}
	shoff := uint64(len(out))
	section := func(name, typ uint32, off, size uint64, link uint32, entsize uint64) []byte {
		sh := make([]byte, 64)
		le.PutUint32(sh[0:], name)
		le.PutUint32(sh[4:], typ)
		le.PutUint64(sh[24:], off)
		le.PutUint64(sh[32:], size)
		le.PutUint32(sh[40:], link)
		le.PutUint64(sh[48:], 1)
		le.PutUint64(sh[56:], entsize)
		return sh
	}
	out = append(out, make([]byte, 64)...)
	out = append(out, section(0, 3, strOff, uint64(len(strtab)), 0, 0)...)
	out = append(out, section(1, 6, dynOff, 16, 9, 16)...)
	le.PutUint64(out[40:], shoff)
	le.PutUint16(out[60:], 3) // shnum
	le.PutUint16(out[62:], 1) // shstrndx
	return out
}

func TestElfInspect(t *testing.T) {
	dir := t.TempDir()
	dyn := filepath.Join(dir, "dyn")
	static := filepath.Join(dir, "static")
	text := filepath.Join(dir, "script")
	mkfile(t, dyn, fakeELF("/lib64/ld-linux-x86-64.so.2"), 0o755)
	mkfile(t, static, fakeELF(""), 0o755)
	mkfile(t, text, []byte("#!/bin/sh\n"), 0o755)
	for path, want := range map[string]string{dyn: "/lib64/ld-linux-x86-64.so.2", static: "", text: ""} {
		info, err := elfInspect(path)
		if err != nil || info.interp != want {
			t.Errorf("elfInspect(%s) = %+v, %v; want interp %q", filepath.Base(path), info, err, want)
		}
	}
	if _, err := elfInspect(filepath.Join(dir, "absent")); err == nil {
		t.Error("elfInspect of a missing file succeeded")
	}
}

// The inspection reports the class and machine library matching needs, and
// surfaces a dependency list it can't read instead of treating it as empty.
func TestElfInspectClassMachineAndDependencyErrors(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good")
	mkfile(t, good, fakeELF(""), 0o755)
	info, err := elfInspect(good)
	if err != nil || info.class != elf.ELFCLASS64 || info.machine != elf.EM_X86_64 {
		t.Fatalf("elfInspect = %+v, %v, want ELFCLASS64 and EM_X86_64", info, err)
	}
	bad := filepath.Join(dir, "bad-dynamic")
	mkfile(t, bad, fakeELFBadDynamic(), 0o755)
	if _, err := elfInspect(bad); err == nil || !strings.Contains(err.Error(), "shared libraries") {
		t.Fatalf("err = %v, want the dependency-list error propagated", err)
	}
}

// A PT_INTERP segment larger than the kernel's path limit is refused before any
// of it is read, so a malformed binary can't make the agent allocate for it.
func TestElfInspectBoundsInterpreter(t *testing.T) {
	dir := t.TempDir()
	big := fakeELF("/lib64/ld.so")
	binary.LittleEndian.PutUint64(big[64+32:], 1<<30) // p_filesz
	binary.LittleEndian.PutUint64(big[64+40:], 1<<30) // p_memsz
	p := filepath.Join(dir, "big-interp")
	mkfile(t, p, big, 0o755)
	if _, err := elfInspect(p); err == nil || !strings.Contains(err.Error(), "PT_INTERP") {
		t.Fatalf("err = %v, want a PT_INTERP refusal", err)
	}
	zero := fakeELF("/lib64/ld.so")
	binary.LittleEndian.PutUint64(zero[64+32:], 0)
	z := filepath.Join(dir, "zero-interp")
	mkfile(t, z, zero, 0o755)
	if _, err := elfInspect(z); err == nil {
		t.Error("an empty PT_INTERP was accepted")
	}
}

// Only a regular file is inspected, and never through a blocking open.
func TestElfInspectNeedsARegularFile(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o755); err != nil {
		t.Skipf("can't make a FIFO here: %v", err)
	}
	done := make(chan error, 1)
	go func() { _, err := elfInspect(fifo); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a FIFO was inspected")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("elfInspect blocked on a FIFO")
	}
	if _, err := elfInspect(dir); err == nil {
		t.Error("a directory was inspected")
	}
}

func TestSandboxExecsProgramAndAll(t *testing.T) {
	plugin := sandboxExecs{compose: "/c", docker: "/d", buildx: "/b"}
	if plugin.program() != "/d" || !slices.Equal(plugin.all(), []string{"/c", "/d", "/b"}) {
		t.Errorf("plugin mode: %q %v", plugin.program(), plugin.all())
	}
	standalone := sandboxExecs{compose: "/c"}
	if standalone.program() != "/c" || !slices.Equal(standalone.all(), []string{"/c"}) {
		t.Errorf("standalone: %q %v", standalone.program(), standalone.all())
	}
}

func resolved(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func assertNoProcSys(t *testing.T, pol sandbox.Policy) {
	t.Helper()
	for _, group := range [][]string{pol.ReadExec, pol.Read, pol.ReadWrite} {
		for _, p := range group {
			if p == "/proc" || p == "/sys" || strings.HasPrefix(p, "/proc/") || strings.HasPrefix(p, "/sys/") {
				t.Errorf("policy contains %q", p)
			}
		}
	}
}

func TestSandboxPolicyNeverGrantsProcOrSys(t *testing.T) {
	for _, set := range [][]string{sandboxReadPaths, sandboxLoaderLibDirs, sandboxLoaderReadPaths} {
		assertNoProcSys(t, sandbox.Policy{Read: set})
	}
}

// The CA grant is the public certificate locations only: no /etc/ssl or
// /etc/pki parent, which would carry the host's private keys.
func TestSandboxReadPathsHoldNoPrivateTLSDirs(t *testing.T) {
	for _, p := range sandboxReadPaths {
		if p == "/etc/ssl" || p == "/etc/pki" || p == "/etc/pki/tls" || strings.Contains(p, "private") {
			t.Errorf("sandboxReadPaths has %q", p)
		}
	}
}

func useTmpBase(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	old := composeTmpBase
	composeTmpBase = func() string { return base }
	t.Cleanup(func() { composeTmpBase = old })
	return base
}

func TestComposeOpLifecycle(t *testing.T) {
	base := useTmpBase(t)
	op, err := newComposeOp("")
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, composeScratchDir)
	if st, err := os.Stat(root); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("scratch root: %v %v", st, err)
	}
	st, err := os.Stat(op.dir)
	if err != nil || !st.IsDir() || st.Mode().Perm() != 0o700 || filepath.Dir(op.dir) != root || !strings.HasPrefix(filepath.Base(op.dir), composeOpPrefix) {
		t.Fatalf("op dir %q: %v %v", op.dir, st, err)
	}
	// The dir is locked while the operation is live.
	probe, err := os.Open(op.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("flock on a live op dir = %v, want EWOULDBLOCK", err)
	}
	_ = probe.Close()

	op.Close()
	op.Close() // idempotent
	if _, err := os.Lstat(op.dir); !os.IsNotExist(err) {
		t.Fatalf("op dir still exists: %v", err)
	}
}

func TestComposeOpScratchRootChecks(t *testing.T) {
	t.Run("a symlink at the root is refused", func(t *testing.T) {
		base := useTmpBase(t)
		victim := t.TempDir()
		if err := os.Symlink(victim, filepath.Join(base, composeScratchDir)); err != nil {
			t.Fatal(err)
		}
		if _, err := newComposeOp(""); err == nil {
			t.Fatal("newComposeOp followed a symlinked scratch root")
		}
		if entries, _ := os.ReadDir(victim); len(entries) != 0 {
			t.Errorf("the symlink target was written to: %v", entries)
		}
	})
	t.Run("a root owned by someone else is refused", func(t *testing.T) {
		base := useTmpBase(t)
		if err := os.Mkdir(filepath.Join(base, composeScratchDir), 0o700); err != nil {
			t.Fatal(err)
		}
		old := composeTmpUID
		composeTmpUID = func() int { return os.Getuid() + 1 }
		t.Cleanup(func() { composeTmpUID = old })
		if _, err := newComposeOp(""); err == nil {
			t.Fatal("newComposeOp used a root owned by another uid")
		}
	})
	t.Run("a loose mode is tightened", func(t *testing.T) {
		base := useTmpBase(t)
		root := filepath.Join(base, composeScratchDir)
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(root, 0o755); err != nil { // #nosec G302 -- the test needs a loose directory mode.
			t.Fatal(err)
		}
		op, err := newComposeOp("")
		if err != nil {
			t.Fatal(err)
		}
		defer op.Close()
		if st, _ := os.Stat(root); st.Mode().Perm() != 0o700 {
			t.Errorf("root mode = %v, want 0700", st.Mode().Perm())
		}
	})
}

func TestComposeOpEnv(t *testing.T) {
	useTmpBase(t)
	op, err := newComposeOp("")
	if err != nil {
		t.Fatal(err)
	}
	defer op.Close()
	in := []string{"TMPDIR=/stale", "BUILDX_CONFIG=/stale", "DOCKER_CONFIG=/stale", "SSH_AUTH_SOCK=/agent.sock", sandbox.DebugEnv + "=1", "KEEP=1"}

	deny := op.env(in, false)
	allow := op.env(in, true)
	for name, env := range map[string][]string{"deny": deny, "allow": allow} {
		for _, want := range []string{"TMPDIR=" + op.dir, "BUILDX_CONFIG=" + filepath.Join(op.dir, "buildx"), "DOCKER_CONFIG=" + filepath.Join(op.dir, "docker-config"), "KEEP=1"} {
			if !slices.Contains(env, want) {
				t.Errorf("%s: env missing %q: %v", name, want, env)
			}
		}
		for _, e := range env {
			if strings.HasSuffix(e, "=/stale") {
				t.Errorf("%s: stale entry kept: %v", name, env)
			}
		}
	}
	// P2-10: the launcher's debug variable is gone from the guard's environment
	// as well as the child's, so both see the same thing.
	for name, env := range map[string][]string{"deny": deny, "allow": allow} {
		for _, e := range env {
			if strings.HasPrefix(e, sandbox.DebugEnv+"=") {
				t.Errorf("%s: the launcher debug variable survived: %v", name, env)
			}
		}
	}
	if slices.Contains(deny, "SSH_AUTH_SOCK=/agent.sock") {
		t.Errorf("SSH_AUTH_SOCK kept under deny: %v", deny)
	}
	if !slices.Contains(allow, "SSH_AUTH_SOCK=/agent.sock") {
		t.Errorf("SSH_AUTH_SOCK dropped under allow: %v", allow)
	}
}

// The scratch Docker config carries registry credential state and nothing
// else, and finds the plugins through links to exactly the granted files.
func TestWriteDockerConfigIsMinimal(t *testing.T) {
	useTmpBase(t)
	src := t.TempDir()
	conf := `{
  "auths": {"registry.example.com": {"auth": "dTpw"}, "other.example.com": {"auth": "eDp5"}},
  "credsStore": "desktop",
  "credHelpers": {"gcr.io": "gcloud"},
  "currentContext": "remote",
  "proxies": {"default": {"httpProxy": "http://p"}},
  "plugins": {"x": {"y": "z"}},
  "aliases": {"builder": "buildx"},
  "cliPluginsExtraDirs": ["/somewhere"],
  "stackOrchestrator": "swarm"
}`
	mkfile(t, filepath.Join(src, "config.json"), []byte(conf), 0o600)
	mkfile(t, filepath.Join(src, "contexts", "tls", "abc", "docker", "key.pem"), []byte("PRIVATE"), 0o600)
	mkfile(t, filepath.Join(src, "contexts", "meta", "abc", "meta.json"), []byte("{}"), 0o600)
	compose, buildx := filepath.Join(t.TempDir(), "docker-compose"), filepath.Join(t.TempDir(), "docker-buildx")
	mkfile(t, compose, fakeELF(""), 0o755)
	mkfile(t, buildx, fakeELF(""), 0o755)

	op, err := newComposeOp("")
	if err != nil {
		t.Fatal(err)
	}
	defer op.Close()
	if err := op.writeDockerConfig(src, sandboxExecs{compose: compose, docker: "/usr/bin/docker", buildx: buildx}); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join(op.dockerConfigDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"auths", "credHelpers", "credsStore"}) {
		t.Errorf("config.json keys = %v, want only auths, credHelpers and credsStore", keys)
	}
	for _, want := range []string{"registry.example.com", "other.example.com", "desktop", "gcloud"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("config.json lost %q: %s", want, raw)
		}
	}
	for _, banned := range []string{"remote", "swarm", "somewhere", "httpProxy", "PRIVATE"} {
		if strings.Contains(string(raw), banned) {
			t.Errorf("config.json carries %q: %s", banned, raw)
		}
	}
	if _, err := os.Lstat(filepath.Join(op.dockerConfigDir(), "contexts")); !os.IsNotExist(err) {
		t.Errorf("the scratch config has a contexts dir: %v", err)
	}
	for name, want := range map[string]string{"docker-compose": compose, "docker-buildx": buildx} {
		target, err := os.Readlink(filepath.Join(op.dockerConfigDir(), "cli-plugins", name))
		if err != nil || target != want {
			t.Errorf("cli-plugins/%s -> %q, %v; want %q", name, target, err, want)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(op.dockerConfigDir(), "cli-plugins"))
	if len(entries) != 2 {
		t.Errorf("cli-plugins has %d entries, want just compose and buildx", len(entries))
	}
}

func TestWriteDockerConfigEdges(t *testing.T) {
	useTmpBase(t)
	t.Run("no source config and standalone mode", func(t *testing.T) {
		op, err := newComposeOp("")
		if err != nil {
			t.Fatal(err)
		}
		defer op.Close()
		if err := op.writeDockerConfig("", sandboxExecs{compose: "/c"}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(op.dockerConfigDir(), "config.json")); err != nil {
			t.Error(err)
		}
		if _, err := os.Lstat(filepath.Join(op.dockerConfigDir(), "cli-plugins")); !os.IsNotExist(err) {
			t.Errorf("standalone mode has cli-plugins: %v", err)
		}
	})
	t.Run("unparseable source config fails", func(t *testing.T) {
		src := t.TempDir()
		mkfile(t, filepath.Join(src, "config.json"), []byte("{not json"), 0o600)
		op, err := newComposeOp("")
		if err != nil {
			t.Fatal(err)
		}
		defer op.Close()
		if err := op.writeDockerConfig(src, sandboxExecs{compose: "/c"}); err == nil {
			t.Fatal("an unparseable config was accepted")
		}
	})
}

// stackKey returns the physical key validateRequest would hand for rel.
func stackKey(t *testing.T, stacks, rel string) string {
	t.Helper()
	base, err := canonicalStackLockPath(stacks)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(base, rel)
}

// P2-1: the stack directory is pinned from the physical STACKS_DIR, one
// no-follow component at a time.
func TestPinStackDir(t *testing.T) {
	stacks := t.TempDir()
	for _, d := range []string{"app/web", "app/other", "sibling"} {
		if err := os.MkdirAll(filepath.Join(stacks, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cm := &ComposeManager{stacksDir: stacks}

	t.Run("names the validated directory", func(t *testing.T) {
		f, err := cm.pinStackDir(stackKey(t, stacks, "app/web"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		want, _ := os.Stat(filepath.Join(stacks, "app", "web"))
		if got, _ := f.Stat(); !os.SameFile(got, want) {
			t.Error("descriptor names a different directory than the stack")
		}
		if err := pinnedDirIs(f, filepath.Join(stacks, "app", "web")); err != nil {
			t.Errorf("pinnedDirIs on the unchanged path: %v", err)
		}
	})

	t.Run("a sibling swapped in after validation is caught", func(t *testing.T) {
		key := stackKey(t, stacks, "app/other")
		f, err := cm.pinStackDir(key)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		original, _ := f.Stat()
		// A workload that can rename inside the stack tree puts another stack
		// (an in-root sibling) at the validated path.
		path := filepath.Join(stacks, "app", "other")
		if err := os.Rename(path, path+".moved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(stacks, "sibling"), path); err != nil {
			t.Fatal(err)
		}
		if got, _ := f.Stat(); !os.SameFile(got, original) {
			t.Fatal("the descriptor moved with the swapped path")
		}
		err = pinnedDirIs(f, path)
		if err == nil || !strings.Contains(err.Error(), "changed") {
			t.Fatalf("pinnedDirIs = %v, want a changed-directory refusal", err)
		}
		// STACKS_DIR itself is no substitute either.
		if err := os.Rename(path, filepath.Join(stacks, "sibling")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(stacks, path); err != nil {
			t.Fatal(err)
		}
		if err := pinnedDirIs(f, path); err == nil {
			t.Fatal("a link to STACKS_DIR passed for the pinned stack")
		}
	})

	t.Run("a link at any component is refused", func(t *testing.T) {
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(stacks, "linkdir")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(outside, "inner"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, rel := range []string{"linkdir", "linkdir/inner"} {
			if f, err := cm.pinStackDir(stackKey(t, stacks, rel)); err == nil {
				_ = f.Close()
				t.Errorf("pinStackDir(%q) followed a link", rel)
			}
		}
	})

	t.Run("a FIFO at the path is refused without blocking", func(t *testing.T) {
		fifo := filepath.Join(stacks, "app", "fifo")
		if err := syscall.Mkfifo(fifo, 0o755); err != nil {
			t.Skipf("no FIFOs here: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			f, err := cm.pinStackDir(stackKey(t, stacks, "app/fifo"))
			if f != nil {
				_ = f.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Error("a FIFO was pinned as a stack directory")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("pinStackDir blocked on a FIFO")
		}
	})

	t.Run("a regular file, a missing path and a path outside STACKS_DIR are refused", func(t *testing.T) {
		mkfile(t, filepath.Join(stacks, "afile"), []byte("x"), 0o644)
		for _, key := range []string{stackKey(t, stacks, "afile"), stackKey(t, stacks, "missing"), stackKey(t, t.TempDir(), "x"), stackKey(t, stacks, "."), filepath.Join(stacks, "..")} {
			if f, err := cm.pinStackDir(key); err == nil {
				_ = f.Close()
				t.Errorf("pinStackDir(%q) succeeded", key)
			}
		}
		if _, err := cm.pinStackDir(stackKey(t, stacks, "missing")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a missing stack: err = %v, want os.ErrNotExist", err)
		}
	})
}

// P2-4: the scratch root and STACKS_DIR never overlap.
func TestScratchOverlapsStacks(t *testing.T) {
	stacks := t.TempDir()
	t.Run("disjoint", func(t *testing.T) {
		useTmpBase(t)
		if err := scratchOverlapsStacks(stacks); err != nil {
			t.Fatalf("scratchOverlapsStacks = %v for disjoint roots", err)
		}
	})
	t.Run("no stacks dir", func(t *testing.T) {
		if err := scratchOverlapsStacks(""); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("scratch inside STACKS_DIR", func(t *testing.T) {
		under := filepath.Join(stacks, "tmp")
		if err := os.MkdirAll(under, 0o755); err != nil {
			t.Fatal(err)
		}
		old := composeTmpBase
		composeTmpBase = func() string { return under }
		t.Cleanup(func() { composeTmpBase = old })
		if err := scratchOverlapsStacks(stacks); !errors.Is(err, errScratchOverlap) {
			t.Fatalf("err = %v, want errScratchOverlap", err)
		}
	})
	t.Run("STACKS_DIR inside scratch", func(t *testing.T) {
		base := t.TempDir()
		old := composeTmpBase
		composeTmpBase = func() string { return base }
		t.Cleanup(func() { composeTmpBase = old })
		inside := filepath.Join(base, composeScratchDir, "stacks")
		if err := os.MkdirAll(inside, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := scratchOverlapsStacks(inside); !errors.Is(err, errScratchOverlap) {
			t.Fatalf("err = %v, want errScratchOverlap", err)
		}
	})
	t.Run("the same directory through a link", func(t *testing.T) {
		base := t.TempDir()
		if err := os.Symlink(stacks, filepath.Join(base, composeScratchDir)); err != nil {
			t.Fatal(err)
		}
		old := composeTmpBase
		composeTmpBase = func() string { return base }
		t.Cleanup(func() { composeTmpBase = old })
		if err := scratchOverlapsStacks(stacks); !errors.Is(err, errScratchOverlap) {
			t.Fatalf("err = %v, want errScratchOverlap through a symlinked scratch root", err)
		}
	})
}

// Two concurrent operations on an overlapping configuration are both refused,
// before either creates a scratch dir.
func TestNewComposeOpRefusesAnOverlappingScratchRoot(t *testing.T) {
	stacks := t.TempDir()
	base := filepath.Join(stacks, "tmp")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	old := composeTmpBase
	composeTmpBase = func() string { return base }
	t.Cleanup(func() { composeTmpBase = old })

	errs := make(chan error, 2)
	for range 2 {
		go func() {
			op, err := newComposeOp(stacks)
			if op != nil {
				op.Close()
			}
			errs <- err
		}()
	}
	for range 2 {
		if err := <-errs; !errors.Is(err, errScratchOverlap) {
			t.Errorf("newComposeOp = %v, want errScratchOverlap", err)
		}
	}
	if _, err := os.Lstat(filepath.Join(base, composeScratchDir)); !os.IsNotExist(err) {
		t.Errorf("the scratch root was created inside STACKS_DIR: %v", err)
	}
}

// P2-7: the config the scratch Docker config is built from is read through a
// bounded, nonblocking descriptor.
func TestWriteDockerConfigReadsThroughTheBoundedReader(t *testing.T) {
	useTmpBase(t)
	t.Run("a FIFO config is refused without blocking", func(t *testing.T) {
		src := t.TempDir()
		if err := syscall.Mkfifo(filepath.Join(src, "config.json"), 0o600); err != nil {
			t.Skipf("no FIFOs here: %v", err)
		}
		op, err := newComposeOp("")
		if err != nil {
			t.Fatal(err)
		}
		defer op.Close()
		done := make(chan error, 1)
		go func() { done <- op.writeDockerConfig(src, sandboxExecs{compose: "/c"}) }()
		select {
		case err := <-done:
			if err == nil {
				t.Error("a FIFO config.json was accepted")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("writeDockerConfig blocked on a FIFO")
		}
	})
	t.Run("an oversized config is refused", func(t *testing.T) {
		src := t.TempDir()
		mkfile(t, filepath.Join(src, "config.json"), bytes.Repeat([]byte(" "), maxDockerConfigBytes+1), 0o600)
		op, err := newComposeOp("")
		if err != nil {
			t.Fatal(err)
		}
		defer op.Close()
		if err := op.writeDockerConfig(src, sandboxExecs{compose: "/c"}); err == nil || !strings.Contains(err.Error(), "larger than") {
			t.Fatalf("err = %v, want a size refusal", err)
		}
	})
}

func TestSweepComposeTmpDirs(t *testing.T) {
	base := useTmpBase(t)
	root := filepath.Join(base, composeScratchDir)
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-2 * time.Hour)

	mkdir := func(name string, mtime time.Time) string {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(p, "buildx"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return p
	}
	stale := mkdir("op-stale", old)
	staleToo := mkdir("op-stale2", now.Add(-61*time.Minute))
	young := mkdir("op-young", now.Add(-59*time.Minute))
	other := mkdir("other-prefix-stale", old)
	bare := mkdir("op-", old)
	live := mkdir("op-live", old)

	// An old dir whose lock is held by a live operation survives.
	lock, err := os.Open(live)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	// A symlink with the prefix pointing at a dir that must survive.
	victim := t.TempDir()
	mkfile(t, filepath.Join(victim, "keep"), []byte("x"), 0o644)
	link := filepath.Join(root, "op-link")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(victim, old, old)
	// A regular file with the prefix.
	file := filepath.Join(root, "op-file")
	mkfile(t, file, []byte("x"), 0o600)
	_ = os.Chtimes(file, old, old)

	// Lookalikes in the temp dir itself are not under the scratch root and are
	// never read, whatever their age (a stack volume mounted at one qualifies
	// for nothing).
	volume := filepath.Join(base, "portwing-compose-stacks")
	mkfile(t, filepath.Join(volume, "data"), []byte("precious"), 0o644)
	_ = os.Chtimes(volume, old, old)

	if got := sweepComposeTmpDirs(now); got != 2 {
		t.Fatalf("removed %d, want 2", got)
	}
	for _, p := range []string{stale, staleToo} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s survived", filepath.Base(p))
		}
	}
	for _, p := range []string{young, other, bare, live, file, filepath.Join(victim, "keep"), filepath.Join(volume, "data")} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s was removed: %v", p, err)
		}
	}
	if st, err := os.Lstat(link); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Errorf("symlink touched: %v %v", st, err)
	}

	// Once the operation ends the same dir is swept.
	_ = lock.Close()
	if got := sweepComposeTmpDirs(now); got != 1 {
		t.Fatalf("second sweep removed %d, want the released dir", got)
	}
}

func TestSweepComposeTmpDirsSkipsOtherUID(t *testing.T) {
	base := useTmpBase(t)
	root := filepath.Join(base, composeScratchDir)
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(root, "op-theirs")
	if err := os.Mkdir(p, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	oldUID := composeTmpUID
	composeTmpUID = func() int { return os.Getuid() + 1 }
	t.Cleanup(func() { composeTmpUID = oldUID })
	if got := sweepComposeTmpDirs(time.Now()); got != 0 {
		t.Fatalf("removed %d dirs owned by another uid", got)
	}
	if _, err := os.Lstat(p); err != nil {
		t.Fatalf("other-uid dir removed: %v", err)
	}
	// Sanity: same dir is removed once the uid matches.
	composeTmpUID = oldUID
	if got := sweepComposeTmpDirs(time.Now()); got != 1 {
		t.Fatalf("own-uid removal = %d, want 1", got)
	}
}

func TestSweepComposeTmpDirsRefusesAForeignRoot(t *testing.T) {
	base := useTmpBase(t)
	victim := t.TempDir()
	stale := filepath.Join(victim, "op-stale")
	if err := os.Mkdir(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	_ = os.Chtimes(stale, old, old)
	// The scratch root is a symlink to a dir holding something that looks stale.
	if err := os.Symlink(victim, filepath.Join(base, composeScratchDir)); err != nil {
		t.Fatal(err)
	}
	if got := sweepComposeTmpDirs(time.Now()); got != 0 {
		t.Fatalf("swept %d entries through a symlinked root", got)
	}
	if _, err := os.Lstat(stale); err != nil {
		t.Fatalf("entry behind the symlinked root removed: %v", err)
	}
}

// P2-13: a root that isn't private is not swept: another writer could change
// its entries between the checks and the removal.
func TestSweepComposeTmpDirsNeedsAPrivateRoot(t *testing.T) {
	for _, mode := range []os.FileMode{0o755, 0o770, 0o707} {
		base := useTmpBase(t)
		root := filepath.Join(base, composeScratchDir)
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(root, mode); err != nil { // #nosec G302 -- the test needs a loose directory mode.
			t.Fatal(err)
		}
		stale := filepath.Join(root, "op-stale")
		if err := os.Mkdir(stale, 0o700); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-3 * time.Hour)
		_ = os.Chtimes(stale, old, old)
		if got := sweepComposeTmpDirs(time.Now()); got != 0 {
			t.Errorf("mode %v: swept %d entries from a root that isn't 0700", mode, got)
		}
		if _, err := os.Lstat(stale); err != nil {
			t.Errorf("mode %v: the entry was removed: %v", mode, err)
		}
	}
}

func TestSweepComposeTmpDirsMissingRoot(t *testing.T) {
	old := composeTmpBase
	composeTmpBase = func() string { return filepath.Join(t.TempDir(), "absent") }
	t.Cleanup(func() { composeTmpBase = old })
	if got := sweepComposeTmpDirs(time.Now()); got != 0 {
		t.Fatalf("removed %d", got)
	}
}

// The removal never enters or deletes a directory on another device: a volume
// mounted inside a stale scratch dir is left alone. A mismatched device id
// stands in for the mount here.
func TestRemoveTreeInRootStopsAtAnotherDevice(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "tree")
	mkfile(t, filepath.Join(dir, "sub", "data"), []byte("precious"), 0o644)
	st, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	dev := uint64(st.Sys().(*syscall.Stat_t).Dev)
	root, err := os.OpenRoot(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	if err := removeTreeInRoot(root, "tree", dev+1); err == nil {
		t.Fatal("removal crossed onto another device")
	}
	if _, err := os.Stat(filepath.Join(dir, "sub", "data")); err != nil {
		t.Fatalf("data on another device was removed: %v", err)
	}
	if err := removeTreeInRoot(root, "tree", dev); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("tree survived: %v", err)
	}
}

// removeTreeInRoot deletes a symlink, not what it points at.
func TestRemoveTreeInRootDoesNotFollowSymlinks(t *testing.T) {
	victim := t.TempDir()
	mkfile(t, filepath.Join(victim, "keep"), []byte("x"), 0o644)
	parent := t.TempDir()
	dir := filepath.Join(parent, "tree")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Lstat(dir)
	root, err := os.OpenRoot(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if err := removeTreeInRoot(root, "tree", uint64(st.Sys().(*syscall.Stat_t).Dev)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(victim, "keep")); err != nil {
		t.Fatalf("symlink target was removed: %v", err)
	}
}
