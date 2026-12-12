// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"testing"
	"time"
)

func TestSweepTreatsAStartTimeMismatchAsDead(t *testing.T) {
	root := ownerScratchRoot(t)
	cmd := startGroup(t, "exec sleep 30")
	pgid := cmd.Process.Pid
	start, ok := procStartTime(pgid)
	if !ok || start == 0 {
		t.Fatalf("procStartTime(%d) = %d, %v", pgid, start, ok)
	}
	reused := agedOpDir(t, root, "reused", ownerJSON(t, pgid, start+1))
	same := agedOpDir(t, root, "same", ownerJSON(t, pgid, start))
	// A record from a platform with no start time is trusted on the kill alone.
	noStart := agedOpDir(t, root, "nostart", ownerJSON(t, pgid, 0))

	if got := sweepComposeTmpDirs(time.Now()); got != 1 {
		t.Fatalf("removed %d, want 1 (only the mismatched start time)", got)
	}
	if exists(reused) {
		t.Error("scratch of a reused pid survived")
	}
	if !exists(same) || !exists(noStart) {
		t.Error("scratch of the live leader was removed")
	}
}

func TestParseProcStartTime(t *testing.T) {
	// comm holds a space and parentheses; field 22 is the 20th after the last ')'.
	line := "4242 (a) b (c)) S 1 4242 4242 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 987654 1024 2 18446744073709551615"
	if got, ok := parseProcStartTime([]byte(line)); !ok || got != 987654 {
		t.Fatalf("got %d, %v, want 987654", got, ok)
	}
	for _, bad := range []string{"", "no paren", "1 (x) S 1 2", "1 (x) S 1 4242 4242 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 notanumber 1"} {
		if _, ok := parseProcStartTime([]byte(bad)); ok {
			t.Errorf("parsed %q", bad)
		}
	}
}
