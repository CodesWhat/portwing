// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ownerTestPID returns a pid that recordOwner will accept. The test binary's
// own pid does, except when it is PID 1 (a container whose entrypoint runs the
// compiled tests directly), where recordOwner correctly refuses it. Then a
// short-lived child stands in for the build's process group leader.
func ownerTestPID(t *testing.T) int {
	t.Helper()
	if pid := os.Getpid(); pid > 1 {
		return pid
	}
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting a stand-in leader: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
}

// ownerScratchRoot creates the private scratch root under a temp base.
func ownerScratchRoot(t *testing.T) string {
	t.Helper()
	root := filepath.Join(useTmpBase(t), composeScratchDir)
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

// agedOpDir makes an unlocked op dir under root that is past the sweep's age
// limit, with owner.json holding data when it is non-nil.
func agedOpDir(t *testing.T, root, name string, data []byte) string {
	t.Helper()
	dir := filepath.Join(root, composeOpPrefix+name)
	if err := os.MkdirAll(filepath.Join(dir, "buildx"), 0o700); err != nil {
		t.Fatal(err)
	}
	if data != nil {
		if err := os.WriteFile(filepath.Join(dir, composeOwnerFile), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	age(t, dir)
	return dir
}

// age sets dir's mtime past the sweep's age limit again after its entries
// changed.
func age(t *testing.T, dir string) {
	t.Helper()
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
}

func ownerJSON(t *testing.T, pgid int, start uint64) []byte {
	t.Helper()
	b, err := json.Marshal(composeOwner{PGID: pgid, LeaderStart: start})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// startGroup starts `sh -c script` as the leader of its own process group and
// kills that whole group when the test ends, whatever happened to the leader.
func startGroup(t *testing.T, script string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	return cmd
}

// waitGroupGone waits for every member of pgid to be gone.
func waitGroupGone(t *testing.T, pgid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(-pgid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		// A zombie keeps the group visible to kill until its parent reaps it,
		// which a container's PID 1 may never do.
		if live, known := groupHasLiveMember(pgid); known && !live {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process group %d still has members", pgid)
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func TestSweepKeepsScratchOfASurvivingChild(t *testing.T) {
	root := ownerScratchRoot(t)
	logs := captureSlog(t)
	cmd := startGroup(t, "exec sleep 30")
	pgid := cmd.Process.Pid
	start, _ := procStartTime(pgid)
	dir := agedOpDir(t, root, "live", ownerJSON(t, pgid, start))

	if got := sweepComposeTmpDirs(time.Now()); got != 0 {
		t.Fatalf("removed %d, want 0 while the group is alive", got)
	}
	if !exists(dir) {
		t.Fatal("scratch of a live build was removed")
	}
	if n := strings.Count(logs.String(), "keeping the scratch of a live build"); n != 1 {
		t.Errorf("logged %d live-skip lines, want 1:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "pgid="+strconv.Itoa(pgid)) {
		t.Errorf("live-skip line doesn't name the group:\n%s", logs.String())
	}

	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if got := sweepComposeTmpDirs(time.Now()); got != 1 {
		t.Fatalf("removed %d after the group died, want 1", got)
	}
	if exists(dir) {
		t.Fatal("scratch survived after its group was gone")
	}
}

func TestSweepKeepsScratchWhileAGroupMemberOutlivesTheLeader(t *testing.T) {
	root := ownerScratchRoot(t)
	cmd := startGroup(t, "sleep 30 & exec sleep 0.1")
	pgid := cmd.Process.Pid
	start, _ := procStartTime(pgid)
	dir := agedOpDir(t, root, "member", ownerJSON(t, pgid, start))

	// The leader exits and is reaped; only the backgrounded sleep is left.
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(-pgid, 0); err != nil {
		t.Fatalf("expected the member to keep the group alive: %v", err)
	}
	if got := sweepComposeTmpDirs(time.Now()); got != 0 || !exists(dir) {
		t.Fatalf("removed %d, exists = %v: scratch of a group with a live member must stay", got, exists(dir))
	}

	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	waitGroupGone(t, pgid)
	if got := sweepComposeTmpDirs(time.Now()); got != 1 || exists(dir) {
		t.Fatalf("removed %d, exists = %v after the last member died", got, exists(dir))
	}
}

func TestSweepIgnoresUnusableOwnerData(t *testing.T) {
	root := ownerScratchRoot(t)
	cmd := startGroup(t, "exec sleep 30")
	live := cmd.Process.Pid
	start, _ := procStartTime(live)

	// A valid record for a live group, padded past the 4 KiB bound.
	oversized := append(ownerJSON(t, live, start), []byte(strings.Repeat(" ", maxComposeOwnerBytes))...)
	dirs := map[string]string{
		"garbage":   agedOpDir(t, root, "garbage", []byte("not json {")),
		"empty":     agedOpDir(t, root, "empty", []byte{}),
		"missing":   agedOpDir(t, root, "missing", nil),
		"oversized": agedOpDir(t, root, "oversized", oversized),
		"pgid0":     agedOpDir(t, root, "pgid0", ownerJSON(t, 0, 0)),
		"pgid1":     agedOpDir(t, root, "pgid1", ownerJSON(t, 1, 0)),
		"negative":  agedOpDir(t, root, "negative", ownerJSON(t, -live, 0)),
		"wrongtype": agedOpDir(t, root, "wrongtype", []byte(`{"pgid":"abc"}`)),
	}
	asDir := agedOpDir(t, root, "isdir", nil)
	if err := os.Mkdir(filepath.Join(asDir, composeOwnerFile), 0o700); err != nil {
		t.Fatal(err)
	}
	dirs["isdir"] = asDir
	age(t, asDir)
	// owner.json as a link to a live record elsewhere is not followed.
	outside := filepath.Join(t.TempDir(), "owner.json")
	if err := os.WriteFile(outside, ownerJSON(t, live, start), 0o600); err != nil {
		t.Fatal(err)
	}
	linked := agedOpDir(t, root, "linked", nil)
	if err := os.Symlink(outside, filepath.Join(linked, composeOwnerFile)); err != nil {
		t.Fatal(err)
	}
	dirs["linked"] = linked
	age(t, linked)

	if got := sweepComposeTmpDirs(time.Now()); got != len(dirs) {
		t.Fatalf("removed %d, want %d", got, len(dirs))
	}
	for name, dir := range dirs {
		if exists(dir) {
			t.Errorf("%s: scratch with unusable owner data survived", name)
		}
	}
	if !exists(outside) {
		t.Error("a file outside the scratch root was touched")
	}
}

func TestRecordOwnerWritesAtomically(t *testing.T) {
	ownerScratchRoot(t)
	op, err := newComposeOp("")
	if err != nil {
		t.Fatal(err)
	}
	defer op.Close()
	pid := ownerTestPID(t)
	op.recordOwner(pid)

	b, err := os.ReadFile(filepath.Join(op.dir, composeOwnerFile))
	if err != nil {
		t.Fatal(err)
	}
	var got composeOwner
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	start, _ := procStartTime(pid)
	if got.PGID != pid || got.LeaderStart != start {
		t.Fatalf("owner = %+v, want pgid %d start %d", got, pid, start)
	}
	if exists(filepath.Join(op.dir, composeOwnerFile+".tmp")) {
		t.Error("the temp file was left behind")
	}
	(*composeOp)(nil).recordOwner(pid) // a nil op is a no-op
	op.recordOwner(1)
}

func TestExecuteSandboxRecordsTheOwner(t *testing.T) {
	r := newSandboxRig(t)
	mkfile(t, r.self, []byte("#!/bin/sh\n"+
		"i=0\n"+
		"while [ ! -f \"$TMPDIR/owner.json\" ] && [ $i -lt 200 ]; do sleep 0.05; i=$((i+1)); done\n"+
		"cat \"$TMPDIR/owner.json\" > '"+r.rec+"/owner-seen'\n"+
		"printf '%s' $$ > '"+r.rec+"/self-pid'\n"+
		fakeLauncherExecs), 0o755)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")

	if resp := r.up(t); !resp.Success {
		t.Fatalf("Execute failed: %s", resp.Error)
	}
	seen, ok := r.read(t, "owner-seen")
	if !ok {
		t.Fatal("owner.json never appeared while the child ran")
	}
	pidText, _ := r.read(t, "self-pid")
	pid, err := strconv.Atoi(pidText)
	if err != nil {
		t.Fatalf("self-pid = %q: %v", pidText, err)
	}
	var got composeOwner
	if err := json.Unmarshal([]byte(seen), &got); err != nil {
		t.Fatalf("owner.json = %q: %v", seen, err)
	}
	if got.PGID != pid {
		t.Fatalf("owner pgid = %d, want the child's pid %d", got.PGID, pid)
	}
	if pgid, err := syscall.Getpgid(pid); err == nil && pgid != pid {
		t.Errorf("child's pgid = %d, want its own pid", pgid)
	}
}

func TestReadComposeOwnerFileRejectsDirectory(t *testing.T) {
	f, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, ok := readComposeOwnerFile(f); ok {
		t.Fatal("accepted a directory in place of the owner file")
	}
}
