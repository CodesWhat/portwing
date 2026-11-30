// SPDX-License-Identifier: MIT

//go:build linux

package main

import "golang.org/x/sys/unix"

func ioctlGetTermios(fd int) (*unix.Termios, error) { return unix.IoctlGetTermios(fd, unix.TCGETS) }

func ioctlSetTermios(fd int, t *unix.Termios) error { return unix.IoctlSetTermios(fd, unix.TCSETS, t) }
