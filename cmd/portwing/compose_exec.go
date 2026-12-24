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

// composeExecStatusFD is the inherited descriptor the launcher reports its exec
// or a failure on, the third extra file of the child. It is fixed, not read from
// the policy, so a policy that can't be read or decoded can still be reported.
// It must match composeSandboxStatusFD in internal/docker.
const composeExecStatusFD = 5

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
// policy and execs the program. Before it reads the policy, the launcher marks
// the status descriptor (the fixed descriptor 5, the caller's status pipe)
// close-on-exec and, on any failure from there on, writes one line to it, the
// errno and the message, before it exits. A policy that can't be read or
// decoded, truncated JSON included, reports on it like any other failure. When
// the policy's status_fd names it (it can name no other), the launcher also
// writes sandbox.ExecMarker right before the exec, and refuses to exec if it
// can't: a successful exec then closes the descriptor after the marker, which
// is how the caller learns the program started. A launcher that dies without
// writing the marker reads as never started. One killed between the marker and
// the exec still reads as started.
//
// A descriptor the policy lists in read_exec_fds, read_fds or read_write_fds
// (the caller passes the stack directory as descriptor 4, in read_write_fds, and
// each approved executable from descriptor 6 on, in read_exec_fds) becomes a
// ReadExec, Read or ReadWrite rule and is closed, and every other inherited
// descriptor is marked close-on-exec, so nothing the launcher was started with
// reaches the program. It never runs the program unsandboxed: any
// setup failure exits non-zero with a short message, and the caller decides
// what to do about it. The subcommand is left out of the usage text on
// purpose. Usage errors exit 2, setup failures exit 1.
//
// openPolicy is only called once the arguments have checked out, so a usage
// error never touches descriptor 3, which is not ours to close when the
// subcommand was run by hand. statusFD is the status descriptor, 0 for none;
// main passes composeExecStatusFD.
func runComposeExec(args []string, openPolicy func() io.Reader, statusFD int, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "--" {
		fmt.Fprintln(stderr, "portwing compose-exec: expected -- before the command")
		return 2
	}
	argv := args[1:]
	if len(argv) == 0 || argv[0] == "" {
		fmt.Fprintln(stderr, "portwing compose-exec: no command after --")
		return 2
	}

	// The status descriptor is taken before the policy is read, so every failure
	// from here on, an unreadable policy included, can be reported on it.
	status := openComposeExecStatus(statusFD)
	policy := openPolicy()
	p, err := readComposeExecPolicy(policy)
	// Close the policy descriptor before exec so it doesn't leak into the
	// program being launched.
	if closer, ok := policy.(io.Closer); ok {
		if closeErr := closer.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close policy descriptor: %w", closeErr))
		}
	}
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

	if p.StatusFD != 0 && p.StatusFD != statusFD {
		return fail(fmt.Errorf("invalid policy: status_fd %d is not the status descriptor %d", p.StatusFD, statusFD))
	}
	for _, group := range []struct {
		name string
		fds  []int
	}{{"read_exec_fds", p.ReadExecFDs}, {"read_fds", p.ReadFDs}, {"read_write_fds", p.ReadWriteFDs}} {
		for _, fd := range group.fds {
			if fd == composeExecPolicyFD {
				return fail(fmt.Errorf("invalid policy: %s names the policy descriptor %d", group.name, fd))
			}
			if statusFD != 0 && fd == statusFD {
				return fail(fmt.Errorf("invalid policy: %s names the status descriptor %d", group.name, fd))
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

	// Only a policy that names status_fd has a reader waiting for the marker.
	// Without it (the compose loader's) descriptor 5 isn't the caller's, and may
	// be a file the launcher's own runtime opened.
	var beforeExec func() error
	if p.StatusFD != 0 {
		beforeExec = status.markExec
	}

	err = composeExecRestrict(p, path, argv, env, onSkipped, beforeExec)
	if errors.Is(err, sandbox.ErrUnavailable) {
		fmt.Fprintln(stderr, "portwing compose-exec: landlock is unavailable on this host")
		status.report(errors.New("landlock is unavailable on this host"))
	} else {
		fail(err)
	}
	return 1
}

// decodePolicy is readComposeExecPolicy over bytes already in memory, the fuzz
// target's entry point.
func decodePolicy(b []byte) (sandbox.Policy, error) {
	return readComposeExecPolicy(bytes.NewReader(b))
}

// readComposeExecPolicy decodes exactly one JSON policy object from r. It does
// not judge the paths or descriptors: sandbox.RestrictAndExecReport validates
// the policy before it restricts anything.
func readComposeExecPolicy(r io.Reader) (sandbox.Policy, error) {
	var p sandbox.Policy
	if r == nil {
		return p, errors.New("no policy descriptor")
	}
	limited := &io.LimitedReader{R: r, N: maxComposeExecPolicy + 1}
	dec := json.NewDecoder(limited)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, fmt.Errorf("invalid policy: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) || limited.N == 0 {
		return p, errors.New("invalid policy: unexpected data after the JSON object")
	}
	return p, nil
}

// composeExecStatus is the descriptor the launcher's exec or failure is
// reported on. The zero value reports nothing.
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

// markExec writes the marker that says the exec is the launcher's next step. It
// leaves the descriptor open: the exec closes it, and a failed exec still has
// to report on it. It is only used when the policy names the descriptor, so one
// that couldn't be opened is an error: an unmarked exec reads as never started,
// and the caller would undo files Compose is using.
func (s composeExecStatus) markExec() error {
	if s.f == nil {
		return errors.New("write the exec marker: the status descriptor is not open")
	}
	if _, err := io.WriteString(s.f, sandbox.ExecMarker); err != nil {
		return fmt.Errorf("write the exec marker: %w", err)
	}
	return nil
}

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
