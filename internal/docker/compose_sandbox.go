// SPDX-License-Identifier: MIT

package docker

import (
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/codeswhat/portwing/internal/sandbox"
)

// composeScratchDir names the private scratch root under the system temp dir.
// Every operation's scratch dir lives in it and the startup sweep looks nowhere
// else.
const composeScratchDir = "portwing-compose"

// composeOpPrefix names the per-operation scratch dirs inside the scratch root.
const composeOpPrefix = "op-"

// composeTmpMaxAge is how old an unlocked scratch dir must be before the
// startup sweep removes it.
const composeTmpMaxAge = time.Hour

// maxSandboxELFBytes caps a binary or library the policy builder will inspect.
const maxSandboxELFBytes = 512 << 20

// maxSandboxLibs bounds the DT_NEEDED walk so a hostile or looping library set
// can't make policy building run away.
const maxSandboxLibs = 256

// maxInterpBytes bounds a PT_INTERP segment. The kernel limits an interpreter
// path to PATH_MAX, so a larger segment is malformed.
const maxInterpBytes = 4096

// Seams for tests.
var (
	composeTmpBase              = os.TempDir
	composeTmpUID               = os.Getuid
	composeScratchMkdir         = os.Mkdir
	composeScratchMkdirTemp     = os.MkdirTemp
	composeScratchOpen          = os.Open
	composeScratchWrite         = os.WriteFile
	composeScratchLink          = os.Symlink
	composeScratchLstat         = os.Lstat
	composeScratchOpenBase      = os.OpenFile
	composeScratchOpenEntry     = (*os.Root).Open
	composeSandboxELFFile       = elf.NewFile
	composeSandboxResolveDocker = filepath.EvalSymlinks
	composeSandboxOpenBuildx    = openComposeBinary
	composeScratchEntryInfo     = (*os.Root).Lstat
)

// sandboxReadPaths are the system files and dirs Compose and its children read
// to resolve names and verify TLS. Only public CA material is listed: a host's
// own TLS keys sit under /etc/ssl/private or /etc/pki/tls/private, and no
// broader parent of those is granted.
var sandboxReadPaths = []string{
	"/etc/ssl/certs",
	"/etc/ssl/cert.pem",
	"/etc/ca-certificates",
	"/etc/pki/tls/certs",
	"/etc/pki/ca-trust",
	"/etc/resolv.conf",
	"/etc/hosts",
	"/etc/nsswitch.conf",
	"/etc/localtime",
	"/usr/share/zoneinfo",
}

// sandboxLoaderLibDirs are the roots the DT_NEEDED walk searches for a library,
// each also searched under its multiarch subdirectories. They are only ever
// searched, never granted: a library is granted as a file.
var sandboxLoaderLibDirs = []string{"/lib", "/lib64", "/usr/lib", "/usr/lib64"}

// sandboxLoaderReadPaths are the loader configuration files read at startup.
var sandboxLoaderReadPaths = []string{"/etc/ld.so.cache"}

// elfLoaderInfo is what a dynamically linked binary needs the loader for.
type elfLoaderInfo struct {
	script  bool
	interp  string      // PT_INTERP path; "" for a static binary
	needed  []string    // DT_NEEDED names
	class   elf.Class   // ELFCLASS32 or ELFCLASS64
	machine elf.Machine // the instruction set, such as EM_X86_64
}

// elfInspect returns the loader info of the ELF file at path. A file that
// isn't an ELF binary is checked for a script interpreter. A variable so tests
// can stub it.
//
// It inspects an open descriptor it has verified (regular file, not larger than
// maxSandboxELFBytes), opened without blocking, so a FIFO or device at the path
// can't hang the build and what is read is what was checked.
var elfInspect = func(path string) (elfLoaderInfo, error) {
	var info elfLoaderInfo
	f, err := openRegularFile(path, maxSandboxELFBytes)
	if err != nil {
		return info, err
	}
	defer func() { _ = f.Close() }()
	ef, err := composeSandboxELFFile(f)
	if err != nil {
		var fe *elf.FormatError
		if errors.As(err, &fe) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			var magic [2]byte
			_, _ = f.ReadAt(magic[:], 0)
			info.script = string(magic[:]) == "#!"
			return info, nil
		}
		return info, err
	}
	defer func() { _ = ef.Close() }()
	info.class, info.machine = ef.Class, ef.Machine
	for _, p := range ef.Progs {
		if p.Type != elf.PT_INTERP {
			continue
		}
		if p.Filesz == 0 || p.Filesz > maxInterpBytes {
			return info, fmt.Errorf("%s has a PT_INTERP segment of %d bytes", path, p.Filesz)
		}
		b := make([]byte, p.Filesz)
		if _, err := io.ReadFull(p.Open(), b); err != nil {
			return info, fmt.Errorf("reading the interpreter of %s: %w", path, err)
		}
		info.interp = strings.TrimRight(string(b), "\x00")
		break
	}
	libs, err := ef.ImportedLibraries()
	if err != nil {
		return info, fmt.Errorf("reading the shared libraries %s needs: %w", path, err)
	}
	info.needed = libs
	return info, nil
}

// sandboxExecs are the executables one Compose operation may run, each a
// specific file resolved from operator-controlled locations. docker and buildx
// are empty in standalone mode.
type sandboxExecs struct {
	compose string
	docker  string
	buildx  string
}

// program is what the launcher execs: the docker CLI in plugin mode, the
// standalone Compose binary otherwise.
func (e sandboxExecs) program() string {
	if e.docker != "" {
		return e.docker
	}
	return e.compose
}

// all lists the executables, without empties.
func (e sandboxExecs) all() []string {
	var out []string
	for _, p := range []string{e.compose, e.docker, e.buildx} {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// errStackControlled marks an executable or plugin location under STACKS_DIR.
// Unlike sandbox.ErrUnavailable it is never a reason to run Compose without the
// sandbox: the request file API writes under STACKS_DIR, so a path there could
// be replaced by a stack's own upload. Callers refuse the operation.
var errStackControlled = errors.New("an executable Compose would run is under STACKS_DIR")

// resolveSandboxExecs resolves docker, Compose and buildx to the specific files
// Compose will run. It returns an error wrapping sandbox.ErrUnavailable when
// Compose can't be resolved, and one wrapping errStackControlled when the
// Docker config dir, a plugin dir or candidate, or any executable lies under
// STACKS_DIR, as written or after its links are followed. When want is set the
// Compose it resolves must be that file (see composeBinaryID), or the operation
// is refused: the version decision and the launch policy are about one binary.
func (cm *ComposeManager) resolveSandboxExecs(want *composeBinaryID) (sandboxExecs, error) {
	var e sandboxExecs
	if cfg := operatorDockerConfigDir(); cfg != "" && cm.stackControlled(cfg) {
		return e, fmt.Errorf("%w: the Docker config dir %s", errStackControlled, cfg)
	}
	bin := cm.selectComposeBinary()
	if bin == nil {
		return e, fmt.Errorf("%w: the compose binary can't be resolved", sandbox.ErrUnavailable)
	}
	defer func() { _ = bin.file.Close() }()
	if want != nil && bin.id != *want {
		return e, refuse("the Compose executable changed while the operation was waiting; retry it")
	}
	e.compose = bin.id.path
	if cm.composeBin == "docker" {
		p, err := exec.LookPath("docker")
		if err != nil {
			return e, fmt.Errorf("%w: the docker CLI can't be resolved", sandbox.ErrUnavailable)
		}
		if cm.stackControlled(p) {
			return e, fmt.Errorf("%w: docker at %s", errStackControlled, p)
		}
		if e.docker, err = composeSandboxResolveDocker(p); err != nil {
			return e, fmt.Errorf("%w: the docker CLI can't be resolved", sandbox.ErrUnavailable)
		}
		if e.buildx, err = cm.hostBuildxPlugin(); err != nil {
			return e, err
		}
	}
	for _, p := range e.all() {
		if cm.stackControlled(p) {
			return e, fmt.Errorf("%w: %s", errStackControlled, p)
		}
	}
	return e, nil
}

// hostBuildxPlugin returns the resolved docker-buildx plugin docker's own
// search would pick, or "" when there is none or the search order is unknown.
// Each candidate path is checked against STACKS_DIR as written, before any link
// in it is followed, and again resolved. What docker would run has to be a
// regular executable, opened and checked as a descriptor: a data file or a
// FIFO in a plugin dir is ambiguous, not a plugin to grant. A candidate that
// is absent is skipped, as docker does.
func (cm *ComposeManager) hostBuildxPlugin() (string, error) {
	dirs, ok := composePluginDirs("")
	if !ok {
		return "", nil
	}
	for _, d := range dirs {
		candidate := filepath.Join(d, "docker-buildx")
		if cm.stackControlled(candidate) {
			return "", fmt.Errorf("%w: the buildx plugin %s", errStackControlled, candidate)
		}
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				continue
			}
			return "", fmt.Errorf("%w: the buildx plugin %s can't be resolved: %w", sandbox.ErrUnavailable, candidate, err)
		}
		bin, err := composeSandboxOpenBuildx(resolved)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return "", fmt.Errorf("%w: the buildx plugin %s: %w", sandbox.ErrUnavailable, candidate, err)
		}
		_ = bin.file.Close()
		return bin.id.path, nil
	}
	return "", nil
}

// sandboxPolicyArgs are the per-operation inputs of the Compose policy.
type sandboxPolicyArgs struct {
	// scratch is the operation's writable scratch dir; empty adds none.
	scratch string
	// stackFD is the inherited descriptor naming the stack directory, granted
	// the scratch read-write rights (no execute, no device nodes); zero means
	// none.
	stackFD int
	// sockets are the pathname Unix sockets Compose may connect to.
	sockets []string
	// compose, when set, is the identity of the Compose binary the operation's
	// version check approved; the policy refuses to resolve a different one.
	compose *composeBinaryID
}

// sandboxPolicy builds the Landlock policy for one compose operation: the
// resolved executables (as files) and the loader files they need, the stack dir
// as an inherited descriptor, the public CA and resolver files, the scratch dir
// it may write and the sockets it may connect to. It returns sandbox.ErrUnavailable
// when there is nothing safe to allow, such as an unresolvable Compose binary.
// The returned execs say which files the launcher execs and which plugins the
// scratch Docker config links.
func (cm *ComposeManager) sandboxPolicy(a sandboxPolicyArgs) (sandbox.Policy, sandboxExecs, error) {
	execs, err := cm.resolveSandboxExecs(a.compose)
	if err != nil {
		return sandbox.Policy{}, execs, err
	}

	var pol sandbox.Policy
	pol.ReadExec = append(pol.ReadExec, execs.all()...)
	loaderExec, loaderRead, err := loaderFiles(execs.all())
	if err != nil {
		return sandbox.Policy{}, execs, fmt.Errorf("%w: %w", sandbox.ErrUnavailable, err)
	}
	pol.ReadExec = append(pol.ReadExec, loaderExec...)

	pol.Read = append(pol.Read, existingPaths(rootedAll(sandboxReadPaths))...)
	pol.Read = append(pol.Read, loaderRead...)
	if a.stackFD > 0 {
		// Buildx and Compose write inside the stack (a local cache export, the
		// lock file of an OCI layout), which the hostile stack's own workload
		// can already do. The boundary is reads and writes outside it.
		pol.ReadWriteFDs = []int{a.stackFD}
	}

	pol.ReadWrite = []string{"/dev/null"}
	if a.scratch != "" {
		pol.ReadWrite = append(pol.ReadWrite, a.scratch)
	}
	pol.UnixSockets = uniquePaths(existingPaths(a.sockets))
	pol.ReadExec = uniquePaths(pol.ReadExec)
	pol.Read = uniquePaths(pol.Read)
	return pol, execs, nil
}

// loaderFiles returns the files a dynamically linked binary among bins needs
// the dynamic loader for: the interpreter, and every DT_NEEDED library
// resolved (transitively) to a file, as execute grants, plus the loader
// config as read grants. Never a directory: a granted directory such as
// /usr/lib would carry whatever else lives there. Static binaries add nothing.
//
// A library is the file of that name built for the same ELF class and machine
// as the binary that needs it, so a foreign-architecture copy that sorts first
// on a multiarch host isn't granted in place of the native one. Two different
// matching files make the choice ambiguous, and an error reading a library's
// dependencies is an error too. A needed library that can't be found, a grant
// that resolves to the filesystem root, or any of those, is an error, so the
// sandbox reports itself unavailable instead of failing every operation at exec
// time.
func loaderFiles(bins []string) (execPaths, readPaths []string, err error) {
	dirs := loaderSearchDirs()
	seen := map[string]bool{}
	type need struct {
		name string
		by   elfLoaderInfo // the binary or library that needs it
	}
	var queue []need
	dynamic := false

	grant := func(p string) error {
		if p == "" || filepath.Clean(p) == string(filepath.Separator) {
			return fmt.Errorf("refusing to grant the filesystem root as a loader file")
		}
		st, err := os.Stat(p)
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("loader file %s is not a regular file", p)
		}
		execPaths = append(execPaths, p)
		if resolved, err := filepath.EvalSymlinks(p); err == nil && resolved != p {
			execPaths = append(execPaths, resolved)
		}
		return nil
	}

	for _, bin := range bins {
		info, err := elfInspect(bin)
		if err != nil {
			return nil, nil, err
		}
		if info.script {
			return nil, nil, fmt.Errorf("%s is a script, the Compose sandbox requires native executables", bin)
		}
		if info.interp == "" && len(info.needed) == 0 {
			continue
		}
		dynamic = true
		if info.interp != "" {
			if err := grant(onSystemRoot(info.interp)); err != nil {
				return nil, nil, fmt.Errorf("interpreter %s of %s: %w", info.interp, bin, err)
			}
		}
		for _, name := range info.needed {
			queue = append(queue, need{name, info})
		}
	}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		key := n.name + "|" + fmt.Sprint(n.by.class, n.by.machine)
		if seen[key] {
			continue
		}
		seen[key] = true
		if len(seen) > maxSandboxLibs {
			return nil, nil, fmt.Errorf("more than %d shared libraries needed", maxSandboxLibs)
		}
		lib, libInfo, err := findLibrary(dirs, n.name, n.by)
		if err != nil {
			return nil, nil, err
		}
		if lib == "" {
			return nil, nil, fmt.Errorf("shared library %s can't be found in the standard library directories", n.name)
		}
		if err := grant(lib); err != nil {
			return nil, nil, fmt.Errorf("shared library %s: %w", n.name, err)
		}
		for _, name := range libInfo.needed {
			queue = append(queue, need{name, libInfo})
		}
	}
	if dynamic {
		readPaths = existingPaths(rootedAll(sandboxLoaderReadPaths))
	}
	return uniquePaths(existingPaths(execPaths)), readPaths, nil
}

// loaderSearchDirs lists the directories a library is looked up in without
// the ld.so cache: the standard roots and their multiarch subdirectories.
func loaderSearchDirs() []string {
	var dirs []string
	for _, root := range rootedAll(sandboxLoaderLibDirs) {
		dirs = append(dirs, root)
		multi, _ := filepath.Glob(filepath.Join(root, "*-linux-*"))
		slices.Sort(multi)
		dirs = append(dirs, multi...)
	}
	return dirs
}

// findLibrary returns the regular file named name in dirs that was built for
// the same ELF class and machine as the binary that needs it (by), with what
// inspecting it found. It returns "" when there is none, and an error when two
// different files match (the loader's own search order isn't reproduced, so
// the choice isn't ours to make) or a candidate can't be inspected. The same
// file reached through two directories (a merged /usr) counts once. An absolute
// name is used as it is.
func findLibrary(dirs []string, name string, by elfLoaderInfo) (string, elfLoaderInfo, error) {
	if filepath.IsAbs(name) {
		p := onSystemRoot(name)
		if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
			return "", elfLoaderInfo{}, nil
		}
		info, err := elfInspect(p)
		if err != nil {
			return "", elfLoaderInfo{}, err
		}
		if !sameELFTarget(by, info) {
			return "", elfLoaderInfo{}, nil
		}
		return p, info, nil
	}
	if strings.Contains(name, "/") {
		return "", elfLoaderInfo{}, nil
	}
	var (
		found     string
		foundInfo elfLoaderInfo
		foundSt   os.FileInfo
	)
	for _, d := range dirs {
		p := filepath.Join(d, name)
		st, err := os.Stat(p)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		info, err := elfInspect(p)
		if err != nil {
			return "", elfLoaderInfo{}, err
		}
		if !sameELFTarget(by, info) {
			continue
		}
		if found != "" {
			if os.SameFile(foundSt, st) {
				continue
			}
			return "", elfLoaderInfo{}, fmt.Errorf("shared library %s is ambiguous: %s and %s both match", name, found, p)
		}
		found, foundInfo, foundSt = p, info, st
	}
	return found, foundInfo, nil
}

// sameELFTarget reports whether two ELF files are built for the same class and
// machine, which the dynamic loader requires of a library and its user.
func sameELFTarget(a, b elfLoaderInfo) bool {
	return a.class == b.class && a.machine == b.machine
}

func rootedAll(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		out = append(out, onSystemRoot(p))
	}
	return out
}

// existingPaths keeps the paths that exist.
func existingPaths(paths []string) []string {
	var out []string
	for _, p := range paths {
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// uniquePaths drops repeats, keeping first-seen order.
func uniquePaths(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	out := paths[:0:0]
	for _, p := range paths {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// composeSandboxStackFD is the descriptor the stack directory is passed as to
// the launcher (the second extra file, after the policy on descriptor 3). It
// must match composeExecStackDirFD in cmd/portwing.
const composeSandboxStackFD = 4

// pinStackDir opens the validated stack directory and returns the descriptor.
// stackDirKey is the physical stack path validateRequest returned. It is opened
// component by component from the physical STACKS_DIR, each step a
// pinOpenFlags openat that follows no link and refuses a non-directory before
// it can block, so the descriptor names the directory that was validated and a
// component swapped for a link, a sibling or a FIFO afterwards can't redirect
// it. The launcher builds its Landlock rule from this descriptor, and
// pinnedDirIs checks the path the guard and Compose use still reaches it.
// The caller closes it.
func (cm *ComposeManager) pinStackDir(stackDirKey string) (*os.File, error) {
	base, err := canonicalStackLockPath(cm.stacksDir)
	if err != nil {
		return nil, fmt.Errorf("resolving the stacks directory: %w", err)
	}
	rel, err := filepath.Rel(base, stackDirKey)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return nil, fmt.Errorf("stack directory %q is not inside the stacks directory", stackDirKey)
	}
	fd, err := unix.Open(base, pinOpenFlags, 0)
	if err != nil {
		return nil, fmt.Errorf("opening the stacks directory: %w", err)
	}
	for _, comp := range strings.Split(rel, string(filepath.Separator)) {
		next, err := unix.Openat(fd, comp, pinOpenFlags, 0)
		_ = unix.Close(fd)
		if err != nil {
			return nil, fmt.Errorf("opening stack directory component %q: %w", comp, err)
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), stackDirKey), nil
}

// pinnedDirIs refuses unless path, followed as the guard and Compose follow it,
// is the directory the descriptor pins.
func pinnedDirIs(pinned *os.File, path string) error {
	want, err := pinned.Stat()
	if err != nil {
		return fmt.Errorf("checking the pinned stack directory: %w", err)
	}
	got, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("checking the stack directory: %w", err)
	}
	if !os.SameFile(want, got) {
		return refuse("the stack directory changed while the operation was waiting; retry it")
	}
	return nil
}

// composeOp is one compose operation's private scratch dir, a child of the
// scratch root. It holds a flock on the dir for as long as the operation is
// live, so the startup sweep (in this or another agent sharing the temp dir)
// can tell a live operation from a stale one.
type composeOp struct {
	dir  string
	lock *os.File
}

// newComposeOp creates the operation's scratch dir (0700) inside the private
// scratch root and locks it. The dir exists before the compose inputs are
// guarded so the guard and the child share one environment. It refuses when
// the scratch root overlaps stacksDir.
func newComposeOp(stacksDir string) (*composeOp, error) {
	if err := scratchOverlapsStacks(stacksDir); err != nil {
		return nil, err
	}
	root, err := ensureScratchRoot()
	if err != nil {
		return nil, err
	}
	dir, err := composeScratchMkdirTemp(root, composeOpPrefix)
	if err != nil {
		return nil, fmt.Errorf("creating compose scratch dir: %w", err)
	}
	lock, err := composeScratchOpen(dir)
	if err == nil {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err != nil {
		if lock != nil {
			_ = lock.Close()
		}
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("locking compose scratch dir: %w", err)
	}
	return &composeOp{dir: dir, lock: lock}, nil
}

// Close removes the scratch dir and releases the lock. It is safe to call more
// than once.
func (op *composeOp) Close() {
	if op == nil || op.lock == nil {
		return
	}
	_ = os.RemoveAll(op.dir)
	_ = op.lock.Close()
	op.lock = nil
}

// errScratchOverlap is the refusal for a scratch root and STACKS_DIR where one
// is inside the other.
var errScratchOverlap = errors.New("the Compose scratch root and STACKS_DIR overlap")

// scratchOverlapsStacks returns errScratchOverlap when the physical scratch
// root (under the temp dir) and the physical stacks dir are the same or one is
// inside the other. A stack's recursive read grant would otherwise include the
// other operations' scratch Docker configs, and the startup sweep would treat a
// stack's directory as agent scratch. The paths are resolved through links and
// the check also fails closed when either can't be resolved.
func scratchOverlapsStacks(stacksDir string) error {
	if stacksDir == "" {
		return nil
	}
	scratch, err := canonicalStackLockPath(filepath.Join(composeTmpBase(), composeScratchDir))
	if err != nil {
		return fmt.Errorf("resolving the Compose scratch root: %w", err)
	}
	stacks, err := canonicalStackLockPath(stacksDir)
	if err != nil {
		return fmt.Errorf("resolving the stacks directory: %w", err)
	}
	if pathWithin(stacks, scratch) || pathWithin(scratch, stacks) {
		return fmt.Errorf("%w: set TMPDIR to a directory outside %s", errScratchOverlap, stacks)
	}
	return nil
}

// dockerConfigDir is where the operation's minimal Docker config goes.
func (op *composeOp) dockerConfigDir() string { return filepath.Join(op.dir, "docker-config") }

// env returns env with TMPDIR, BUILDX_CONFIG and DOCKER_CONFIG pointing into
// the scratch dir, replacing any existing values. SSH_AUTH_SOCK is dropped
// unless allowSSHAgent: a build that forwards the default SSH agent would
// otherwise reach the agent's socket. The launcher-only debug variable is
// dropped too: the launcher strips it before Compose starts, so leaving it in
// would let an interpolation see it while the guard validates and not when
// Compose runs. The result is the one environment both the input guard and the
// Compose child use.
func (op *composeOp) env(env []string, allowSSHAgent bool) []string {
	out := make([]string, 0, len(env)+3)
	for _, entry := range env {
		switch {
		case strings.HasPrefix(entry, "TMPDIR="),
			strings.HasPrefix(entry, "BUILDX_CONFIG="),
			strings.HasPrefix(entry, "DOCKER_CONFIG="),
			strings.HasPrefix(entry, sandbox.DebugEnv+"="):
			continue
		case !allowSSHAgent && strings.HasPrefix(entry, "SSH_AUTH_SOCK="):
			continue
		}
		out = append(out, entry)
	}
	return append(out,
		"TMPDIR="+op.dir,
		"BUILDX_CONFIG="+filepath.Join(op.dir, "buildx"),
		"DOCKER_CONFIG="+op.dockerConfigDir(),
	)
}

// writeDockerConfig creates the operation's minimal Docker config from the
// config in srcDir (the operator's, or a request's registry config; empty for
// none). config.json carries only the registry credential state (auths,
// credsStore, credHelpers): no contexts, no currentContext, no other keys, and
// no contexts directory, so Docker context TLS keys and unrelated settings stay
// out of reach. In plugin mode the docker-compose and docker-buildx plugins are
// symlinked into cli-plugins, so the CLI finds exactly the files the policy
// grants. The credentials Compose needs to pull stay readable by Compose.
func (op *composeOp) writeDockerConfig(srcDir string, execs sandboxExecs) error {
	cfg := newOperatorConfig()
	if srcDir != "" {
		raw, err := readDockerConfigFile(srcDir)
		switch {
		case err == nil:
			parsed, perr := parseOperatorConfig(raw)
			if perr != nil {
				return perr
			}
			cfg.auths, cfg.credHelpers, cfg.credsStore = parsed.auths, parsed.credHelpers, parsed.credsStore
		case !errors.Is(err, os.ErrNotExist):
			return fmt.Errorf("reading docker config: %w", err)
		}
	}
	dir := op.dockerConfigDir()
	if err := composeScratchMkdir(dir, 0o700); err != nil {
		return fmt.Errorf("creating the scratch docker config: %w", err)
	}
	if err := composeScratchWrite(filepath.Join(dir, "config.json"), cfg.marshal(), 0o600); err != nil {
		return fmt.Errorf("writing the scratch docker config: %w", err)
	}
	if execs.docker == "" {
		return nil
	}
	plugins := filepath.Join(dir, "cli-plugins")
	if err := composeScratchMkdir(plugins, 0o700); err != nil {
		return fmt.Errorf("creating the scratch cli-plugins dir: %w", err)
	}
	for name, target := range map[string]string{"docker-compose": execs.compose, "docker-buildx": execs.buildx} {
		if target == "" {
			continue
		}
		if err := composeScratchLink(target, filepath.Join(plugins, name)); err != nil {
			return fmt.Errorf("linking %s: %w", name, err)
		}
	}
	return nil
}

// ensureScratchRoot returns the private scratch root under the system temp dir,
// creating it 0700 when absent. An existing root must be a real directory (not
// a symlink) owned by this uid; its mode is tightened to 0700.
func ensureScratchRoot() (string, error) {
	root := filepath.Join(composeTmpBase(), composeScratchDir)
	if err := os.Mkdir(root, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", fmt.Errorf("creating compose scratch root: %w", err)
	}
	st, err := composeScratchLstat(root)
	if err != nil {
		return "", fmt.Errorf("checking compose scratch root: %w", err)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("compose scratch root %s is not a directory", root)
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || int(sys.Uid) != composeTmpUID() {
		return "", fmt.Errorf("compose scratch root %s is not owned by this user", root)
	}
	if st.Mode().Perm() != 0o700 {
		if err := os.Chmod(root, 0o700); err != nil { // #nosec G302 -- a directory, owner-only.
			return "", fmt.Errorf("securing compose scratch root: %w", err)
		}
	}
	return root, nil
}

// sweepComposeTmpDirs removes scratch dirs left by an agent that was killed
// mid-operation. It looks only inside the private scratch root, which it opens
// without following a link and checks through that descriptor: a directory
// owned by this uid with mode 0700, so no one else can change its entries
// between the checks and the removal. Everything after that goes through a
// rooted handle on the verified directory. An entry is removed only when it is
// a real directory owned by this uid on the same device as the root, is older
// than composeTmpMaxAge and nobody holds its lock. The removal never crosses
// onto another device, so a volume mounted inside it is left alone. It returns
// the number removed.
func sweepComposeTmpDirs(now time.Time) int {
	rootPath := filepath.Join(composeTmpBase(), composeScratchDir)
	opened, err := composeScratchOpenBase(rootPath, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("compose temp sweep: the scratch root can't be opened as a plain directory", "dir", rootPath, "error", err)
		}
		return 0
	}
	defer func() { _ = opened.Close() }()
	rootSt, err := opened.Stat()
	if err != nil {
		slog.Warn("compose temp sweep: checking the scratch root failed", "dir", rootPath, "error", err)
		return 0
	}
	uid := composeTmpUID()
	rootSys, ok := rootSt.Sys().(*syscall.Stat_t)
	if !rootSt.IsDir() || !ok || int(rootSys.Uid) != uid {
		slog.Warn("compose temp sweep: the scratch root is not a directory owned by this user", "dir", rootPath)
		return 0
	}
	if rootSt.Mode().Perm() != 0o700 {
		slog.Warn("compose temp sweep: the scratch root is not private (mode is not 0700); not sweeping it", "dir", rootPath, "mode", rootSt.Mode().Perm())
		return 0
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		slog.Warn("compose temp sweep: opening the scratch root failed", "dir", rootPath, "error", err)
		return 0
	}
	defer func() { _ = root.Close() }()
	// The handle must be on the directory that was just verified.
	if st, err := root.Stat("."); err != nil || !os.SameFile(rootSt, st) {
		slog.Warn("compose temp sweep: the scratch root changed while it was being opened", "dir", rootPath)
		return 0
	}
	entries, err := readComposeScratchDir(root)
	if err != nil {
		slog.Warn("compose temp sweep: reading the scratch root failed", "dir", rootPath, "error", err)
		return 0
	}
	removed := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, composeOpPrefix) || name == composeOpPrefix {
			continue
		}
		st, err := composeScratchEntryInfo(root, name)
		if err != nil || !st.IsDir() {
			continue
		}
		sys, ok := st.Sys().(*syscall.Stat_t)
		if !ok || int(sys.Uid) != uid || sys.Dev != rootSys.Dev {
			continue
		}
		if now.Sub(st.ModTime()) <= composeTmpMaxAge {
			continue
		}
		lock, err := composeScratchOpenEntry(root, name)
		if err != nil {
			continue
		}
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			// Held by a live operation (or unreadable): not ours to remove.
			_ = lock.Close()
			continue
		}
		err = removeTreeInRoot(root, name, uint64(sys.Dev)) // #nosec G115 -- device ids are only compared.
		_ = lock.Close()
		if err != nil {
			slog.Warn("compose temp sweep: removing stale dir failed", "dir", filepath.Join(rootPath, name), "error", err)
			continue
		}
		removed++
	}
	return removed
}

// removeTreeInRoot removes name under r, never following a symlink out of r and
// never entering or removing a directory on a device other than dev (a mount
// point inside it). It returns an error when it had to leave anything behind.
func removeTreeInRoot(r *os.Root, name string, dev uint64) error {
	st, err := r.Lstat(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if st.IsDir() {
		sys, ok := st.Sys().(*syscall.Stat_t)
		if !ok || uint64(sys.Dev) != dev { // #nosec G115 -- device ids are only compared.
			return fmt.Errorf("%s is on another device", name)
		}
		sub, err := r.OpenRoot(name)
		if err != nil {
			return err
		}
		defer func() { _ = sub.Close() }()
		entries, err := readComposeScratchDir(sub)
		if err != nil {
			return err
		}
		var firstErr error
		for _, e := range entries {
			if err := removeTreeInRoot(sub, e.Name(), dev); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if firstErr != nil {
			return firstErr
		}
	}
	return r.Remove(name)
}

func readComposeScratchDir(root *os.Root) ([]os.DirEntry, error) {
	listing, err := composeScratchOpenEntry(root, ".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = listing.Close() }()
	return listing.ReadDir(-1)
}
