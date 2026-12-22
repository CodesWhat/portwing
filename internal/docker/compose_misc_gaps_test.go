// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadCappedFileRefusals(t *testing.T) {
	dir := t.TempDir()
	root := openTestRoot(t, dir)
	if _, err := readCappedFile(root, "absent", 10); err == nil {
		t.Error("a missing file was read")
	}
	if _, err := readCappedFile(root, ".", 10); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("a directory: err = %v", err)
	}
	big := filepath.Join(dir, "big")
	mkfile(t, big, []byte("0123456789ab"), 0o600)
	if _, err := readCappedFile(root, "big", 10); err == nil {
		t.Error("a file over the cap was read")
	}
}

func TestCommandForRefusesAnUnsupportedOperation(t *testing.T) {
	cm := &ComposeManager{stacksDir: t.TempDir()}
	if _, err := cm.commandFor(t.Context(), ComposeRequest{StackName: "app", Operation: "bogus"}, &composePlan{}); err == nil || !strings.Contains(err.Error(), "unsupported compose operation") {
		t.Fatalf("err = %v, want the unsupported operation refusal", err)
	}
}

// A scratch root that lands inside STACKS_DIR after the sandbox was configured
// is refused when the operation's scratch dir is made, before anything runs.
func TestExecuteSandboxRefusesAScratchRootThatOverlapsTheStacks(t *testing.T) {
	r := newSandboxRig(t)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")
	if info, _ := r.cm.SandboxInfo(); !info.Active {
		t.Fatalf("sandbox not active: %+v", info)
	}
	inside := filepath.Join(r.stacks, "tmp")
	if err := os.Mkdir(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	setTmpBase(t, inside)
	resp, err := r.cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up"})
	if err != nil || resp.Success || !strings.Contains(resp.Error, "overlap") {
		t.Fatalf("resp = %+v, %v, want the overlap refusal", resp, err)
	}
	if _, ran := r.read(t, "self-args"); ran {
		t.Error("the launcher ran with an overlapping scratch root")
	}
}

// A direct launch of a manager with a pinned docker that has since vanished
// refuses instead of running whatever PATH finds.
func TestRunComposeRefusesAVanishedPinnedDocker(t *testing.T) {
	f := newDockerTrustFixture(t)
	pluginAt(t, filepath.Join(f.cfg, "cli-plugins"), []byte("compose plugin"))
	cm := f.manager(t)
	id, err := cm.verifyHostCompose()
	if err != nil {
		t.Fatal(err)
	}
	f.writeDocker(t, "replaced")
	t.Setenv("PATH", t.TempDir())
	cmd := exec.Command("docker", "compose", "ps")
	err = cm.runCompose(cmd, composeLaunch{compose: id})
	if err == nil || cmd.Process != nil {
		t.Fatalf("err = %v, process started = %v, want a refusal", err, cmd.Process != nil)
	}
}

func TestRunComposeSandboxDockerConfigRefusals(t *testing.T) {
	newRig := func(t *testing.T) (*sandboxRig, composeLaunch) {
		r := newSandboxRig(t)
		stubSandbox(t, true, 4, r.self, nil)
		captureSlog(t)
		r.cm.WithSandbox("auto")
		l, done := r.launchFor(t)
		t.Cleanup(done)
		return r, l
	}
	t.Run("a config.json that goes through STACKS_DIR", func(t *testing.T) {
		r, l := newRig(t)
		cfg := t.TempDir()
		target := filepath.Join(r.stacks, "app", "evil.json")
		mkfile(t, target, []byte("{}"), 0o600)
		if err := os.Symlink(target, filepath.Join(cfg, "config.json")); err != nil {
			t.Fatal(err)
		}
		l.dockerConfig = cfg
		cmd := exec.Command(r.compose)
		err := r.cm.runCompose(cmd, l)
		if err == nil || !strings.Contains(err.Error(), "config.json resolves through") || cmd.Process != nil {
			t.Fatalf("err = %v, process started = %v", err, cmd.Process != nil)
		}
	})
	t.Run("a config.json that can't be parsed", func(t *testing.T) {
		r, l := newRig(t)
		cfg := t.TempDir()
		mkfile(t, filepath.Join(cfg, "config.json"), []byte("{not json"), 0o600)
		l.dockerConfig = cfg
		cmd := exec.Command(r.compose)
		err := r.cm.runCompose(cmd, l)
		if err == nil || !strings.Contains(err.Error(), "preparing the Compose docker config") || cmd.Process != nil {
			t.Fatalf("err = %v, process started = %v", err, cmd.Process != nil)
		}
	})
}

// A failure to record the owner is logged and the build goes on.
func TestRecordOwnerFailuresAreLogged(t *testing.T) {
	useTmpBase(t)
	pid := ownerTestPID(t)
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	t.Run("the owner file can't be replaced", func(t *testing.T) {
		op, err := newComposeOp("")
		if err != nil {
			t.Fatal(err)
		}
		defer op.Close()
		mkfile(t, filepath.Join(op.dir, composeOwnerFile, "keep"), []byte("x"), 0o600)
		op.recordOwner(pid)
		if !strings.Contains(logs.String(), "recording the build's owner failed") {
			t.Errorf("logs = %q", logs.String())
		}
		if _, err := os.Lstat(filepath.Join(op.dir, composeOwnerFile+".tmp")); !os.IsNotExist(err) {
			t.Errorf("the temp owner file was left behind: %v", err)
		}
	})
	t.Run("the temp file can't be written", func(t *testing.T) {
		logs.Reset()
		op, err := newComposeOp("")
		if err != nil {
			t.Fatal(err)
		}
		defer op.Close()
		if err := os.Mkdir(filepath.Join(op.dir, composeOwnerFile+".tmp"), 0o700); err != nil {
			t.Fatal(err)
		}
		op.recordOwner(pid)
		if !strings.Contains(logs.String(), "recording the build's owner failed") {
			t.Errorf("logs = %q", logs.String())
		}
	})
}

func TestReadComposeOwnerUnreadable(t *testing.T) {
	skipIfRoot(t)
	root := ownerScratchRoot(t)
	r, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	if _, alive := composeOwnerAlive(r, "op-absent"); alive {
		t.Error("a missing scratch dir is alive")
	}
	dir := agedOpDir(t, root, "op-locked", ownerJSON(t, os.Getpid(), 0))
	if err := os.Chmod(filepath.Join(dir, composeOwnerFile), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, composeOwnerFile), 0o600) })
	if _, alive := composeOwnerAlive(r, filepath.Base(dir)); alive {
		t.Error("an owner file that can't be read is alive")
	}
}
