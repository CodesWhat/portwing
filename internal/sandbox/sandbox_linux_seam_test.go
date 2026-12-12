// SPDX-License-Identifier: MIT

//go:build linux

package sandbox

import (
	"errors"
	"reflect"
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
