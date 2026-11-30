// SPDX-License-Identifier: MIT

//go:build linux

package main

import (
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// A pipe is not a terminal, so both ioctl wrappers report ENOTTY.
func TestIoctlTermiosOnNonTerminal(t *testing.T) {
	t.Parallel()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	fd := int(r.Fd()) // #nosec G115 -- descriptor fits in int

	if _, err := ioctlGetTermios(fd); !errors.Is(err, unix.ENOTTY) {
		t.Fatalf("get: err = %v, want ENOTTY", err)
	}
	if err := ioctlSetTermios(fd, &unix.Termios{}); !errors.Is(err, unix.ENOTTY) {
		t.Fatalf("set: err = %v, want ENOTTY", err)
	}
}
