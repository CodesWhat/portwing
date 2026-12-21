// SPDX-License-Identifier: MIT

package sandbox

// Landlock filesystem access rights, from include/uapi/linux/landlock.h. They
// are repeated here so the mask logic builds and is tested on every platform;
// a Linux test pins each value to golang.org/x/sys/unix.
const (
	accessFSExecute     uint64 = 1 << 0
	accessFSWriteFile   uint64 = 1 << 1
	accessFSReadFile    uint64 = 1 << 2
	accessFSReadDir     uint64 = 1 << 3
	accessFSRemoveDir   uint64 = 1 << 4
	accessFSRemoveFile  uint64 = 1 << 5
	accessFSMakeChar    uint64 = 1 << 6
	accessFSMakeDir     uint64 = 1 << 7
	accessFSMakeReg     uint64 = 1 << 8
	accessFSMakeSock    uint64 = 1 << 9
	accessFSMakeFifo    uint64 = 1 << 10
	accessFSMakeBlock   uint64 = 1 << 11
	accessFSMakeSym     uint64 = 1 << 12
	accessFSRefer       uint64 = 1 << 13 // ABI 2
	accessFSTruncate    uint64 = 1 << 14 // ABI 3
	accessFSIoctlDev    uint64 = 1 << 15 // ABI 5
	accessFSResolveUnix uint64 = 1 << 16 // ABI 9
)

// maxKnownABI is the newest Landlock ABI whose filesystem rights this package
// handles. A newer kernel is clamped to it. ABI 9 added RESOLVE_UNIX, which is
// handled: connecting to a pathname Unix socket is denied unless the policy
// lists the socket in UnixSockets (the Docker daemon socket, an approved SSH
// agent). Below ABI 9 the kernel can't restrict it.
const maxKnownABI = 9

// FullConfinementABI is the first Landlock ABI that can confine truncate. On
// ABI 1 and 2 a confined process can still truncate an existing file outside
// every policy path when the user may write it, so the write boundary is only
// partial there. Reads are confined from ABI 1.
const FullConfinementABI = 3

// accessFSBase is the full ABI 1 set.
const accessFSBase = accessFSExecute | accessFSWriteFile | accessFSReadFile |
	accessFSReadDir | accessFSRemoveDir | accessFSRemoveFile | accessFSMakeChar |
	accessFSMakeDir | accessFSMakeReg | accessFSMakeSock | accessFSMakeFifo |
	accessFSMakeBlock | accessFSMakeSym

// accessFSFileOnly is what the kernel accepts in a rule whose path is not a
// directory. Any other bit makes landlock_add_rule fail with EINVAL.
const accessFSFileOnly = accessFSExecute | accessFSWriteFile | accessFSReadFile |
	accessFSTruncate | accessFSIoctlDev | accessFSResolveUnix

// handledAccessFS returns the filesystem rights a ruleset handles on a kernel
// reporting abi. Asking for a right the kernel doesn't know fails
// landlock_create_ruleset, so the set never goes above the probed ABI, and an
// ABI newer than maxKnownABI is clamped. ABI 4 and 6+ add no filesystem rights
// this package handles.
func handledAccessFS(abi int) uint64 {
	if abi < 1 {
		return 0
	}
	if abi > maxKnownABI {
		abi = maxKnownABI
	}
	mask := accessFSBase
	if abi >= 2 {
		mask |= accessFSRefer
	}
	if abi >= 3 {
		mask |= accessFSTruncate
	}
	if abi >= 5 {
		mask |= accessFSIoctlDev
	}
	if abi >= 9 {
		mask |= accessFSResolveUnix
	}
	return mask
}

// grant names which of the three policy lists a path came from.
type grant int

const (
	grantReadExec grant = iota
	grantRead
	grantReadWrite
	// grantUnixSocket carries only RESOLVE_UNIX, for a pathname socket the
	// process may connect to. Below ABI 9 it is empty and no rule is added.
	grantUnixSocket
)

// pathAccess returns the rights a rule for one path carries. The result is
// always a subset of handledAccessFS(abi), and for a non-directory it is cut
// down to the rights the kernel allows on a file.
func pathAccess(abi int, g grant, isDir bool) uint64 {
	handled := handledAccessFS(abi)
	var mask uint64
	switch g {
	case grantReadExec:
		mask = accessFSReadFile | accessFSReadDir | accessFSExecute
	case grantRead:
		mask = accessFSReadFile | accessFSReadDir
	case grantReadWrite:
		// Every right Compose needs to read and write its scratch files, and
		// nothing that makes the dir a launch pad. A socket is granted by name
		// through UnixSockets, never by sitting under a writable dir. Execute is
		// left out so nothing written there can be run, and device nodes can't
		// be created in it.
		mask = handled &^ (accessFSResolveUnix | accessFSExecute | accessFSMakeChar | accessFSMakeBlock)
	case grantUnixSocket:
		mask = accessFSResolveUnix
	}
	mask &= handled
	if !isDir {
		mask &= accessFSFileOnly
	}
	return mask
}
