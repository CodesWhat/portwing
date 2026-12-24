// SPDX-License-Identifier: MIT

//go:build linux

package sandbox

import (
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// These tests swap the syscall seams, so they never run in parallel with each
// other, and each restores the real function before it returns.

func stubLandlockVersion(t *testing.T, r uintptr, errno unix.Errno) {
	t.Helper()
	orig := landlockVersionSyscall
	landlockVersionSyscall = func() (uintptr, unix.Errno) { return r, errno }
	t.Cleanup(func() { landlockVersionSyscall = orig })
}

func TestProbeReadsTheKernelVersionResult(t *testing.T) {
	tests := []struct {
		name    string
		r       uintptr
		errno   unix.Errno
		wantABI int
		wantOK  bool
	}{
		{"no syscall (kernel before 5.13)", 0, unix.ENOSYS, 0, false},
		{"landlock not in the LSM list", 0, unix.EOPNOTSUPP, 0, false},
		{"an error wins over a positive result", 5, unix.ENOSYS, 0, false},
		{"zero version", 0, 0, 0, false},
		{"lowest valid version", 1, 0, 1, true},
		{"version 2", 2, 0, 2, true},
		{"newest known version", 9, 0, 9, true},
		{"large version", 1000, 0, 1000, true},
		{"result that wraps negative as an int", ^uintptr(0), 0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubLandlockVersion(t, tt.r, tt.errno)
			abi, ok := Probe()
			if abi != tt.wantABI || ok != tt.wantOK {
				t.Errorf("Probe() = (%d, %v), want (%d, %v)", abi, ok, tt.wantABI, tt.wantOK)
			}
		})
	}
}

func TestReportSkipped(t *testing.T) {
	var got [][]string
	record := func(skipped []string) { got = append(got, skipped) }

	reportSkipped(record, nil)
	reportSkipped(record, []string{})
	if len(got) != 0 {
		t.Errorf("callback ran for no skipped paths: %v", got)
	}

	reportSkipped(record, []string{"/a"})
	reportSkipped(record, []string{"/b", "/c"})
	want := [][]string{{"/a"}, {"/b", "/c"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("callback calls = %v, want %v", got, want)
	}

	// A nil callback with paths to report must not panic.
	reportSkipped(nil, []string{"/d"})
}

func TestCloseInheritedFDsMarksEverythingFromThreeUp(t *testing.T) {
	orig := closeRange
	t.Cleanup(func() { closeRange = orig })

	var first, last uint
	var flags uint
	closeRange = func(f, l uint, fl uint) error {
		first, last, flags = f, l, fl
		return nil
	}
	if err := closeInheritedFDs(); err != nil {
		t.Fatalf("closeInheritedFDs() = %v, want nil", err)
	}
	if first != 3 || last != ^uint(0) || flags != uint(unix.CLOSE_RANGE_CLOEXEC) {
		t.Errorf("close_range(%d, %d, %#x), want (3, max, CLOSE_RANGE_CLOEXEC)", first, last, flags)
	}
}

func TestCloseInheritedFDsFailsClosed(t *testing.T) {
	orig := closeRange
	t.Cleanup(func() { closeRange = orig })

	closeRange = func(uint, uint, uint) error { return unix.EPERM }
	err := closeInheritedFDs()
	if !errors.Is(err, unix.EPERM) {
		t.Errorf("closeInheritedFDs() = %v, want an error wrapping EPERM", err)
	}
}

func stubLandlockKernel(t *testing.T) {
	t.Helper()
	stubLandlockVersion(t, 9, 0)
	prctl, create, add, restrict := landlockPrctl, landlockCreateRuleset, landlockAddRule, landlockRestrictSelf
	t.Cleanup(func() {
		landlockPrctl, landlockCreateRuleset, landlockAddRule, landlockRestrictSelf = prctl, create, add, restrict
	})
	dir := t.TempDir()
	landlockPrctl = func(int, uintptr, uintptr, uintptr, uintptr) error { return nil }
	landlockCreateRuleset = func(*unix.LandlockRulesetAttr) (uintptr, unix.Errno) {
		fd, err := unix.Open(dir, unix.O_PATH|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Error(err)
			return 0, unix.EIO
		}
		return uintptr(fd), 0
	}
	landlockAddRule = func(int, *unix.LandlockPathBeneathAttr) unix.Errno { return 0 }
	landlockRestrictSelf = func(int) unix.Errno { return 0 }
}

func TestRestrictThreadKernelFailures(t *testing.T) {
	tests := []struct {
		name   string
		stub   func()
		policy Policy
	}{
		{"set no_new_privs", func() {
			landlockPrctl = func(int, uintptr, uintptr, uintptr, uintptr) error { return unix.EPERM }
		}, Policy{}},
		{"create ruleset", func() {
			landlockCreateRuleset = func(*unix.LandlockRulesetAttr) (uintptr, unix.Errno) { return 0, unix.EPERM }
		}, Policy{}},
		{"open", func() {}, Policy{Read: []string{"/invalid\x00path"}}},
		{"stat descriptor", func() {}, Policy{ReadFDs: []int{-1}}},
		{"restrict self", func() {
			landlockRestrictSelf = func(int) unix.Errno { return unix.EPERM }
		}, Policy{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubLandlockKernel(t)
			tt.stub()
			if _, err := restrictThread(tt.policy); err == nil || !strings.Contains(err.Error(), tt.name) {
				t.Errorf("restrictThread() = %v, want %q", err, tt.name)
			}
		})
	}
}

func TestAddFDRuleChecksLandlockDescriptorRange(t *testing.T) {
	orig := landlockFstat
	t.Cleanup(func() { landlockFstat = orig })
	landlockFstat = func(_ int, st *unix.Stat_t) error {
		st.Mode = unix.S_IFDIR
		return nil
	}
	if err := addFDRule(-1, 1, grantRead, -1); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Errorf("out of range parent descriptor: %v", err)
	}
}

func TestRestrictAndExecReportsAndClosesBeforeExec(t *testing.T) {
	for _, failClose := range []bool{false, true} {
		name := "exec failure"
		if failClose {
			name = "close_range failure"
		}
		t.Run(name, func(t *testing.T) {
			stubLandlockKernel(t)
			closeOrig, execOrig := closeRange, landlockExec
			t.Cleanup(func() { closeRange, landlockExec = closeOrig, execOrig })
			closeRange = func(uint, uint, uint) error {
				if failClose {
					return unix.EPERM
				}
				return nil
			}

			dir := t.TempDir()
			open := func() *int {
				t.Helper()
				fd, err := unix.Open(dir, unix.O_PATH|unix.O_CLOEXEC, 0)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if fd >= 0 {
						_ = unix.Close(fd)
					}
				})
				return &fd
			}
			readFD, writeFD := open(), open()
			missing := filepath.Join(dir, "missing")
			var reported []string
			called := false
			landlockExec = func(path string, args, env []string) error {
				called = true
				if path != "/bin/true" || !slices.Equal(args, []string{"true"}) || len(env) != 0 {
					t.Errorf("exec arguments = %q, %v, %v", path, args, env)
				}
				return unix.EACCES
			}
			done := make(chan error, 1)
			go func() {
				done <- RestrictAndExecReport(
					Policy{Read: []string{dir, missing}, ReadFDs: []int{*readFD}, ReadWriteFDs: []int{*writeFD}},
					"/bin/true", []string{"true"}, nil,
					func(skipped []string) { reported = slices.Clone(skipped) }, nil)
			}()
			err := <-done
			want := unix.EACCES
			if failClose {
				want = unix.EPERM
			}
			if !errors.Is(err, want) || called == failClose {
				t.Errorf("launcher error = %v, exec called = %v, want %v and %v", err, called, want, !failClose)
			}
			if !slices.Equal(reported, []string{missing}) {
				t.Errorf("reported %q, want [%q]", reported, missing)
			}
			for _, fd := range []*int{readFD, writeFD} {
				if _, err := unix.FcntlInt(uintptr(*fd), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
					t.Errorf("descriptor %d still open: %v", *fd, err)
				} else {
					*fd = -1
				}
			}
		})
	}
}

func TestLandlockKernelEntryPointsRejectInvalidArguments(t *testing.T) {
	if fd, errno := landlockCreateRuleset(&unix.LandlockRulesetAttr{}); errno == 0 {
		_ = unix.Close(int(fd))
		t.Error("kernel accepted an empty ruleset")
	}
	if errno := landlockRestrictSelf(-1); errno == 0 {
		t.Error("kernel accepted an invalid ruleset descriptor")
	}
}

// beforeExec runs once the inherited descriptors are marked and before the
// exec, and its error stops the exec.
func TestRestrictAndExecReportRunsBeforeExecLast(t *testing.T) {
	hookFault := errors.New("no marker")
	for _, tc := range []struct {
		name     string
		closeErr error
		hookErr  error
		want     error
		steps    []string
	}{
		{"then execs", nil, nil, unix.EACCES, []string{"close_range", "before_exec", "exec"}},
		{"error stops the exec", nil, hookFault, hookFault, []string{"close_range", "before_exec"}},
		{"close_range failure skips it", unix.EPERM, nil, unix.EPERM, []string{"close_range"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubLandlockKernel(t)
			closeOrig, execOrig := closeRange, landlockExec
			t.Cleanup(func() { closeRange, landlockExec = closeOrig, execOrig })
			var steps []string
			closeRange = func(uint, uint, uint) error {
				steps = append(steps, "close_range")
				return tc.closeErr
			}
			landlockExec = func(string, []string, []string) error {
				steps = append(steps, "exec")
				return unix.EACCES
			}
			done := make(chan error, 1)
			go func() {
				done <- RestrictAndExecReport(Policy{}, "/bin/true", []string{"true"}, nil, nil, func() error {
					steps = append(steps, "before_exec")
					return tc.hookErr
				})
			}()
			if err := <-done; !errors.Is(err, tc.want) {
				t.Errorf("error = %v, want %v", err, tc.want)
			}
			if !slices.Equal(steps, tc.steps) {
				t.Errorf("steps = %q, want %q", steps, tc.steps)
			}
		})
	}
}
