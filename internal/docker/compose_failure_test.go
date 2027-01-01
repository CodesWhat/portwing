// SPDX-License-Identifier: MIT

package docker

// compose_failure_test.go pins how Execute reports a compose subprocess that
// does not finish cleanly. Hawser issue #84 was an edge compose subprocess that
// exited while the job reported success. The caller reads ComposeResponse, so
// the exit status or kill reason must be in Error with Success false.
//
// These tests write and exec a script, so none are parallel: a concurrent fork
// inherits the script's still-open write descriptor and exec fails with
// ETXTBSY (see TestExecute_MergesStdoutAndStderr).

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// mkStack creates a stack directory holding a minimal compose file, so a
// request for it gets past the compose input guard, which refuses a stack with
// no compose file of its own.
func mkStack(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func composeScriptManager(t *testing.T, script string) *ComposeManager {
	t.Helper()
	dir := t.TempDir()
	mkStack(t, filepath.Join(dir, "app"))
	bin := filepath.Join(dir, "compose.sh")
	if err := os.WriteFile(bin, []byte("#!/usr/bin/env sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &ComposeManager{stacksDir: dir, composeBin: bin, isV2: false}
}

func TestExecuteReportsNonZeroExitStatus(t *testing.T) {
	cm := composeScriptManager(t, "printf 'pulling' \nprintf 'boom' >&2\nexit 3\n")

	resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up"})
	if err != nil {
		t.Fatalf("Execute: unexpected error %v", err)
	}
	if resp.Success {
		t.Fatal("Success = true for a subprocess that exited 3")
	}
	if !strings.Contains(resp.Error, "exit status 3") {
		t.Errorf("Error = %q, want it to carry the exit status", resp.Error)
	}
	if resp.Output != "pulling\nboom" {
		t.Errorf("Output = %q, want stdout then stderr so the caller can see why", resp.Output)
	}
}

func TestExecuteReportsSelfKilledSubprocess(t *testing.T) {
	cm := composeScriptManager(t, "printf 'starting'\nkill -9 $$\n")

	resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up"})
	if err != nil {
		t.Fatalf("Execute: unexpected error %v", err)
	}
	if resp.Success {
		t.Fatal("Success = true for a subprocess killed by SIGKILL")
	}
	if !strings.Contains(resp.Error, "signal: killed") {
		t.Errorf("Error = %q, want it to carry the kill reason", resp.Error)
	}
	if resp.Output != "starting" {
		t.Errorf("Output = %q, want the output produced before the kill", resp.Output)
	}
}

func TestExecuteReportsSubprocessStoppedByContextCancel(t *testing.T) {
	cm := composeScriptManager(t, "touch started\nexec sleep 30\n")
	startedFile := filepath.Join(cm.stacksDir, "app", "started")
	ctx, cancel, started := contextWithCancelOnFile(t, startedFile)
	defer cancel()

	resp, err := cm.Execute(ctx, ComposeRequest{StackName: "app", Operation: "up"})
	if err != nil {
		t.Fatalf("Execute: unexpected error %v", err)
	}
	if !started() {
		t.Fatal("the compose script never wrote its start marker, so the cancel did not prove an in-flight kill")
	}
	if resp.Success {
		t.Fatal("Success = true for a subprocess killed by context cancellation")
	}
	if !strings.Contains(resp.Error, "terminated") {
		t.Errorf("Error = %q, want it to carry the SIGTERM reason", resp.Error)
	}
	if !resp.Cancelled {
		t.Error("Cancelled = false for a subprocess stopped by context cancellation")
	}
}

// TestExecuteZeroExitWithStderrIsSuccessWithOutputSurfaced documents the
// chosen contract for the exit-zero-with-stderr case. Compose writes ordinary
// progress ("Container x Started") to stderr, so stderr output alone cannot
// mean failure, and the exit status is authoritative. The stderr text is still
// returned in Output so a caller that wants to inspect it can.
func TestExecuteZeroExitWithStderrIsSuccessWithOutputSurfaced(t *testing.T) {
	cm := composeScriptManager(t, "printf 'warning: orphan containers' >&2\nexit 0\n")

	resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up"})
	if err != nil {
		t.Fatalf("Execute: unexpected error %v", err)
	}
	if !resp.Success || resp.Error != "" {
		t.Fatalf("Success = %v, Error = %q, want success: exit status is authoritative", resp.Success, resp.Error)
	}
	if resp.Output != "warning: orphan containers" {
		t.Errorf("Output = %q, want the stderr text surfaced", resp.Output)
	}
}

func TestExecuteReportsMissingComposeBinary(t *testing.T) {
	dir := t.TempDir()
	mkStack(t, filepath.Join(dir, "app"))
	cm := &ComposeManager{stacksDir: dir, composeBin: filepath.Join(dir, "does-not-exist"), isV2: false}

	resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up"})
	if err != nil {
		t.Fatalf("Execute: unexpected error %v", err)
	}
	if resp.Success || resp.Error == "" {
		t.Fatalf("Success = %v, Error = %q, want a failure that names the cause", resp.Success, resp.Error)
	}
}

// contextWithCancelOnFile returns a context that is canceled once path exists,
// so a test kills the subprocess only after it has really started. The 10s
// bound only stops the watcher if the script never starts; a healthy run
// cancels within milliseconds.
func contextWithCancelOnFile(t *testing.T, path string) (context.Context, context.CancelFunc, func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	var seen atomic.Bool
	go func() {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(path); err == nil {
				seen.Store(true)
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
		cancel()
	}()
	return ctx, cancel, seen.Load
}

func TestExecutePSDiagnostics(t *testing.T) {
	const rows = "{\"ID\":\"first\"}\n{\"ID\":\"second\"}\n"
	const warning = "version is obsolete"
	for _, tc := range []struct {
		name, script string
		want         ComposeResponse
	}{
		{"success", "printf '" + rows + "'\nprintf '" + warning + "' >&2\n", ComposeResponse{Success: true, Output: rows, Stderr: warning}},
		{"failure", "printf 'partial'\nprintf 'failed' >&2\nexit 1\n", ComposeResponse{Output: "partial\nfailed", Error: "exit status 1"}},
		{"truncated", "dd if=/dev/zero bs=1048576 count=11 2>/dev/null\n", ComposeResponse{Error: "compose ps exceeded the combined output limit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cm := composeScriptManager(t, tc.script)
			resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "ps"})
			if err != nil {
				t.Fatal(err)
			}
			if *resp != tc.want {
				t.Fatalf("success=%t output=%.100q stderr=%.100q error=%q", resp.Success, resp.Output, resp.Stderr, resp.Error)
			}
		})
	}
}
