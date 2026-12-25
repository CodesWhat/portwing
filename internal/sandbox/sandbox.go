// SPDX-License-Identifier: MIT

// Package sandbox restricts a child process's filesystem access with Landlock
// before it execs. The launcher applies the ruleset to its own thread and then
// execs from that same thread, so the new program starts inside the domain and
// cannot leave it. It is Linux only; other platforms report unavailable.
package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
)

// ErrUnavailable means Landlock cannot be used on this host: a non-Linux
// platform, a kernel older than 5.13, or Landlock missing from the LSM list.
// Callers decide whether to run unsandboxed; this package never does.
var ErrUnavailable = errors.New("sandbox: landlock is unavailable")

// Policy lists the filesystem paths the sandboxed process may touch. Anything
// not under one of these paths is denied. Paths that don't exist are skipped.
type Policy struct {
	// ReadExec grants read_file, read_dir and execute.
	ReadExec []string `json:"read_exec,omitempty"`
	// Read grants read_file and read_dir.
	Read []string `json:"read,omitempty"`
	// ReadWrite grants the rights to read, create, write, truncate, rename and
	// remove files and dirs. It does not grant execute, creating character or
	// block device nodes, or connecting to sockets: a writable path is never a
	// place to run something from.
	ReadWrite []string `json:"read_write,omitempty"`
	// UnixSockets are pathname Unix sockets the process may connect to. The
	// kernel enforces this from Landlock ABI 9; on older kernels any socket the
	// user can reach stays reachable, and the grant is a no-op.
	UnixSockets []string `json:"unix_sockets,omitempty"`
	// ReadExecFDs are inherited descriptors granted the ReadExec rights, built
	// from the descriptor itself like ReadFDs. A caller that verified an
	// executable (its identity, its type) and holds it open passes it here, so
	// the execute right lands on that very file: if the path is swapped before
	// the exec, the new file has no rule and the kernel refuses it. Each is
	// closed before exec.
	ReadExecFDs []int `json:"read_exec_fds,omitempty"`
	// ReadFDs are descriptors the launcher inherited that already name a
	// directory (or file) to grant Read on. The rule is built from the
	// descriptor itself, so what is granted is what the opener validated, with
	// no path lookup left to race. Each is closed before exec.
	ReadFDs []int `json:"read_fds,omitempty"`
	// ReadWriteFDs are inherited descriptors granted the ReadWrite rights, the
	// same way ReadFDs are built from the descriptor itself: no execute, no
	// device nodes. Each is closed before exec.
	ReadWriteFDs []int `json:"read_write_fds,omitempty"`
	// StatusFD is an inherited descriptor, the write end of a pipe the caller
	// reads, on which the launcher reports how far it got. Right before the exec
	// it writes ExecMarker, and on a failure to set up or exec it writes the
	// error's errno and a short message, after the marker when the exec itself
	// is what failed. The launcher marks it close-on-exec, so a successful exec
	// closes it and the caller reads the marker and then end of file. End of
	// file without the marker means the launcher ended before the exec. A
	// launcher killed after it wrote the marker and before the exec took hold
	// reads the same as a successful exec. Zero is none. It is not closed before
	// the exec and is not granted any access.
	StatusFD int `json:"status_fd,omitempty"`
	// Debug makes the launcher report the policy paths it skipped for not
	// existing. The caller sets it here, out of band, instead of through the
	// environment: an environment variable would also reach the program the
	// launcher execs, or be stripped after the input guard had already seen it.
	Debug bool `json:"debug,omitempty"`
}

// DebugEnv is the agent environment variable that turns Policy.Debug on. It is
// read by the caller that builds the policy and never reaches the launcher or
// the program it execs.
const DebugEnv = "PORTWING_COMPOSE_EXEC_DEBUG"

// ExecMarker is the line the launcher writes to Policy.StatusFD right before it
// execs. It can't be mistaken for a failure line, which starts with a digit.
const ExecMarker = "exec\n"

// Validate reports whether the policy is well formed: no empty or relative
// path, no descriptor below 3, and no descriptor named twice across status_fd,
// read_exec_fds, read_fds and read_write_fds. RestrictAndExecReport runs it first, and the
// launcher runs it on the policy it decodes, so a bad policy never reaches the
// kernel.
func (p Policy) Validate() error { return p.validate() }

// validate rejects empty and relative paths, a descriptor below 3 and a
// descriptor named twice. A relative path would resolve against whatever the
// launcher's working directory happens to be.
func (p Policy) validate() error {
	for _, group := range []struct {
		name  string
		paths []string
	}{{"read_exec", p.ReadExec}, {"read", p.Read}, {"read_write", p.ReadWrite}, {"unix_sockets", p.UnixSockets}} {
		for _, path := range group.paths {
			if path == "" {
				return fmt.Errorf("sandbox: empty path in %s", group.name)
			}
			if !filepath.IsAbs(path) {
				return fmt.Errorf("sandbox: %s path %q is not absolute", group.name, path)
			}
		}
	}
	// Each descriptor names one thing: closing one that is also another group's
	// would take that group's rule away, and a status descriptor that is also a
	// rule's would be closed before the exec.
	owner := map[int]string{}
	if p.StatusFD != 0 {
		if p.StatusFD < 3 {
			return fmt.Errorf("sandbox: status_fd descriptor %d is not an inherited descriptor", p.StatusFD)
		}
		owner[p.StatusFD] = "status_fd"
	}
	for _, group := range []struct {
		name string
		fds  []int
	}{{"read_exec_fds", p.ReadExecFDs}, {"read_fds", p.ReadFDs}, {"read_write_fds", p.ReadWriteFDs}} {
		for _, fd := range group.fds {
			// 0 to 2 are stdio. The launcher rejects its own policy descriptor.
			if _, ok := landlockFD(fd); !ok || fd < 3 {
				return fmt.Errorf("sandbox: %s descriptor %d is not an inherited descriptor", group.name, fd)
			}
			if prev, ok := owner[fd]; ok {
				if prev == "status_fd" {
					return fmt.Errorf("sandbox: %s descriptor %d is the status descriptor", group.name, fd)
				}
				if prev == group.name {
					return fmt.Errorf("sandbox: %s names descriptor %d twice", group.name, fd)
				}
				return fmt.Errorf("sandbox: descriptor %d is in both %s and %s", fd, prev, group.name)
			}
			owner[fd] = group.name
		}
	}
	return nil
}

// maxPolicySize caps the policy read so a runaway writer can't fill memory
// before the launcher has restricted anything.
const maxPolicySize = 1 << 20

// DecodePolicy decodes exactly one JSON policy object from r. It does not judge
// the paths or descriptors: RestrictAndExecReport validates the policy before it
// restricts anything.
func DecodePolicy(r io.Reader) (Policy, error) {
	var p Policy
	if r == nil {
		return p, errors.New("no policy descriptor")
	}
	limited := &io.LimitedReader{R: r, N: maxPolicySize + 1}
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

// landlockFD checks the signed 32-bit descriptor field in the kernel ABI.
func landlockFD(fd int) (int32, bool) {
	if fd < 0 || fd > math.MaxInt32 {
		return 0, false
	}
	return int32(fd), true
}
