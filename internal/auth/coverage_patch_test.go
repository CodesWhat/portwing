// SPDX-License-Identifier: MIT

//go:build !windows && !solaris && !aix

package auth

import (
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckEnrollmentUnspentStatFailure(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "authorized_keys"))
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	err = checkEnrollmentUnspent(f, "authorized_keys", sha256.Sum256([]byte("x")))
	if !errors.Is(err, errAppendNotStarted) || !strings.Contains(err.Error(), "checking authorized_keys") {
		t.Fatalf("a closed descriptor must fail the pre-check as not started: %v", err)
	}
}

func TestCheckEnrollmentUnspentReadFailure(t *testing.T) {
	// A directory stats fine but cannot be read as a file.
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	err = checkEnrollmentUnspent(dir, "authorized_keys", sha256.Sum256([]byte("x")))
	if !errors.Is(err, errAppendNotStarted) || !strings.Contains(err.Error(), "reading authorized_keys") {
		t.Fatalf("an unreadable keys file must fail the pre-check as not started: %v", err)
	}
}

func TestOpenManagedStateFileRefusesDirectory(t *testing.T) {
	dir := t.TempDir()
	if _, err := openManagedStateFile(dir, "agent ID"); err == nil || !strings.Contains(err.Error(), "is not a regular file") {
		t.Fatalf("a directory must not pass as a state file: %v", err)
	}
}

// The first line in a new file also persists the directory entry, and a
// failure there must reach the caller instead of an acknowledged enrollment.
func TestAppendLockedLineDirectorySyncFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "authorized_keys")
	err := appendLockedLine(path, "ed25519 AAAA key", func(*os.File) error {
		// Drop read access once the file exists so the directory can't be
		// opened for the sync.
		return os.Chmod(dir, 0o300) //nolint:gosec // fixture directory
	})
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // restore for cleanup
	if err == nil || !strings.Contains(err.Error(), "persisting authorized_keys directory entry") {
		t.Fatalf("err = %v, want the directory sync failure", err)
	}
}

func TestAppendLockedLineWriteFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authorized_keys")
	err := appendLockedLine(path, "ed25519 AAAA key", func(f *os.File) error {
		return f.Close() // the descriptor is gone before the append
	})
	if err == nil || !strings.Contains(err.Error(), "writing authorized_keys") {
		t.Fatalf("err = %v, want the write failure", err)
	}
}
