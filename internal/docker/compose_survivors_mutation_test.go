// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/sandbox"
)

// The launcher's status message wraps the run error when the launcher also
// exited non-zero, and stands alone when it exited cleanly after reporting.
func TestSandboxLauncherFailureWrapsTheRunErrorOnlyWhenThereIsOne(t *testing.T) {
	run := func(t *testing.T, exit int) *ComposeResponse {
		t.Helper()
		r := newSandboxRig(t)
		mkfile(t, r.self, []byte("#!/bin/sh\n"+
			"cat <&3 > '"+r.rec+"/policy.json'\n"+
			"echo '13 setting up the ruleset failed' >&5\n"+
			fmt.Sprintf("exit %d\n", exit)), 0o755)
		stubSandbox(t, true, 4, r.self, nil)
		captureSlog(t)
		r.cm.WithSandbox("auto")
		r.cm.WithTxnDir(t.TempDir())
		resp, err := r.cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up"})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	const msg = "the Compose sandbox launcher failed before it ran Compose: setting up the ruleset failed"
	t.Run("a non-zero exit is wrapped", func(t *testing.T) {
		resp := run(t, 1)
		if resp.Success || !strings.Contains(resp.Error, msg+": exit status 1") {
			t.Fatalf("resp = %+v, want the message followed by the exit status", resp)
		}
	})
	t.Run("a clean exit is not", func(t *testing.T) {
		resp := run(t, 0)
		if resp.Success || !strings.Contains(resp.Error, msg) || strings.Contains(resp.Error, "exit status") {
			t.Fatalf("resp = %+v, want the message alone", resp)
		}
	})
}

// A status pipe read that failed with nothing read is reported, and one that
// held nothing and ended cleanly has no message. Neither counts as marked.
func TestParseLauncherStatusReadFailureWithNoData(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"read failure": {errors.New("boom"), "its status pipe could not be read: boom"},
		"clean end":    {nil, ""},
		"deadline":     {os.ErrDeadlineExceeded, ""},
	} {
		if marked, got := parseLauncherStatus(nil, tc.err); marked || got != tc.want {
			t.Errorf("%s: parseLauncherStatus(nil, %v) = %t, %q, want false, %q", name, tc.err, marked, got, tc.want)
		}
	}
}

// With no inherited environment the result is still the three scratch entries.
// A capacity hint of len-3 would panic here.
func TestComposeOpEnvWithAnEmptyEnvironment(t *testing.T) {
	op := &composeOp{dir: t.TempDir()}
	got := op.env(nil, false)
	if len(got) != 3 || got[0] != "TMPDIR="+op.dir {
		t.Fatalf("env(nil) = %v, want the three scratch entries", got)
	}
}

// The launcher debug flag follows the variable: set means on, unset means off.
func TestLoadSandboxPolicyDebugFollowsTheVariable(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	self := filepath.Join(dir, "agent")
	mkfile(t, self, []byte("x"), 0o755)
	oldInspect := elfInspect
	elfInspect = func(string) (elfLoaderInfo, error) { return elfLoaderInfo{}, nil }
	t.Cleanup(func() { elfInspect = oldInspect })
	debug := func(value string) bool {
		t.Helper()
		t.Setenv(sandbox.DebugEnv, value)
		cm := &ComposeManager{}
		cm.sandbox.self = self
		pol, err := cm.loadSandboxPolicy(composeSandboxStackFD)
		if err != nil {
			t.Fatal(err)
		}
		return pol.Debug
	}
	if !debug("1") {
		t.Error("Debug is off with the variable set")
	}
	if debug("") {
		t.Error("Debug is on with the variable empty")
	}
}

// A PT_INTERP segment of exactly maxInterpBytes is read, and one byte more is
// refused.
func TestElfInspectInterpreterAtTheExactBound(t *testing.T) {
	dir := t.TempDir()
	at := filepath.Join(dir, "at")
	mkfile(t, at, fakeELF(strings.Repeat("a", maxInterpBytes-1)), 0o755) // plus the NUL
	info, err := elfInspect(at)
	if err != nil || len(info.interp) != maxInterpBytes-1 {
		t.Fatalf("elfInspect at the bound = %d bytes, %v", len(info.interp), err)
	}
	over := filepath.Join(dir, "over")
	mkfile(t, over, fakeELF(strings.Repeat("a", maxInterpBytes)), 0o755)
	if _, err := elfInspect(over); err == nil || !strings.Contains(err.Error(), "PT_INTERP") {
		t.Fatalf("err = %v, want a PT_INTERP refusal one byte over", err)
	}
}

// A scratch dir is swept only once it is older than composeTmpMaxAge: at
// exactly that age it stays.
func TestSweepComposeTmpDirsAtTheExactAge(t *testing.T) {
	base := useTmpBase(t)
	root := filepath.Join(base, composeScratchDir)
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	mtime := time.Now().Truncate(time.Second)
	p := filepath.Join(root, "op-edge")
	if err := os.MkdirAll(filepath.Join(p, "buildx"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if got := sweepComposeTmpDirs(mtime.Add(composeTmpMaxAge)); got != 0 {
		t.Fatalf("a dir exactly %v old was swept", composeTmpMaxAge)
	}
	if got := sweepComposeTmpDirs(mtime.Add(composeTmpMaxAge + time.Second)); got != 1 {
		t.Fatalf("swept %d, want the dir one second past the age", got)
	}
}

// A restore copies a backup of exactly the per-file limit and refuses one byte
// more.
func TestRestoreBackupAtTheExactLimit(t *testing.T) {
	gapsNoSync(t)
	try := func(t *testing.T, limit int64) error {
		t.Helper()
		setInt64(t, &txnMaxBackupFile, limit)
		stacks, _ := journalFixture(t)
		app := filepath.Join(stacks, "app")
		opDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(opDir, "0000.bak"), []byte("old\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		change := stackChange{Rel: "compose.yaml", Backup: "0000.bak", Restore: ".portwing-r1", Mode: 0o640}
		return restoreBackup(gapsPinned(t, app), opDir, change)
	}
	if err := try(t, 4); err != nil {
		t.Fatalf("a 4 byte backup with a 4 byte limit: %v", err)
	}
	if err := try(t, 3); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("a 4 byte backup with a 3 byte limit: %v", err)
	}
}

// A backup that fails its size check leaves no temp file behind.
func TestSaveBackupRemovesItsTempFileOnFailure(t *testing.T) {
	gapsNoSync(t)
	setInt64(t, &txnMaxBackupFile, 5)
	setInt64(t, &txnMaxBackupTotal, 1<<20)
	stacks, _ := journalFixture(t)
	opDir := t.TempDir()
	txn := &stackTxn{pin: gapsPinned(t, filepath.Join(stacks, "app")), opDir: opDir}
	err := txn.saveBackup(&stackChange{Rel: "compose.yaml", Backup: "0000.bak"})
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("saveBackup = %v, want the size refusal", err)
	}
	left, rerr := os.ReadDir(opDir)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if len(left) != 0 {
		t.Fatalf("op dir holds %v after a failed backup", left)
	}
}

// A failed unlink of the env file is the request's error and the file stays.
func TestRemoveEnvFileReportsAFailedUnlink(t *testing.T) {
	gapsSkipAsRoot(t)
	stacks, state := journalFixture(t)
	app := filepath.Join(stacks, "app")
	if err := os.Chmod(app, 0o500); err != nil { // #nosec G302 -- the test needs a directory mode that denies the unlink.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(app, 0o750) }) // #nosec G302 -- restoring a test-owned temp dir.
	if err := journalManager(stacks, state).removeEnvFile(ComposeRequest{StackName: "app"}); err == nil {
		t.Fatal("a failed unlink was reported as a success")
	}
	if _, err := os.Lstat(filepath.Join(app, ".env.drydock")); err != nil {
		t.Fatalf(".env.drydock is gone: %v", err)
	}
}

// The include graph is accepted with exactly guardMaxBases directories,
// counting the project directory, and refused with one more.
func TestGuardIncludeGraphAtTheExactBound(t *testing.T) {
	graph := func(t *testing.T, dirs int) error {
		t.Helper()
		var compose strings.Builder
		compose.WriteString("include:\n")
		files := map[string]string{}
		for i := range dirs {
			fmt.Fprintf(&compose, "  - d%d/inc.yaml\n", i)
			files[fmt.Sprintf("d%d/inc.yaml", i)] = "services: {}\n"
		}
		cm, _, _ := guardFixture(t, compose.String(), files)
		_, err := runGuard(t, cm, guardReq(), "")
		return err
	}
	if err := graph(t, guardMaxBases-1); err != nil {
		t.Fatalf("%d include dirs plus the project dir: %v", guardMaxBases-1, err)
	}
	if err := graph(t, guardMaxBases); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("%d include dirs plus the project dir: %v, want too large", guardMaxBases, err)
	}
}

// A commit that can't make its decision durable is the request's error, and
// the removed env file is put back.
func TestRemoveEnvFileReportsAFailedCommit(t *testing.T) {
	stacks, state := journalFixture(t)
	failNext := false
	setTxnStep(t, func(step, _ string) {
		if step == "promote" {
			failNext = true
		}
	})
	setTxnFsync(t, func(*os.File) error {
		if failNext {
			failNext = false
			return syscall.EIO
		}
		return nil
	})
	err := journalManager(stacks, state).removeEnvFile(ComposeRequest{StackName: "app"})
	if err == nil {
		t.Fatal("a failed commit was reported as a success")
	}
	if b, rerr := os.ReadFile(filepath.Join(stacks, "app", ".env.drydock")); rerr != nil || string(b) != "OLD=1\n" {
		t.Fatalf(".env.drydock after the rolled back removal = %q, %v", b, rerr)
	}
}
