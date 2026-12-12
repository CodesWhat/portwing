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
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/codeswhat/portwing/internal/sandbox"
)

// composeExecPolicyFD is the inherited descriptor the launcher reads its JSON
// policy from. The caller passes it as the first extra file of the child.
const composeExecPolicyFD = 3

// composeExecDebugEnv names the agent variable that asks for the policy paths
// the launcher skipped for not existing. The agent turns it into the policy's
// debug field, so the launcher itself never reads it; it is stripped from the
// environment of the program it execs whether it is set, empty or absent.
const composeExecDebugEnv = sandbox.DebugEnv

// maxComposeExecPolicy caps the policy read so a runaway writer can't fill
// memory before the launcher has restricted anything.
const maxComposeExecPolicy = 1 << 20

// composeExecRestrict is the sandbox call, swapped in tests so they can check
// what the launcher passes without sandboxing the test process.
var composeExecRestrict = sandbox.RestrictAndExecReport

// runComposeExec implements the hidden `portwing compose-exec` subcommand:
//
//	portwing compose-exec -- <program> [args...]
//
// It reads a JSON sandbox.Policy from descriptor 3, confines itself to that
// policy and execs the program. When the policy names a status descriptor
// (status_fd, the caller passes it as descriptor 5), the launcher marks it
// close-on-exec before anything else and, on any failure from there on, writes
// one line to it, the errno and the message, before it exits: a successful exec
// closes it with nothing written, which is how the caller learns the program
// started. A policy that can't be read still reports, when the status
// descriptor can be found in it. A descriptor the policy lists in read_exec_fds,
// read_fds or read_write_fds (the caller passes the stack directory as
// descriptor 4, in read_write_fds, and each approved executable from descriptor
// 6 on, in read_exec_fds) becomes a ReadExec, Read or ReadWrite rule and is closed, and every other inherited descriptor is marked close-on-exec, so
// nothing the launcher was started with reaches the program. It never runs the
// program unsandboxed: any
// setup failure exits non-zero with a short message, and the caller decides
// what to do about it. The subcommand is left out of the usage text on
// purpose. Usage errors exit 2, setup failures exit 1.
//
// openPolicy is only called once the arguments have checked out, so a usage
// error never touches descriptor 3, which is not ours to close when the
// subcommand was run by hand.
func runComposeExec(args []string, openPolicy func() io.Reader, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "--" {
		fmt.Fprintln(stderr, "portwing compose-exec: expected -- before the command")
		return 2
	}
	argv := args[1:]
	if len(argv) == 0 || argv[0] == "" {
		fmt.Fprintln(stderr, "portwing compose-exec: no command after --")
		return 2
	}

	policy := openPolicy()
	p, statusFD, err := readComposeExecPolicy(policy)
	// Close the policy descriptor before exec so it doesn't leak into the
	// program being launched.
	if closer, ok := policy.(io.Closer); ok {
		closer.Close()
	}
	status := openComposeExecStatus(statusFD)
	// fail reports the failure on the status descriptor as well as stderr, and
	// is the only way out of here but the exec.
	fail := func(err error) int {
		fmt.Fprintf(stderr, "portwing compose-exec: %v\n", err)
		status.report(err)
		return 1
	}
	if err != nil {
		return fail(err)
	}

	for _, group := range []struct {
		name string
		fds  []int
	}{{"read_exec_fds", p.ReadExecFDs}, {"read_fds", p.ReadFDs}, {"read_write_fds", p.ReadWriteFDs}} {
		for _, fd := range group.fds {
			if fd == composeExecPolicyFD {
				return fail(fmt.Errorf("invalid policy: %s names the policy descriptor %d", group.name, fd))
			}
		}
	}

	path, err := exec.LookPath(argv[0])
	if err != nil {
		return fail(err)
	}

	// The policy's debug field decides whether skipped paths are printed. The
	// debug variable never reaches the program, even when it is set to an empty
	// string, which Compose could tell apart from unset.
	env := withoutEnv(os.Environ(), composeExecDebugEnv)
	var onSkipped func([]string)
	if p.Debug {
		onSkipped = func(skipped []string) {
			fmt.Fprintf(stderr, "portwing compose-exec: skipped missing paths: %s\n", strings.Join(skipped, ", "))
		}
	}

	err = composeExecRestrict(p, path, argv, env, onSkipped)
	if errors.Is(err, sandbox.ErrUnavailable) {
		fmt.Fprintln(stderr, "portwing compose-exec: landlock is unavailable on this host")
		status.report(errors.New("landlock is unavailable on this host"))
	} else {
		fail(err)
	}
	return 1
}

// readComposeExecPolicy decodes exactly one JSON policy object from r. It also
// returns the policy's status descriptor, found leniently, so a policy that
// doesn't decode can still be reported on it.
func readComposeExecPolicy(r io.Reader) (sandbox.Policy, int, error) {
	var p sandbox.Policy
	if r == nil {
		return p, 0, errors.New("no policy descriptor")
	}
	data, err := io.ReadAll(io.LimitReader(r, maxComposeExecPolicy))
	var lenient struct {
		StatusFD int `json:"status_fd"`
	}
	_ = json.Unmarshal(data, &lenient)
	if err != nil {
		return p, lenient.StatusFD, fmt.Errorf("invalid policy: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return sandbox.Policy{}, lenient.StatusFD, fmt.Errorf("invalid policy: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return sandbox.Policy{}, lenient.StatusFD, errors.New("invalid policy: unexpected data after the JSON object")
	}
	return p, p.StatusFD, nil
}

// composeExecStatus is the descriptor a launcher failure is reported on. The
// zero value reports nothing.
type composeExecStatus struct{ f *os.File }

// openComposeExecStatus takes the inherited status descriptor and marks it
// close-on-exec, so the program the launcher execs doesn't inherit it and the
// caller sees end of file when that exec succeeds. A descriptor that isn't an
// inherited one (stdio, the policy's own, one that isn't open) is none.
func openComposeExecStatus(fd int) composeExecStatus {
	if fd < 3 || fd == composeExecPolicyFD {
		return composeExecStatus{}
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC); err != nil { // #nosec G115 -- fd is at least 3.
		return composeExecStatus{}
	}
	return composeExecStatus{f: os.NewFile(uintptr(fd), "compose-exec-status")} // #nosec G115 -- fd is at least 3.
}

// maxComposeExecStatus bounds the line written, well under a pipe's atomic
// write size, so the caller reads it whole.
const maxComposeExecStatus = 512

// report writes the failure as one line, "<errno> <message>", where errno is 0
// when the error carries none.
func (s composeExecStatus) report(err error) {
	if s.f == nil {
		return
	}
	var errno syscall.Errno
	code := 0
	if errors.As(err, &errno) {
		code = int(errno)
	}
	msg := strings.ReplaceAll(err.Error(), "\n", " ")
	if len(msg) > maxComposeExecStatus-16 {
		msg = msg[:maxComposeExecStatus-16]
	}
	_, _ = fmt.Fprintf(s.f, "%d %s\n", code, msg)
	_ = s.f.Close()
}

// composeExecPolicyFile wraps the inherited policy descriptor. A descriptor
// that isn't open surfaces as a read error, which the launcher reports.
func composeExecPolicyFile() io.Reader {
	return os.NewFile(composeExecPolicyFD, "compose-exec-policy")
}

// withoutEnv drops every NAME=value entry for name.
func withoutEnv(env []string, name string) []string {
	out := make([]string, 0, len(env))
	prefix := name + "="
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return out
}
