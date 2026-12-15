// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A label-mode working directory can't be made inside an operation directory
// that is gone.
func TestLabelCwdFailsWhenTheOperationDirIsGone(t *testing.T) {
	cm := &ComposeManager{stacksDir: t.TempDir()}
	op := &composeOp{dir: filepath.Join(t.TempDir(), "gone")}
	cwd, cleanup, err := cm.labelCwd(op)
	if err == nil || !strings.Contains(err.Error(), "creating the label-mode working directory") {
		t.Fatalf("labelCwd = %q, %v, want the creation failure", cwd, err)
	}
	if cleanup != nil {
		t.Fatal("a failed labelCwd returned a cleanup func")
	}
}

// Outside the sandbox the working directory is an operation of its own, which
// the scratch-root overlap check can still refuse.
func TestLabelCwdRefusesAScratchRootOverlappingTheStacksDir(t *testing.T) {
	stacks := useTmpBase(t)
	cm := &ComposeManager{stacksDir: stacks}
	if _, _, err := cm.labelCwd(nil); !errors.Is(err, errScratchOverlap) {
		t.Fatalf("labelCwd(nil) = %v, want errScratchOverlap", err)
	}
}

// A refused stack that can't get a label-mode working directory stays refused,
// and the response names both reasons.
func TestLabelModeUnavailableWithoutAWorkingDirectoryStaysRefused(t *testing.T) {
	cm, _ := refusedStack(t)
	// Point the scratch root at the stacks directory itself, so the operation
	// directory label mode needs can't be created.
	base := cm.stacksDir
	old := composeTmpBase
	composeTmpBase = func() string { return base }
	t.Cleanup(func() { composeTmpBase = old })

	resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "down"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || resp.LabelMode || !strings.Contains(resp.Error, "label mode is not available") {
		t.Fatalf("resp = %+v, want a refusal that says label mode is not available", resp)
	}
	if entries, err := os.ReadDir(filepath.Join(base, composeScratchDir)); err == nil && len(entries) != 0 {
		t.Fatalf("scratch entries left behind: %v", entries)
	}
}

// The journal sync runs before the sandbox opens the verified executables. When
// it fails, the launch is refused and the launcher never starts.
func TestRunComposeSandboxedRefusesWhenThePrepareFails(t *testing.T) {
	r := newSandboxRig(t)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")
	l, done := r.launchFor(t)
	defer done()
	l.beforeStart = func() error { return errors.New("journal sync failed") }
	l.started = func() { t.Error("started ran for a refused launch") }

	cmd := exec.Command(r.compose)
	err := r.cm.runCompose(cmd, l)
	if err == nil || !strings.Contains(err.Error(), "journal sync failed") {
		t.Fatalf("err = %v, want the prepare failure", err)
	}
	if cmd.Process != nil {
		t.Fatal("the launcher started after the prepare failed")
	}
	if _, ran := r.read(t, "self-args"); ran {
		t.Error("the launcher ran after the prepare failed")
	}
}

// A launcher that can't be started reports the start error as it is: there is
// no status pipe to wait on, and the unused write end is closed again.
func TestRunComposeSandboxedReportsALauncherThatCantStart(t *testing.T) {
	r := newSandboxRig(t)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")
	l, done := r.launchFor(t)
	defer done()
	if err := os.Chmod(r.self, 0o600); err != nil {
		t.Fatal(err)
	}
	l.started = func() { t.Error("started ran for a launcher that never started") }

	cmd := exec.CommandContext(t.Context(), r.compose)
	err := r.cm.runCompose(cmd, l)
	if err == nil || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("err = %v, want the permission error from the failed start", err)
	}
	if cmd.Process != nil {
		t.Fatal("a launcher that can't be executed has a process")
	}
}

// A process that escapes the launcher's group while holding the status pipe
// keeps it open past the drain. Exit status 0 then isn't evidence that Compose
// started, so the run fails instead of reporting success.
func TestRunComposeSandboxedRefusesAnUnconfirmedLaunch(t *testing.T) {
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("needs perl to leave the process group")
	}
	r := newSandboxRig(t)
	// The launcher inherits the status pipe as descriptor 5 and hands it to a
	// session of its own, then exits cleanly without ever execing Compose.
	mkfile(t, r.self, []byte("#!/bin/sh\n"+perl+" -MPOSIX -e 'POSIX::setsid(); exec \"sleep\", \"2\"' &\nexit 0\n"), 0o755)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")
	oldDrain := composeStatusDrain
	composeStatusDrain = 100 * time.Millisecond
	t.Cleanup(func() { composeStatusDrain = oldDrain })
	l, done := r.launchFor(t)
	defer done()
	l.started = func() { t.Error("started ran for an unconfirmed launch") }

	err = r.cm.runCompose(exec.CommandContext(t.Context(), r.compose), l)
	if err == nil || !strings.Contains(err.Error(), "did not confirm that Compose started") {
		t.Fatalf("err = %v, want the unconfirmed launch refused", err)
	}
}
