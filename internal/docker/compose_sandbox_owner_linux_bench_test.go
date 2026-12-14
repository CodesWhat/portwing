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

// fakeProc builds a proc tree of n processes, each in its own group (pid), plus
// one member of group pgid at the last pid with the given state. When leader is
// set the group's leader (pid pgid) is live and present as well.
func fakeProc(b *testing.B, n, pgid int, memberState string, leader bool) string {
	b.Helper()
	root := b.TempDir()
	write := func(pid int, state string, grp int) {
		dir := filepath.Join(root, strconv.Itoa(pid))
		if err := os.Mkdir(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		stat := fmt.Sprintf("%d (proc name) %s 1 %d %d 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 12345 1000000 100 18446744073709551615", pid, state, grp, grp)
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	for i := 0; i < n; i++ {
		pid := 1000 + i
		if pid == pgid {
			continue
		}
		write(pid, "S", pid)
	}
	if leader {
		write(pgid, "S", pgid)
	}
	write(900000, memberState, pgid)
	return root
}

// BenchmarkGroupHasLiveMemberScan is the scratch sweep's /proc check for one
// stale dir, against a proc tree of n processes. "leader" is the typical case
// (the group's leader is alive); "member" is a leader that is gone with one live
// member left, which has to be found by scanning; "zombie" is a finished group,
// which has to look at everything.
func BenchmarkGroupHasLiveMemberScan(b *testing.B) {
	const pgid = 5000000
	for _, n := range []int{200, 2000, 8000} {
		for _, c := range []struct {
			name   string
			state  string
			leader bool
			want   bool
		}{
			{"leader", "S", true, true},
			{"member", "S", false, true},
			{"zombie", "Z", false, false},
		} {
			root := fakeProc(b, n, pgid, c.state, c.leader)
			b.Run(fmt.Sprintf("%s/procs=%d", c.name, n), func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					live, known := groupHasLiveMemberIn(root, pgid)
					if !known || live != c.want {
						b.Fatalf("live=%v known=%v, want %v", live, known, c.want)
					}
				}
			})
		}
	}
}
