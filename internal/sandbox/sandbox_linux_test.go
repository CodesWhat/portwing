// SPDX-License-Identifier: MIT

//go:build linux

package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The enforcement tests re-exec this test binary twice. The "launch" role
// restricts itself with the policy it is handed and execs the binary again as
// the "probe" role, which runs filesystem operations inside the sandbox and
// prints what happened as JSON. The parent test only ever sees the probe's
// output, so the test process itself is never restricted.
const (
	roleEnv   = "PORTWING_SANDBOX_TEST_ROLE"
	policyEnv = "PORTWING_SANDBOX_TEST_POLICY"
	opsEnv    = "PORTWING_SANDBOX_TEST_OPS"
)

type probeOp struct {
	Kind string `json:"kind"` // read, exec (Path is a program to run), write (create or truncate), append (existing file only), readfd (Path is a descriptor number), connect (Path is a unix socket)
	Path string `json:"path"`
}

type probeResult struct {
	probeOp
	Errno int    `json:"errno"`
	Data  string `json:"data,omitempty"`
}

func TestMain(m *testing.M) {
	switch os.Getenv(roleEnv) {
	case "launch":
		os.Exit(launchRole())
	case "probe":
		os.Exit(probeRole())
	case "exit0":
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func launchRole() int {
	var p Policy
	if err := json.Unmarshal([]byte(os.Getenv(policyEnv)), &p); err != nil {
		fmt.Fprintln(os.Stderr, "launch: bad policy:", err)
		return 3
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "launch:", err)
		return 3
	}
	env := append(withoutRole(os.Environ()), roleEnv+"=probe")
	err = RestrictAndExecReport(p, exe, []string{exe}, env, func(skipped []string) {
		for _, s := range skipped {
			fmt.Fprintln(os.Stderr, "skipped:"+s)
		}
	}, nil)
	fmt.Fprintln(os.Stderr, "launch: exec failed:", err)
	return 3
}

func probeRole() int {
	var ops []probeOp
	if err := json.Unmarshal([]byte(os.Getenv(opsEnv)), &ops); err != nil {
		fmt.Fprintln(os.Stderr, "probe: bad ops:", err)
		return 4
	}
	results := make([]probeResult, 0, len(ops))
	for _, op := range ops {
		res := probeResult{probeOp: op}
		var err error
		switch op.Kind {
		case "read":
			var data []byte
			data, err = os.ReadFile(op.Path)
			res.Data = string(data)
		case "write":
			err = writeFile(op.Path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		case "append":
			err = writeFile(op.Path, os.O_WRONLY|os.O_APPEND)
		case "readfd":
			var n int
			n, err = strconv.Atoi(op.Path)
			if err == nil {
				var buf [64]byte
				var got int
				got, err = syscall.Read(n, buf[:])
				res.Data = string(buf[:max(got, 0)])
			}
		case "exec":
			// Path is a program, started in the one-shot exit0 role so it exits
			// 0 at once instead of probing again or running tests. Stdio is the
			// probe's own already-open descriptors: with nil the runtime opens
			// /dev/null, which the policy may not grant, and the exec would fail
			// for that and not for the right under test.
			cmd := exec.Command(op.Path)
			cmd.Env = append(withoutRole(os.Environ()), roleEnv+"=exit0")
			cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
			err = cmd.Run()
		case "connect":
			var conn net.Conn
			conn, err = net.Dial("unix", op.Path)
			if err == nil {
				_ = conn.Close()
			}
		}
		var errno syscall.Errno
		if errors.As(err, &errno) {
			res.Errno = int(errno)
		} else if err != nil {
			res.Errno = -1
		}
		results = append(results, res)
	}
	if err := json.NewEncoder(os.Stdout).Encode(results); err != nil {
		return 4
	}
	return 0
}

func withoutRole(environ []string) []string {
	var env []string
	for _, kv := range environ {
		if !strings.HasPrefix(kv, roleEnv+"=") {
			env = append(env, kv)
		}
	}
	return env
}

func writeFile(path string, flag int) error {
	f, err := os.OpenFile(path, flag, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString("x")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func requireLandlock(t *testing.T) int {
	t.Helper()
	abi, ok := Probe()
	if !ok {
		t.Skip("landlock is unavailable on this kernel (Probe reported false); the enforcement test can't run here and is unverified")
	}
	return abi
}

// launch runs the launch role under policy and returns the probe's results and
// the launcher's stderr.
func launch(t *testing.T, policy Policy, ops []probeOp) ([]probeResult, string) {
	t.Helper()
	return launchWithFiles(t, policy, ops, nil)
}

// launchWithFiles is launch with extra files the launcher inherits as
// descriptors 3 and up, in order.
func launchWithFiles(t *testing.T, policy Policy, ops []probeOp, files []*os.File) ([]probeResult, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	policyJSON, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	opsJSON, err := json.Marshal(ops)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe)
	cmd.ExtraFiles = files
	cmd.Env = append(os.Environ(), roleEnv+"=launch", policyEnv+"="+string(policyJSON), opsEnv+"="+string(opsJSON))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("launcher failed: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	var results []probeResult
	if err := json.Unmarshal(stdout.Bytes(), &results); err != nil {
		t.Fatalf("decode probe output %q: %v", stdout.String(), err)
	}
	if len(results) != len(ops) {
		t.Fatalf("probe returned %d results for %d ops", len(results), len(ops))
	}
	return results, stderr.String()
}

// basePolicy is what the re-exec'd test binary needs to start at all: the
// binary itself and, for a dynamically linked build (cgo, -race), the loader
// and libraries.
func basePolicy(t *testing.T) Policy {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Policy{ReadExec: []string{exe, "/lib", "/lib64", "/usr/lib", "/usr/local/lib", "/etc/ld.so.cache"}}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func wantErrno(t *testing.T, r probeResult, want syscall.Errno) {
	t.Helper()
	if r.Errno != int(want) {
		t.Errorf("%s %s: errno %d, want %d (%v)", r.Kind, r.Path, r.Errno, int(want), want)
	}
}

func TestRestrictAndExecEnforcesPolicy(t *testing.T) {
	requireLandlock(t)
	root := t.TempDir()
	dirA, dirB, dirC := filepath.Join(root, "a"), filepath.Join(root, "b"), filepath.Join(root, "c")
	writeTestFile(t, filepath.Join(dirA, "file"), "inside")
	writeTestFile(t, filepath.Join(dirB, "file"), "outside")
	if err := os.MkdirAll(dirC, 0o755); err != nil {
		t.Fatal(err)
	}

	policy := basePolicy(t)
	policy.Read = []string{dirA}
	policy.ReadWrite = []string{dirC}

	results, _ := launch(t, policy, []probeOp{
		{"read", filepath.Join(dirA, "file")},
		{"read", filepath.Join(dirB, "file")},
		{"write", filepath.Join(dirA, "new")},
		{"append", filepath.Join(dirA, "file")},
		{"write", filepath.Join(dirB, "new")},
		{"write", filepath.Join(dirC, "new")},
	})

	if results[0].Errno != 0 || results[0].Data != "inside" {
		t.Errorf("read of dirA/file: errno %d data %q, want success with %q", results[0].Errno, results[0].Data, "inside")
	}
	wantErrno(t, results[1], syscall.EACCES) // outside the policy
	wantErrno(t, results[2], syscall.EACCES) // Read is read-only: no create
	wantErrno(t, results[3], syscall.EACCES) // Read is read-only: no write to an existing file
	wantErrno(t, results[4], syscall.EACCES)
	if results[5].Errno != 0 {
		t.Errorf("write under ReadWrite dirC: errno %d, want success", results[5].Errno)
	}
	if got, err := os.ReadFile(filepath.Join(dirC, "new")); err != nil || string(got) != "x" {
		t.Errorf("dirC/new = %q, %v; want the sandboxed write to have landed", got, err)
	}
	if _, err := os.Stat(filepath.Join(dirA, "new")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dirA/new exists (%v); the denied write must not land", err)
	}
}

// A policy path that is a single file gets only the rights a file can carry. A
// directory-only right on it would make add_rule fail with EINVAL, and the
// grant must not spill over to siblings.
func TestRestrictAndExecFileRules(t *testing.T) {
	requireLandlock(t)
	root := t.TempDir()
	readable := filepath.Join(root, "readable")
	writable := filepath.Join(root, "writable")
	sibling := filepath.Join(root, "sibling")
	writeTestFile(t, readable, "r")
	writeTestFile(t, writable, "w")
	writeTestFile(t, sibling, "s")

	policy := basePolicy(t)
	policy.Read = []string{readable}
	policy.ReadWrite = []string{writable}

	results, _ := launch(t, policy, []probeOp{
		{"read", readable},
		{"append", readable},
		{"read", writable},
		{"write", writable},
		{"read", sibling},
	})

	if results[0].Errno != 0 || results[0].Data != "r" {
		t.Errorf("read of the Read file: errno %d data %q", results[0].Errno, results[0].Data)
	}
	wantErrno(t, results[1], syscall.EACCES)
	if results[2].Errno != 0 {
		t.Errorf("read of the ReadWrite file: errno %d", results[2].Errno)
	}
	if results[3].Errno != 0 {
		t.Errorf("write to the ReadWrite file: errno %d", results[3].Errno)
	}
	wantErrno(t, results[4], syscall.EACCES)
}

func TestRestrictAndExecSetsNoNewPrivs(t *testing.T) {
	requireLandlock(t)
	policy := basePolicy(t)
	// Reading /proc/self/status needs a grant of its own; this is the only test
	// that opens /proc.
	policy.Read = []string{"/proc/self"}

	results, _ := launch(t, policy, []probeOp{{"read", "/proc/self/status"}})
	if results[0].Errno != 0 {
		t.Fatalf("read /proc/self/status: errno %d", results[0].Errno)
	}
	var line string
	for _, l := range strings.Split(results[0].Data, "\n") {
		if strings.HasPrefix(l, "NoNewPrivs:") {
			line = l
		}
	}
	if fields := strings.Fields(line); len(fields) != 2 || fields[1] != "1" {
		t.Errorf("status line %q, want NoNewPrivs: 1", line)
	}
}

func TestRestrictAndExecDeniesProcByDefault(t *testing.T) {
	requireLandlock(t)
	results, _ := launch(t, basePolicy(t), []probeOp{{"read", "/proc/self/environ"}})
	wantErrno(t, results[0], syscall.EACCES)
}

func TestRestrictAndExecSkipsMissingPaths(t *testing.T) {
	requireLandlock(t)
	root := t.TempDir()
	dir := filepath.Join(root, "present")
	writeTestFile(t, filepath.Join(dir, "file"), "ok")
	missing := []string{filepath.Join(root, "missing-exec"), filepath.Join(root, "missing-read"), filepath.Join(root, "missing-rw")}

	policy := basePolicy(t)
	policy.ReadExec = append(policy.ReadExec, missing[0])
	policy.Read = []string{missing[1], dir}
	policy.ReadWrite = []string{missing[2]}

	results, stderr := launch(t, policy, []probeOp{{"read", filepath.Join(dir, "file")}})
	if results[0].Errno != 0 {
		t.Errorf("read of the present dir: errno %d, a missing sibling path must not fail the launch", results[0].Errno)
	}
	for _, m := range missing {
		if !strings.Contains(stderr, "skipped:"+m+"\n") {
			t.Errorf("stderr %q doesn't list skipped path %s", stderr, m)
		}
	}
	if strings.Contains(stderr, "skipped:"+dir+"\n") {
		t.Errorf("stderr %q lists an existing path as skipped", stderr)
	}
}

func TestRestrictAndExecRejectsInvalidPolicyBeforeRestricting(t *testing.T) {
	// Validation runs before the thread is locked or restricted, so it is safe
	// to call in-process.
	err := RestrictAndExec(Policy{Read: []string{"relative/path"}}, "/bin/true", []string{"true"}, nil)
	if err == nil || errors.Is(err, ErrUnavailable) {
		t.Errorf("error = %v, want a validation error", err)
	}
}

func TestProbeIsConsistent(t *testing.T) {
	abi, ok := Probe()
	if ok && abi < 1 {
		t.Errorf("Probe() = (%d, true), want an ABI of at least 1", abi)
	}
	if !ok && abi != 0 {
		t.Errorf("Probe() = (%d, false), want abi 0", abi)
	}
	t.Logf("landlock probe: abi=%d ok=%v", abi, ok)
}

func TestRightsMatchUnixConstants(t *testing.T) {
	pairs := []struct {
		name string
		ours uint64
		sys  uint64
	}{
		{"EXECUTE", accessFSExecute, unix.LANDLOCK_ACCESS_FS_EXECUTE},
		{"WRITE_FILE", accessFSWriteFile, unix.LANDLOCK_ACCESS_FS_WRITE_FILE},
		{"READ_FILE", accessFSReadFile, unix.LANDLOCK_ACCESS_FS_READ_FILE},
		{"READ_DIR", accessFSReadDir, unix.LANDLOCK_ACCESS_FS_READ_DIR},
		{"REMOVE_DIR", accessFSRemoveDir, unix.LANDLOCK_ACCESS_FS_REMOVE_DIR},
		{"REMOVE_FILE", accessFSRemoveFile, unix.LANDLOCK_ACCESS_FS_REMOVE_FILE},
		{"MAKE_CHAR", accessFSMakeChar, unix.LANDLOCK_ACCESS_FS_MAKE_CHAR},
		{"MAKE_DIR", accessFSMakeDir, unix.LANDLOCK_ACCESS_FS_MAKE_DIR},
		{"MAKE_REG", accessFSMakeReg, unix.LANDLOCK_ACCESS_FS_MAKE_REG},
		{"MAKE_SOCK", accessFSMakeSock, unix.LANDLOCK_ACCESS_FS_MAKE_SOCK},
		{"MAKE_FIFO", accessFSMakeFifo, unix.LANDLOCK_ACCESS_FS_MAKE_FIFO},
		{"MAKE_BLOCK", accessFSMakeBlock, unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK},
		{"MAKE_SYM", accessFSMakeSym, unix.LANDLOCK_ACCESS_FS_MAKE_SYM},
		{"REFER", accessFSRefer, unix.LANDLOCK_ACCESS_FS_REFER},
		{"TRUNCATE", accessFSTruncate, unix.LANDLOCK_ACCESS_FS_TRUNCATE},
		{"IOCTL_DEV", accessFSIoctlDev, unix.LANDLOCK_ACCESS_FS_IOCTL_DEV},
		{"RESOLVE_UNIX", accessFSResolveUnix, unix.LANDLOCK_ACCESS_FS_RESOLVE_UNIX},
	}
	for _, p := range pairs {
		if p.ours != p.sys {
			t.Errorf("%s: local constant %#x differs from x/sys %#x", p.name, p.ours, p.sys)
		}
	}
}

// A descriptor the launcher inherited (here a file outside every policy path)
// must not reach the program it execs: Landlock doesn't revoke access through
// a descriptor that is already open.
func TestRestrictAndExecDropsInheritedDescriptors(t *testing.T) {
	requireLandlock(t)
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	writeTestFile(t, outside, "secret")
	f, err := os.Open(outside)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	g, err := os.Open(outside)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	// Descriptors 3 and 4 in the launcher: neither is in the policy.
	// The descriptor probes run first, before the runtime opens descriptors of
	// its own that could land on 3 or 4.
	results, _ := launchWithFiles(t, basePolicy(t), []probeOp{
		{"readfd", "3"},
		{"readfd", "4"},
		{"read", outside},
	}, []*os.File{f, g})
	wantErrno(t, results[0], syscall.EBADF)
	wantErrno(t, results[1], syscall.EBADF)
	wantErrno(t, results[2], syscall.EACCES)
	if results[0].Data != "" || results[1].Data != "" {
		t.Errorf("inherited descriptors leaked data: %q %q", results[0].Data, results[1].Data)
	}
}

// ReadFDs grant Read on exactly what the descriptor names, and the descriptor
// itself is gone by the time the program runs.
func TestRestrictAndExecReadFDs(t *testing.T) {
	requireLandlock(t)
	root := t.TempDir()
	inside, sibling := filepath.Join(root, "stack"), filepath.Join(root, "sibling")
	writeTestFile(t, filepath.Join(inside, "file"), "inside")
	writeTestFile(t, filepath.Join(sibling, "file"), "sibling")
	dir, err := os.Open(inside)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()

	policy := basePolicy(t)
	policy.ReadFDs = []int{3}
	// The descriptor probe runs first, before the runtime opens descriptors of
	// its own that could land on number 3.
	results, _ := launchWithFiles(t, policy, []probeOp{
		{"readfd", "3"},
		{"read", filepath.Join(inside, "file")},
		{"write", filepath.Join(inside, "new")},
		{"read", filepath.Join(sibling, "file")},
	}, []*os.File{dir})
	wantErrno(t, results[0], syscall.EBADF)
	if results[1].Errno != 0 || results[1].Data != "inside" {
		t.Errorf("read through the descriptor's rule: errno %d data %q", results[1].Errno, results[1].Data)
	}
	wantErrno(t, results[2], syscall.EACCES)
	wantErrno(t, results[3], syscall.EACCES)
}

// ReadWriteFDs grant the scratch read-write rights on exactly what the
// descriptor names: Compose can create and write inside it, can't execute
// anything there, and gets nothing in a sibling.
func TestRestrictAndExecReadWriteFDs(t *testing.T) {
	requireLandlock(t)
	root := t.TempDir()
	inside, sibling := filepath.Join(root, "stack"), filepath.Join(root, "sibling")
	writeTestFile(t, filepath.Join(inside, "file"), "inside")
	copyTestBinary(t, filepath.Join(inside, "prog"))
	writeTestFile(t, filepath.Join(sibling, "file"), "sibling")
	dir, err := os.Open(inside)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()

	policy := basePolicy(t)
	policy.ReadWriteFDs = []int{3}
	results, _ := launchWithFiles(t, policy, []probeOp{
		{"readfd", "3"},
		{"read", filepath.Join(inside, "file")},
		{"write", filepath.Join(inside, "new")},
		{"exec", filepath.Join(inside, "prog")},
		{"write", filepath.Join(sibling, "new")},
		{"read", filepath.Join(sibling, "file")},
	}, []*os.File{dir})
	wantErrno(t, results[0], syscall.EBADF)
	if results[1].Errno != 0 || results[1].Data != "inside" {
		t.Errorf("read through the descriptor's rule: errno %d data %q", results[1].Errno, results[1].Data)
	}
	if results[2].Errno != 0 {
		t.Errorf("write through the descriptor's rule: errno %d, want success", results[2].Errno)
	}
	wantErrno(t, results[3], syscall.EACCES)
	wantErrno(t, results[4], syscall.EACCES)
	wantErrno(t, results[5], syscall.EACCES)
}

// ReadExecFDs grant execute on exactly the file the descriptor names. The rule
// follows the inode, not the path: a different file that took over the path
// after the descriptor was verified gets no rule, so the exec fails closed.
func TestRestrictAndExecReadExecFDs(t *testing.T) {
	requireLandlock(t)
	root := t.TempDir()
	approved, sibling := filepath.Join(root, "tools", "approved"), filepath.Join(root, "tools", "sibling")
	copyTestBinary(t, approved)
	copyTestBinary(t, sibling)
	fileFD, err := os.Open(approved)
	if err != nil {
		t.Fatal(err)
	}
	defer fileFD.Close()

	policy := basePolicy(t)
	policy.ReadExecFDs = []int{3}
	ops := []probeOp{
		{"readfd", "3"},
		{"exec", approved},
		{"exec", sibling},
	}
	results, _ := launchWithFiles(t, policy, ops, []*os.File{fileFD})
	wantErrno(t, results[0], syscall.EBADF)
	if results[1].Errno != 0 {
		t.Errorf("exec of the descriptor's file: errno %d, want success", results[1].Errno)
	}
	wantErrno(t, results[2], syscall.EACCES)

	// The path is taken over by another file after the descriptor was opened.
	if err := os.Rename(sibling, approved); err != nil {
		t.Fatal(err)
	}
	results, _ = launchWithFiles(t, policy, []probeOp{{"exec", approved}}, []*os.File{fileFD})
	wantErrno(t, results[0], syscall.EACCES)
}

// A listed descriptor that isn't open fails the launch before any exec.
func TestRestrictAndExecReadFDNotOpenFails(t *testing.T) {
	requireLandlock(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	policy := basePolicy(t)
	policy.ReadFDs = []int{200}
	policyJSON, _ := json.Marshal(policy)
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), roleEnv+"=launch", policyEnv+"="+string(policyJSON), opsEnv+"=[]")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "descriptor 200") {
		t.Fatalf("launch with a closed read fd: err %v, output %q; want a descriptor error", err, out)
	}
}

func listenUnix(t *testing.T, path string) {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
}

// From ABI 9 a pathname socket is reachable only when the policy lists it.
// Older kernels can't restrict it, so the test needs a newer one.
func TestRestrictAndExecUnixSocketGrants(t *testing.T) {
	if abi := requireLandlock(t); abi < 9 {
		t.Skipf("landlock ABI %d can't restrict pathname unix sockets (needs 9); unverified here", abi)
	}
	root, err := os.MkdirTemp("", "pw-sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	granted, other := filepath.Join(root, "granted.sock"), filepath.Join(root, "other.sock")
	listenUnix(t, granted)
	listenUnix(t, other)

	policy := basePolicy(t)
	policy.UnixSockets = []string{granted}
	results, _ := launch(t, policy, []probeOp{{"connect", granted}, {"connect", other}})
	if results[0].Errno != 0 {
		t.Errorf("connect to the listed socket: errno %d", results[0].Errno)
	}
	wantErrno(t, results[1], syscall.EACCES)
}

// copyTestBinary copies the running test binary to dst, mode 0755.
func copyTestBinary(t *testing.T, dst string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatal(err)
	}
}

// A ReadWrite path is writable, not a place to run from: the kernel refuses to
// execute a file there, while the same program under ReadExec starts. This
// asserts the effective rights, not just the policy lists.
func TestReadWriteScratchCannotExecute(t *testing.T) {
	requireLandlock(t)
	root := t.TempDir()
	scratch, tools := filepath.Join(root, "scratch"), filepath.Join(root, "tools")
	copyTestBinary(t, filepath.Join(scratch, "prog"))
	copyTestBinary(t, filepath.Join(tools, "prog"))

	policy := basePolicy(t)
	policy.ReadWrite = []string{scratch}
	policy.ReadExec = append(policy.ReadExec, tools)
	results, _ := launch(t, policy, []probeOp{
		{"exec", filepath.Join(tools, "prog")},
		{"exec", filepath.Join(scratch, "prog")},
		{"write", filepath.Join(scratch, "new")},
	})
	if results[0].Errno != 0 {
		t.Errorf("exec under ReadExec: errno %d, want the copy to reach the exit0 role and exit 0 (the control)", results[0].Errno)
	}
	wantErrno(t, results[1], syscall.EACCES)
	if results[2].Errno != 0 {
		t.Errorf("write under ReadWrite: errno %d, want success", results[2].Errno)
	}
}

// A rule that names a socket must name a socket. A directory would carry
// RESOLVE_UNIX to every socket beneath it and a regular file is a stand-in for
// nothing, so both are refused on any kernel, not only ABI 9.
func TestUnixSocketRuleRequiresASocket(t *testing.T) {
	abi := requireLandlock(t)
	root, err := os.MkdirTemp("", "pw-sockrule-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	sock, file, dir := filepath.Join(root, "real.sock"), filepath.Join(root, "plain"), filepath.Join(root, "dir")
	listenUnix(t, sock)
	writeTestFile(t, file, "x")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	attr := unix.LandlockRulesetAttr{Handled_access_fs: handledAccessFS(abi)}
	//nolint:gosec // G103: the kernel copies the test ruleset ABI struct during this syscall.
	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET,
		uintptr(unsafe.Pointer(&attr)), unsafe.Offsetof(attr.Handled_access_net), 0) //nolint:gosec // G103: Landlock syscall ABI needs unsafe.Pointer
	if errno != 0 {
		t.Fatalf("create ruleset: %v", errno)
	}
	rulesetFD := int(fd)
	t.Cleanup(func() { _ = unix.Close(rulesetFD) })

	if _, err := addPathRule(rulesetFD, abi, grantUnixSocket, sock); err != nil {
		t.Errorf("a real socket was refused: %v", err)
	}
	for name, path := range map[string]string{"regular file": file, "directory": dir} {
		if _, err := addPathRule(rulesetFD, abi, grantUnixSocket, path); err == nil || !strings.Contains(err.Error(), "not a socket") {
			t.Errorf("a %s as a socket rule: err %v, want a not-a-socket refusal", name, err)
		}
	}
}
