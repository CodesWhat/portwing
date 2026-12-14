// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"errors"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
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
	got, err := composeVersionProbe(t.Context(), "docker", nil, "compose", "version")
	if err != nil || strings.TrimSpace(got) != "compose version" {
		t.Fatalf("probe = %q, %v", got, err)
	}
	cm := &ComposeManager{stacksDir: t.TempDir()}
	if cm.stackControlled("") {
		t.Fatal("empty path classified as stack controlled")
	}
	t.Setenv("DOCKER_CONFIG", bin)
	mkfile(t, filepath.Join(bin, "config.json"), []byte("{"), 0o600)
	if got := cm.execTrustProblem(); !strings.Contains(got, "config.json can't be read") {
		t.Fatalf("malformed config should fail trust checks: %s", got)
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

func TestStandaloneComposeVersionRefresh(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	writeVersion := func(dir, version string) string {
		return pluginAt(t, dir, []byte("#!/bin/sh\n[ \"$*\" = version ] || exit 1\necho 'docker-compose version "+version+"'\n"))
	}
	executable := writeVersion(bin, "1.29.2")
	cm := NewComposeManager(t.TempDir(), "1.45", "")
	if got := cm.HostInfo().Version; got != "1.29.2" {
		t.Fatalf("standalone version = %q, want 1.29.2", got)
	}
	if err := os.Rename(writeVersion(t.TempDir(), "1.29.3"), executable); err != nil {
		t.Fatal(err)
	}
	if got := cm.HostInfo().Version; got != "1.29.3" {
		t.Fatalf("updated standalone version = %q, want 1.29.3", got)
	}
}

func TestChangedComposeIsCheckedForTrustBeforeVersionProbe(t *testing.T) {
	cm, stacks, cfg := trustFixture(t)
	plugin := cm.selectComposeBinary()
	cm.versionID, cm.versionIDSet = plugin.id, true
	if err := plugin.file.Close(); err != nil {
		t.Fatal(err)
	}
	target := pluginAt(t, stacks, []byte("untrusted"))
	replacement := filepath.Join(cfg, "cli-plugins", "docker-compose.new")
	if err := os.Symlink(target, replacement); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, filepath.Join(cfg, "cli-plugins", "docker-compose")); err != nil {
		t.Fatal(err)
	}
	orig := composeVersionProbe
	composeVersionProbe = func(context.Context, string, []string, ...string) (string, error) {
		t.Fatal("probed a stack-controlled executable")
		return "", nil
	}
	t.Cleanup(func() { composeVersionProbe = orig })
	if got := cm.HostInfo().Version; got != "" {
		t.Fatalf("untrusted Compose version = %q, want unknown", got)
	}
	if err := cm.verifyComposeIdentity(cm.versionID); err == nil || !strings.Contains(err.Error(), "STACKS_DIR") {
		t.Fatalf("verifyComposeIdentity = %v, want an executable trust refusal", err)
	}
}

func TestExecuteRefusesComposeChangedAfterVersionCheck(t *testing.T) {
	cm, stacks, cfg := trustFixture(t)
	mkStack(t, filepath.Join(stacks, "app"))
	plugin := filepath.Join(cfg, "cli-plugins", "docker-compose")
	next := pluginAt(t, t.TempDir(), []byte("new plugin"))
	orig := readBuildInfo
	readBuildInfo = func(r io.ReaderAt) (*debug.BuildInfo, error) {
		if err := os.Rename(next, plugin); err != nil {
			t.Fatal(err)
		}
		return fakeBuildInfo("v2.17.0")(r)
	}
	t.Cleanup(func() { readBuildInfo = orig })
	resp, err := cm.Execute(t.Context(), ComposeRequest{Operation: "ps", StackName: "app"})
	if err != nil || resp.Success || !strings.Contains(resp.Error, "Compose executable changed") {
		t.Fatalf("Execute = %+v, %v, want a changed executable refusal", resp, err)
	}
}

func TestExecuteChecksComposeVersionAfterWaitingForStack(t *testing.T) {
	cm, stacks, cfg := trustFixture(t)
	cm.versionCheck = ComposeVersionCheckRequire
	mkStack(t, filepath.Join(stacks, "app"))
	req := ComposeRequest{Operation: "ps", StackName: "app"}
	lockKey, err := cm.validateRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	unlock, err := cm.lockStackChain(ctx, lockKey)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(unlock)
	defer release()

	orig := readBuildInfo
	readBuildInfo = func(r io.ReaderAt) (*debug.BuildInfo, error) {
		buf := make([]byte, len("plugin"))
		_, err := r.ReadAt(buf, 0)
		if err != nil {
			return nil, err
		}
		version := "v2.17.0"
		if string(buf) == "update" {
			version = "v2.14.1"
		}
		return fakeBuildInfo(version)(r)
	}
	t.Cleanup(func() { readBuildInfo = orig })
	type result struct {
		resp *ComposeResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := cm.Execute(ctx, req)
		done <- result{resp: resp, err: err}
	}()
	defer func() {
		cancel()
		release()
		<-done
	}()
	waitQueued(t, cm, lockKey, 1)
	plugin := filepath.Join(cfg, "cli-plugins", "docker-compose")
	if err := os.Rename(pluginAt(t, t.TempDir(), []byte("update")), plugin); err != nil {
		t.Fatal(err)
	}
	release()
	select {
	case got := <-done:
		close(done)
		if got.err != nil || got.resp.Success || !strings.Contains(got.resp.Error, "v2.14.1") {
			t.Fatalf("Execute = %+v, %v, want a refusal naming the new version", got.resp, got.err)
		}
	case <-ctx.Done():
		t.Fatal("Execute did not complete after lock release")
	}
}
