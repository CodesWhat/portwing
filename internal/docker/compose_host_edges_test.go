// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func TestComposeHostDescriptorErrors(t *testing.T) {
	dir := t.TempDir()
	f, err := os.CreateTemp(dir, "closed")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := regularFileInfo(f, 1); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("closed file: %v", err)
	}
	if _, err := openComposeBinary(filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing binary: %v", err)
	}
	if _, err := readDockerConfigBytes(iotest.ErrReader(io.ErrUnexpectedEOF), dir); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read failure: %v", err)
	}
	if _, err := readDockerConfigBytes(strings.NewReader(strings.Repeat("x", maxDockerConfigBytes+1)), dir); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("config grew past limit: %v", err)
	}
}

func TestComposeHostProbeAndUnknownPluginOrder(t *testing.T) {
	bin := t.TempDir()
	mkfile(t, filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"$@\"\n"), 0o755)
	t.Setenv("PATH", bin)
	got, err := composeVersionProbe(t.Context())
	if err != nil || strings.TrimSpace(got) != "compose version" {
		t.Fatalf("probe = %q, %v", got, err)
	}
	cm := &ComposeManager{stacksDir: t.TempDir()}
	if cm.stackControlled("") {
		t.Fatal("empty path classified as stack controlled")
	}
	t.Setenv("DOCKER_CONFIG", bin)
	mkfile(t, filepath.Join(bin, "config.json"), []byte("{"), 0o600)
	if got := cm.execTrustProblem(); got != "" {
		t.Fatalf("malformed config classified as a stack path: %s", got)
	}
}

func TestOperatorConfigWithoutUsableHome(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", "")
	origHome, origUser := userHomeDir, currentUser
	userHomeDir = func() (string, error) { return "relative/home", nil }
	currentUser = func() (*user.User, error) { return nil, errors.New("no account") }
	t.Cleanup(func() { userHomeDir, currentUser = origHome, origUser })
	if got := operatorDockerConfigDir(); got != "" {
		t.Fatalf("config directory = %q, want none", got)
	}
}

func TestOperatorConfigRelativeToRemovedDirectory(t *testing.T) {
	gone := t.TempDir()
	t.Chdir(gone)
	if err := os.Remove(gone); err != nil {
		t.Skipf("cannot remove current directory: %v", err)
	}
	if _, err := os.Getwd(); err == nil {
		t.Skip("removed working directory still resolves")
	}
	t.Setenv("DOCKER_CONFIG", "relative-config")
	if got := operatorDockerConfigDir(); got != "" {
		t.Fatalf("config directory = %q, want none", got)
	}
}
