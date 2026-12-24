// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"debug/elf"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/sandbox"
)

// benchGuardCompose is a compose file with n services, each with an image, an
// environment, a port, a relative bind mount and a relative env_file, so the
// guard has paths to resolve and check.
func benchGuardCompose(n int) string {
	var sb strings.Builder
	sb.WriteString("services:\n")
	for i := range n {
		fmt.Fprintf(&sb, "  svc%03d:\n    image: nginx:stable\n    environment:\n      A: \"1\"\n      B: \"${HOME:-x}\"\n    ports:\n      - \"%d:80\"\n    volumes:\n      - ./data:/data\n    env_file:\n      - ./svc.env\n", i, 10000+i)
	}
	return sb.String()
}

// benchGuardStack makes a stacks directory whose stack "app" has a compose file
// with n services plus the files it names.
func benchGuardStack(b testing.TB, n int) (stacks string, cm *ComposeManager) {
	b.Helper()
	stacks = benchStacksDir(b, 1)
	stack := filepath.Join(stacks, "app")
	if err := os.WriteFile(filepath.Join(stack, "compose.yaml"), []byte(benchGuardCompose(n)), 0o640); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stack, "svc.env"), []byte("X=1\n"), 0o640); err != nil {
		b.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(stack, "data"), 0o750); err != nil {
		b.Fatal(err)
	}
	return stacks, &ComposeManager{stacksDir: stacks, composeBin: benchFakeCompose(b)}
}

// benchGuardName is the nameFor Execute hands the guard.
func benchGuardName(cm *ComposeManager) composeNameFor {
	return func(g *composeGuard, files []string) (string, error) {
		declared, err := g.declaresName(files)
		if err != nil {
			return "", err
		}
		return cm.projectNameGiven(context.Background(), "app", g.real, declared)
	}
}

// benchNativeScripts has elfInspect take the shell scripts with these base
// names for native executables, which the sandbox policy requires.
func benchNativeScripts(b testing.TB, names ...string) {
	b.Helper()
	old := elfInspect
	elfInspect = func(path string) (elfLoaderInfo, error) {
		info, err := old(path)
		if slices.Contains(names, filepath.Base(path)) {
			info.script = false
		}
		return info, err
	}
	b.Cleanup(func() { elfInspect = old })
}

// benchPinnedStack is the stack "app" pinned as Execute pins it.
func benchPinnedStack(b testing.TB, cm *ComposeManager, req ComposeRequest) *os.File {
	b.Helper()
	key, err := cm.validateRequest(req)
	if err != nil {
		b.Fatal(err)
	}
	stack, err := cm.pinStackDir(key)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = stack.Close() })
	return stack
}

// BenchmarkGuardLoad is the compose input guard on one stack: the in-process
// load Execute runs when the sandbox is off, and the confined-child path with
// the launcher replaced by a shell script that applies no Landlock, through a
// stub loader that answers at once and through the real `portwing compose-load`.
func BenchmarkGuardLoad(b *testing.B) {
	benchQuietLog(b)
	req := ComposeRequest{StackName: "app", Operation: "up"}
	for _, n := range []int{1, 50} {
		b.Run(fmt.Sprintf("in_process/services=%d", n), func(b *testing.B) {
			_, cm := benchGuardStack(b, n)
			stack := benchPinnedStack(b, cm, req)
			env := cm.buildEnv()
			nameFor := benchGuardName(cm)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := cm.guardComposeInputsPinned(context.Background(), req, env, stack, nameFor); err != nil {
					b.Fatal(err)
				}
			}
		})
	}

	// The confined path. self stands in for the agent executable: Execute runs
	// `<self> compose-exec -- <self> compose-load`.
	for _, loader := range []string{"stub_loader", "real_loader"} {
		b.Run("confined/"+loader+"/services=1", func(b *testing.B) {
			_, cm := benchGuardStack(b, 1)
			dir := b.TempDir()
			self := filepath.Join(dir, "self")
			switch loader {
			case "stub_loader":
				plan := ComposeLoadResponse{Plan: &ComposeLoadPlan{
					ProjectDir:  filepath.Join(cm.stacksDir, "app"),
					ProjectName: deriveProjectName("app"),
					Files:       []string{filepath.Join(cm.stacksDir, "app", "compose.yaml")},
				}}
				out, err := json.Marshal(plan)
				if err != nil {
					b.Fatal(err)
				}
				script := "#!/bin/sh\ncat <&3 >/dev/null\ncat >/dev/null\nprintf '%s' '" + string(out) + "'\n"
				if err := os.WriteFile(self, []byte(script), 0o755); err != nil {
					b.Fatal(err)
				}
			case "real_loader":
				pw := benchBuildPortwing(b, dir)
				script := "#!/bin/sh\ncase \"$1\" in\n" +
					"compose-exec) cat <&3 >/dev/null; shift 2; exec \"$@\" ;;\n" +
					"compose-load) exec '" + pw + "' compose-load ;;\n" +
					"esac\nexit 1\n"
				if err := os.WriteFile(self, []byte(script), 0o755); err != nil {
					b.Fatal(err)
				}
			}
			cm.sandbox = composeSandbox{configured: true, info: ComposeSandboxInfo{Mode: ComposeSandboxAuto, Active: true}, self: self}
			benchNativeScripts(b, "self")
			stack := benchPinnedStack(b, cm, req)
			env := cm.buildEnv()
			nameFor := benchGuardName(cm)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := cm.guardPlan(context.Background(), req, env, stack, nameFor); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// benchBuildPortwing builds the agent into dir and returns its path.
func benchBuildPortwing(b testing.TB, dir string) string {
	b.Helper()
	bin := filepath.Join(dir, "portwing")
	cmd := exec.Command("go", "build", "-o", bin, "github.com/codeswhat/portwing/cmd/portwing")
	if out, err := cmd.CombinedOutput(); err != nil {
		b.Fatalf("building the agent: %v\n%s", err, out)
	}
	return bin
}

// BenchmarkPolicyBuild is each piece of the Landlock policy an operation
// builds: the Compose run's policy, the loader's, the dynamic-loader walk and
// the policy's JSON.
func BenchmarkPolicyBuild(b *testing.B) {
	benchQuietLog(b)
	b.Run("sandbox_policy", func(b *testing.B) {
		cm := &ComposeManager{stacksDir: benchStacksDir(b, 1), composeBin: benchFakeCompose(b)}
		benchNativeScripts(b, "docker-compose")
		id, err := cm.verifyHostCompose()
		if err != nil {
			b.Fatal(err)
		}
		args := sandboxPolicyArgs{scratch: b.TempDir(), stackFD: composeSandboxStackFD, sockets: []string{"/var/run/docker.sock"}, compose: &id}
		b.ReportAllocs()
		for b.Loop() {
			_, execs, err := cm.sandboxPolicy(args)
			if err != nil {
				b.Fatal(err)
			}
			if execs.compose == "" || len(execs.files) == 0 {
				b.Fatal("the policy resolved no Compose executable")
			}
			execs.close()
		}
	})

	b.Run("loader_policy", func(b *testing.B) {
		cm := &ComposeManager{stacksDir: benchStacksDir(b, 1), composeBin: benchFakeCompose(b)}
		self := filepath.Join(b.TempDir(), "self")
		if err := os.WriteFile(self, []byte("#!/bin/sh\n"), 0o755); err != nil {
			b.Fatal(err)
		}
		cm.sandbox = composeSandbox{configured: true, info: ComposeSandboxInfo{Active: true}, self: self}
		benchNativeScripts(b, "self")
		b.ReportAllocs()
		for b.Loop() {
			if _, err := cm.loadSandboxPolicy(composeSandboxStackFD); err != nil {
				b.Fatal(err)
			}
		}
	})

	// The dynamic-loader walk on a synthetic dynamic binary that needs 12
	// libraries, each of which needs libc: the stat and glob work of
	// loaderFiles with the ELF reads stubbed, since the files here are plain.
	b.Run("loader_files/synthetic_12_libs", func(b *testing.B) {
		root := b.TempDir()
		libdir := filepath.Join(root, "usr", "lib", "x86_64-linux-gnu")
		if err := os.MkdirAll(libdir, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "lib64"), 0o755); err != nil {
			b.Fatal(err)
		}
		interp := filepath.Join(root, "lib64", "ld-linux-x86-64.so.2")
		var needed []string
		write := func(p string) {
			if err := os.WriteFile(p, []byte("x"), 0o755); err != nil {
				b.Fatal(err)
			}
		}
		write(interp)
		write(filepath.Join(libdir, "libc.so.6"))
		for i := range 11 {
			name := fmt.Sprintf("lib%02d.so.1", i)
			write(filepath.Join(libdir, name))
			needed = append(needed, name)
		}
		needed = append(needed, "libc.so.6")
		bin := filepath.Join(root, "usr", "bin", "agent")
		if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
			b.Fatal(err)
		}
		write(bin)
		oldRoot, oldInspect := systemRoot, elfInspect
		systemRoot = root
		elfInspect = func(path string) (elfLoaderInfo, error) {
			info := elfLoaderInfo{class: elf.ELFCLASS64, machine: elf.EM_X86_64}
			switch {
			case path == bin:
				info.interp, info.needed = "/lib64/ld-linux-x86-64.so.2", needed
			case filepath.Base(path) != "libc.so.6":
				info.needed = []string{"libc.so.6"}
			}
			return info, nil
		}
		b.Cleanup(func() { systemRoot, elfInspect = oldRoot, oldInspect })
		// The interpreter, libc and the other 11 libraries.
		if execPaths, _, err := loaderFiles([]string{bin}); err != nil || len(execPaths) < 13 {
			b.Fatalf("loaderFiles = %d files, %v", len(execPaths), err)
		}
		b.ReportAllocs()
		for b.Loop() {
			if _, _, err := loaderFiles([]string{bin}); err != nil {
				b.Fatal(err)
			}
		}
	})

	// The test binary: a real ELF with real libraries on Linux, a non-ELF no-op
	// on macOS.
	b.Run("loader_files/test_binary", func(b *testing.B) {
		self, err := os.Executable()
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		for b.Loop() {
			if _, _, err := loaderFiles([]string{self}); err != nil {
				b.Fatal(err)
			}
		}
	})

	// A policy of the size a Compose run gets: the three executables, about
	// twenty loader files and the read paths.
	b.Run("policy_json", func(b *testing.B) {
		var pol sandbox.Policy
		for i := range 24 {
			pol.ReadExec = append(pol.ReadExec, fmt.Sprintf("/usr/lib/x86_64-linux-gnu/libexample%02d.so.1", i))
		}
		pol.ReadExec = append(pol.ReadExec, "/usr/local/bin/docker", "/usr/libexec/docker/cli-plugins/docker-compose", "/usr/libexec/docker/cli-plugins/docker-buildx")
		pol.Read = []string{"/etc/ssl/certs", "/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf", "/etc/localtime", "/usr/share/zoneinfo", "/etc/ld.so.cache"}
		pol.ReadWrite = []string{"/dev/null", "/tmp/portwing-compose/op-123456789"}
		pol.ReadWriteFDs = []int{composeSandboxStackFD}
		pol.UnixSockets = []string{"/var/run/docker.sock"}
		pol.StatusFD = composeSandboxStatusFD
		b.ReportAllocs()
		for b.Loop() {
			if _, err := json.Marshal(pol); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkSandboxOp is the per-operation pieces of the sandbox setup that need
// no Landlock: the scratch dir, its Docker config, and the pinned stack
// directory.
func BenchmarkSandboxOp(b *testing.B) {
	benchQuietLog(b)
	oldBase := composeTmpBase
	base, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	composeTmpBase = func() string { return base }
	b.Cleanup(func() { composeTmpBase = oldBase })

	stacks := benchStacksDir(b, 1)
	// Creating the scratch dir and removing it again.
	b.Run("new_compose_op", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			op, err := newComposeOp(stacks)
			if err != nil {
				b.Fatal(err)
			}
			op.Close()
		}
	})
	b.Run("write_docker_config", func(b *testing.B) {
		op, err := newComposeOp(stacks)
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(op.Close)
		src := b.TempDir()
		if err := os.WriteFile(filepath.Join(src, "config.json"), []byte(`{"auths":{"registry.example.com":{"auth":"dTpw"}}}`), 0o600); err != nil {
			b.Fatal(err)
		}
		execs := sandboxExecs{compose: "/usr/bin/docker-compose"}
		// The config dir is created exclusively, so each write needs a fresh op
		// dir. They're made a batch at a time: stopping the timer on every
		// iteration costs far more than the write and made the result noisy.
		ops := make([]composeOp, 128)
		for i := range ops {
			ops[i].dir = filepath.Join(op.dir, fmt.Sprintf("it%03d", i))
		}
		next := len(ops)
		b.ReportAllocs()
		for b.Loop() {
			if next == len(ops) {
				b.StopTimer()
				for i := range ops {
					if err := os.RemoveAll(ops[i].dir); err != nil {
						b.Fatal(err)
					}
					if err := os.Mkdir(ops[i].dir, 0o700); err != nil {
						b.Fatal(err)
					}
				}
				next = 0
				b.StartTimer()
			}
			if err := ops[next].writeDockerConfig(src, execs); err != nil {
				b.Fatal(err)
			}
			next++
		}
	})
	b.Run("pin_stack_dir", func(b *testing.B) {
		cm := &ComposeManager{stacksDir: stacks}
		key, err := cm.validateRequest(ComposeRequest{StackName: "app", Operation: "up"})
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		for b.Loop() {
			f, err := cm.pinStackDir(key)
			if err != nil {
				b.Fatal(err)
			}
			if err := pinnedDirIs(f, key); err != nil {
				b.Fatal(err)
			}
			_ = f.Close()
		}
	})
}

// BenchmarkExecuteAdmission is what Execute does before it touches the stack,
// with the stack lock alone as the control: validation, the lock chain, the
// unresolved-journal check, and the identity check of the Compose binary.
func BenchmarkExecuteAdmission(b *testing.B) {
	benchQuietLog(b)
	stacks := benchStacksDir(b, 1)
	cm := &ComposeManager{stacksDir: stacks, composeBin: benchFakeCompose(b)}
	cm.WithTxnDir(b.TempDir())
	req := ComposeRequest{StackName: "app", Operation: "up"}
	key, err := cm.validateRequest(req)
	if err != nil {
		b.Fatal(err)
	}
	b.Run("validate_request", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := cm.validateRequest(req); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("lock_stack_only", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			unlock, err := cm.lockStack(context.Background(), key)
			if err != nil {
				b.Fatal(err)
			}
			unlock()
		}
	})
	b.Run("lock_stack_admitted", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			unlock, err := cm.lockStackAdmitted(context.Background(), key)
			if err != nil {
				b.Fatal(err)
			}
			unlock()
		}
	})
	b.Run("verify_host_compose", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := cm.verifyHostCompose(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("verify_compose_identity", func(b *testing.B) {
		id, err := cm.verifyHostCompose()
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		for b.Loop() {
			if err := cm.verifyComposeIdentity(id); err != nil {
				b.Fatal(err)
			}
		}
	})
}
