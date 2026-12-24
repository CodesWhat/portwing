// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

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

// BenchmarkComposeExecLauncher is the launcher's own work on the way to its
// exec: read and decode the policy, check its descriptors, look up the program,
// strip the environment and write the exec marker. The sandbox call is stubbed,
// so this is everything but the kernel. A real exec never returns, so the stub
// returns an error, and the failure report that follows is timed too. So is the
// duplicate of /dev/null that stands in for the inherited status pipe, which
// the launcher closes each time. Both are a few system calls.
func BenchmarkComposeExecLauncher(b *testing.B) {
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = null.Close() })
	newStatus := func() int {
		fd, err := unix.FcntlInt(null.Fd(), unix.F_DUPFD, 100)
		if err != nil {
			b.Fatal(err)
		}
		return fd
	}
	statusFD := newStatus()
	if err := unix.Close(statusFD); err != nil {
		b.Fatal(err)
	}
	pol := benchLauncherPolicy()
	pol.StatusFD = statusFD
	data, err := json.Marshal(pol)
	if err != nil {
		b.Fatal(err)
	}
	errStubExec := errors.New("stub exec")
	marked := 0
	old := composeExecRestrict
	composeExecRestrict = func(_ sandbox.Policy, _ string, _, _ []string, _ func([]string), beforeExec func() error) error {
		if beforeExec == nil {
			return errors.New("no exec marker hook")
		}
		if err := beforeExec(); err != nil {
			return err
		}
		marked++
		return errStubExec
	}
	b.Cleanup(func() { composeExecRestrict = old })
	args := []string{"--", "/bin/sh", "-c", "true"}
	b.ReportAllocs()
	for b.Loop() {
		if fd := newStatus(); fd != statusFD {
			b.Fatalf("status descriptor %d, want %d", fd, statusFD)
		}
		before := marked
		code := runComposeExec(args, func() io.Reader { return bytes.NewReader(data) }, statusFD, io.Discard)
		if code != 1 || marked != before+1 {
			b.Fatalf("exit %d, exec marker written %d times", code, marked-before)
		}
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
		// A refusal exits 0 too.
		if !bytes.Contains(out.Bytes(), []byte(`"plan":`)) {
			b.Fatalf("no plan: %s", out.String())
		}
	}
}

// BenchmarkComposeExecSpawn is the launcher as a process, started the way the
// agent starts it: policy on descriptor 3, stack directory on 4, status pipe on
// 5. Where Landlock is available this is the whole confined run of a shell that
// does nothing. Elsewhere the launcher reports that it is unavailable and
// exits, so it is process start, runtime init, policy decode and the report.
// The two aren't comparable, so the sub-benchmark's name says which one ran.
func BenchmarkComposeExecSpawn(b *testing.B) {
	dir := b.TempDir()
	bin := filepath.Join(dir, "portwing")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		b.Fatalf("building the agent: %v\n%s", err, out)
	}
	pol := benchLauncherPolicy()
	// The shell and its libraries.
	pol.ReadExec = append(pol.ReadExec, "/bin", "/usr", "/lib", "/lib64")
	data, err := json.Marshal(pol)
	if err != nil {
		b.Fatal(err)
	}
	stack, err := os.Open(dir)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = stack.Close() })
	_, confined := sandbox.Probe()
	name := "unavailable"
	if confined {
		name = "confined"
	}
	b.Run(name, func(b *testing.B) {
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
			// The policy is far smaller than the pipe buffer.
			if _, err := pw.Write(data); err != nil {
				b.Fatal(err)
			}
			if err := pw.Close(); err != nil {
				b.Fatal(err)
			}
			var stderr bytes.Buffer
			cmd := exec.Command(bin, "compose-exec", "--", "/bin/sh", "-c", "true")
			cmd.ExtraFiles = []*os.File{pr, stack, sw}
			cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
			cmd.Stderr = &stderr
			runErr := cmd.Run()
			_ = sw.Close()
			status, err := io.ReadAll(sr)
			if err != nil {
				b.Fatal(err)
			}
			_ = pr.Close()
			_ = sr.Close()
			if confined {
				if runErr != nil || string(status) != sandbox.ExecMarker {
					b.Fatalf("confined run: %v, status %q, stderr %s", runErr, status, stderr.String())
				}
			} else if cmd.ProcessState.ExitCode() != 1 || !bytes.Contains(status, []byte("landlock is unavailable")) {
				b.Fatalf("unconfined host: %v, status %q, stderr %s", runErr, status, stderr.String())
			}
		}
	})
}
