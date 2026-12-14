// SPDX-License-Identifier: MIT

package sandbox

import (
	"math"
	"strconv"
	"strings"
	"testing"
)

func TestHandledAccessFSPerABI(t *testing.T) {
	tests := []struct {
		abi  int
		want uint64
	}{
		{-1, 0},
		{0, 0},
		{1, accessFSBase},
		{2, accessFSBase | accessFSRefer},
		{3, accessFSBase | accessFSRefer | accessFSTruncate},
		{4, accessFSBase | accessFSRefer | accessFSTruncate},
		{5, accessFSBase | accessFSRefer | accessFSTruncate | accessFSIoctlDev},
		// Newer kernels clamp to the newest ABI this package knows.
		{6, accessFSBase | accessFSRefer | accessFSTruncate | accessFSIoctlDev},
		{8, accessFSBase | accessFSRefer | accessFSTruncate | accessFSIoctlDev},
		// ABI 9 adds RESOLVE_UNIX, so a pathname socket is denied unless listed.
		{9, accessFSBase | accessFSRefer | accessFSTruncate | accessFSIoctlDev | accessFSResolveUnix},
		{1000, accessFSBase | accessFSRefer | accessFSTruncate | accessFSIoctlDev | accessFSResolveUnix},
	}
	for _, tt := range tests {
		if got := handledAccessFS(tt.abi); got != tt.want {
			t.Errorf("handledAccessFS(%d) = %#x, want %#x", tt.abi, got, tt.want)
		}
	}
}

func TestHandledAccessFSNeverExceedsABI(t *testing.T) {
	if accessFSBase != 0x1fff {
		t.Fatalf("accessFSBase = %#x, want the 13 ABI 1 rights (0x1fff)", accessFSBase)
	}
	if got := handledAccessFS(1) & (accessFSRefer | accessFSTruncate | accessFSIoctlDev); got != 0 {
		t.Errorf("ABI 1 handles rights from a newer ABI: %#x", got)
	}
	if got := handledAccessFS(2) & (accessFSTruncate | accessFSIoctlDev); got != 0 {
		t.Errorf("ABI 2 handles rights from a newer ABI: %#x", got)
	}
	if got := handledAccessFS(4) & accessFSIoctlDev; got != 0 {
		t.Errorf("ABI 4 handles IOCTL_DEV, which arrived in ABI 5: %#x", got)
	}
	if got := handledAccessFS(8) & accessFSResolveUnix; got != 0 {
		t.Errorf("ABI 8 handles RESOLVE_UNIX, which arrived in ABI 9: %#x", got)
	}
}

func TestFullConfinementABIIsTruncate(t *testing.T) {
	if handledAccessFS(FullConfinementABI-1)&accessFSTruncate != 0 || handledAccessFS(FullConfinementABI)&accessFSTruncate == 0 {
		t.Errorf("FullConfinementABI = %d is not the ABI that adds truncate", FullConfinementABI)
	}
}

func TestPathAccessUnixSocketGrant(t *testing.T) {
	for abi := 1; abi < 9; abi++ {
		if got := pathAccess(abi, grantUnixSocket, false); got != 0 {
			t.Errorf("abi %d: socket grant = %#x, want none below ABI 9", abi, got)
		}
	}
	if got := pathAccess(9, grantUnixSocket, false); got != accessFSResolveUnix {
		t.Errorf("abi 9 socket grant = %#x, want RESOLVE_UNIX only", got)
	}
	for _, g := range []grant{grantReadExec, grantRead, grantReadWrite} {
		for _, isDir := range []bool{true, false} {
			if pathAccess(12, g, isDir)&accessFSResolveUnix != 0 {
				t.Errorf("grant %d dir=%v carries RESOLVE_UNIX; sockets are granted by name only", g, isDir)
			}
		}
	}
}

// scratchBase is the ABI 1 set a ReadWrite rule carries: everything but
// execute and creating device nodes.
const scratchBase = accessFSBase &^ (accessFSExecute | accessFSMakeChar | accessFSMakeBlock)

// The writable scratch mask: no execute, no character or block device nodes, no
// sockets, on every ABI and for files and directories alike. What Compose
// writes there can't be run from there.
func TestReadWriteMaskExcludesExecuteAndDeviceNodes(t *testing.T) {
	const denied = accessFSExecute | accessFSMakeChar | accessFSMakeBlock | accessFSResolveUnix
	for abi := 1; abi <= 12; abi++ {
		for _, isDir := range []bool{true, false} {
			got := pathAccess(abi, grantReadWrite, isDir)
			if got&denied != 0 {
				t.Errorf("abi %d dir=%v: ReadWrite carries %#x, which must stay out of scratch", abi, isDir, got&denied)
			}
			for _, need := range []uint64{accessFSReadFile, accessFSWriteFile} {
				if got&need == 0 {
					t.Errorf("abi %d dir=%v: ReadWrite lost %#x", abi, isDir, need)
				}
			}
		}
		for _, need := range []uint64{accessFSReadDir, accessFSMakeReg, accessFSMakeDir, accessFSRemoveFile, accessFSRemoveDir, accessFSMakeSym} {
			if pathAccess(abi, grantReadWrite, true)&need == 0 {
				t.Errorf("abi %d: ReadWrite dir rule lost %#x that Compose's scratch needs", abi, need)
			}
		}
	}
}

func TestPathAccessDirectoryRules(t *testing.T) {
	const readRights = accessFSReadFile | accessFSReadDir
	tests := []struct {
		name string
		abi  int
		g    grant
		want uint64
	}{
		{"read", 1, grantRead, readRights},
		{"read exec", 1, grantReadExec, readRights | accessFSExecute},
		{"read write abi1 has no refer", 1, grantReadWrite, scratchBase},
		{"read write abi2 adds refer", 2, grantReadWrite, scratchBase | accessFSRefer},
		{"read write abi3 adds truncate", 3, grantReadWrite, scratchBase | accessFSRefer | accessFSTruncate},
		{"read write abi5 adds ioctl", 5, grantReadWrite, scratchBase | accessFSRefer | accessFSTruncate | accessFSIoctlDev},
		{"read write abi9 clamps and leaves sockets out", 9, grantReadWrite, scratchBase | accessFSRefer | accessFSTruncate | accessFSIoctlDev},
	}
	for _, tt := range tests {
		if got := pathAccess(tt.abi, tt.g, true); got != tt.want {
			t.Errorf("%s: pathAccess(%d, dir) = %#x, want %#x", tt.name, tt.abi, got, tt.want)
		}
	}
}

func TestPathAccessFileRules(t *testing.T) {
	tests := []struct {
		name string
		abi  int
		g    grant
		want uint64
	}{
		{"read", 1, grantRead, accessFSReadFile},
		{"read exec", 1, grantReadExec, accessFSReadFile | accessFSExecute},
		{"read write abi1", 1, grantReadWrite, accessFSWriteFile | accessFSReadFile},
		{"read write abi3", 3, grantReadWrite, accessFSWriteFile | accessFSReadFile | accessFSTruncate},
		{"read write abi5", 5, grantReadWrite, accessFSWriteFile | accessFSReadFile | accessFSTruncate | accessFSIoctlDev},
	}
	for _, tt := range tests {
		if got := pathAccess(tt.abi, tt.g, false); got != tt.want {
			t.Errorf("%s: pathAccess(%d, file) = %#x, want %#x", tt.name, tt.abi, got, tt.want)
		}
	}
}

// The kernel rejects a rule that carries a right the ruleset doesn't handle, or
// a directory-only right on a file, with EINVAL. Check the invariant over every
// combination rather than trusting the individual cases.
func TestPathAccessInvariants(t *testing.T) {
	for abi := 1; abi <= 12; abi++ {
		for _, g := range []grant{grantReadExec, grantRead, grantReadWrite} {
			for _, isDir := range []bool{true, false} {
				got := pathAccess(abi, g, isDir)
				if got == 0 {
					t.Errorf("abi %d grant %d dir=%v: empty rule, the kernel rejects it", abi, g, isDir)
				}
				if got&^handledAccessFS(abi) != 0 {
					t.Errorf("abi %d grant %d dir=%v: %#x is outside the handled set %#x", abi, g, isDir, got, handledAccessFS(abi))
				}
				if !isDir && got&^accessFSFileOnly != 0 {
					t.Errorf("abi %d grant %d: file rule carries directory rights %#x", abi, g, got&^accessFSFileOnly)
				}
			}
		}
	}
}

func TestLandlockFDRange(t *testing.T) {
	if got, ok := landlockFD(math.MaxInt32); !ok || got != math.MaxInt32 {
		t.Fatalf("maximum descriptor = %d, %t", got, ok)
	}
	if _, ok := landlockFD(-1); ok {
		t.Fatal("negative descriptor accepted")
	}
	if strconv.IntSize > 32 {
		tooLarge := int64(math.MaxInt32) + 1
		if err := (Policy{ReadFDs: []int{int(tooLarge)}}).validate(); err == nil {
			t.Fatal("descriptor beyond the kernel's signed range accepted")
		}
	}
}

func TestPolicyValidate(t *testing.T) {
	if err := (Policy{ReadExec: []string{"/bin/sh"}, Read: []string{"/etc"}, ReadWrite: []string{"/tmp"}}).validate(); err != nil {
		t.Errorf("valid policy rejected: %v", err)
	}
	if err := (Policy{UnixSockets: []string{"/run/docker.sock"}, ReadFDs: []int{4}, ReadWriteFDs: []int{5}, ReadExecFDs: []int{6}}).validate(); err != nil {
		t.Errorf("valid socket and fd policy rejected: %v", err)
	}
	if err := (Policy{}).validate(); err != nil {
		t.Errorf("empty policy rejected: %v", err)
	}
	if err := (Policy{ReadFDs: []int{4}, ReadWriteFDs: []int{5}, StatusFD: 6}).validate(); err != nil {
		t.Errorf("valid status descriptor rejected: %v", err)
	}
	for name, p := range map[string]Policy{
		"stdio status fd":      {StatusFD: 2},
		"negative status fd":   {StatusFD: -1},
		"status fd read fd":    {ReadFDs: []int{5}, StatusFD: 5},
		"status fd read_write": {ReadWriteFDs: []int{5}, StatusFD: 5},
	} {
		if err := p.validate(); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	for name, p := range map[string]Policy{
		"empty read_exec":     {ReadExec: []string{""}},
		"relative read":       {Read: []string{"etc/hosts"}},
		"relative read_write": {ReadWrite: []string{"./tmp"}},
		"empty socket":        {UnixSockets: []string{""}},
		"relative socket":     {UnixSockets: []string{"run/docker.sock"}},
		"stdio read fd":       {ReadFDs: []int{2}},
		"negative read fd":    {ReadFDs: []int{-1}},
		"stdio exec fd":       {ReadExecFDs: []int{2}},
		"negative exec fd":    {ReadExecFDs: []int{-1}},
		"stdio rw fd":         {ReadWriteFDs: []int{1}},
		"negative rw fd":      {ReadWriteFDs: []int{-1}},
	} {
		if err := p.validate(); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestPolicyValidateRejectsOverlappingDescriptors(t *testing.T) {
	tests := []struct {
		name string
		p    Policy
		want string
	}{
		{"status vs read-exec", Policy{StatusFD: 5, ReadExecFDs: []int{5, 6}}, "status descriptor"},
		{"status vs read", Policy{StatusFD: 5, ReadFDs: []int{5}}, "status descriptor"},
		{"status vs read-write", Policy{StatusFD: 5, ReadWriteFDs: []int{5}}, "status descriptor"},
		{"read-exec vs read-write", Policy{ReadExecFDs: []int{6}, ReadWriteFDs: []int{4, 6}}, "both"},
		{"read-exec vs read", Policy{ReadExecFDs: []int{6}, ReadFDs: []int{6}}, "both"},
		{"read vs read-write", Policy{ReadFDs: []int{4}, ReadWriteFDs: []int{4}}, "both"},
		{"duplicate read-exec", Policy{ReadExecFDs: []int{6, 7, 6}}, "twice"},
		{"duplicate read", Policy{ReadFDs: []int{4, 4}}, "twice"},
		{"duplicate read-write", Policy{ReadWriteFDs: []int{4, 4}}, "twice"},
		{"stdio status", Policy{StatusFD: 2}, "not an inherited descriptor"},
		{"stdio read-exec", Policy{StatusFD: 5, ReadExecFDs: []int{2}}, "not an inherited descriptor"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.p.validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("validate() = %v, want an error containing %q", err, tt.want)
			}
		})
	}
	// The layout the agent builds, with the status descriptor next to the
	// verified executables, is well formed.
	ok := Policy{StatusFD: 5, ReadWriteFDs: []int{4}, ReadExecFDs: []int{6, 7, 8}}
	if err := ok.validate(); err != nil {
		t.Errorf("the compose layout was rejected: %v", err)
	}
}
