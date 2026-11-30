// SPDX-License-Identifier: MIT

//go:build linux || darwin || freebsd || netbsd || openbsd

package main

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDisableEchoClearsOnlyEcho(t *testing.T) {
	t.Parallel()
	in := unix.Termios{Lflag: unix.ECHO | unix.ICANON | unix.ISIG | unix.ECHOE, Iflag: unix.ICRNL, Oflag: unix.OPOST}
	got := disableEcho(in)
	if got.Lflag&unix.ECHO != 0 {
		t.Error("ECHO still set")
	}
	if want := in.Lflag &^ unix.ECHO; got.Lflag != want {
		t.Errorf("Lflag = %#x, want %#x", got.Lflag, want)
	}
	if got.Iflag != in.Iflag || got.Oflag != in.Oflag {
		t.Errorf("Iflag/Oflag changed: %+v", got)
	}
	if in.Lflag&unix.ECHO == 0 {
		t.Error("disableEcho mutated its argument")
	}
}

// /dev/null is a character device but not a terminal: there's no echo to turn
// off, so it's read as plain input and reports EOF.
func TestRunHashTokenCharDeviceThatIsNotATerminal(t *testing.T) {
	t.Parallel()
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var stdout, stderr bytes.Buffer
	if code := runHashToken(f, &stdout, &stderr); code != 1 {
		t.Fatalf("want exit 1, got %d", code)
	}
	if !strings.Contains(stderr.String(), "no input provided") {
		t.Fatalf("expected 'no input provided', got %q", stderr.String())
	}
}
