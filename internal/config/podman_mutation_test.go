// SPDX-License-Identifier: MIT

package config

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestPodmanSocketCandidatesUIDBoundary(t *testing.T) {
	const run1 = "/run/user/1/podman/podman.sock"
	got := podmanSocketCandidates("", 1)
	if len(got) != 2 || got[1] != run1 {
		t.Fatalf("uid 1 candidates = %v, want run-user path %s", got, run1)
	}
	if got := podmanSocketCandidates("", 0); len(got) != 1 {
		t.Fatalf("uid 0 candidates = %v, want rootful only", got)
	}
	if got := podmanSocketCandidates("", -1); len(got) != 1 {
		t.Fatalf("uid -1 candidates = %v, want rootful only", got)
	}
}

func rootlessFake(owner uint32) func(string) (fileOwnership, bool) {
	return func(p string) (fileOwnership, bool) {
		if p == "/run/user/1/podman/podman.sock" {
			return fileOwnership{IsSocket: true, UID: owner}, true
		}
		return fileOwnership{IsDir: true, UID: owner}, true
	}
}

func TestTrustedPodmanSocketUIDBoundary(t *testing.T) {
	const p = "/run/user/1/podman/podman.sock"
	if !trustedPodmanSocket(p, 1, rootlessFake(1)) {
		t.Error("uid 1 owning socket and dirs should be trusted")
	}
	// uid 0 must never trust a rootless path, even when everything is owned by root.
	if trustedPodmanSocket(p, 0, rootlessFake(0)) {
		t.Error("uid 0 must not trust a rootless path")
	}
}

func TestSafeAncestorsUIDBoundary(t *testing.T) {
	const p = "/run/user/1/podman/podman.sock"
	lstat := func(path string) (fileOwnership, bool) {
		if path == "/run/user/1" {
			return fileOwnership{IsDir: true, UID: 1}, true
		}
		return fileOwnership{IsDir: true, UID: 0}, true
	}
	if !safeAncestors(p, 1, lstat) {
		t.Error("ancestor owned by agent uid 1 should be accepted")
	}
	if safeAncestors(p, 0, lstat) {
		t.Error("ancestor owned by 1 must be rejected for agent uid 0")
	}
	if safeAncestors(p, -1, lstat) {
		t.Error("ancestor owned by 1 must be rejected for agent uid -1")
	}
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "pw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestDialUnixSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets")
	}
	dir := shortTempDir(t)
	path := filepath.Join(dir, "s.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if !dialUnixSocket(path) {
		t.Error("dial to a listening socket should succeed")
	}
	if dialUnixSocket(filepath.Join(dir, "none.sock")) {
		t.Error("dial to a missing socket should fail")
	}
}

func TestDockerDialTimeout(t *testing.T) {
	if got := dockerDialTimeout(); got != 250*time.Millisecond {
		t.Fatalf("dockerDialTimeout = %v, want 250ms", got)
	}
}

func TestStatPath(t *testing.T) {
	dir := t.TempDir()
	if err := statPath(dir); err != nil {
		t.Error("existing path should exist")
	}
	if err := statPath(filepath.Join(dir, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Error("missing path should not exist")
	}
}
