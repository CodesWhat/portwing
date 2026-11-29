// SPDX-License-Identifier: MIT

//go:build linux || darwin || freebsd || netbsd || openbsd

package main

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

// disableEcho returns t with local echo cleared. ICANON and every other flag
// are left alone, so the terminal keeps line editing.
func disableEcho(t unix.Termios) unix.Termios {
	t.Lflag &^= unix.ECHO
	return t
}

// readSecretLine reads one line from the terminal f without echoing it, then
// restores the terminal. A character device that isn't a terminal (/dev/null)
// has no echo to disable and is read as plain input.
func readSecretLine(f *os.File, stderr io.Writer) (string, error) {
	fd := int(f.Fd())
	orig, err := ioctlGetTermios(fd)
	if err != nil {
		// A real terminal always answers; the error differs by OS (ENOTTY on
		// Linux, ENODEV on macOS for /dev/null), so any failure means no echo.
		return readLine(f)
	}
	quiet := disableEcho(*orig)
	if err := ioctlSetTermios(fd, &quiet); err != nil {
		return "", fmt.Errorf("disabling terminal echo: %w", err)
	}
	restore := func() { _ = ioctlSetTermios(fd, orig) }
	defer restore()

	// An interrupt mid-prompt would otherwise leave the user's shell with echo off.
	sigs := make(chan os.Signal, 1)
	done := make(chan struct{})
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case <-sigs:
			restore()
			fmt.Fprintln(stderr)
			os.Exit(130)
		case <-done:
		}
	}()
	defer func() {
		signal.Stop(sigs)
		close(done)
	}()

	line, err := readLine(f)
	fmt.Fprintln(stderr)
	return line, err
}
