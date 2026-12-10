// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// The minimum a stat line needs after comm is exactly three fields (state,
// ppid, pgrp), and comm's closing paren may be the very first byte when the
// line has no pid or name in front of it.
func TestParseProcStatBoundaries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		in    string
		state byte
		pgrp  int
		ok    bool
	}{
		{"exactly three fields after comm", "5 (x) S 1 42", 'S', 42, true},
		{"closing paren at index zero", ") R 1 99", 'R', 99, true},
		{"two fields after comm", "5 (x) S 1", 0, 0, false},
		{"nothing after comm", "5 (x)", 0, 0, false},
	} {
		state, pgrp, ok := parseProcStat([]byte(tc.in))
		if state != tc.state || pgrp != tc.pgrp || ok != tc.ok {
			t.Errorf("%s: got (%c, %d, %v), want (%c, %d, %v)", tc.name, state, pgrp, ok, tc.state, tc.pgrp, tc.ok)
		}
	}
}

// waitLeaderExit must block until the leader exits. Waitid with no WEXITED
// option fails at once with EINVAL, which the loop reads as "done", so a
// leader that is still running would be treated as gone.
func TestWaitLeaderExitBlocksWhileTheLeaderRuns(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})

	done := make(chan struct{})
	go func() {
		waitLeaderExit(pid)
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("waitLeaderExit returned while the leader was still running")
	case <-time.After(300 * time.Millisecond):
	}

	_ = syscall.Kill(-pid, syscall.SIGKILL)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("waitLeaderExit did not return after the leader exited")
	}
}
