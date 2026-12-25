// SPDX-License-Identifier: MIT

//go:build !linux

package sandbox

// Probe reports that Landlock is unavailable: it exists only on Linux.
func Probe() (abi int, ok bool) { return 0, false }

// RestrictAndExec always returns ErrUnavailable. It never execs.
func RestrictAndExec(p Policy, argv0 string, argv, env []string) error {
	return ErrUnavailable
}

// RestrictAndExecReport always returns ErrUnavailable. It never execs.
func RestrictAndExecReport(p Policy, argv0 string, argv, env []string, onSkipped func(skipped []string), beforeExec func() error) error {
	return ErrUnavailable
}
