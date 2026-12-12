// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/sandbox"
)

// benchLauncherPolicy is a policy of the size a Compose run gets.
func benchLauncherPolicy() sandbox.Policy {
	var pol sandbox.Policy
	for i := range 24 {
		pol.ReadExec = append(pol.ReadExec, fmt.Sprintf("/usr/lib/x86_64-linux-gnu/libexample%02d.so.1", i))
	}
	pol.ReadExec = append(pol.ReadExec, "/usr/local/bin/docker", "/usr/libexec/docker/cli-plugins/docker-compose", "/usr/libexec/docker/cli-plugins/docker-buildx")
	pol.Read = []string{"/etc/ssl/certs", "/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf", "/etc/localtime", "/usr/share/zoneinfo", "/etc/ld.so.cache"}
	pol.ReadWrite = []string{"/dev/null", "/tmp/portwing-compose/op-123456789"}
	pol.ReadWriteFDs = []int{4}
	pol.UnixSockets = []string{"/var/run/docker.sock"}
	pol.StatusFD = composeExecStatusFD
	return pol
}

// BenchmarkComposeExecLauncher is the launcher's own work before it would
// restrict itself: read and decode the policy, check its descriptors, look up
// the program and strip the environment. The Landlock call is stubbed out, so
// this is everything but the kernel. What Landlock adds needs a Linux kernel
// with it (the CI Integration job).
func BenchmarkComposeExecLauncher(b *testing.B) {
	data, err := json.Marshal(benchLauncherPolicy())
	if err != nil {
		b.Fatal(err)
	}
	old := composeExecRestrict
	composeExecRestrict = func(sandbox.Policy, string, []string, []string, func([]string)) error { return nil }
	b.Cleanup(func() { composeExecRestrict = old })
	args := []string{"--", "/bin/sh", "-c", "true"}
	b.ReportAllocs()
	for b.Loop() {
		runComposeExec(args, func() io.Reader { return bytes.NewReader(data) }, 0, io.Discard)
	}
}

// BenchmarkComposeExecPolicyDecode is the strict decode alone.
func BenchmarkComposeExecPolicyDecode(b *testing.B) {
	data, err := json.Marshal(benchLauncherPolicy())
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := readComposeExecPolicy(bytes.NewReader(data)); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkComposeLoad is `portwing compose-load` without the process: decode
// the request, run the guard on a stack and encode the plan.
func BenchmarkComposeLoad(b *testing.B) {
	stacks, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stacks, "app"), 0o755); err != nil {
		b.Fatal(err)
	}
	compose := "services:\n  web:\n    image: nginx:stable\n    ports:\n      - \"8080:80\"\n"
	if err := os.WriteFile(filepath.Join(stacks, "app", "compose.yaml"), []byte(compose), 0o600); err != nil {
		b.Fatal(err)
	}
	req, err := json.Marshal(docker.ComposeLoadRequest{StacksDir: stacks, StackDir: "app", ProjectName: "app-1234567890"})
	if err != nil {
		b.Fatal(err)
	}
	env := []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent"}
	b.ReportAllocs()
	for b.Loop() {
		var out bytes.Buffer
		if code := runComposeLoad(nil, bytes.NewReader(req), &out, io.Discard, env); code != 0 {
			b.Fatalf("exit %d", code)
		}
	}
}

// BenchmarkComposeExecSpawn is the launcher as a process, started the way the
// agent starts it: policy on descriptor 3, status pipe on 5. Without Landlock
// the launcher reports that it is unavailable and exits, so this is process
// start, runtime init, policy decode and the failure report, and it is a floor
// for the confined run, not a measure of it.
func BenchmarkComposeExecSpawn(b *testing.B) {
	dir := b.TempDir()
	bin := filepath.Join(dir, "portwing")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		b.Skipf("building the agent: %v\n%s", err, out)
	}
	data, err := json.Marshal(benchLauncherPolicy())
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		pr, pw, err := os.Pipe()
		if err != nil {
			b.Fatal(err)
		}
		sr, sw, err := os.Pipe()
		if err != nil {
			b.Fatal(err)
		}
		go func() { _, _ = pw.Write(data); _ = pw.Close() }()
		// Descriptor 4 is the stack directory.
		stack, err := os.Open(dir)
		if err != nil {
			b.Fatal(err)
		}
		cmd := exec.Command(bin, "compose-exec", "--", "/bin/sh", "-c", "true")
		cmd.ExtraFiles = []*os.File{pr, stack, sw}
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		_ = cmd.Run()
		for _, f := range []*os.File{pr, sr, sw, stack} {
			_ = f.Close()
		}
	}
}
