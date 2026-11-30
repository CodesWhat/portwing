// SPDX-License-Identifier: MIT

//go:build darwin || freebsd || netbsd || openbsd

package main

import "golang.org/x/sys/unix"

func ioctlGetTermios(fd int) (*unix.Termios, error) { return unix.IoctlGetTermios(fd, unix.TIOCGETA) }

func ioctlSetTermios(fd int, t *unix.Termios) error {
	return unix.IoctlSetTermios(fd, unix.TIOCSETA, t)
}
