// SPDX-License-Identifier: MIT

//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Keep the kernel entry points together so launcher error paths can be tested
// without confining the Go test process.
var (
	landlockVersionSyscall = func() (uintptr, unix.Errno) {
		r, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
		return r, errno
	}
	landlockCreateRuleset = func(attr *unix.LandlockRulesetAttr) (uintptr, unix.Errno) {
		// Pass only the filesystem field. The kernel zero-fills the rest.
		// #nosec G103 -- the kernel copies the filesystem field during the syscall.
		fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET,
			uintptr(unsafe.Pointer(attr)), unsafe.Offsetof(attr.Handled_access_net), 0)
		return fd, errno
	}
	landlockRestrictSelf = func(fd int) unix.Errno {
		_, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(fd), 0, 0)
		return errno
	}
	landlockAddRule = func(fd int, rule *unix.LandlockPathBeneathAttr) unix.Errno {
		// #nosec G103 -- the kernel copies the rule during the syscall.
		_, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(fd),
			unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(rule)), 0, 0, 0)
		return errno
	}
	landlockPrctl = unix.Prctl
	landlockFstat = unix.Fstat
	closeRange    = unix.CloseRange
	landlockExec  = syscall.Exec
)

// Probe returns the Landlock ABI version the running kernel supports. ok is
// false when Landlock can't be used: the syscall is missing (ENOSYS, a kernel
// before 5.13), the kernel was built without it or it is absent from the LSM
// list (EOPNOTSUPP), or it reports a nonsense version.
func Probe() (abi int, ok bool) {
	r, errno := landlockVersionSyscall()
	if errno != 0 || int(r) < 1 {
		return 0, false
	}
	return int(r), true
}

// RestrictAndExec confines the calling thread to p and replaces the process
// with argv0. See RestrictAndExecReport; this drops the skipped-path list and
// runs no beforeExec hook.
func RestrictAndExec(p Policy, argv0 string, argv, env []string) error {
	return RestrictAndExecReport(p, argv0, argv, env, nil, nil)
}

// RestrictAndExecReport is RestrictAndExec, and calls onSkipped (when non-nil)
// with the policy paths that don't exist, before the exec. beforeExec (when
// non-nil) runs last, on the restricted thread with the exec as the next step;
// its error is returned, wrapped, and nothing is execed.
//
// It pins the goroutine to its OS thread, sets no_new_privs, builds a ruleset
// from p, restricts that thread, then execs from it so the new program starts
// inside the domain. Landlock doesn't revoke access through a descriptor that
// is already open, so once the rules are in it closes p.ReadFDs and
// p.ReadWriteFDs (and p.ReadExecFDs) and marks every other descriptor above stderr close-on-exec; if that fails it returns
// the error and never execs. It returns only on failure, and an error from the
// exec itself leaves the thread restricted: the goroutine stays locked so the
// runtime retires the thread instead of reusing it.
func RestrictAndExecReport(p Policy, argv0 string, argv, env []string, onSkipped func(skipped []string), beforeExec func() error) error {
	if err := p.validate(); err != nil {
		return err
	}
	runtime.LockOSThread()
	skipped, err := restrictThread(p)
	if err != nil {
		return err
	}
	reportSkipped(onSkipped, skipped)
	for _, fds := range [][]int{p.ReadExecFDs, p.ReadFDs, p.ReadWriteFDs} {
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
	}
	if err := closeInheritedFDs(); err != nil {
		return err
	}
	if beforeExec != nil {
		if err := beforeExec(); err != nil {
			return fmt.Errorf("sandbox: before exec: %w", err)
		}
	}
	// #nosec G204 -- this is the launcher entry point, and exec runs directly inside the applied Landlock domain.
	return landlockExec(argv0, argv, env)
}

func reportSkipped(onSkipped func([]string), skipped []string) {
	if onSkipped != nil && len(skipped) > 0 {
		onSkipped(skipped)
	}
}

// closeInheritedFDs marks every descriptor from 3 up close-on-exec, so nothing
// the launcher inherited reaches the program it execs. Compose would otherwise
// keep, say, a readable credential file or a connected socket the launcher was
// started with, and the ruleset can't take that back. It fails closed.
func closeInheritedFDs() error {
	if err := closeRange(3, ^uint(0), unix.CLOSE_RANGE_CLOEXEC); err != nil {
		return fmt.Errorf("sandbox: marking inherited descriptors close-on-exec: %w", err)
	}
	return nil
}

// restrictThread applies p to the calling thread, which the caller has already
// locked. It returns the policy paths that were skipped because they don't
// exist.
func restrictThread(p Policy) (skipped []string, err error) {
	abi, ok := Probe()
	if !ok {
		return nil, ErrUnavailable
	}
	if err := landlockPrctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return nil, fmt.Errorf("sandbox: set no_new_privs: %w", err)
	}

	attr := unix.LandlockRulesetAttr{Handled_access_fs: handledAccessFS(abi)}
	fd, errno := landlockCreateRuleset(&attr)
	if errno != 0 {
		return nil, fmt.Errorf("sandbox: create ruleset: %w", errno)
	}
	rulesetFD := int(fd)
	defer func() { _ = unix.Close(rulesetFD) }()

	for _, rule := range []struct {
		grant grant
		paths []string
	}{{grantReadExec, p.ReadExec}, {grantRead, p.Read}, {grantReadWrite, p.ReadWrite}, {grantUnixSocket, p.UnixSockets}} {
		for _, path := range rule.paths {
			added, err := addPathRule(rulesetFD, abi, rule.grant, path)
			if err != nil {
				return nil, err
			}
			if !added {
				skipped = append(skipped, path)
			}
		}
	}

	for _, rule := range []struct {
		grant grant
		fds   []int
	}{{grantReadExec, p.ReadExecFDs}, {grantRead, p.ReadFDs}, {grantReadWrite, p.ReadWriteFDs}} {
		for _, fd := range rule.fds {
			if err := addFDRule(rulesetFD, abi, rule.grant, fd); err != nil {
				return nil, err
			}
		}
	}

	if errno := landlockRestrictSelf(rulesetFD); errno != 0 {
		return nil, fmt.Errorf("sandbox: restrict self: %w", errno)
	}
	return skipped, nil
}

// addPathRule adds one path-beneath rule. A path that doesn't exist is not an
// error: it returns added=false so the caller can list it.
func addPathRule(rulesetFD, abi int, g grant, path string) (added bool, err error) {
	pathFD, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
			return false, nil
		}
		return false, fmt.Errorf("sandbox: open %q: %w", path, err)
	}
	defer func() { _ = unix.Close(pathFD) }()

	if err := addFDRule(rulesetFD, abi, g, pathFD); err != nil {
		return false, fmt.Errorf("%w (path %q)", err, path)
	}
	return true, nil
}

// addFDRule adds one path-beneath rule for an open descriptor. A grant with no
// rights on this ABI (a socket below ABI 9) adds nothing and isn't an error. A
// socket grant needs the descriptor to name a socket: RESOLVE_UNIX on a
// directory would cover every socket beneath it, so any other file type is an
// error whatever the ABI.
func addFDRule(rulesetFD, abi int, g grant, fd int) error {
	var st unix.Stat_t
	if err := landlockFstat(fd, &st); err != nil {
		return fmt.Errorf("sandbox: stat descriptor %d: %w", fd, err)
	}
	if g == grantUnixSocket && st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return fmt.Errorf("sandbox: descriptor %d is not a socket", fd)
	}
	access := pathAccess(abi, g, st.Mode&unix.S_IFMT == unix.S_IFDIR)
	if access == 0 {
		return nil
	}
	parent, ok := landlockFD(fd)
	if !ok {
		return fmt.Errorf("sandbox: descriptor %d is out of range for Landlock", fd)
	}
	rule := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: parent}
	if errno := landlockAddRule(rulesetFD, &rule); errno != 0 {
		return fmt.Errorf("sandbox: add rule for descriptor %d: %w", fd, errno)
	}
	return nil
}
