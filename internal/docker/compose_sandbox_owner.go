// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
)

// composeOwnerFile is where an operation records the process group that runs
// its Compose child, so the startup sweep can tell a build that outlived its
// agent from stale scratch. The flock can't: only the agent holds it, and the
// launcher marks inherited descriptors close-on-exec, so Compose never does.
const composeOwnerFile = "owner.json"

// maxComposeOwnerBytes bounds what the sweep reads from owner.json.
const maxComposeOwnerBytes = 4 << 10

// composeOwner is the content of owner.json. PGID is the Compose child's pid,
// which is its process group id because the child is started with Setpgid and
// the launcher execs in place. LeaderStart is the leader's start time from
// /proc on Linux and 0 elsewhere; it tells a reused pid from the original.
type composeOwner struct {
	PGID        int    `json:"pgid"`
	LeaderStart uint64 `json:"leaderStart"`
}

// recordOwner writes owner.json for the child that just started, atomically so
// the sweep never reads a partial file. It is the onStart hook of
// runInProcessGroupWith. A failure is logged and otherwise ignored: the build
// is already running, and without the record the sweep keeps its old rules.
func (op *composeOp) recordOwner(pid int) {
	if op == nil || pid <= 1 {
		return
	}
	start, _ := procStartTime(pid)
	data, err := json.Marshal(composeOwner{PGID: pid, LeaderStart: start})
	if err == nil {
		tmp := filepath.Join(op.dir, composeOwnerFile+".tmp")
		if err = os.WriteFile(tmp, data, 0o600); err == nil {
			if err = os.Rename(tmp, filepath.Join(op.dir, composeOwnerFile)); err != nil {
				_ = os.Remove(tmp)
			}
		}
	}
	if err != nil {
		slog.Warn("compose scratch: recording the build's owner failed; a restarted agent won't know it is live", "dir", op.dir, "error", err)
	}
}

// composeOwnerAlive reports the recorded process group of the operation dir
// name under root and whether it is still alive. It is read-only and never
// signals anything. A missing, unreadable, oversized or malformed owner.json,
// or a pgid of 1 or less, reports false, so the sweep's other rules apply.
//
// The group is alive when kill(-pgid, 0) succeeds or fails with EPERM, which
// includes a group whose leader has exited but whose members remain. A group
// whose every remaining member is a zombie is finished, and on Linux counts as
// gone. The one other exception is a leader pid that was reused: on Linux,
// when /proc/<pgid>/stat exists and its start time differs from the recorded one, the recorded
// leader is gone and the group is a stranger's.
func composeOwnerAlive(root *os.Root, name string) (int, bool) {
	owner, ok := readComposeOwner(root, name)
	if !ok {
		return 0, false
	}
	err := syscall.Kill(-owner.PGID, 0)
	if err != nil && !errors.Is(err, syscall.EPERM) {
		return owner.PGID, false
	}
	// A group of nothing but zombies is finished. Only when the signal check
	// succeeded: on EPERM the members are another user's, and /proc may hide
	// them.
	if err == nil {
		if live, known := groupHasLiveMember(owner.PGID); known && !live {
			return owner.PGID, false
		}
	}
	if owner.LeaderStart != 0 {
		if now, ok := procStartTime(owner.PGID); ok && now != owner.LeaderStart {
			return owner.PGID, false
		}
	}
	return owner.PGID, true
}

// readComposeOwner reads and validates owner.json through a rooted handle on
// the operation dir.
func readComposeOwner(root *os.Root, name string) (composeOwner, bool) {
	var owner composeOwner
	sub, err := root.OpenRoot(name)
	if err != nil {
		return owner, false
	}
	defer func() { _ = sub.Close() }()
	if st, err := sub.Lstat(composeOwnerFile); err != nil || !st.Mode().IsRegular() {
		return owner, false
	}
	// O_NONBLOCK so a FIFO swapped in after the Lstat can't hang the sweep.
	f, err := sub.OpenFile(composeOwnerFile, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return owner, false
	}
	defer func() { _ = f.Close() }()
	return readComposeOwnerFile(f)
}

func readComposeOwnerFile(f *os.File) (composeOwner, bool) {
	var owner composeOwner
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return owner, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxComposeOwnerBytes+1))
	if err != nil || len(data) > maxComposeOwnerBytes {
		return owner, false
	}
	if err := json.Unmarshal(data, &owner); err != nil || owner.PGID <= 1 {
		return composeOwner{}, false
	}
	return owner, true
}
