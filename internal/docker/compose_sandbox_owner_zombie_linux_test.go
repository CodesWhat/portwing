// SPDX-License-Identifier: MIT

package docker

import (
	"syscall"
	"testing"
	"time"
)

// prSetChildSubreaper is PR_SET_CHILD_SUBREAPER from <linux/prctl.h>.
const prSetChildSubreaper = 36

// A group whose only members are zombies is finished. The test process becomes
// the reaper of orphans and never waits for them, like an agent that runs as
// PID 1 in a container, so the killed group's leftover member stays a zombie
// that kill(-pgid, 0) still reports.
func TestSweepRemovesScratchWhenOnlyZombiesRemain(t *testing.T) {
	if _, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0); e != 0 {
		t.Skipf("PR_SET_CHILD_SUBREAPER unavailable: %v", e)
	}
	t.Cleanup(func() { _, _, _ = syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, 0, 0) })

	root := ownerScratchRoot(t)
	cmd := startGroup(t, "sleep 30 & exec sleep 0.1")
	pgid := cmd.Process.Pid
	start, _ := procStartTime(pgid)
	dir := agedOpDir(t, root, "zombie", ownerJSON(t, pgid, start))
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := sweepComposeTmpDirs(time.Now()); got != 0 || !exists(dir) {
		t.Fatalf("removed %d, exists = %v: a group with a live member must stay", got, exists(dir))
	}

	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	// The member is now a zombie child of this process, which never reaps it.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if live, known := groupHasLiveMember(pgid); known && !live {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := syscall.Kill(-pgid, 0); err != nil {
		t.Skipf("the member was reaped (%v), so the zombie case can't be made here", err)
	}
	if got := sweepComposeTmpDirs(time.Now()); got != 1 || exists(dir) {
		t.Fatalf("removed %d, exists = %v: scratch of a zombie-only group must go", got, exists(dir))
	}
}
