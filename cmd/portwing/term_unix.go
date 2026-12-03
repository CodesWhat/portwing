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
	"time"

	"golang.org/x/sys/unix"
)

// Seams for the interrupt path, so a test can deliver a signal without taking
// the test process down.
var (
	notifySignals = signal.Notify
	stopSignals   = signal.Stop
	exitProcess   = os.Exit
)

// interruptNewlineWait bounds how long an interrupted prompt waits to write its
// closing newline before exiting.
const interruptNewlineWait = time.Duration(100e6) // 100ms, spelled without arithmetic: a constant expression is never in the coverage profile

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
	restore := func() { _ = setTermios(fd, orig) }

	// An interrupt must restore the terminal, so the handler is registered
	// before echo goes off and before the prompt is written. A prompt write
	// that blocks on stderr would otherwise leave the user's shell with echo
	// off. The channel is only registered here; the goroutine that acts on it
	// starts after echo is off and the restore is deferred, so a signal that
	// arrives earlier waits in the buffer instead of restoring echo and exiting
	// ahead of the main goroutine turning it off.
	sigs := make(chan os.Signal, 1)
	notifySignals(sigs, os.Interrupt, syscall.SIGTERM)
	defer stopSignals(sigs)

	quiet := disableEcho(*orig)
	if err := setTermios(fd, &quiet); err != nil {
		return "", fmt.Errorf("disabling terminal echo: %w", err)
	}
	defer restore()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-sigs:
			restore()
			// The newline is cosmetic and stderr may be the very write that is
			// blocked, so it can't be allowed to hold the exit.
			nl := make(chan struct{})
			go func() {
				fmt.Fprintln(stderr)
				close(nl)
			}()
			select {
			case <-nl:
			case <-time.After(interruptNewlineWait):
			}
			exitProcess(130)
		case <-done:
		}
	}()
	fmt.Fprint(stderr, prompt)

	line, err := readLine(f)
	fmt.Fprintln(stderr)
	return line, err
}
