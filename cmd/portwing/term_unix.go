// SPDX-License-Identifier: MIT

//go:build linux || darwin || freebsd || netbsd || openbsd

package main

import (
	"errors"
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

// notATerminal reports whether err from the termios query means f is a
// character device with no terminal behind it (ENOTTY on Linux and the BSDs,
// ENODEV on macOS for /dev/null). Any other failure is not evidence of that.
func notATerminal(err error) bool {
	return errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.ENODEV)
}

// readSecretLine prompts for and reads one line from the terminal f without
// echoing it, then restores the terminal. The prompt is written only after echo
// is off, so a client that answers the moment it sees the prompt can't have the
// credential echoed back. A character device that isn't a terminal (/dev/null)
// has no echo to disable and is read as plain input.
func readSecretLine(f *os.File, stderr io.Writer, prompt string) (string, error) {
	return readSecret(f, stderr, prompt, ioctlGetTermios, ioctlSetTermios)
}

func readSecret(
	f *os.File,
	stderr io.Writer,
	prompt string,
	getTermios func(fd int) (*unix.Termios, error),
	setTermios func(fd int, t *unix.Termios) error,
) (string, error) {
	fd := int(f.Fd())
	orig, err := getTermios(fd)
	if err != nil {
		if !notATerminal(err) {
			return "", fmt.Errorf("reading terminal settings: %w", err)
		}
		fmt.Fprint(stderr, prompt)
		return readLine(f)
	}
	quiet := disableEcho(*orig)
	if err := setTermios(fd, &quiet); err != nil {
		return "", fmt.Errorf("disabling terminal echo: %w", err)
	}
	restore := func() { _ = setTermios(fd, orig) }
	defer restore()
	fmt.Fprint(stderr, prompt)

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
