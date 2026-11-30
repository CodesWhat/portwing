// SPDX-License-Identifier: MIT

//go:build linux || darwin || freebsd || netbsd || openbsd

package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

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

// blockingWriter stalls every write until unblock is closed, like a stderr
// whose reader has stopped.
type blockingWriter struct {
	entered chan struct{}
	unblock chan struct{}
	once    sync.Once
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	<-w.unblock
	return len(p), nil
}

// An interrupt that lands while the prompt write is stuck must still restore
// echo and exit, so the signal handler has to be installed before echo goes off
// and before the prompt is written. Not parallel: it swaps the signal seams.
func TestReadSecretInterruptDuringBlockedPromptRestoresEcho(t *testing.T) {
	origNotify, origStop, origExit := notifySignals, stopSignals, exitProcess
	t.Cleanup(func() { notifySignals, stopSignals, exitProcess = origNotify, origStop, origExit })

	var mu sync.Mutex
	var events []string
	record := func(e string) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, e)
	}
	notified := make(chan chan<- os.Signal, 1)
	exited := make(chan int, 1)
	notifySignals = func(c chan<- os.Signal, _ ...os.Signal) {
		record("notify")
		notified <- c
	}
	stopSignals = func(chan<- os.Signal) {}
	exitProcess = func(code int) { exited <- code }

	get := func(int) (*unix.Termios, error) {
		return &unix.Termios{Lflag: unix.ECHO | unix.ICANON}, nil
	}
	set := func(_ int, term *unix.Termios) error {
		if term.Lflag&unix.ECHO == 0 {
			record("echo-off")
		} else {
			record("restore")
		}
		return nil
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
	bw := &blockingWriter{entered: make(chan struct{}), unblock: make(chan struct{})}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = readSecret(r, bw, "Enter token: ", get, set)
	}()

	var sigs chan<- os.Signal
	select {
	case sigs = <-notified:
	case <-time.After(2 * time.Second):
		t.Fatal("signal handling was not installed before the prompt write blocked")
	}
	select {
	case <-bw.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("prompt was never written")
	}
	sigs <- os.Interrupt
	select {
	case code := <-exited:
		if code != 130 {
			t.Errorf("exit code = %d, want 130", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("an interrupt during a blocked prompt did not exit")
	}

	mu.Lock()
	got := strings.Join(events, ",")
	mu.Unlock()
	if got != "notify,echo-off,restore" {
		t.Errorf("events = %s, want notify,echo-off,restore", got)
	}

	close(bw.unblock)
	_ = w.Close()
	<-finished
}

// A signal delivered before echo is disabled must not let the exit path run
// ahead of the main goroutine: echo has to be off and then restored by the time
// the process exits, or the shell is left with echo off. The echo-off write is
// slowed so a handler goroutine started too early would restore and exit first.
// Not parallel: it swaps the signal seams.
func TestReadSecretSignalBeforeEchoOffStillRestoresEchoOnExit(t *testing.T) {
	origNotify, origStop, origExit := notifySignals, stopSignals, exitProcess
	t.Cleanup(func() { notifySignals, stopSignals, exitProcess = origNotify, origStop, origExit })

	var mu sync.Mutex
	var events []string
	record := func(e string) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, e)
	}
	atExit := make(chan string, 1)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	notifySignals = func(c chan<- os.Signal, _ ...os.Signal) {
		record("notify")
		c <- os.Interrupt // delivered before echo is disabled
	}
	stopSignals = func(chan<- os.Signal) {}
	exitProcess = func(int) {
		mu.Lock()
		atExit <- strings.Join(events, ",")
		mu.Unlock()
		<-release // the process is gone; nothing after this point happens
	}

	get := func(int) (*unix.Termios, error) {
		return &unix.Termios{Lflag: unix.ECHO | unix.ICANON}, nil
	}
	set := func(_ int, term *unix.Termios) error {
		if term.Lflag&unix.ECHO == 0 {
			time.Sleep(50 * time.Millisecond)
			record("echo-off")
		} else {
			record("restore")
		}
		return nil
	}

	// The input arrives only after the exit, so the main goroutine is still
	// blocked in its read when the handler runs.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = readSecret(r, io.Discard, "Enter token: ", get, set)
	}()

	select {
	case got := <-atExit:
		if got != "notify,echo-off,restore" {
			t.Errorf("terminal state at exit: events = %s, want notify,echo-off,restore", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a signal delivered before echo was disabled never exited")
	}
	_, _ = w.WriteString("x\n")
	<-finished
}

// A terminal that refuses the echo-off change must not prompt or read, and
// the error says what failed.
func TestReadSecretEchoOffFailure(t *testing.T) {
	t.Parallel()
	var events []string
	f := pipeWithInput(t, "typed-secret\n")
	_, err := readSecret(f, recordingWriter{&events}, "Enter token: ",
		func(int) (*unix.Termios, error) {
			return &unix.Termios{Lflag: unix.ECHO | unix.ICANON}, nil
		},
		func(int, *unix.Termios) error { return unix.EIO })
	if err == nil || !errors.Is(err, unix.EIO) || !strings.Contains(err.Error(), "disabling terminal echo") {
		t.Fatalf("err = %v, want the echo-off failure", err)
	}
	if len(events) != 0 {
		t.Fatalf("a failed echo change must not prompt: %v", events)
	}
	if rest, _ := io.ReadAll(f); string(rest) != "typed-secret\n" {
		t.Fatal("input was consumed after a failed echo change")
	}
}
