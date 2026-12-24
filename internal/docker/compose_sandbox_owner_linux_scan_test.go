// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func writeFakeProcStat(t *testing.T, root string, pid int, state string, pgrp int) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stat := fmt.Sprintf("%d (a b) %s 1 %d %d 0 -1", pid, state, pgrp, pgrp)
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
}

func makeUnreadableFakeProcStat(t *testing.T, root string, pid int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, strconv.Itoa(pid), "stat"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestGroupHasLiveMemberInFakeProc(t *testing.T) {
	const pgid = 4000
	cases := []struct {
		name      string
		setup     func(t *testing.T, root string)
		wantLive  bool
		wantKnown bool
	}{
		{"live leader", func(t *testing.T, root string) {
			writeFakeProcStat(t, root, pgid, "S", pgid)
		}, true, true},
		{"zombie leader, live member", func(t *testing.T, root string) {
			writeFakeProcStat(t, root, pgid, "Z", pgid)
			writeFakeProcStat(t, root, 4001, "R", pgid)
		}, true, true},
		{"no leader, live member", func(t *testing.T, root string) {
			writeFakeProcStat(t, root, 4001, "S", pgid)
		}, true, true},
		{"only zombies", func(t *testing.T, root string) {
			writeFakeProcStat(t, root, pgid, "Z", pgid)
			writeFakeProcStat(t, root, 4001, "Z", pgid)
			writeFakeProcStat(t, root, 4002, "X", pgid)
		}, false, true},
		{"pid reused by another group", func(t *testing.T, root string) {
			writeFakeProcStat(t, root, pgid, "S", 77)
			writeFakeProcStat(t, root, 4001, "S", 77)
		}, false, true},
		{"unreadable leader", func(t *testing.T, root string) {
			makeUnreadableFakeProcStat(t, root, pgid)
		}, false, false},
		{"unreadable member", func(t *testing.T, root string) {
			makeUnreadableFakeProcStat(t, root, 4001)
		}, false, false},
		{"unreadable leader, live member", func(t *testing.T, root string) {
			makeUnreadableFakeProcStat(t, root, pgid)
			writeFakeProcStat(t, root, 4001, "R", pgid)
		}, true, true},
		{"member disappeared", func(t *testing.T, root string) {
			if err := os.Mkdir(filepath.Join(root, "4001"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, false, true},
		{"empty", func(*testing.T, string) {}, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			c.setup(t, root)
			if live, known := groupHasLiveMemberIn(root, pgid); live != c.wantLive || known != c.wantKnown {
				t.Fatalf("groupHasLiveMemberIn = live %v known %v, want live %v known %v", live, known, c.wantLive, c.wantKnown)
			}
		})
	}
	if live, known := groupHasLiveMemberIn(filepath.Join(t.TempDir(), "missing"), pgid); live || known {
		t.Fatalf("an unreadable proc tree = live %v known %v, want false, false", live, known)
	}
}

// A listing larger than one batch is still searched to the end.
func TestGroupHasLiveMemberInFindsAMemberPastTheFirstBatch(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 3*procListBatch; i++ {
		writeFakeProcStat(t, root, 10000+i, "S", 10000+i)
	}
	dir, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	names, err := dir.Readdirnames(procListBatch + 1)
	closeErr := dir.Close()
	if err != nil || closeErr != nil || len(names) != procListBatch+1 {
		t.Fatalf("reading fixture directory: got %d names, read error %v, close error %v", len(names), err, closeErr)
	}
	pid, err := strconv.Atoi(names[procListBatch])
	if err != nil {
		t.Fatal(err)
	}
	writeFakeProcStat(t, root, pid, "S", 4000)
	if live, known := groupHasLiveMemberIn(root, 4000); !live || !known {
		t.Fatalf("live %v known %v, want true, true", live, known)
	}
	if live, known := groupHasLiveMemberIn(root, 4001); live || !known {
		t.Fatalf("an absent group: live %v known %v, want false, true", live, known)
	}
}

// The digit filter takes entries that start with 0 and with 9, so a process at
// either end is counted.
func TestGroupHasLiveMemberInReadsBothEndsOfTheDigitRange(t *testing.T) {
	for _, pid := range []int{0, 9999999} {
		t.Run(strconv.Itoa(pid), func(t *testing.T) {
			root := t.TempDir()
			writeFakeProcStat(t, root, pid, "S", 100)
			if live, known := groupHasLiveMemberIn(root, 100); !live || !known {
				t.Fatalf("groupHasLiveMemberIn = %v, %v, want a live member", live, known)
			}
		})
	}
}
