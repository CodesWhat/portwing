// SPDX-License-Identifier: MIT

//go:build linux

package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// These cover the launcher's failure paths, which need no Landlock enforcement:
// a ruleset descriptor that isn't one, a descriptor that isn't what the grant
// needs, and a kernel that has no Landlock. The enforcement itself is in
// sandbox_linux_test.go and runs where the kernel has it.

func TestRestrictThreadReportsAKernelWithoutLandlock(t *testing.T) {
	stubLandlockVersion(t, 0, unix.ENOSYS)
	if _, err := restrictThread(Policy{}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("restrictThread = %v, want ErrUnavailable", err)
	}
	err := RestrictAndExecReport(Policy{}, "/bin/true", []string{"true"}, nil, nil)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("RestrictAndExecReport = %v, want ErrUnavailable", err)
	}
	if err := RestrictAndExec(Policy{Read: []string{"relative"}}, "/bin/true", nil, nil); err == nil {
		t.Error("a relative path was accepted")
	}
}

// With a version the kernel claims but no ruleset to be had, creating the
// ruleset fails and nothing is restricted. Skipped where the kernel really has
// Landlock: the call would then restrict the test's own thread.
func TestRestrictThreadFailsWhenTheRulesetCannotBeCreated(t *testing.T) {
	if _, ok := Probe(); ok {
		t.Skip("this kernel has Landlock; the failure can't be provoked without restricting the thread")
	}
	stubLandlockVersion(t, 1, 0)
	runtime.LockOSThread() // the thread is retired with this goroutine; no_new_privs ends with it
	_, err := restrictThread(Policy{})
	if err == nil || !strings.Contains(err.Error(), "create ruleset") {
		t.Fatalf("restrictThread = %v, want the ruleset failure", err)
	}
}

func TestAddFDRuleRefusals(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	file, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	sock, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(sock) }()

	if err := addFDRule(-1, 1, grantRead, -1); err == nil || !strings.Contains(err.Error(), "stat descriptor") {
		t.Errorf("a bad descriptor: err = %v", err)
	}
	if err := addFDRule(-1, 9, grantUnixSocket, int(file.Fd())); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Errorf("a file as a socket grant: err = %v", err)
	}
	if err := addFDRule(-1, 9, grantUnixSocket, int(dir.Fd())); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Errorf("a directory as a socket grant: err = %v", err)
	}
	// A socket grant below the ABI that can enforce it adds nothing.
	if err := addFDRule(-1, 1, grantUnixSocket, sock); err != nil {
		t.Errorf("a socket grant on ABI 1: err = %v, want a no-op", err)
	}
	// A descriptor that is no ruleset makes the kernel refuse the rule.
	if err := addFDRule(-1, 1, grantRead, int(dir.Fd())); err == nil || !strings.Contains(err.Error(), "add rule for descriptor") {
		t.Errorf("an invalid ruleset: err = %v", err)
	}
}

func TestAddPathRuleOutcomes(t *testing.T) {
	dir := t.TempDir()
	if added, err := addPathRule(-1, 1, grantRead, filepath.Join(dir, "absent")); added || err != nil {
		t.Errorf("a missing path = %v, %v, want skipped without an error", added, err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if added, err := addPathRule(-1, 1, grantRead, filepath.Join(file, "below")); added || err != nil {
		t.Errorf("a path below a file = %v, %v, want skipped without an error", added, err)
	}
	if _, err := addPathRule(-1, 1, grantRead, dir+"\x00x"); err == nil || !strings.Contains(err.Error(), "open") {
		t.Errorf("an unopenable path: err = %v", err)
	}
	if added, err := addPathRule(-1, 1, grantRead, dir); added || err == nil || !strings.Contains(err.Error(), "(path ") {
		t.Errorf("a rule the kernel refuses = %v, %v, want the path named", added, err)
	}
}
