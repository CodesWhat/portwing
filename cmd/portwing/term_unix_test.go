// SPDX-License-Identifier: MIT

//go:build linux || darwin || freebsd || netbsd || openbsd

package main

import (
	"bytes"
	"errors"
	"io"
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

// recordingWriter logs a "prompt" event to the shared event list when written.
type recordingWriter struct{ events *[]string }

func (w recordingWriter) Write(p []byte) (int, error) {
	*w.events = append(*w.events, "prompt")
	return len(p), nil
}

func pipeWithInput(t *testing.T, input string) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	if _, err := w.WriteString(input); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	return r
}

// The prompt is what a PTY client answers, so echo has to be off before it is
// written.
func TestReadSecretDisablesEchoBeforePrompting(t *testing.T) {
	t.Parallel()
	var events []string
	get := func(int) (*unix.Termios, error) {
		events = append(events, "get")
		return &unix.Termios{Lflag: unix.ECHO | unix.ICANON}, nil
	}
	set := func(_ int, term *unix.Termios) error {
		if term.Lflag&unix.ECHO == 0 {
			events = append(events, "echo-off")
		} else {
			events = append(events, "restore")
		}
		return nil
	}
	got, err := readSecret(pipeWithInput(t, "secret\n"), recordingWriter{&events}, "Enter token: ", get, set)
	if err != nil {
		t.Fatal(err)
	}
	if got != "secret" {
		t.Fatalf("line = %q", got)
	}
	want := []string{"get", "echo-off", "prompt", "prompt", "restore"}
	// The second "prompt" is the newline written after the line is read.
	if strings.Join(events, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v", events, want)
	}
}

// Only the errors a non-terminal character device returns mean "plain input".
// Anything else must not silently fall back to echoing the credential.
func TestReadSecretFallsBackToPlainInputOnlyForNonTerminals(t *testing.T) {
	t.Parallel()
	for _, errno := range []error{unix.ENOTTY, unix.ENODEV} {
		var events []string
		got, err := readSecret(pipeWithInput(t, "plain\n"), recordingWriter{&events}, "Enter token: ",
			func(int) (*unix.Termios, error) { return nil, errno },
			func(int, *unix.Termios) error { t.Fatal("set called for a non-terminal"); return nil })
		if err != nil || got != "plain" {
			t.Fatalf("%v: got %q, %v; want plain input", errno, got, err)
		}
	}

	var events []string
	read := false
	f := pipeWithInput(t, "typed-secret\n")
	_, err := readSecret(f, recordingWriter{&events}, "Enter token: ",
		func(int) (*unix.Termios, error) { return nil, unix.EIO },
		func(int, *unix.Termios) error { read = true; return nil })
	if err == nil || !errors.Is(err, unix.EIO) {
		t.Fatalf("err = %v, want the termios failure", err)
	}
	if read || len(events) != 0 {
		t.Fatalf("a failed terminal query must not prompt or change the terminal: %v", events)
	}
	if rest, _ := io.ReadAll(f); string(rest) != "typed-secret\n" {
		t.Fatal("input was consumed after a failed terminal query")
	}
}
