// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/codeswhat/portwing/internal/sandbox"
)

func reader(s string) func() io.Reader {
	return func() io.Reader { return strings.NewReader(s) }
}

type composeExecCall struct {
	policy     sandbox.Policy
	argv0      string
	argv       []string
	env        []string
	onSkipped  func([]string)
	beforeExec func() error
}

// stubComposeExecRestrict swaps in a recorder that returns err instead of
// sandboxing the test process. It returns a pointer to the recorded call, nil
// until the launcher reaches the sandbox.
func stubComposeExecRestrict(t *testing.T, err error) **composeExecCall {
	t.Helper()
	var got *composeExecCall
	old := composeExecRestrict
	composeExecRestrict = func(p sandbox.Policy, argv0 string, argv, env []string, onSkipped func([]string), beforeExec func() error) error {
		got = &composeExecCall{p, argv0, argv, env, onSkipped, beforeExec}
		return err
	}
	t.Cleanup(func() { composeExecRestrict = old })
	return &got
}

func TestComposeExecPassesPolicyAndArgv(t *testing.T) {
	call := stubComposeExecRestrict(t, errors.New("stub exec"))
	var stderr bytes.Buffer
	policy := `{"read_exec":["/usr/bin/docker"],"read":["/etc/ssl"],"read_write":["/dev/null"]}`

	code := runComposeExec([]string{"--", "/bin/sh", "-c", "true"}, reader(policy), 0, &stderr)

	if code != 1 || !strings.Contains(stderr.String(), "stub exec") {
		t.Fatalf("code %d stderr %q, want exit 1 carrying the sandbox error", code, stderr.String())
	}
	if *call == nil {
		t.Fatal("the sandbox was never invoked")
	}
	want := sandbox.Policy{ReadExec: []string{"/usr/bin/docker"}, Read: []string{"/etc/ssl"}, ReadWrite: []string{"/dev/null"}}
	if !reflect.DeepEqual((*call).policy, want) {
		t.Errorf("policy = %+v, want %+v", (*call).policy, want)
	}
	if (*call).argv0 != "/bin/sh" || !reflect.DeepEqual((*call).argv, []string{"/bin/sh", "-c", "true"}) {
		t.Errorf("argv0 %q argv %q, want /bin/sh and the full argv after --", (*call).argv0, (*call).argv)
	}
	if (*call).onSkipped != nil {
		t.Error("onSkipped set without the debug env var")
	}
}

func TestComposeExecRejectsMissingSeparator(t *testing.T) {
	call := stubComposeExecRestrict(t, nil)
	for name, args := range map[string][]string{
		"no args":            {},
		"command, no --":     {"/bin/sh", "-c", "true"},
		"-- not first":       {"/bin/sh", "--", "true"},
		"flag instead of --": {"-x", "/bin/sh"},
	} {
		var stderr bytes.Buffer
		if code := runComposeExec(args, reader(`{}`), 0, &stderr); code != 2 {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
		if !strings.Contains(stderr.String(), "expected --") {
			t.Errorf("%s: stderr %q, want a message about the missing --", name, stderr.String())
		}
	}
	if *call != nil {
		t.Error("the sandbox ran despite a usage error")
	}
}

func TestComposeExecRejectsEmptyCommand(t *testing.T) {
	call := stubComposeExecRestrict(t, nil)
	for _, args := range [][]string{{"--"}, {"--", ""}} {
		var stderr bytes.Buffer
		if code := runComposeExec(args, reader(`{}`), 0, &stderr); code != 2 {
			t.Errorf("args %q: exit %d, want 2", args, code)
		}
		if !strings.Contains(stderr.String(), "no command after --") {
			t.Errorf("args %q: stderr %q", args, stderr.String())
		}
	}
	if *call != nil {
		t.Error("the sandbox ran with no command")
	}
}

func TestComposeExecRejectsBadPolicy(t *testing.T) {
	cases := map[string]string{
		"malformed json":  `{"read":`,
		"empty input":     ``,
		"not an object":   `["/etc"]`,
		"wrong type":      `{"read":"/etc"}`,
		"unknown field":   `{"read":["/etc"],"write":["/tmp"]}`,
		"trailing object": `{"read":["/etc"]}{"read":["/"]}`,
		"trailing text":   `{"read":["/etc"]} nope`,
	}
	for name, policy := range cases {
		call := stubComposeExecRestrict(t, nil)
		var stderr bytes.Buffer
		code := runComposeExec([]string{"--", "/bin/sh"}, reader(policy), 0, &stderr)
		if code != 1 {
			t.Errorf("%s: exit %d, want 1", name, code)
		}
		if !strings.Contains(stderr.String(), "invalid policy") {
			t.Errorf("%s: stderr %q, want an invalid policy message", name, stderr.String())
		}
		if *call != nil {
			t.Errorf("%s: the sandbox ran with a bad policy", name)
		}
	}
}

func TestComposeExecMissingPolicyDescriptor(t *testing.T) {
	call := stubComposeExecRestrict(t, nil)
	var stderr bytes.Buffer
	if code := runComposeExec([]string{"--", "/bin/sh"}, func() io.Reader { return nil }, 0, &stderr); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "no policy descriptor") {
		t.Errorf("stderr %q", stderr.String())
	}
	if *call != nil {
		t.Error("the sandbox ran without a policy")
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("bad descriptor") }

func TestComposeExecUnreadablePolicy(t *testing.T) {
	call := stubComposeExecRestrict(t, nil)
	var stderr bytes.Buffer
	if code := runComposeExec([]string{"--", "/bin/sh"}, func() io.Reader { return errReader{} }, 0, &stderr); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "bad descriptor") || *call != nil {
		t.Errorf("stderr %q, sandbox called: %v", stderr.String(), *call != nil)
	}
}

func TestComposeExecUnknownCommand(t *testing.T) {
	call := stubComposeExecRestrict(t, nil)
	var stderr bytes.Buffer
	code := runComposeExec([]string{"--", "/nonexistent/portwing-compose-exec-test"}, reader(`{}`), 0, &stderr)
	if code != 1 || *call != nil {
		t.Errorf("exit %d, sandbox called: %v; want exit 1 and no sandbox", code, *call != nil)
	}
}

func TestComposeExecUnavailableNeverRunsUnsandboxed(t *testing.T) {
	stubComposeExecRestrict(t, sandbox.ErrUnavailable)
	var stderr bytes.Buffer
	code := runComposeExec([]string{"--", "/bin/sh"}, reader(`{}`), 0, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "unavailable") {
		t.Errorf("code %d stderr %q, want exit 1 and an unavailable message", code, stderr.String())
	}
}

func TestComposeExecDebugReportsSkippedPaths(t *testing.T) {
	t.Setenv(composeExecDebugEnv, "1")
	call := stubComposeExecRestrict(t, errors.New("stub exec"))
	var stderr bytes.Buffer
	runComposeExec([]string{"--", "/bin/sh"}, reader(`{"debug":true}`), 0, &stderr)

	if *call == nil || (*call).onSkipped == nil {
		t.Fatal("onSkipped not set with debug in the policy")
	}
	if !(*call).policy.Debug {
		t.Error("the policy's debug field did not reach the sandbox call")
	}
	for _, kv := range (*call).env {
		if strings.HasPrefix(kv, composeExecDebugEnv+"=") {
			t.Errorf("debug variable leaked into the exec'd environment: %q", kv)
		}
	}
	(*call).onSkipped([]string{"/a", "/b"})
	if !strings.Contains(stderr.String(), "skipped missing paths: /a, /b") {
		t.Errorf("stderr %q, want the skipped paths", stderr.String())
	}
}

// The debug decision travels in the policy. The launcher's own environment
// can't turn it on, so a variable the agent already stripped or the guard
// never saw has no say.
func TestComposeExecDebugVariableAloneDoesNotEnableDebug(t *testing.T) {
	t.Setenv(composeExecDebugEnv, "1")
	call := stubComposeExecRestrict(t, errors.New("stub exec"))
	var stderr bytes.Buffer
	runComposeExec([]string{"--", "/bin/sh"}, reader(`{}`), 0, &stderr)

	if *call == nil {
		t.Fatal("the sandbox was never invoked")
	}
	if (*call).onSkipped != nil {
		t.Error("onSkipped set from the environment variable alone")
	}
	for _, kv := range (*call).env {
		if strings.HasPrefix(kv, composeExecDebugEnv+"=") {
			t.Errorf("debug variable leaked into the exec'd environment: %q", kv)
		}
	}
}

// An explicitly empty debug variable still has to go: Compose could tell it
// apart from an unset one.
func TestComposeExecStripsEmptyDebugVariable(t *testing.T) {
	t.Setenv(composeExecDebugEnv, "")
	call := stubComposeExecRestrict(t, errors.New("stub exec"))
	var stderr bytes.Buffer
	runComposeExec([]string{"--", "/bin/sh"}, reader(`{}`), 0, &stderr)

	if *call == nil {
		t.Fatal("the sandbox was never invoked")
	}
	if (*call).onSkipped != nil {
		t.Error("onSkipped set for an empty debug variable")
	}
	for _, kv := range (*call).env {
		if strings.HasPrefix(kv, composeExecDebugEnv+"=") {
			t.Errorf("empty debug variable leaked into the exec'd environment: %q", kv)
		}
	}
}

func TestComposeExecPassesReadFDs(t *testing.T) {
	call := stubComposeExecRestrict(t, errors.New("stub exec"))
	var stderr bytes.Buffer
	code := runComposeExec([]string{"--", "/bin/sh"}, reader(`{"read_fds":[4],"unix_sockets":["/run/docker.sock"]}`), 0, &stderr)
	if code != 1 || *call == nil {
		t.Fatalf("code %d, sandbox called %v; stderr %q", code, *call != nil, stderr.String())
	}
	if !reflect.DeepEqual((*call).policy.ReadFDs, []int{4}) || !reflect.DeepEqual((*call).policy.UnixSockets, []string{"/run/docker.sock"}) {
		t.Errorf("policy = %+v, want read_fds [4] and the socket", (*call).policy)
	}
}

func TestComposeExecPassesReadExecFDs(t *testing.T) {
	call := stubComposeExecRestrict(t, errors.New("stub exec"))
	var stderr bytes.Buffer
	code := runComposeExec([]string{"--", "/bin/sh"}, reader(`{"read_exec_fds":[6,7]}`), 0, &stderr)
	if code != 1 || *call == nil {
		t.Fatalf("code %d, sandbox called %v; stderr %q", code, *call != nil, stderr.String())
	}
	if !reflect.DeepEqual((*call).policy.ReadExecFDs, []int{6, 7}) {
		t.Errorf("policy = %+v, want read_exec_fds [6 7]", (*call).policy)
	}
}

func TestComposeExecRejectsPolicyDescriptorInReadExecFDs(t *testing.T) {
	call := stubComposeExecRestrict(t, nil)
	var stderr bytes.Buffer
	code := runComposeExec([]string{"--", "/bin/sh"}, reader(`{"read_exec_fds":[3]}`), 0, &stderr)
	if code != 1 || *call != nil || !strings.Contains(stderr.String(), "policy descriptor") {
		t.Errorf("code %d, sandbox called %v, stderr %q; want a refusal before the sandbox", code, *call != nil, stderr.String())
	}
}

func TestComposeExecPassesReadWriteFDs(t *testing.T) {
	call := stubComposeExecRestrict(t, errors.New("stub exec"))
	var stderr bytes.Buffer
	code := runComposeExec([]string{"--", "/bin/sh"}, reader(`{"read_write_fds":[4]}`), 0, &stderr)
	if code != 1 || *call == nil {
		t.Fatalf("code %d, sandbox called %v; stderr %q", code, *call != nil, stderr.String())
	}
	if !reflect.DeepEqual((*call).policy.ReadWriteFDs, []int{4}) {
		t.Errorf("policy = %+v, want read_write_fds [4]", (*call).policy)
	}
}

func TestComposeExecRejectsPolicyDescriptorInReadWriteFDs(t *testing.T) {
	call := stubComposeExecRestrict(t, nil)
	var stderr bytes.Buffer
	code := runComposeExec([]string{"--", "/bin/sh"}, reader(`{"read_write_fds":[3]}`), 0, &stderr)
	if code != 1 || *call != nil || !strings.Contains(stderr.String(), "policy descriptor") {
		t.Errorf("code %d, sandbox called %v, stderr %q; want a refusal before the sandbox", code, *call != nil, stderr.String())
	}
}

func TestComposeExecRejectsPolicyDescriptorInReadFDs(t *testing.T) {
	call := stubComposeExecRestrict(t, nil)
	var stderr bytes.Buffer
	code := runComposeExec([]string{"--", "/bin/sh"}, reader(`{"read_fds":[3]}`), 0, &stderr)
	if code != 1 || *call != nil || !strings.Contains(stderr.String(), "policy descriptor") {
		t.Errorf("code %d, sandbox called %v, stderr %q; want a refusal before the sandbox", code, *call != nil, stderr.String())
	}
}

type closeTracker struct {
	io.Reader
	closed *bool
	err    error
}

func (c *closeTracker) Close() error {
	*c.closed = true
	return c.err
}

func TestComposeExecClosesPolicyDescriptorBeforeExec(t *testing.T) {
	call := stubComposeExecRestrict(t, errors.New("stub exec"))
	closed := false
	var stderr bytes.Buffer
	runComposeExec([]string{"--", "/bin/sh"}, func() io.Reader { return &closeTracker{Reader: strings.NewReader(`{}`), closed: &closed} }, 0, &stderr)
	if *call == nil || !closed {
		t.Errorf("sandbox called: %v, policy closed: %v; want both so fd 3 can't leak into the child", *call != nil, closed)
	}
}

func TestComposeExecStopsIfPolicyDescriptorCannotClose(t *testing.T) {
	call := stubComposeExecRestrict(t, errors.New("stub exec"))
	closed := false
	var stderr bytes.Buffer
	policy := &closeTracker{Reader: strings.NewReader(`{}`), closed: &closed, err: errors.New("close failed")}
	code := runComposeExec([]string{"--", "/bin/sh"}, func() io.Reader { return policy }, 0, &stderr)
	if !closed || *call != nil || code != 1 || !strings.Contains(stderr.String(), "close policy descriptor: close failed") {
		t.Fatalf("close attempted = %t, sandbox called = %t, exit = %d, stderr = %q", closed, *call != nil, code, stderr.String())
	}
}

func TestComposeExecDispatchedFromRunButHiddenFromUsage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"portwing", "compose-exec"}, strings.NewReader(""), &stdout, &stderr); code != 2 {
		t.Errorf("exit %d, want 2 for a missing --; stderr %q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "compose-exec") {
		t.Errorf("stderr %q, want the compose-exec usage error", stderr.String())
	}

	var help bytes.Buffer
	printUsage(&help)
	if strings.Contains(help.String(), "compose-exec") {
		t.Errorf("usage text mentions the hidden subcommand:\n%s", help.String())
	}
}

func TestWithoutEnv(t *testing.T) {
	got := withoutEnv([]string{"A=1", "PORTWING_X=1", "PORTWING_XY=2", "B=PORTWING_X=3"}, "PORTWING_X")
	want := []string{"A=1", "PORTWING_XY=2", "B=PORTWING_X=3"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("withoutEnv = %q, want %q", got, want)
	}
}

// statusPipe returns a descriptor for the launcher's status pipe, a duplicate of
// the write end so the launcher can close its own, and the read end.
func statusPipe(t *testing.T) (fd int, read *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	dup, err := unix.FcntlInt(w.Fd(), unix.F_DUPFD, 10)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	t.Cleanup(func() { _ = r.Close() })
	return dup, r
}

func readStatus(t *testing.T, r *os.File) string {
	t.Helper()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestComposeExecReportsAFailureOnTheStatusDescriptor(t *testing.T) {
	fd, r := statusPipe(t)
	stubComposeExecRestrict(t, fmt.Errorf("add rule: %w", syscall.ENOSYS))
	var stderr bytes.Buffer
	code := runComposeExec([]string{"--", "/bin/sh"}, reader(fmt.Sprintf(`{"status_fd":%d}`, fd)), fd, &stderr)
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	want := fmt.Sprintf("%d add rule: %v\n", int(syscall.ENOSYS), syscall.ENOSYS)
	if got := readStatus(t, r); got != want {
		t.Fatalf("status = %q, want %q", got, want)
	}
}

func TestComposeExecMarksTheStatusDescriptorCloseOnExec(t *testing.T) {
	fd, r := statusPipe(t)
	var flags int
	old := composeExecRestrict
	composeExecRestrict = func(sandbox.Policy, string, []string, []string, func([]string), func() error) error {
		var err error
		flags, err = unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
		if err != nil {
			t.Error(err)
		}
		return errors.New("stub exec")
	}
	t.Cleanup(func() { composeExecRestrict = old })
	var stderr bytes.Buffer
	runComposeExec([]string{"--", "/bin/sh"}, reader(fmt.Sprintf(`{"status_fd":%d}`, fd)), fd, &stderr)
	if flags&unix.FD_CLOEXEC == 0 {
		t.Fatal("the status descriptor was still inheritable when the launcher reached its exec")
	}
	if got := readStatus(t, r); !strings.HasSuffix(got, " stub exec\n") {
		t.Fatalf("status = %q", got)
	}
}

func TestComposeExecReportsAPolicyThatCantBeDecoded(t *testing.T) {
	fd, r := statusPipe(t)
	call := stubComposeExecRestrict(t, nil)
	var stderr bytes.Buffer
	code := runComposeExec([]string{"--", "/bin/sh"}, reader(fmt.Sprintf(`{"status_fd":%d,"nonsense":true}`, fd)), fd, &stderr)
	if code != 1 || *call != nil {
		t.Fatalf("exit %d, sandbox called %v", code, *call != nil)
	}
	if got := readStatus(t, r); !strings.Contains(got, "invalid policy") {
		t.Fatalf("status = %q, want the decoding failure", got)
	}
}

func TestComposeExecReportsALauncherSetupFailureBeforeTheSandbox(t *testing.T) {
	fd, r := statusPipe(t)
	call := stubComposeExecRestrict(t, nil)
	var stderr bytes.Buffer
	code := runComposeExec([]string{"--", "/nonexistent/portwing-compose-exec-test"}, reader(fmt.Sprintf(`{"status_fd":%d}`, fd)), fd, &stderr)
	if code != 1 || *call != nil {
		t.Fatalf("exit %d, sandbox called %v", code, *call != nil)
	}
	if got := readStatus(t, r); !strings.Contains(got, "portwing-compose-exec-test") {
		t.Fatalf("status = %q, want the lookup failure", got)
	}
}

func TestComposeExecReportsAnUnavailableSandbox(t *testing.T) {
	fd, r := statusPipe(t)
	stubComposeExecRestrict(t, sandbox.ErrUnavailable)
	var stderr bytes.Buffer
	runComposeExec([]string{"--", "/bin/sh"}, reader(fmt.Sprintf(`{"status_fd":%d}`, fd)), fd, &stderr)
	if got := readStatus(t, r); !strings.Contains(got, "landlock is unavailable") {
		t.Fatalf("status = %q", got)
	}
}

func TestComposeExecIgnoresAStatusDescriptorItCantUse(t *testing.T) {
	for _, fd := range []int{0, 1, 2, composeExecPolicyFD, 9999, -1} {
		if s := openComposeExecStatus(fd); s.f != nil {
			t.Errorf("fd %d was taken as a status descriptor", fd)
		}
	}
	// Reporting on none writes nothing and doesn't panic.
	composeExecStatus{}.report(errors.New("nobody to tell"))
}

func TestComposeExecRejectsAPolicyThatNamesAnotherStatusDescriptor(t *testing.T) {
	fd, r := statusPipe(t)
	call := stubComposeExecRestrict(t, nil)
	var stderr bytes.Buffer
	code := runComposeExec([]string{"--", "/bin/sh"}, reader(`{"status_fd":7}`), fd, &stderr)
	if code != 1 || *call != nil {
		t.Fatalf("exit %d, sandbox called %v", code, *call != nil)
	}
	if got := readStatus(t, r); !strings.Contains(got, "status_fd 7 is not the status descriptor") {
		t.Fatalf("status = %q", got)
	}
}

func TestComposeExecRejectsAReadDescriptorThatIsTheStatusDescriptor(t *testing.T) {
	fd, r := statusPipe(t)
	call := stubComposeExecRestrict(t, nil)
	var stderr bytes.Buffer
	code := runComposeExec([]string{"--", "/bin/sh"}, reader(fmt.Sprintf(`{"read_write_fds":[%d]}`, fd)), fd, &stderr)
	if code != 1 || *call != nil {
		t.Fatalf("exit %d, sandbox called %v", code, *call != nil)
	}
	if got := readStatus(t, r); !strings.Contains(got, "names the status descriptor") {
		t.Fatalf("status = %q", got)
	}
}

// helperEnv makes TestComposeExecHelperProcess run the launcher as this test
// binary's own process, with the descriptors the caller passed it.
const helperEnv = "PORTWING_TEST_COMPOSE_EXEC_HELPER"

func TestComposeExecHelperProcess(t *testing.T) {
	if os.Getenv(helperEnv) != "1" {
		t.Skip("runs only as the launcher, in a child process")
	}
	os.Exit(run([]string{"portwing", "compose-exec", "--", "/bin/sh", "-c", "true"}, nil, os.Stdout, os.Stderr))
}

// runLauncherProcess runs the launcher in a child process the way the agent
// does: the policy on descriptor 3 and the status pipe on descriptor 5, both
// real pipes. It writes policy to the policy pipe, closes it, and returns what
// the launcher wrote to the status pipe and its exit code.
func runLauncherProcess(t *testing.T, policy string) (status string, code int) {
	t.Helper()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	sr, sw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stack, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stack.Close(); _ = sr.Close() })

	cmd := exec.Command(os.Args[0], "-test.run=^TestComposeExecHelperProcess$") // #nosec G204,G702 -- the test binary re-run as the launcher.
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	// Descriptor 3 is the policy, 4 the stack directory and 5 the status pipe.
	cmd.ExtraFiles = []*os.File{pr, stack, sw}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The launcher's copies are the only ones left open, so the status pipe
	// reads end of file when it exits.
	_ = pr.Close()
	_ = sw.Close()
	if _, err := pw.WriteString(policy); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	data, err := io.ReadAll(sr)
	if err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	var exit *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exit):
		code = exit.ExitCode()
	default:
		t.Fatal(err)
	}
	t.Logf("launcher stderr: %s", stderr.String())
	return string(data), code
}

func TestComposeExecReportsAPolicyReadFailureOnTheFixedStatusDescriptor(t *testing.T) {
	for name, policy := range map[string]string{
		"truncated JSON":      `{"read":["/etc","/usr/li`,
		"an unknown field":    `{"nonsense":true}`,
		"a stray second JSON": `{} {}`,
		"an empty policy":     ``,
	} {
		t.Run(name, func(t *testing.T) {
			status, code := runLauncherProcess(t, policy)
			if code != 1 {
				t.Fatalf("exit %d, want 1", code)
			}
			if !strings.Contains(status, "invalid policy") || !strings.HasSuffix(status, "\n") {
				t.Fatalf("status = %q, want the policy failure as one line", status)
			}
		})
	}
}

// A long, multi-line failure is flattened to one line and cut to the status
// bound, so the caller reads it whole from a single pipe write.
func TestComposeExecTruncatesALongFailureOnTheStatusDescriptor(t *testing.T) {
	fd, r := statusPipe(t)
	long := strings.Repeat("x", 2*maxComposeExecStatus)
	stubComposeExecRestrict(t, errors.New("first line\n"+long))
	var stderr bytes.Buffer
	if code := runComposeExec([]string{"--", "/bin/sh"}, reader(fmt.Sprintf(`{"status_fd":%d}`, fd)), fd, &stderr); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	got := readStatus(t, r)
	if !strings.HasPrefix(got, "0 first line xxx") {
		t.Fatalf("status = %.40q, want the newline flattened and no errno", got)
	}
	if !strings.HasSuffix(got, "x\n") || len(got) > maxComposeExecStatus {
		t.Fatalf("status is %d bytes, want at most %d ending in one newline", len(got), maxComposeExecStatus)
	}
	if strings.Count(got, "\n") != 1 {
		t.Fatalf("status = %q, want exactly one line", got)
	}
}

// The failure message is cut to exactly maxComposeExecStatus-16 bytes, which
// leaves room for the errno and the newline; a shorter one is written whole.
func TestComposeExecStatusLineBoundIsExact(t *testing.T) {
	const bound = maxComposeExecStatus - 16
	for _, n := range []int{bound - 1, bound, bound + 1, maxComposeExecStatus, maxComposeExecStatus + 17} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			fd, r := statusPipe(t)
			stubComposeExecRestrict(t, errors.New(strings.Repeat("x", n)))
			var stderr bytes.Buffer
			if code := runComposeExec([]string{"--", "/bin/sh"}, reader(fmt.Sprintf(`{"status_fd":%d}`, fd)), fd, &stderr); code != 1 {
				t.Fatalf("exit %d, want 1", code)
			}
			want := "0 " + strings.Repeat("x", min(n, bound)) + "\n"
			if got := readStatus(t, r); got != want {
				t.Fatalf("status for a %d byte message is %d bytes, want %d", n, len(got), len(want))
			}
		})
	}
}

// The cut lands on a rune boundary, so a multi-byte character that straddles
// the bound is left out whole. Bytes that were never valid UTF-8 are cut at the
// bound.
func TestComposeExecStatusLineIsCutAtARuneBoundary(t *testing.T) {
	const bound = maxComposeExecStatus - 16
	x := func(n int) string { return strings.Repeat("x", n) }
	stray := strings.Repeat("\x80", bound+8)
	type cut struct{ name, msg, want string }
	cases := []cut{
		{"invalid continuation bytes", stray, stray[:bound]},
		{"incomplete sequence", x(bound-2) + "\xe2\x82" + x(8), x(bound-2) + "\xe2\x82"},
		{"stray byte at the bound", x(bound-1) + "\x80\x80" + x(8), x(bound-1) + "\x80"},
	}
	for _, r := range []string{"é", "€", "😀"} {
		for start := bound - len(r); start <= bound; start++ {
			want := x(start)
			if start+len(r) <= bound {
				want += r + x(bound-start-len(r))
			}
			cases = append(cases, cut{fmt.Sprintf("%s at %d", r, start), x(start) + r + x(8), want})
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fd, r := statusPipe(t)
			stubComposeExecRestrict(t, errors.New(tc.msg))
			var stderr bytes.Buffer
			if code := runComposeExec([]string{"--", "/bin/sh"}, reader(fmt.Sprintf(`{"status_fd":%d}`, fd)), fd, &stderr); code != 1 {
				t.Fatalf("exit %d, want 1", code)
			}
			if got, want := readStatus(t, r), "0 "+tc.want+"\n"; got != want {
				t.Fatalf("status is %d bytes ending %q, want %d ending %q", len(got), got[max(0, len(got)-8):], len(want), want[len(want)-8:])
			}
		})
	}
}

// The marker is on the pipe before the exec is attempted, without closing the
// descriptor, so a failed exec appends its failure line after it.
func TestComposeExecWritesTheMarkerBeforeExec(t *testing.T) {
	fd, r := statusPipe(t)
	old := composeExecRestrict
	composeExecRestrict = func(_ sandbox.Policy, _ string, _, _ []string, _ func([]string), beforeExec func() error) error {
		if beforeExec == nil {
			t.Error("a policy that names status_fd got no beforeExec")
			return syscall.ENOENT
		}
		if err := beforeExec(); err != nil {
			t.Error(err)
		}
		buf := make([]byte, maxComposeExecStatus)
		n, err := r.Read(buf)
		if err != nil || string(buf[:n]) != sandbox.ExecMarker {
			t.Errorf("status before the exec = %q, %v, want the marker", buf[:n], err)
		}
		return syscall.ENOENT
	}
	t.Cleanup(func() { composeExecRestrict = old })
	var stderr bytes.Buffer
	if code := runComposeExec([]string{"--", "/bin/sh"}, reader(fmt.Sprintf(`{"status_fd":%d}`, fd)), fd, &stderr); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	want := fmt.Sprintf("%d %v\n", int(syscall.ENOENT), syscall.ENOENT)
	if got := readStatus(t, r); got != want {
		t.Fatalf("status after the failed exec = %q, want %q", got, want)
	}
}

func TestComposeExecRefusesTheExecWhenTheMarkerCantBeWritten(t *testing.T) {
	fd, r := statusPipe(t)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	var markErr error
	old := composeExecRestrict
	composeExecRestrict = func(_ sandbox.Policy, _ string, _, _ []string, _ func([]string), beforeExec func() error) error {
		markErr = beforeExec()
		return markErr
	}
	t.Cleanup(func() { composeExecRestrict = old })
	var stderr bytes.Buffer
	if code := runComposeExec([]string{"--", "/bin/sh"}, reader(fmt.Sprintf(`{"status_fd":%d}`, fd)), fd, &stderr); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !errors.Is(markErr, syscall.EPIPE) || !strings.Contains(stderr.String(), "write the exec marker") {
		t.Fatalf("beforeExec = %v, stderr = %q, want the failed marker write", markErr, stderr.String())
	}
}

// A policy without status_fd, the compose loader's, has no reader for the
// marker: descriptor 5 isn't the caller's and is left alone.
func TestComposeExecWritesNoMarkerWithoutAStatusFD(t *testing.T) {
	fd, r := statusPipe(t)
	call := stubComposeExecRestrict(t, errors.New("stub exec"))
	var stderr bytes.Buffer
	runComposeExec([]string{"--", "/bin/sh"}, reader(`{}`), fd, &stderr)
	if *call == nil || (*call).beforeExec != nil {
		t.Fatal("a policy without status_fd got a beforeExec hook")
	}
	if got := readStatus(t, r); strings.HasPrefix(got, sandbox.ExecMarker) {
		t.Fatalf("status = %q, want no marker", got)
	}
}

// A named status descriptor that isn't open refuses the exec, since the caller
// would read an unmarked one as never started.
func TestComposeExecMarkerNeedsAnOpenStatusDescriptor(t *testing.T) {
	if err := (composeExecStatus{}).markExec(); err == nil || !strings.Contains(err.Error(), "not open") {
		t.Fatalf("markExec with no status descriptor = %v, want a refusal", err)
	}
}

// Through a real exec, the status pipe holds the marker and then ends, and
// nothing at all for a policy without status_fd.
func TestComposeExecProcessStatusAcrossARealExec(t *testing.T) {
	if _, ok := sandbox.Probe(); !ok {
		t.Skip("needs Landlock")
	}
	for name, tc := range map[string]struct{ policy, want string }{
		"status_fd named":    {`{"read_exec":["/"],"status_fd":5}`, sandbox.ExecMarker},
		"no status_fd named": {`{"read_exec":["/"]}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			status, code := runLauncherProcess(t, tc.policy)
			if code != 0 || status != tc.want {
				t.Fatalf("exit %d, status = %q, want 0 and %q", code, status, tc.want)
			}
		})
	}
}
