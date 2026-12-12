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
// policy and execs the program. A descriptor the policy lists in read_fds or
// read_write_fds (the caller passes the stack directory as descriptor 4, in
// read_write_fds) becomes a Read or ReadWrite rule and is closed, and every other inherited descriptor is marked close-on-exec, so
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
	p, err := readComposeExecPolicy(policy)
	// Close the policy descriptor before exec so it doesn't leak into the
	// program being launched.
	if closer, ok := policy.(io.Closer); ok {
		closer.Close()
	}
	if err != nil {
		fmt.Fprintf(stderr, "portwing compose-exec: %v\n", err)
		return 1
	}

	for _, group := range []struct {
		name string
		fds  []int
	}{{"read_fds", p.ReadFDs}, {"read_write_fds", p.ReadWriteFDs}} {
		for _, fd := range group.fds {
			if fd == composeExecPolicyFD {
				fmt.Fprintf(stderr, "portwing compose-exec: invalid policy: %s names the policy descriptor %d\n", group.name, fd)
				return 1
			}
		}
	}

	path, err := exec.LookPath(argv[0])
	if err != nil {
		fmt.Fprintf(stderr, "portwing compose-exec: %v\n", err)
		return 1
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
	} else {
		fmt.Fprintf(stderr, "portwing compose-exec: %v\n", err)
	}
	return 1
}

// decodePolicy decodes and validates a policy held in memory. It is
// readComposeExecPolicy without the reader, and the fuzz target's entry point.
func decodePolicy(b []byte) (sandbox.Policy, error) {
	return readComposeExecPolicy(bytes.NewReader(b))
}

// readComposeExecPolicy decodes exactly one JSON policy object from r and
// rejects one the sandbox would refuse (an empty or relative path, a
// descriptor below 3), so a bad policy fails here with the launcher's own
// message.
func readComposeExecPolicy(r io.Reader) (sandbox.Policy, error) {
	var p sandbox.Policy
	if r == nil {
		return p, errors.New("no policy descriptor")
	}
	dec := json.NewDecoder(io.LimitReader(r, maxComposeExecPolicy))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, fmt.Errorf("invalid policy: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return p, errors.New("invalid policy: unexpected data after the JSON object")
	}
	if err := p.Validate(); err != nil {
		return sandbox.Policy{}, fmt.Errorf("invalid policy: %w", err)
	}
	return p, nil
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
