// SPDX-License-Identifier: MIT

package config

import (
	"bytes"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

// captureDetectLog swaps the default logger for one writing to the returned
// buffer.
func captureDetectLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

// The rootless socket under the given XDG_RUNTIME_DIR is listed.
func TestTrustedPodmanSocketsUsesTheGivenRuntimeDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Podman socket detection is unix-only")
	}
	const sock = "/srv/xdg/podman/podman.sock"
	lstat := func(p string) (fileOwnership, bool) {
		if p == sock {
			return fileOwnership{IsSocket: true, UID: 1}, true
		}
		return fileOwnership{IsDir: true, UID: 1}, p != rootfulPodmanSocket
	}
	if got := trustedPodmanSockets("/srv/xdg", 1, lstat); !slices.Equal(got, []string{sock}) {
		t.Fatalf("trustedPodmanSockets = %v, want [%s]", got, sock)
	}
}

// A Podman socket the process doesn't trust is never listed.
func TestTrustedPodmanSocketsDropsAnUntrustedSocket(t *testing.T) {
	if got := trustedPodmanSockets("", 1, rootlessFake(2)); len(got) != 0 {
		t.Fatalf("trustedPodmanSockets = %v, want none", got)
	}
}

// The real environment, uid and filesystem reach the trust check.
func TestHostPodmanSockets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Podman socket detection is unix-only")
	}
	if os.Getuid() == 0 {
		t.Skip("root ignores XDG_RUNTIME_DIR")
	}
	// Short and symlink-free: unix socket paths are limited to 104 bytes on
	// macOS, and a symlinked ancestor isn't trusted.
	tmp, err := os.MkdirTemp("", "lk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	dir, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "podman"), 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "podman", "podman.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	t.Setenv("XDG_RUNTIME_DIR", dir)

	if got := hostPodmanSockets(); !slices.Contains(got, sock) {
		t.Fatalf("hostPodmanSockets = %v, want %s listed", got, sock)
	}
}
