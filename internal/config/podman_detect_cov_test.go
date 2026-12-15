// SPDX-License-Identifier: MIT

package config

import (
	"bytes"
	"log/slog"
	"strings"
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

// With no Docker socket present and a trusted rootless Podman socket that
// accepts a connection, detection picks the Podman socket and says why.
func TestDetectDockerSocketFallsBackToATrustedPodmanSocket(t *testing.T) {
	const podman = "/run/user/1/podman/podman.sock"
	logs := captureDetectLog(t)
	exists := func(p string) bool { return p == podman }
	dial := func(p string) bool { return p == podman }

	got := detectDockerSocketWith(t.TempDir(), "", 1, rootlessFake(1), exists, dial)
	if got != podman {
		t.Fatalf("detectDockerSocketWith = %q, want %q", got, podman)
	}
	if !strings.Contains(logs.String(), "using the first Podman socket that did") {
		t.Fatalf("log = %q, want the Podman fallback named", logs.String())
	}
}

// A Podman socket the process doesn't trust is never picked, and a lone
// existing Docker path that refuses connections still wins by existence.
func TestDetectDockerSocketIgnoresAnUntrustedPodmanSocket(t *testing.T) {
	const podman = "/run/user/1/podman/podman.sock"
	logs := captureDetectLog(t)
	exists := func(p string) bool { return p == podman }
	dial := func(string) bool { return true }

	// Owned by another user: not trusted, so the candidate list stays empty and
	// nothing is probed.
	got := detectDockerSocketWith(t.TempDir(), "", 1, rootlessFake(2), exists, dial)
	if got == podman {
		t.Fatalf("detectDockerSocketWith picked the untrusted Podman socket %q", got)
	}
	if strings.Contains(logs.String(), "Podman socket") {
		t.Fatalf("log = %q, want no Podman fallback line", logs.String())
	}
}
