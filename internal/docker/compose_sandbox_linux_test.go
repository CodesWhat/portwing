// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/sandbox"
)

// fakeComposeSource is a stand-in Compose that reports what it can reach. It is
// a static Go binary so the policy needs no loader paths for it.
const fakeComposeSource = `package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func main() {
	// Descriptors the launcher was started with (the policy on 3, the stack
	// directory on 4) must be gone by the time Compose runs.
	var open []int
	for fd := 3; fd < 32; fd++ {
		if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0); e == 0 {
			open = append(open, fd)
		}
	}
	fmt.Printf("openfds=%%v\n", open)

	probe := func(name, path string) {
		_, err := os.ReadFile(path)
		switch {
		case err == nil:
			fmt.Printf("%%s=ok\n", name)
		case os.IsPermission(err):
			fmt.Printf("%%s=denied\n", name)
		default:
			fmt.Printf("%%s=error %%v\n", name, err)
		}
	}
	probe("inside", %[1]q)
	probe("outside", %[2]q)
	probe("dockerconfig", filepath.Join(os.Getenv("DOCKER_CONFIG"), "config.json"))
	err := os.WriteFile(filepath.Join(os.Getenv("TMPDIR"), "scratch"), []byte("x"), 0o600)
	fmt.Printf("tmpwrite=%%v\n", err == nil)
	fmt.Printf("tmpdir=%%s\n", os.Getenv("TMPDIR"))
}
`

func goBuild(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("go", append([]string{"build"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %v: %v\n%s", args, err, out)
	}
}

// TestComposeSandboxRealLauncher runs a fake Compose through the real
// `portwing compose-exec` launcher and the real Landlock probe. It skips on
// hosts without Landlock (macOS, the NAS's 4.4 kernel); CI's runners have it.
func TestComposeSandboxRealLauncher(t *testing.T) {
	abi, ok := sandbox.Probe()
	if !ok {
		t.Skip("Landlock is unavailable on this host")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH")
	}
	_, thisFile, _, _ := runtime.Caller(0)
	repoRoot := filepath.Join(filepath.Dir(thisFile), "..", "..")

	stacks := t.TempDir()
	stack := filepath.Join(stacks, "app")
	mkStack(t, stack)
	marker := filepath.Join(t.TempDir(), "marker")
	mkfile(t, marker, []byte("secret"), 0o600)

	bin := t.TempDir()
	self := filepath.Join(bin, "portwing")
	goBuild(t, repoRoot, "-o", self, "./cmd/portwing")
	src := t.TempDir()
	mkfile(t, filepath.Join(src, "go.mod"), []byte("module fakecompose\n\ngo 1.21\n"), 0o644)
	mkfile(t, filepath.Join(src, "main.go"), []byte(fmt.Sprintf(fakeComposeSource, filepath.Join(stack, "compose.yaml"), marker)), 0o644)
	fake := filepath.Join(bin, "fake-compose")
	goBuild(t, src, "-o", fake, ".")

	run := func(t *testing.T, mode string) (resp *ComposeResponse, tmpBase string) {
		t.Helper()
		tmpBase = useTmpBase(t)
		oldExe := sandboxExecutable
		sandboxExecutable = func() (string, error) { return self, nil }
		t.Cleanup(func() { sandboxExecutable = oldExe })
		captureSlog(t)
		cm := (&ComposeManager{stacksDir: stacks, composeBin: fake}).WithSandbox(mode)
		resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up"})
		if err != nil {
			t.Fatal(err)
		}
		return resp, tmpBase
	}
	mustRun := func(t *testing.T, mode string) (out string, tmpBase string) {
		t.Helper()
		resp, tmpBase := run(t, mode)
		if !resp.Success {
			t.Fatalf("Execute failed: %s\n%s", resp.Error, resp.Output)
		}
		return resp.Output, tmpBase
	}

	// Below ABI 3 the kernel can't confine truncate, so required mode refuses
	// the operation and auto runs the sandbox as a partial one. Both are
	// checked on the kernel the test runs on.
	boundaryMode := "required"
	if abi < sandbox.FullConfinementABI {
		boundaryMode = "auto"
		t.Run("required is refused on ABI "+fmt.Sprint(abi), func(t *testing.T) {
			resp, tmpBase := run(t, "required")
			if resp.Success || !strings.Contains(resp.Error, "sandbox is required but unavailable") {
				t.Fatalf("resp = %+v, want the required-mode refusal", resp)
			}
			if entries, _ := os.ReadDir(filepath.Join(tmpBase, composeScratchDir)); len(entries) != 0 {
				t.Errorf("scratch dirs left behind by a refused operation: %v", entries)
			}
		})
	}

	t.Run(boundaryMode+" runs inside the boundary", func(t *testing.T) {
		out, tmpBase := mustRun(t, boundaryMode)
		for _, want := range []string{"inside=ok", "outside=denied", "tmpwrite=true", "dockerconfig=ok", "openfds=[]"} {
			if !strings.Contains(out, want) {
				t.Errorf("output lacks %q:\n%s", want, out)
			}
		}
		entries, err := os.ReadDir(filepath.Join(tmpBase, composeScratchDir))
		if err != nil || len(entries) != 0 {
			t.Errorf("scratch root = %v, %v: the compose scratch dir wasn't removed", entries, err)
		}
	})

	t.Run("off reads outside the stack", func(t *testing.T) {
		out, _ := mustRun(t, "off")
		if !strings.Contains(out, "outside=ok") {
			t.Errorf("output lacks outside=ok:\n%s", out)
		}
	})
}
