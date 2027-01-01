// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	applog "github.com/codeswhat/portwing/internal/log"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// composeStopGrace is how long a cancelled compose subprocess gets to wind down
// after SIGTERM before it is SIGKILLed. A variable so tests can shorten it.
var composeStopGrace = 30 * time.Second

var (
	envVarKeyPattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

	envVarDenylist = map[string]bool{
		"LD_PRELOAD":        true,
		"LD_LIBRARY_PATH":   true,
		"PATH":              true,
		"DOCKER_HOST":       true,
		"DOCKER_CONFIG":     true,
		"DOCKER_CERT_PATH":  true,
		"DOCKER_TLS_VERIFY": true,
		"DOCKER_CONTEXT":    true,
		"HOME":              true,
		"SHELL":             true,
		"BASH_ENV":          true,
		"ENV":               true,
		"CDPATH":            true,
		"IFS":               true,
	}
)

type ComposeRequest struct {
	Operation     string            `json:"operation"`
	StackName     string            `json:"stackName"`
	StackDir      string            `json:"stackDir,omitempty"`
	Services      []string          `json:"services,omitempty"`
	Build         bool              `json:"build,omitempty"`
	ForceRecreate bool              `json:"forceRecreate,omitempty"`
	RemoveVolumes bool              `json:"removeVolumes,omitempty"`
	NoDeps        bool              `json:"noDeps,omitempty"`
	Tail          int               `json:"tail,omitempty"`
	EnvVars       map[string]string `json:"envVars,omitempty"`
	// ClearEnvFile removes the stack's .env.drydock and skips --env-file for
	// this run. Omitted envVars keep the previous file, so this is the only
	// way to drop it. It can't be combined with envVars.
	ClearEnvFile bool              `json:"clearEnvFile,omitempty"`
	Files        map[string]string `json:"files,omitempty"`
	// FileModes holds the optional per-file permission bits from the object
	// form of a files entry, keyed like Files. It is filled by UnmarshalJSON,
	// already masked by maskStackFileMode.
	FileModes    map[string]os.FileMode `json:"-"`
	RegistryAuth *RegistryAuth          `json:"registryAuth,omitempty"`
}

// stackFileDefaultMode is the mode of a stack file whose entry carries none.
const stackFileDefaultMode os.FileMode = 0o600

// maskStackFileMode limits a requested mode to 0o755 so setuid, setgid, sticky
// and group/other write bits can't be set, and keeps the owner's read/write so
// the agent can always replace the file.
func maskStackFileMode(m uint32) os.FileMode {
	return os.FileMode(m&0o755) | stackFileDefaultMode
}

// stackFileEntry is one files value: a plain string, or an object with content
// and an optional mode.
type stackFileEntry struct {
	Content *string         `json:"content"`
	Mode    json.RawMessage `json:"mode"`
}

// parseStackFileMode reads a mode given as a JSON number (permission bits, as
// an integer) or an octal string such as "0755".
func parseStackFileMode(raw json.RawMessage) (uint32, error) {
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		v, err := strconv.ParseUint(str, 8, 32)
		if err != nil {
			return 0, fmt.Errorf("mode %q is not an octal string", str)
		}
		return uint32(v), nil
	}
	var num uint32
	if err := json.Unmarshal(raw, &num); err != nil {
		return 0, fmt.Errorf("mode must be an integer or an octal string")
	}
	return num, nil
}

// UnmarshalJSON accepts each files value as either a plain string (content,
// default mode) or {"content": "...", "mode": ...}.
func (r *ComposeRequest) UnmarshalJSON(data []byte) error {
	type plain ComposeRequest
	aux := struct {
		*plain
		Files map[string]json.RawMessage `json:"files,omitempty"`
	}{plain: (*plain)(r)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	r.Files, r.FileModes = nil, nil
	if aux.Files == nil {
		return nil
	}
	r.Files = make(map[string]string, len(aux.Files))
	for name, raw := range aux.Files {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return fmt.Errorf("files[%q]: must be a string or an object with content and mode, not null", name)
		}
		var content string
		if err := json.Unmarshal(raw, &content); err == nil {
			r.Files[name] = content
			continue
		}
		var entry stackFileEntry
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&entry); err != nil {
			return fmt.Errorf("files[%q]: must be a string or an object with content and mode: %w", name, err)
		}
		if entry.Content == nil {
			return fmt.Errorf("files[%q]: content is required and must be a string", name)
		}
		r.Files[name] = *entry.Content
		if len(entry.Mode) > 0 && string(entry.Mode) != "null" {
			m, err := parseStackFileMode(entry.Mode)
			if err != nil {
				return fmt.Errorf("files[%q]: %w", name, err)
			}
			if r.FileModes == nil {
				r.FileModes = make(map[string]os.FileMode)
			}
			r.FileModes[name] = maskStackFileMode(m)
		}
	}
	return nil
}

type RegistryAuth struct {
	Server   string `json:"server"`
	Username string `json:"username"`
	Password string `json:"password"`
}

type ComposeResponse struct {
	Success bool   `json:"success"`
	Output  string `json:"output"`
	Stderr  string `json:"stderr,omitempty"`
	Error   string `json:"error,omitempty"`
	// Cancelled is set when the request context ended while the compose
	// subprocess was running and the subprocess has since exited. It is not
	// part of the wire response; callers use it to audit the outcome.
	Cancelled bool `json:"-"`
	// LabelMode is set when the compose input guard refused the stack and the
	// operation ran by project label only (compose_label.go). It is not part of
	// the wire response; the audit record carries it as a reason.
	LabelMode bool `json:"-"`
}

const (
	// defaultComposeLogsTail and maxComposeLogsTail bound the "logs"
	// operation's --tail flag, which is otherwise unbounded and can dump an
	// entire container's log history into memory. Mirrors the MCP
	// container-logs default/cap in internal/mcp/mcp.go so the two log-tail
	// entry points behave the same way.
	defaultComposeLogsTail = 100
	maxComposeLogsTail     = 500

	// maxComposeOutputBytes bounds the combined stdout+stderr captured from a
	// compose subprocess. A verbose "up --build" or an unfiltered "logs" call
	// can otherwise write without limit, and since Execute buffers the whole
	// thing before returning, that's an easy way to OOM the agent process
	// that's managing every other stack too. 10MB is generous for a compose
	// invocation's output while still bounding worst case.
	maxComposeOutputBytes = 10 * 1024 * 1024
)

// composeLogsTail clamps a requested --tail value to
// [1, maxComposeLogsTail], defaulting to defaultComposeLogsTail when the
// request didn't specify one (or specified a nonsense non-positive value).
// The logs operation always passes --tail so an unbounded dump is never the
// default behavior.
func composeLogsTail(requested int) int {
	if requested <= 0 {
		return defaultComposeLogsTail
	}
	return min(requested, maxComposeLogsTail)
}

// outputLimiter enforces a shared byte budget across a compose subprocess's
// stdout and stderr writers, so the two streams are bounded together rather
// than each independently up to the cap (which would let combined output run
// to 2x the intended limit). os/exec drains stdout and stderr concurrently
// from separate goroutines, so the budget is mutex-guarded.
type outputLimiter struct {
	mu        sync.Mutex
	remaining int
	truncated bool
}

func newOutputLimiter(limit int) *outputLimiter {
	return &outputLimiter{remaining: limit}
}

// reserve claims up to n bytes from the remaining budget and returns how
// many were actually granted, flipping truncated once the budget runs out.
func (l *outputLimiter) reserve(n int) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n > l.remaining {
		l.truncated = true
		n = l.remaining
	}
	l.remaining -= n
	return n
}

func (l *outputLimiter) isTruncated() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.truncated
}

// boundedWriter retains bytes up to its shared limiter's remaining budget and
// silently drops the rest. Write always reports success and the full length
// written even when it drops bytes: the caller here is os/exec's internal
// pipe-copy goroutine, and returning an error would stop it draining the
// pipe, which would leave the subprocess blocked writing to a full pipe and
// cmd.Run never returning — trading an OOM for a permanent hang.
type boundedWriter struct {
	buf     bytes.Buffer
	limiter *outputLimiter
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	// A zero grant writes nothing, so there is no need to test for it.
	w.buf.Write(p[:w.limiter.reserve(len(p))])
	return len(p), nil
}

// ComposeManager executes Docker Compose operations in a managed stacks
// directory.
type ComposeManager struct {
	stacksDir    string
	composeBin   string
	isV2         bool
	apiVersion   string
	dockerSocket string

	// stackLocks holds one reference-counted shared/exclusive lock per active
	// stack directory (canonical, cleaned, absolute path), not per StackName:
	// file and process operations are keyed by directory, so the lock must be
	// too, or two requests naming the same directory under different
	// StackNames can interleave. Entries are removed after the final holder or
	// waiter releases them.
	stackLocksMu sync.Mutex
	stackLocks   map[string]*stackLockEntry

	// lister finds containers left by stacks deployed under the old
	// directory-basename project name so they can be adopted. Optional: nil
	// means no adoption.
	lister ContainerLister
	// adoptionLogged records project directories already announced as adopted
	// so the info log fires once per stack, not per operation.
	adoptionLogged sync.Map
	// recoveryLoads holds the stacks (by their own name, a *recoveryLoad) whose recovery guard
	// load is still running after the guard gave up on it at its deadline, an
	// in-process load that can't be interrupted. See guardInterrupted.
	recoveryLoads sync.Map

	// composeVersion is the host Compose version parsed from the output of the
	// detection run. versionCheck is COMPOSE_VERSION_CHECK ("" means warn).
	// host is read from the selected Compose binary and cached by that file's
	// identity (hostSeen), so a replaced executable is re-read.
	composeVersion string
	versionCheck   string
	hostMu         sync.Mutex
	hostSeen       composeBinaryID
	hostSet        bool
	host           ComposeHost
	logOnce        sync.Once
	// versionID is the identity of the Compose binary composeVersion was read
	// for, valid when versionIDSet. A different identity means the executable
	// was replaced and the version is read again.
	versionID    composeBinaryID
	versionIDSet bool
	// distrust is why Compose is refused in every mode: an executable or plugin
	// location it would use is under STACKS_DIR. Set before the first
	// subprocess, in NewComposeManager.
	distrust string
	// trust is the docker CLI and the Docker config dir pinned at startup.
	trust dockerTrust

	// sandbox is the COMPOSE_SANDBOX state, resolved once at startup by
	// WithSandbox. The zero value runs Compose unsandboxed. allowSSHAgent is
	// COMPOSE_SSH_AGENT=allow: without it a sandboxed Compose gets no
	// SSH_AUTH_SOCK.
	sandbox       composeSandbox
	allowSSHAgent bool
	// txnDir holds the journals and backups of open stack file transactions
	// (see WithTxnDir). Empty keeps them in a temporary directory.
	txnDir string
	// txnPending maps the operation directory of a transaction that could not
	// be finished to its stack's directory, below the stacks directory. The
	// stacks it overlaps take no operation until it has been (see
	// lockStackAdmitted). txnUnknown holds the ones whose journal could not be
	// read, so their stack isn't known: no stack takes one until they are read.
	txnMu      sync.Mutex
	txnPending map[string]string
	txnUnknown map[string]bool
	// txnScanIncomplete is set while the startup scan of the transaction
	// directory could not list all of it. scanMu serialises the scans.
	txnScanIncomplete bool
	scanMu            sync.Mutex
	// retainScan is the lock budget of the scan in progress, nil outside one
	// (guarded by txnMu).
	retainScan *retainBudget
}

// stackLockEntry is a reader/writer lock that waiters can abandon on context
// cancellation. A request takes the lock exclusively for its own stack
// directory and shared for each ancestor, so a parent excludes its descendants
// while siblings under one parent run together.
//
// Grants are in arrival order. A request is granted only when every request
// queued before it has been, so a steady stream of parent requests can't hold
// back a child that arrived earlier, nor the reverse. Consecutive shared
// requests at the head of the queue are granted together.
type stackLockEntry struct {
	refs    int // holders and waiters; the entry is dropped at zero
	readers int
	writer  bool
	queue   []*stackLockWaiter
}

type stackLockWaiter struct {
	shared bool
	// granted is set under stackLocksMu, and ready is closed, once the waiter
	// holds the lock.
	granted bool
	ready   chan struct{}
}

// grant hands the lock to the waiters at the head of the queue that can have
// it: a run of shared requests when no writer holds it, or a single exclusive
// request when nothing holds it. It stops at the first waiter that can't be
// granted, which keeps arrival order.
func (e *stackLockEntry) grant() {
	for len(e.queue) > 0 {
		w := e.queue[0]
		if w.shared {
			if e.writer {
				return
			}
			e.readers++
		} else {
			if e.writer || e.readers > 0 {
				return
			}
			e.writer = true
		}
		w.granted = true
		close(w.ready)
		e.queue[0] = nil
		e.queue = e.queue[1:]
	}
}

// abandon removes a waiter that gave up, then grants whatever its departure
// let through.
func (e *stackLockEntry) abandon(w *stackLockWaiter) {
	for i, q := range e.queue {
		if q == w {
			e.queue = append(e.queue[:i], e.queue[i+1:]...)
			break
		}
	}
	e.grant()
}

// NewComposeManager creates a ComposeManager. It auto-detects whether the
// system has Compose v2 (docker compose) or v1 (docker-compose).
func NewComposeManager(stacksDir, apiVersion, dockerSocket string) *ComposeManager {
	cm := &ComposeManager{
		stacksDir:    stacksDir,
		apiVersion:   apiVersion,
		dockerSocket: dockerSocket,
	}
	// The trust check runs before detectCompose, whose `docker compose version`
	// is the first subprocess: an executable a stack can replace never runs. The
	// Docker config dir is resolved first (one absolute dir every child gets as
	// DOCKER_CONFIG), and an unresolvable one refuses Compose like a
	// stack-controlled location does.
	cm.initTrust()
	if cm.distrust == "" {
		cm.distrust = cm.execTrustProblem()
	}
	if cm.distrust != "" {
		slog.Error("compose refused: an executable, plugin or config location can't be trusted", "reason", applog.Sanitize(cm.distrust))
		cm.composeBin, cm.isV2 = "docker", true
		return cm
	}
	cm.pinDocker()
	cm.detectCompose()
	return cm
}

// NewComposeManagerWithLister is NewComposeManager plus adoption of stacks
// deployed by Portwing <= 1.3.0 under their directory-basename project name,
// discovered through lister.
func NewComposeManagerWithLister(stacksDir, apiVersion, dockerSocket string, lister ContainerLister) *ComposeManager {
	cm := NewComposeManager(stacksDir, apiVersion, dockerSocket)
	cm.SetContainerLister(lister)
	return cm
}

// SetContainerLister enables adoption of stacks deployed by Portwing <= 1.3.0
// under their directory-basename project name. Call before serving requests.
func (cm *ComposeManager) SetContainerLister(l ContainerLister) {
	cm.lister = l
}

var composeVersionRe = regexp.MustCompile(`(?i)\bv?(\d+)\.\d+`)

// composePluginMajor returns the major version in `docker compose version`
// output, or false when none can be parsed.
func composePluginMajor(out string) (int, bool) {
	m := composeVersionRe.FindStringSubmatch(out)
	if m == nil {
		return 0, false
	}
	major, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	return major, true
}

// detectCompose checks for a Compose v2 or later plugin first, then falls back to v1.
// The plugin probe runs the docker file pinned for this manager, in the child
// environment with the one trusted DOCKER_CONFIG.
func (cm *ComposeManager) detectCompose() {
	if docker, _, err := cm.dockerLaunchPath(); err == nil {
		if docker == "" {
			docker = "docker"
		}
		if out, err := composeVersionProbe(context.Background(), docker, cm.probeEnv(), "compose", "version"); err == nil {
			if major, ok := composePluginMajor(out); ok && major >= 2 {
				cm.composeBin = "docker"
				cm.isV2 = true
				cm.composeVersion = parseComposeVersion(out)
				if bin := cm.selectComposeBinary(); bin != nil {
					cm.versionID, cm.versionIDSet = bin.id, true
					_ = bin.file.Close()
				}
				return
			}
		}
	}

	if _, err := exec.LookPath("docker-compose"); err == nil {
		cm.composeBin = "docker-compose"
		cm.isV2 = false
		// HostInfo probes the resolved standalone binary on its first read.
		cm.versionIDSet = true
		return
	}

	// Default to v2.
	cm.composeBin = "docker"
	cm.isV2 = true
}

// lockStack acquires the exclusive per-stack-directory lock and returns a
// release function. The key must be a canonical directory path, and is folded
// (foldStackKey) into the lock's identity. Canceled waiters drop their
// references immediately without disturbing the holders or other waiters.
func (cm *ComposeManager) lockStack(ctx context.Context, stackDirKey string) (func(), error) {
	return cm.acquireStack(ctx, stackDirKey, false)
}

// lockStackShared is lockStack for a shared hold: any number of shared holders
// of one key coexist, and none coexists with an exclusive holder.
func (cm *ComposeManager) lockStackShared(ctx context.Context, stackDirKey string) (func(), error) {
	return cm.acquireStack(ctx, stackDirKey, true)
}

func (cm *ComposeManager) acquireStack(ctx context.Context, key string, shared bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key = foldStackKey(key)
	cm.stackLocksMu.Lock()
	if cm.stackLocks == nil {
		cm.stackLocks = make(map[string]*stackLockEntry)
	}
	entry := cm.stackLocks[key]
	if entry == nil {
		entry = &stackLockEntry{}
		cm.stackLocks[key] = entry
	}
	entry.refs++
	// dropReference runs with stackLocksMu held.
	dropReference := func() {
		entry.refs--
		if entry.refs == 0 && cm.stackLocks[key] == entry {
			delete(cm.stackLocks, key)
		}
	}
	unlock := func() {
		cm.stackLocksMu.Lock()
		if shared {
			entry.readers--
		} else {
			entry.writer = false
		}
		entry.grant()
		dropReference()
		cm.stackLocksMu.Unlock()
	}

	w := &stackLockWaiter{shared: shared, ready: make(chan struct{})}
	entry.queue = append(entry.queue, w)
	entry.grant()
	cm.stackLocksMu.Unlock()

	select {
	case <-w.ready:
	case <-ctx.Done():
		cm.stackLocksMu.Lock()
		if w.granted {
			// The grant won the race with the cancellation: release it.
			cm.stackLocksMu.Unlock()
			unlock()
			return nil, ctx.Err()
		}
		entry.abandon(w)
		dropReference()
		cm.stackLocksMu.Unlock()
		return nil, ctx.Err()
	}
	// Cancellation and a free lock can become ready together.
	if err := ctx.Err(); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

// foldStackKey is the lock identity of a physical stack path: the path in
// Unicode NFC with its case folded away (and NFC again, since folding can
// decompose). Case- and normalization-insensitive volumes (APFS, NTFS, exFAT)
// give one directory to every spelling that folds to the same string, so the
// identity is a pure function of the path, with no directory reads and no
// dependence on how the directory happens to be stored: "team/APP", "team/app"
// and an NFD "Cafe\u0301" all take the same lock, including before the directory
// exists. On a case-sensitive volume "App" and "app" are two directories that
// now serialize against each other, which costs a little parallelism and
// nothing else. The same fold compares journal owners (unresolvedFor).
//
// It runs for every lock key and every journal owner a request compares, so
// the ASCII path (every name Drydock generates) is just a lowercase: NFC leaves
// ASCII alone and Unicode's full case fold of ASCII is the lowercase. Other
// names borrow a pooled Caser, which isn't safe for concurrent use.
//
// cases.Fold swaps the case of Cherokee letters instead of folding them (U+13A0
// gives U+AB70 and U+AB70 gives U+13A0), so U+13A0 and U+AB70, one directory on an
// APFS or NTFS volume, would take two locks. Unicode folds Cherokee to the
// capital, so foldCherokee puts every Cherokee letter there.
func foldStackKey(path string) string {
	if isASCII(path) {
		return strings.ToLower(path)
	}
	c := foldCasers.Get().(*cases.Caser)
	defer foldCasers.Put(c)
	return norm.NFC.String(foldCherokee(c.String(norm.NFC.String(path))))
}

// foldCherokee maps each Cherokee letter in s to its capital form, the one
// Unicode's case folding table gives, and leaves every other byte alone,
// invalid UTF-8 included.
func foldCherokee(s string) string {
	if strings.IndexFunc(s, isCherokee) < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, w := utf8.DecodeRuneInString(s[i:])
		if isCherokee(r) {
			b.WriteRune(unicode.ToUpper(r))
		} else {
			b.WriteString(s[i : i+w])
		}
		i += w
	}
	return b.String()
}

func isCherokee(r rune) bool {
	return r >= 0x13A0 && unicode.Is(unicode.Cherokee, r)
}

var foldCasers = sync.Pool{New: func() any {
	c := cases.Fold()
	return &c
}}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// stackLockChain returns the lock keys for the stack at stackDirKey: every
// directory from the first one below STACKS_DIR down to the stack itself,
// root-first, so the stack is the last key. STACKS_DIR is not locked, since
// that would serialize every stack, and validateRequest refuses a stack that
// resolves to it. Taking the keys in this one order is what keeps a parent's
// and a child's requests from deadlocking. The keys stay physical paths, which
// pinStackDir opens; acquireStack folds them into lock identities.
func (cm *ComposeManager) stackLockChain(stackDirKey string) []string {
	chain := []string{stackDirKey}
	base, err := canonicalStackLockPath(cm.stacksDir)
	if err == nil && pathWithin(base, stackDirKey) {
		for dir := filepath.Dir(stackDirKey); dir != base && pathWithin(base, dir) && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			chain = append([]string{dir}, chain...)
		}
	}
	return chain
}

// lockStackChain locks the stack directory exclusively and each of its
// ancestors below STACKS_DIR shared, root-first, and returns one function that
// releases them all. A parent's request therefore excludes its descendants and
// theirs excludes it, while sibling stacks under one parent run together. A
// failure on any one (a canceled wait) releases the ones already held.
func (cm *ComposeManager) lockStackChain(ctx context.Context, stackDirKey string) (func(), error) {
	var unlocks []func()
	release := func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
	chain := cm.stackLockChain(stackDirKey)
	for i, key := range chain {
		lock := cm.lockStackShared
		if i == len(chain)-1 {
			lock = cm.lockStack
		}
		unlock, err := lock(ctx, key)
		if err != nil {
			release()
			return nil, err
		}
		unlocks = append(unlocks, unlock)
	}
	return release, nil
}

// effectiveStackDir returns the stack directory a request operates on: the
// explicit StackDir if set, else StackName (matching validateRequest,
// writeStackFiles, and buildCommand).
func effectiveStackDir(req ComposeRequest) string {
	return req.EffectiveStackDir()
}

// EffectiveStackDir returns the stack directory the request operates on: the
// explicit StackDir if set, else StackName.
func (r ComposeRequest) EffectiveStackDir() string {
	if r.StackDir != "" {
		return r.StackDir
	}
	return r.StackName
}

func (cm *ComposeManager) pinValidatedStack(stackDir, stackDirKey string) (*os.File, error) {
	projectDir, err := cm.resolveStackRoot(stackDir)
	if err != nil {
		return nil, err
	}
	stack, err := cm.pinStackDir(stackDirKey)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = refuse("the stack directory does not exist")
		}
		return nil, err
	}
	if err := pinnedDirIs(stack, projectDir); err != nil {
		_ = stack.Close()
		return nil, err
	}
	return stack, nil
}

// Execute dispatches a compose operation and returns the result.
func (cm *ComposeManager) Execute(ctx context.Context, req ComposeRequest) (*ComposeResponse, error) {
	if err := cm.checkExecTrust(); err != nil {
		return &ComposeResponse{Success: false, Error: err.Error()}, nil
	}
	if err := cm.checkSandbox(); err != nil {
		return &ComposeResponse{Success: false, Error: err.Error()}, nil
	}
	if err := validateComposeOperation(req.Operation); err != nil {
		return &ComposeResponse{Success: false, Error: err.Error()}, nil
	}
	// validateRequest returns the physical stack lock identity, including
	// existing symlink aliases. File operations retain their rooted paths.
	stackDirKey, err := cm.validateRequest(req)
	if err != nil {
		return &ComposeResponse{Success: false, Error: err.Error()}, nil
	}

	// Serialize the write-then-exec sequence below per stack directory:
	// without this, two concurrent "up" requests for the same directory can
	// interleave — request A writes its compose files, request B overwrites
	// them before A runs "docker compose", and A deploys B's configuration
	// while reporting success for A's request. This is keyed by the
	// canonical stack directory rather than StackName because file and
	// process operations below are keyed by directory: two requests with
	// different StackNames but the same StackDir must still serialize. Both
	// requests are already authenticated with full compose control over this
	// stack, so the lock is about correctness (deploying the config you
	// asked for) rather than access control.
	//
	// The directories above the stack, down from STACKS_DIR, are locked too,
	// root-first. Compose files in a parent stack can include or extend files in
	// a child stack's directory, so a parent's validation and a child's rewrite
	// must not interleave.
	//
	// A stack whose or whose neighbors' earlier update could not be rolled back
	// is refused here, after that rollback has been retried under its own locks.
	unlock, err := cm.lockStackAdmitted(ctx, stackDirKey)
	if errors.Is(err, errTxnUnresolved) {
		return &ComposeResponse{Success: false, Error: err.Error()}, nil
	}
	if err != nil {
		return &ComposeResponse{Success: false, Error: fmt.Sprintf("waiting for stack: %v", err)}, nil
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return &ComposeResponse{Success: false, Error: err.Error()}, nil
	}

	if err := cm.checkExecTrust(); err != nil {
		return &ComposeResponse{Success: false, Error: err.Error()}, nil
	}
	// A replacement while the request waited for the stack lock must pass
	// the same version check as the original executable.
	composeID, err := cm.verifyHostCompose()
	if err != nil {
		return &ComposeResponse{Success: false, Error: err.Error()}, nil
	}

	// The docker CLI this operation runs is settled here too: a docker replaced
	// since startup is re-resolved and, if it passes the trust check, re-pinned.
	// The identity decided here is the one every launch below must match.
	var dockerID *composeBinaryID
	if cm.trust.init && (cm.composeBin == "docker" || req.RegistryAuth != nil) {
		id, err := cm.refreshDocker()
		if err != nil {
			return &ComposeResponse{Success: false, Error: refuse("Compose is refused: " + err.Error()).Error()}, nil
		}
		dockerID = &id
	}

	// The request's file changes land first so the guard validates the stack as
	// it will run, and are undone if the guard refuses the result: a refused
	// update leaves the previous stack on disk.
	var txn stackTxn
	defer txn.rollback() // no-op once committed
	// An empty files object with no env vars writes nothing, so it takes no
	// part in the update. Uploads and the env file's removal are one plan, so
	// the whole request is checked, and every backup it needs is made, before
	// the first file changes.
	if len(req.Files) > 0 || len(req.EnvVars) > 0 || req.ClearEnvFile {
		if err := cm.updateStackTxn(req, &txn); err != nil {
			prefix := "writing stack files"
			if len(req.Files) == 0 && len(req.EnvVars) == 0 {
				prefix = "clearing env file"
			}
			return &ComposeResponse{Success: false, Error: fmt.Sprintf("%s: %v", prefix, err)}, nil
		}
	}

	// The environment is final before the guard runs, so the guard loads the
	// project with exactly what the subprocess will get, including the
	// DOCKER_CONFIG a registry login selects. Nothing here starts a process.
	env := cm.buildEnv()
	// SSH_AUTH_SOCK is decided here, before anything depends on whether the
	// sandbox is in use: under COMPOSE_SSH_AGENT=deny no mode lets a build reach
	// the agent's SSH agent, and the guard and Compose see the same environment.
	if !cm.allowSSHAgent {
		env = withoutSSHAgent(env)
	}
	var (
		login     *RegistryAuth
		configDir string
		spellings []string
	)
	if req.RegistryAuth != nil {
		// A request that supplies registry credentials logs in and runs
		// Compose against its own Docker config, removed on every exit, so it
		// can't replace or inherit another request's registry identity or
		// touch the operator's config.
		l := *req.RegistryAuth
		rawServer := l.Server
		l.Server = normalizeRegistryServer(rawServer)
		login = &l
		// Compose looks credentials up under the exact host an image names,
		// so other-case spellings of this host in the request's files get
		// the same pin and login as the lowercase name.
		texts := append([][]byte{[]byte(rawServer)}, cm.stackRegistryTexts(req)...)
		spellings = registryHostSpellings(login.Server, texts...)
		var cleanupConfig func()
		// The request's config lives under the verified scratch root (never
		// under STACKS_DIR or a path through it), in every sandbox mode.
		scratchRoot, err := verifiedScratchRoot(cm.stacksDir)
		if err != nil {
			return &ComposeResponse{Success: false, Error: fmt.Sprintf("registry login: %v", err)}, nil
		}
		configDir, cleanupConfig, err = newRegistryConfigDir(scratchRoot, cm.dockerConfigDir(), login.Server, spellings...)
		if err != nil {
			return &ComposeResponse{Success: false, Error: fmt.Sprintf("registry login: %v", err)}, nil
		}
		defer cleanupConfig()
		env = withoutRegistryAuthConfig(withDockerConfig(env, configDir), login.Server)
	}

	// The project name is worked out from the compose files the guard validates,
	// so nothing outside that list is read for it.
	nameFor := func(guard *composeGuard, files []string) (string, error) {
		declared, err := guard.declaresName(files)
		if err != nil {
			return "", err
		}
		return cm.projectNameGiven(ctx, effectiveStackDir(req), guard.real, declared)
	}

	// The stack directory is pinned first, before the guard loads anything, in
	// every sandbox mode: the descriptor names the directory that was validated.
	// The guard reads the project through it (the Compose sandbox's loader
	// inherits it, and the in-process guard opens it as /proc/self/fd/N where
	// the OS has that), and the launch refuses if the stack path reaches a
	// different directory.
	projectDir, err := cm.resolveStackRoot(effectiveStackDir(req))
	if err != nil {
		return &ComposeResponse{Success: false, Error: "the stack directory is not valid"}, nil
	}
	stack, err := cm.pinStackDir(stackDirKey)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = refuse("the stack directory does not exist")
		}
		return &ComposeResponse{Success: false, Error: err.Error()}, nil
	}
	defer func() { _ = stack.Close() }()
	if err := pinnedDirIs(stack, projectDir); err != nil {
		return &ComposeResponse{Success: false, Error: err.Error()}, nil
	}

	// Under the sandbox the operation's scratch dir exists before the guard, and
	// the environment the guard loads the project with is the one the child
	// runs with (TMPDIR, BUILDX_CONFIG and DOCKER_CONFIG in the scratch dir,
	// no SSH agent unless allowed), so an interpolation such as ${TMPDIR:-.}
	// resolves the same way in both. The registry login keeps env: it runs
	// unsandboxed against the request's own config dir.
	var op *composeOp
	childEnv := env
	if cm.sandbox.info.Active {
		op, err = newComposeOp(cm.stacksDir)
		if err != nil {
			return &ComposeResponse{Success: false, Error: err.Error()}, nil
		}
		defer op.Close()
		childEnv = op.env(env, cm.allowSSHAgent)
	}

	// Refuse stack file references outside the stack directory before any
	// Compose (or docker login) process starts. Every operation loads the
	// project, so every operation is checked, after the files are written.
	plan, err := guardInputs(cm, ctx, req, childEnv, stack, nameFor)
	if err != nil {
		var refused *composeInputError
		if !errors.As(err, &refused) {
			return &ComposeResponse{Success: false, Error: err.Error()}, nil
		}
		slog.Warn("compose input refused", "stack", applog.Sanitize(req.StackName), "operation", applog.Sanitize(req.Operation), "reason", applog.Sanitize(err.Error()))
		// A refused stack can still be torn down or inspected by its project
		// labels, which reads none of the files the guard refused. A request that
		// writes anything, and up or pull, stays refused, and so does a final
		// refusal, which isn't about those files.
		if !labelModeEligible(req) || refused.final || ctx.Err() != nil {
			return &ComposeResponse{Success: false, Error: err.Error()}, nil
		}
		cwd, cleanupCwd, cwdErr := cm.labelCwd(op)
		if cwdErr != nil {
			return &ComposeResponse{Success: false, Error: fmt.Sprintf("%s; label mode is not available: %v", err.Error(), cwdErr)}, nil
		}
		defer cleanupCwd()
		lp, lerr := cm.labelModePlan(ctx, req, refused, projectDir, cwd)
		if lerr != nil {
			return &ComposeResponse{Success: false, Error: fmt.Sprintf("%s; label mode is not available: %v", err.Error(), lerr)}, nil
		}
		slog.Warn("compose input guard bypassed: running by project label only", "stack", applog.Sanitize(req.StackName), "operation", applog.Sanitize(req.Operation), "project", applog.Sanitize(lp.projectName))
		plan = lp
	}
	// done marks a response as one label mode produced, which the audit record
	// says, once Compose has started. The note goes before the output of an
	// operation whose output is prose; ps prints JSON that a caller parses, so
	// it gets no extra line.
	var composeRan bool
	done := func(r *ComposeResponse) *ComposeResponse {
		if plan.labelMode && composeRan {
			r.LabelMode = true
			if req.Operation != "ps" {
				r.Output = plan.note + "\n" + r.Output
			}
		}
		return r
	}
	// The path still reaches the pinned directory once the guard is done, so a
	// stack swapped in and out while it ran is caught where the OS gives no
	// descriptor path to read through.
	if err := pinnedDirIs(stack, projectDir); err != nil {
		return &ComposeResponse{Success: false, Error: err.Error()}, nil
	}

	if login != nil {
		if err := cm.registryLoginAs(ctx, login, env, dockerID); err != nil {
			return &ComposeResponse{Success: false, Error: fmt.Sprintf("registry login: %v", err)}, nil
		}
		// Compose looks Hub credentials up under the image's literal domain,
		// so what the login saved is copied to the other Hub keys and to
		// every other spelling of the host.
		if login.Server == "docker.io" || len(spellings) > 0 {
			if err := copyRegistryLogin(configDir, login.Server, spellings); err != nil {
				return &ComposeResponse{Success: false, Error: fmt.Sprintf("registry login: %v", err)}, nil
			}
		}
	}

	cmd, err := cm.commandFor(ctx, req, plan)
	if err != nil {
		return &ComposeResponse{Success: false, Error: err.Error()}, nil
	}

	cmd.Env = plan.childEnv(childEnv)

	// stdout and stderr share one limiter so the combined capture is bounded,
	// not each stream up to the cap independently.
	limiter := newOutputLimiter(maxComposeOutputBytes)
	stdout := &boundedWriter{limiter: limiter}
	stderr := &boundedWriter{limiter: limiter}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	// The run returns only once the subprocess and its whole process group are
	// gone, so the per-stack lock stays held until then even when the request
	// is cancelled. launchErr is set from the start hook, which runCompose has
	// finished with by then.
	var launchErr error
	err = cm.runCompose(cmd, composeLaunch{
		op:           op,
		stack:        stack,
		projectDir:   plan.projectDir,
		dockerConfig: configDir,
		compose:      composeID,
		docker:       dockerID,
		ctx:          ctx,
		// The new files become the stack's revision once the process is known
		// to be running, and the backups go then. Until then the journal says
		// applying: the prepare (which runs ahead of the identity checks), an
		// identity check, the policy, the start or the launcher's own setup
		// failing, and a crash anywhere before the journal is promoted, leave
		// the previous files to be put back.
		beforeStart: txn.prepare,
		ran:         func() { composeRan = true },
		started: func() {
			if err := txn.launched(); err != nil {
				launchErr = err
			}
		},
	})
	cancelled := err != nil && ctx.Err() != nil

	output := stdout.buf.String()
	if req.Operation == "ps" && err == nil && launchErr == nil {
		// ps returns JSON lines. A warning or truncation marker would corrupt them.
		if limiter.isTruncated() {
			return done(&ComposeResponse{Error: "compose ps exceeded the combined output limit", Stderr: stderr.buf.String()}), nil
		}
		return done(&ComposeResponse{Success: true, Output: output, Stderr: stderr.buf.String()}), nil
	}
	if stderr.buf.Len() > 0 {
		if output != "" {
			output += "\n"
		}
		output += stderr.buf.String()
	}
	if limiter.isTruncated() {
		output += fmt.Sprintf("\n[output truncated: exceeded %d MB combined output limit]", maxComposeOutputBytes/(1024*1024))
	}

	if err != nil {
		return done(&ComposeResponse{
			Success: false,
			Output:  output,
			Error:   err.Error(),

			Cancelled: cancelled,
		}), nil
	}

	if launchErr != nil {
		// Compose ran on the new files but the update couldn't be recorded as
		// committed. The files stay and the stack is held until recovery has
		// read the journal.
		return done(&ComposeResponse{
			Success: false,
			Output:  output,
			Error:   fmt.Sprintf("the update started but could not be recorded as committed: %v", launchErr),
		}), nil
	}

	return done(&ComposeResponse{
		Success: true,
		Output:  output,
	}), nil
}

// maxNameBytes is NAME_MAX: the longest single path component the filesystem
// accepts. A longer one fails at write time with ENAMETOOLONG.
const maxNameBytes = 255

// checkNameMax rejects a path with a "/"-separated component over maxNameBytes.
func checkNameMax(p string) error {
	for _, part := range strings.Split(p, "/") {
		if len(part) > maxNameBytes {
			return fmt.Errorf("a path component is longer than %d bytes", maxNameBytes)
		}
	}
	return nil
}

// envDrydockKey is the folded key of the generated env file.
const envDrydockKey = ".env.drydock"

// validateRequest checks the request for invalid or dangerous inputs. On
// success it also returns the physical stack lock identity. File operations
// retain their original paths and the existing os.Root checks.
func (cm *ComposeManager) validateRequest(req ComposeRequest) (string, error) {
	if req.StackName == "" {
		return "", fmt.Errorf("stack name is required")
	}
	if req.Operation != "" {
		if err := validateComposeOperation(req.Operation); err != nil {
			return "", err
		}
	}

	if req.ClearEnvFile && len(req.EnvVars) > 0 {
		return "", fmt.Errorf("clearEnvFile and envVars are mutually exclusive")
	}
	if req.ClearEnvFile {
		for relPath := range req.Files {
			if filepath.Clean(relPath) == ".env.drydock" {
				return "", fmt.Errorf("clearEnvFile conflicts with files[%q]", relPath)
			}
		}
	}

	// Validate env var keys and values.
	for key, val := range req.EnvVars {
		if !envVarKeyPattern.MatchString(key) {
			return "", fmt.Errorf("invalid env var key: %q", key)
		}
		if envVarDenylist[key] {
			return "", fmt.Errorf("env var %q is not allowed", key)
		}
		if strings.ContainsAny(val, "\n\r\x00") {
			return "", fmt.Errorf("env var %q value contains invalid characters (newline, carriage return, or null)", key)
		}
	}

	// Validate service names (reject names starting with "-").
	for _, svc := range req.Services {
		if strings.HasPrefix(svc, "-") {
			return "", fmt.Errorf("invalid service name: %q", svc)
		}
	}

	// Validate registry auth server if present.
	if req.RegistryAuth != nil {
		if err := validateRegistryServer(req.RegistryAuth.Server); err != nil {
			return "", err
		}
	}

	// Validate stack path is within stacksDir, capturing its canonical form.
	stackDir := effectiveStackDir(req)
	physicalBase, err := canonicalStackLockPath(cm.stacksDir)
	if err != nil {
		return "", fmt.Errorf("resolving physical stacks directory: %w", err)
	}
	// Lengths are checked on the cleaned paths, which are what gets written: a
	// long component that ".." removes never reaches the filesystem.
	if err := checkNameMax(filepath.Clean(stackDir)); err != nil {
		return "", fmt.Errorf("invalid stack path %q: %w", stackDir, err)
	}
	if _, err := cm.resolveStackRoot(stackDir); err != nil {
		return "", fmt.Errorf("invalid stack path: %w", err)
	}
	// The stacks directory itself is not a stack: it is no one's ancestor lock,
	// so an operation on it would share no lock with the stacks below it.
	if filepath.Clean(stackDir) == "." {
		return "", errStackIsStacksDir
	}
	targets := make(map[string]string, len(req.Files)+1)
	cleaned := make([]string, 0, len(req.Files)+1)
	for relPath := range req.Files {
		// An empty or "." key names the stack directory itself, never a file.
		if relPath == "" || filepath.Clean(relPath) == "." {
			return "", fmt.Errorf("invalid stack file path %q: names the stack directory, not a file", relPath)
		}
		// Key the target by where it lands inside the stack, not by how it is
		// spelled: "../app/a.txt" in stack "app" is "a.txt", and the writer
		// keys its own duplicate and conflict checks by the same location.
		clean, err := cm.stackFileRel(stackDir, relPath)
		if err != nil {
			return "", fmt.Errorf("invalid stack file path %q: %w", relPath, err)
		}
		// Lengths are checked on the cleaned path, which is what gets written.
		if err := checkNameMax(clean); err != nil {
			return "", fmt.Errorf("invalid stack file path %q: %w", relPath, err)
		}
		// Compare by the stack lock's fold, not the exact spelling: on a
		// case- or normalization-insensitive volume (APFS, NTFS) "a.txt" and
		// "A.txt" are one file and the later write would replace the earlier.
		// The writer still keeps the caller's spelling.
		folded := foldStackKey(clean)
		if name, bad := reservedTxnSegment(folded); bad {
			return "", fmt.Errorf("invalid stack file path %q: %q is reserved for the agent's own temp files and asides", relPath, name)
		}
		if req.ClearEnvFile && folded == envDrydockKey {
			return "", fmt.Errorf("clearEnvFile conflicts with files[%q]", relPath)
		}
		if other, dup := targets[folded]; dup {
			return "", fmt.Errorf("invalid stack file path: %q and %q resolve to the same file", other, relPath)
		}
		targets[folded] = relPath
		cleaned = append(cleaned, folded)
	}
	if len(req.EnvVars) > 0 {
		if other, dup := targets[envDrydockKey]; dup {
			return "", fmt.Errorf("invalid stack file path: %q and the envVars file resolve to the same file", other)
		}
		targets[envDrydockKey] = ".env.drydock"
		cleaned = append(cleaned, envDrydockKey)
	}
	if req.ClearEnvFile {
		// The removal's target is a file too. envVars and clearEnvFile can't both
		// be set, and a key that is this file was refused above.
		targets[envDrydockKey] = ".env.drydock"
		cleaned = append(cleaned, envDrydockKey)
	}
	if err := checkStackPathConflicts(targets, cleaned); err != nil {
		return "", fmt.Errorf("invalid stack file path: %w", err)
	}

	root, err := os.OpenRoot(physicalBase)
	if os.IsNotExist(err) {
		// A missing configured root cannot contain request-controlled aliases.
		return filepath.Join(physicalBase, filepath.Clean(stackDir)), nil
	}
	if err != nil {
		return "", fmt.Errorf("resolving physical stacks directory: directory is not accessible")
	}
	defer func() { _ = root.Close() }()
	lockKey, err := rootedStackLockPath(root, physicalBase, filepath.Clean(stackDir))
	if err != nil {
		return "", fmt.Errorf("stack path is not accessible within stacks directory")
	}
	// A symlink inside the stacks directory can point back at it.
	if lockKey == physicalBase {
		return "", errStackIsStacksDir
	}
	// So can a bind mount of it, which resolves to another path. The directory
	// is the same one, so compare identity, not spelling.
	if sameDirectoryAsRoot(root, physicalBase, filepath.Clean(stackDir)) {
		return "", errStackIsStacksDir
	}
	return lockKey, nil
}

// reservedTxnPrefix starts every name the stack transaction creates beside a
// stack file: the asides (displacedPrefix, ".portwing-displaced-<op>-<n>") and
// the staging and restore temp files (tempName, ".portwing-<12 hex>" and
// ".portwing-r<12 hex>"). None is derived from the target's name, so the whole
// namespace is the agent's. A caller key with a segment in it, as a file or as
// a directory the transaction would have to create beside a temp name, could
// land on one of them.
const reservedTxnPrefix = ".portwing-"

// reservedTxnSegment reports the first segment of folded, a key already run
// through foldStackKey, that starts in the reserved namespace. Folding means a
// case-insensitive volume's spelling of the name is caught too.
func reservedTxnSegment(folded string) (string, bool) {
	for seg := range strings.SplitSeq(filepath.ToSlash(folded), "/") {
		if strings.HasPrefix(seg, reservedTxnPrefix) {
			return seg, true
		}
	}
	return "", false
}

// sameDirectoryAsRoot reports whether relative, looked up inside root, is the
// directory at base itself, however it is spelled or reached.
func sameDirectoryAsRoot(root *os.Root, base, relative string) bool {
	target, err := root.Stat(relative)
	if err != nil {
		return false
	}
	rootInfo, err := os.Stat(base)
	return err == nil && os.SameFile(target, rootInfo)
}

var errStackIsStacksDir = fmt.Errorf("invalid stack path: the stack directory is the stacks directory itself")

func rootedStackLockPath(root *os.Root, base, relative string) (string, error) {
	current, suffix := relative, ""
	for current != "." {
		if _, err := root.Lstat(current); err == nil {
			if _, err := root.Stat(current); err != nil {
				return "", err
			}
			// The rooted lookup has bounded every link before canonicalization.
			resolved, err := filepath.EvalSymlinks(filepath.Join(base, current))
			return filepath.Join(resolved, suffix), err
		} else if !os.IsNotExist(err) {
			return "", err
		}
		suffix = filepath.Join(filepath.Base(current), suffix)
		current = filepath.Dir(current)
	}
	return filepath.Join(base, suffix), nil
}

// canonicalStackLockPath resolves a trusted configured root to an absolute
// identity. Missing suffixes are retained for first deployment. Request paths
// use rootedStackLockPath instead.
func canonicalStackLockPath(path string) (string, error) {
	current, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	suffix := ""
	for current != filepath.Dir(current) {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			return filepath.Join(resolved, suffix), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		// An existing node that cannot resolve is a dangling alias, not a
		// missing directory suffix that can be appended unchanged.
		if _, statErr := os.Lstat(current); statErr == nil {
			return "", err
		}
		parent := filepath.Dir(current)
		suffix = filepath.Join(filepath.Base(current), suffix)
		current = parent
	}
	resolved, err := filepath.EvalSymlinks(current)
	return filepath.Join(resolved, suffix), err
}

func validateComposeOperation(operation string) error {
	switch operation {
	case "up", "down", "pull", "ps", "logs", "restart", "stop", "start":
		return nil
	default:
		return fmt.Errorf("unsupported compose operation: %q", operation)
	}
}

func validateRegistryServer(server string) error {
	if server == "" {
		return fmt.Errorf("registryAuth.server is required and must be an https URI or bare registry host")
	}
	if strings.HasPrefix(server, "-") {
		return fmt.Errorf("registryAuth.server must not start with '-'")
	}

	effectiveURI := server
	if !strings.Contains(server, "://") {
		effectiveURI = "https://" + server
	}
	u, err := url.ParseRequestURI(effectiveURI)
	if err != nil {
		return fmt.Errorf("registryAuth.server is not valid: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("registryAuth.server must use https scheme, got %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("registryAuth.server must include a host")
	}
	if u.User != nil {
		return fmt.Errorf("registryAuth.server must not include user info")
	}
	if u.Path != "" || u.RawPath != "" {
		return fmt.Errorf("registryAuth.server must not include a path")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return fmt.Errorf("registryAuth.server must not include a query")
	}
	if u.Fragment != "" {
		return fmt.Errorf("registryAuth.server must not include a fragment")
	}
	if strings.HasSuffix(u.Host, ":") {
		return fmt.Errorf("registryAuth.server has an invalid port")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("registryAuth.server has an invalid port")
		}
	}
	// A host of nothing but non-ASCII white space parses, then normalizes away,
	// and docker login would be given an empty server.
	if normalizeRegistryServer(server) == "" {
		return fmt.Errorf("registryAuth.server must include a host")
	}
	return nil
}

// stackWrite is one fully validated file ready to land in the stack directory.
type stackWrite struct {
	rel  string
	data []byte
	mode os.FileMode
}

// quoteEnvValue renders value as a .env.drydock right-hand side that Compose's
// dotenv parser reads back byte for byte.
//
// Single quotes are the literal form: no interpolation, no escapes, no inline
// comment, whitespace kept. They cannot carry a ' or a trailing backslash (the
// parser reads \' as an escaped quote, so an odd run of backslashes before a
// quote has no single-quoted spelling). Values with either use the
// double-quoted form with \, \" and \$ escaped, which round-trips every byte
// that matters and doesn't depend on \' support in the Compose build.
// A newline, carriage return or NUL has no spelling that every Compose
// version agrees on, so those are rejected by name.
func quoteEnvValue(key, value string) (string, error) {
	if strings.ContainsAny(value, "\n\r\x00") {
		return "", fmt.Errorf("env var %q value contains invalid characters (newline, carriage return, or null)", key)
	}
	if !strings.ContainsAny(value, "'\\") {
		return "'" + value + "'", nil
	}
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`).Replace(value)
	return `"` + escaped + `"`, nil
}

// renderEnvFile returns the .env.drydock contents for envVars in key order.
func renderEnvFile(envVars map[string]string) ([]byte, error) {
	keys := make([]string, 0, len(envVars))
	for key := range envVars {
		if !envVarKeyPattern.MatchString(key) {
			return nil, fmt.Errorf("invalid env var key: %q", key)
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var buf bytes.Buffer
	for _, key := range keys {
		quoted, err := quoteEnvValue(key, envVars[key])
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&buf, "%s=%s\n", key, quoted)
	}
	return buf.Bytes(), nil
}

// prepareStackWrites resolves, decodes and renders everything a request will
// write, without touching the disk. Any bad path, base64 body or env var fails
// here, before the first file lands.
func (cm *ComposeManager) prepareStackWrites(req ComposeRequest) ([]stackWrite, error) {
	stackDir := req.StackDir
	if stackDir == "" {
		stackDir = req.StackName
	}

	relPaths := make([]string, 0, len(req.Files))
	for relPath := range req.Files {
		relPaths = append(relPaths, relPath)
	}
	sort.Strings(relPaths)

	writes := make([]stackWrite, 0, len(relPaths)+1)
	seen := make(map[string]string, len(relPaths)+1)
	add := func(name, rel string, data []byte, mode os.FileMode) error {
		if other, dup := seen[rel]; dup {
			return fmt.Errorf("%q and %q resolve to the same file", other, name)
		}
		seen[rel] = name
		writes = append(writes, stackWrite{rel: rel, data: data, mode: mode})
		return nil
	}

	for _, relPath := range relPaths {
		content := req.Files[relPath]
		if _, err := cm.stackFileRel(stackDir, relPath); err != nil {
			return nil, fmt.Errorf("resolving path %q: %w", relPath, err)
		}
		rootedPath, err := cm.rootedPath(stackDir, relPath)
		if err != nil {
			return nil, fmt.Errorf("resolving path %q: %w", relPath, err)
		}
		data := []byte(content)
		if strings.HasPrefix(content, "base64:") {
			decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(content, "base64:"))
			if err != nil {
				return nil, fmt.Errorf("decoding base64 for %q: %w", relPath, err)
			}
			data = decoded
		}
		mode := stackFileDefaultMode
		if m, ok := req.FileModes[relPath]; ok {
			mode = maskStackFileMode(uint32(m))
		}
		if err := add(relPath, rootedPath, data, mode); err != nil {
			return nil, err
		}
	}

	if len(req.EnvVars) > 0 {
		envPath, err := cm.rootedPath(stackDir, ".env.drydock")
		if err != nil {
			return nil, fmt.Errorf("resolving .env.drydock path: %w", err)
		}
		data, err := renderEnvFile(req.EnvVars)
		if err != nil {
			return nil, err
		}
		if err := add(".env.drydock", envPath, data, stackFileDefaultMode); err != nil {
			return nil, err
		}
	}

	rels := make([]string, 0, len(writes))
	for _, w := range writes {
		rels = append(rels, w.rel)
	}
	// The env file the request clears is a file target as well, whether or not
	// it exists yet to be removed: an upload that needs it to be a directory
	// can't be part of the same request.
	if req.ClearEnvFile {
		envPath, err := cm.rootedPath(stackDir, ".env.drydock")
		if err != nil {
			return nil, fmt.Errorf("resolving .env.drydock path: %w", err)
		}
		if _, dup := seen[envPath]; !dup {
			seen[envPath] = "clearEnvFile"
		}
	}
	if err := checkStackPathConflicts(seen, rels); err != nil {
		return nil, err
	}
	return writes, nil
}

// checkStackPathConflicts rejects a target that is also a parent directory of
// another target: it can't be both a file and a directory. Staging the child
// would create the directory and the rename of the file would fail only after
// earlier files had landed. names maps each cleaned target path to the request
// name that produced it; rels lists the targets to check.
func checkStackPathConflicts(names map[string]string, rels []string) error {
	for _, rel := range rels {
		for dir := filepath.Dir(rel); dir != "." && dir != string(filepath.Separator); dir = filepath.Dir(dir) {
			if other, conflict := names[dir]; conflict {
				return fmt.Errorf("%q is a file but %q needs it to be a directory", other, names[rel])
			}
		}
	}
	return nil
}

// writeStackFiles writes the files from the request into the stack directory.
// File contents prefixed with "base64:" are decoded before writing.
//
// It validates and decodes everything first, then stages every file as a temp
// file beside its target and renames them into place, so a bad request changes
// nothing and a failed write doesn't leave a half-updated stack behind.
func (cm *ComposeManager) writeStackFiles(req ComposeRequest) error {
	var txn stackTxn
	if err := cm.writeStackFilesTxn(req, &txn); err != nil {
		txn.rollback()
		return err
	}
	if err := txn.commit(); err != nil {
		txn.rollback()
		return err
	}
	return nil
}

// writeStackFilesTxn is writeStackFiles with the replaced files recorded in
// txn, so the caller can still undo the whole update with txn.rollback. On an
// error it may leave journaled temp files and applied changes in txn, which
// the caller's rollback removes.
func (cm *ComposeManager) writeStackFilesTxn(req ComposeRequest, txn *stackTxn) error {
	return cm.applyStackTxn(req, txn, true, false)
}

// updateStackTxn applies everything a request changes in its stack, the
// uploaded files and the removal of the env file, as one plan.
func (cm *ComposeManager) updateStackTxn(req ComposeRequest, txn *stackTxn) error {
	return cm.applyStackTxn(req, txn, len(req.Files) > 0 || len(req.EnvVars) > 0, req.ClearEnvFile)
}

// applyStackTxn journals and applies the request's uploads when upload is set,
// and the removal of its .env.drydock when clearEnv is, in one plan: the whole
// plan is checked against the limits and every backup it needs is made before
// the first file is staged, so a request that is too large for one transaction
// changes nothing.
func (cm *ComposeManager) applyStackTxn(req ComposeRequest, txn *stackTxn, upload, clearEnv bool) error {
	var writes []stackWrite
	if upload {
		var err error
		if writes, err = cm.prepareStackWrites(req); err != nil {
			return err
		}
		if err := mkdirAllDurable(cm.stacksDir, 0o750); err != nil {
			return fmt.Errorf("creating stacks directory: %w", err)
		}
	} else if _, err := cm.rootedPath(effectiveStackDir(req), ".env.drydock"); err != nil {
		return err
	}
	root, err := txn.open(cm)
	if err != nil {
		if !upload && os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("opening stacks directory: %w", err)
	}

	for _, w := range writes {
		if err := checkRootedTarget(root, w.rel); err != nil {
			return fmt.Errorf("writing %q: %w", w.rel, err)
		}
	}
	if upload {
		lexical, err := cm.rootedPath(effectiveStackDir(req), ".")
		if err != nil {
			return fmt.Errorf("resolving stack directory: %w", err)
		}
		if err := txn.setOwn(effectiveStackDir(req)); err != nil {
			return fmt.Errorf("resolving stack directory: %w", err)
		}
		if lexical != txn.own {
			return fmt.Errorf("resolving stack directory: %q is an alias for %q", lexical, txn.own)
		}
	} else if err := txn.setOwn(effectiveStackDir(req)); err != nil {
		return err
	}

	files := make([]txnFile, len(writes), len(writes)+1)
	for i, w := range writes {
		rel, err := filepath.Rel(txn.own, w.rel)
		if err != nil {
			return fmt.Errorf("writing %q: %w", w.rel, err)
		}
		files[i] = txnFile{rel: rel, staged: true, data: w.data, mode: w.mode}
	}
	if clearEnv {
		// A stack reached through an alias is rolled back where its files are.
		info, err := root.Lstat(filepath.Join(txn.own, ".env.drydock"))
		switch {
		case err == nil && info.IsDir():
			return fmt.Errorf("%q is a directory, not a file", ".env.drydock")
		case err == nil:
			files = append(files, txnFile{rel: ".env.drydock"})
		case !os.IsNotExist(err):
			return err
		}
	}
	if len(files) == 0 {
		return nil
	}
	first, err := txn.begin(files)
	if err != nil {
		return fmt.Errorf("preparing the update: %w", err)
	}
	for i, w := range writes {
		if err := txn.stageFile(txn.changes[first+i], w.data, w.mode); err != nil {
			return fmt.Errorf("writing %q: %w", w.rel, err)
		}
	}
	for i, w := range writes {
		if err := txn.replace(txn.changes[first+i]); err != nil {
			return fmt.Errorf("writing %q: %w", w.rel, err)
		}
	}
	if len(txn.changes) > first+len(writes) {
		if err := txn.unlink(txn.changes[first+len(writes)]); err != nil {
			return err
		}
	}
	return nil
}

// checkRootedTarget is the read-only pre-flight for a write: it
// rejects a symlinked directory component, a non-directory component, or a
// symlink or non-regular file at the target, without creating anything.
func checkRootedTarget(root *os.Root, name string) error {
	current := ""
	parts := strings.Split(filepath.Clean(name), string(filepath.Separator))
	for i, component := range parts {
		current = filepath.Join(current, component)
		info, err := root.Lstat(current)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("checking %q: %w", current, err)
		}
		last := i == len(parts)-1
		// Plain ifs, not a switch: Go's coverage profile has no block for a
		// case expression, so the mutation tool reads those as uncovered.
		isSymlink := info.Mode()&os.ModeSymlink != 0
		if isSymlink && last {
			return fmt.Errorf("refusing symlink file %q", current)
		}
		if isSymlink {
			return fmt.Errorf("refusing symlink directory %q", current)
		}
		if last && !info.Mode().IsRegular() {
			return fmt.Errorf("refusing non-regular file %q", current)
		}
		if !last && !info.IsDir() {
			return fmt.Errorf("path component %q is not a directory", current)
		}
	}
	return nil
}

// stagingSuffixBytes is how many random bytes stagingSuffix encodes.
const stagingSuffixBytes = 6

// Tests can force name collisions and descriptor or write failures during staging.
var (
	stagingSuffix = func() string {
		var suffix [stagingSuffixBytes]byte
		_, _ = rand.Read(suffix[:]) // never returns an error (crypto/rand docs)
		return hex.EncodeToString(suffix[:])
	}
	dupStaged   = dupFile
	writeStaged = writeAndClose
)

// stageRootedFile writes data to a fresh temp file with the given mode next to
// name and returns the temp file's rooted path. The caller renames it into
// place.
func stageRootedFile(root *os.Root, name string, data []byte, mode os.FileMode) (string, error) {
	if err := mkdirRootedNoSymlinks(root, filepath.Dir(name)); err != nil {
		return "", err
	}
	for range 8 {
		tmp := filepath.Join(filepath.Dir(name), "."+filepath.Base(name)+".portwing-"+stagingSuffix())
		_, err := stageNamedFile(root, tmp, data, mode)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		return tmp, nil
	}
	return "", fmt.Errorf("could not create a unique temp file for %q", name)
}

// stageNamedFile creates the temp file tmp, which must not exist, with the
// given mode and content, and returns the permission bits the filesystem gave
// it. They are read from a second descriptor on the file after the write and
// the chmod, so a filesystem that ignores the chmod (CIFS, FUSE) is seen as it
// is. A file it fails to write is removed again.
func stageNamedFile(root *os.Root, tmp string, data []byte, mode os.FileMode) (os.FileMode, error) {
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	probe, err := dupStaged(f)
	if err != nil {
		_ = f.Close()
		_ = root.Remove(tmp)
		return 0, err
	}
	defer func() { _ = probe.Close() }()
	if err := writeStaged(f, data, mode); err != nil {
		_ = root.Remove(tmp)
		return 0, err
	}
	info, err := txnFstat(probe)
	if err != nil {
		_ = root.Remove(tmp)
		return 0, err
	}
	return info.Mode().Perm(), nil
}

func writeAndClose(f *os.File, data []byte, mode os.FileMode) error {
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return fmt.Errorf("setting permissions: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	// The staged bytes have to be on disk before the rename that publishes
	// them, or a crash can leave the new name on empty or partial content.
	if err := txnFsync(f); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func (cm *ComposeManager) rootedPath(stackDir, path string) (string, error) {
	rel, _, err := cm.rootedPathAndRoot(stackDir, path)
	return rel, err
}

// rootedPathAndRoot is rootedPath plus the absolute stacks directory it
// resolved against, so a caller that needs both doesn't resolve it twice.
func (cm *ComposeManager) rootedPathAndRoot(stackDir, path string) (rel, absRoot string, err error) {
	absRoot, err = filepath.Abs(cm.stacksDir)
	if err != nil {
		return "", "", fmt.Errorf("resolving stacks directory: %w", err)
	}
	absPath, err := cm.resolvePath(stackDir, path)
	if err != nil {
		return "", "", err
	}
	// Both paths are absolute, so Rel only fails across Windows volumes,
	// which is also "not below the stacks directory".
	rel, err = filepath.Rel(absRoot, absPath)
	if err != nil || rel == "." || !pathWithin(".", rel) {
		return "", "", fmt.Errorf("path %q is not a file below stacks directory", path)
	}
	return rel, absRoot, nil
}

func mkdirRootedNoSymlinks(root *os.Root, dir string) error {
	_, err := mkdirRootedTracked(root, dir)
	return err
}

// mkdirRootedTracked is mkdirRootedNoSymlinks that also returns the
// directories its own mkdir calls made, shallowest first, including those made
// before an error. A directory that was already there, or that a sibling stack
// made first, isn't in the list.
func mkdirRootedTracked(root *os.Root, dir string) (created []string, err error) {
	if dir == "." || dir == "" {
		return nil, nil
	}
	current := ""
	for _, component := range strings.Split(filepath.Clean(dir), string(filepath.Separator)) {
		if component == "" || component == "." {
			continue
		}
		current = filepath.Join(current, component)
		info, err := root.Lstat(current)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return created, fmt.Errorf("refusing symlink directory %q", current)
			}
			if !info.IsDir() {
				return created, fmt.Errorf("path component %q is not a directory", current)
			}
			continue
		}
		if !os.IsNotExist(err) {
			return created, fmt.Errorf("checking directory %q: %w", current, err)
		}
		if err := root.Mkdir(current, 0o750); err != nil {
			// A sibling stack deploying into the same parent can create it
			// first. That's fine when what's there is a real directory.
			if os.IsExist(err) {
				if info, statErr := root.Lstat(current); statErr == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
					continue
				}
			}
			return created, fmt.Errorf("creating directory %q: %w", current, err)
		}
		created = append(created, current)
	}
	return created, nil
}

// removeEnvFile deletes the stack's .env.drydock through os.Root. A missing
// file (or stacks directory) is not an error.
func (cm *ComposeManager) removeEnvFile(req ComposeRequest) error {
	var txn stackTxn
	if err := cm.removeEnvFileTxn(req, &txn); err != nil {
		txn.rollback()
		return err
	}
	if err := txn.commit(); err != nil {
		txn.rollback()
		return err
	}
	return nil
}

// removeEnvFileTxn is removeEnvFile with the removal recorded in txn, so the
// caller can put the file back with txn.rollback.
func (cm *ComposeManager) removeEnvFileTxn(req ComposeRequest, txn *stackTxn) error {
	return cm.applyStackTxn(req, txn, false, true)
}

// statRootedEnvFile reports the absolute path of the stack's .env.drydock file
// when it exists as a regular file beneath STACKS_DIR. The lookup is performed
// through os.Root so path resolution stays contained even if a component is
// swapped for a symlink between resolution and use. An empty path and a nil
// error mean the stack simply has no env file.
func (cm *ComposeManager) statRootedEnvFile(stackDir string) (string, error) {
	rootedEnv, absRoot, err := cm.rootedPathAndRoot(stackDir, ".env.drydock")
	if err != nil {
		return "", err
	}

	root, err := os.OpenRoot(cm.stacksDir)
	if err != nil {
		return "", fmt.Errorf("opening stacks directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	info, err := root.Stat(rootedEnv)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("checking env file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", nil
	}

	return filepath.Join(absRoot, rootedEnv), nil
}

// buildCommand constructs the exec.Cmd for the requested compose operation,
// working out the project name itself and leaving Compose to find its own
// files. Execute runs commandFor with the plan the compose input guard
// validated instead.
func (cm *ComposeManager) buildCommand(ctx context.Context, req ComposeRequest) (*exec.Cmd, error) {
	if err := validateComposeOperation(req.Operation); err != nil {
		return nil, err
	}

	stackDir := effectiveStackDir(req)
	projectDir, err := cm.resolvePath(stackDir, ".")
	if err != nil {
		return nil, fmt.Errorf("resolving project dir: %w", err)
	}

	// Project name. Compose would otherwise derive it from the directory
	// basename, so customer-a/v2 and customer-b/v2 would both become "v2" and
	// "up --remove-orphans" on one would remove the other's containers. An
	// empty name means the compose file sets its own, which -p would override.
	projectName, err := cm.projectNameFor(ctx, stackDir, projectDir)
	if err != nil {
		return nil, err
	}
	return cm.commandFor(ctx, req, &composePlan{projectDir: projectDir, projectName: projectName})
}

// commandFor builds the compose invocation for plan. A plan from the guard
// (explicit) names the compose files and env files Compose must use, so it
// can't discover or select others. Any other plan leaves file discovery to
// Compose and passes the stack's .env.drydock when it exists.
func (cm *ComposeManager) commandFor(ctx context.Context, req ComposeRequest, plan *composePlan) (*exec.Cmd, error) {
	if err := validateComposeOperation(req.Operation); err != nil {
		return nil, err
	}

	stackDir := effectiveStackDir(req)
	projectDir := plan.projectDir

	// Label mode names no file, project directory or env file: Compose works from
	// the project's labels. Only the operations that act on existing containers
	// get that, whatever the plan says.
	if plan.labelMode && (!labelModeOps[req.Operation] || plan.projectName == "") {
		return nil, fmt.Errorf("compose operation %q can't run by project label", req.Operation)
	}
	if plan.labelMode && req.RemoveVolumes {
		return nil, errors.New("label mode never removes volumes")
	}

	var args []string

	if cm.isV2 {
		args = append(args, "compose")
	}

	if plan.projectName != "" {
		args = append(args, "-p", plan.projectName)
	}

	if !plan.labelMode {
		for _, f := range plan.files {
			args = append(args, "-f", f)
		}

		// Project directory.
		args = append(args, "--project-directory", projectDir)

		if plan.explicit {
			for _, f := range plan.envFiles {
				args = append(args, "--env-file", f)
			}
		} else if envFile, err := cm.statRootedEnvFile(stackDir); !req.ClearEnvFile && err == nil && envFile != "" {
			// Env file if it exists. The existence check goes through os.Root so a
			// swapped symlink cannot make it stat a file outside STACKS_DIR.
			// clearEnvFile skips it for this run.
			args = append(args, "--env-file", envFile)
		}
	}

	switch req.Operation {
	case "up":
		args = append(args, "up", "-d", "--remove-orphans")
		if req.Build {
			args = append(args, "--build")
		}
		if req.ForceRecreate {
			args = append(args, "--force-recreate")
		}
		if req.NoDeps {
			args = append(args, "--no-deps")
		}
		args = append(args, req.Services...)

	case "down":
		args = append(args, "down", "--remove-orphans")
		if req.RemoveVolumes {
			args = append(args, "--volumes")
		}

	case "pull":
		args = append(args, "pull")
		args = append(args, req.Services...)

	case "ps":
		args = append(args, "ps", "--format", "json")

	case "logs":
		args = append(args, "logs")
		// --tail is always passed (never omitted) so an unset or unbounded
		// request can't dump a container's entire log history through the
		// bounded-but-still-finite output capture above.
		args = append(args, "--tail", fmt.Sprintf("%d", composeLogsTail(req.Tail)))
		args = append(args, req.Services...)

	case "restart":
		args = append(args, "restart")
		args = append(args, req.Services...)

	case "stop":
		args = append(args, "stop")
		args = append(args, req.Services...)

	case "start":
		args = append(args, "start")
		args = append(args, req.Services...)

	default:
		return nil, fmt.Errorf("unsupported compose operation: %q", req.Operation)
	}

	// #nosec G204 -- compose binary is detected locally and args are built from validated request fields without shell expansion.
	cmd := exec.CommandContext(ctx, cm.composeBin, args...)
	cmd.Dir = projectDir
	if plan.labelMode {
		cmd.Dir = plan.cwd
	}
	// Execute runs it through runInProcessGroup: a dropped tunnel or client
	// must not SIGKILL a half-finished deploy, so the whole process group gets
	// SIGTERM and is only killed after composeStopGrace.
	return cmd, nil
}

// registryLogin performs a docker login using --password-stdin, in env. It runs
// the docker file pinned at startup, checked right before the launch.
func (cm *ComposeManager) registryLogin(ctx context.Context, auth *RegistryAuth, env []string) error {
	return cm.registryLoginAs(ctx, auth, env, nil)
}

// registryLoginAs is registryLogin for an operation that settled which docker
// file to trust (want): the login runs that file or refuses. With none the
// docker pin is refreshed first.
func (cm *ComposeManager) registryLoginAs(ctx context.Context, auth *RegistryAuth, env []string, want *composeBinaryID) error {
	var docker string
	if want != nil {
		if err := verifyDockerID(*want); err != nil {
			return err
		}
		docker = want.path
	} else {
		var err error
		if docker, _, err = cm.dockerLaunchPath(); err != nil {
			return err
		}
	}
	if docker == "" {
		docker = "docker"
	}
	// #nosec G204 -- arguments are passed directly to docker without a shell; password is sent on stdin.
	cmd := exec.CommandContext(ctx, docker, "login", "--username", auth.Username, "--password-stdin", "--", auth.Server)
	cmd.Stdin = strings.NewReader(auth.Password)
	cmd.Env = env

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker login: %s: %w", stderr.String(), err)
	}
	return nil
}

// resolvePath resolves a relative path within a single stack directory.
func (cm *ComposeManager) resolvePath(stackDir, path string) (string, error) {
	base, err := cm.resolveStackRoot(stackDir)
	if err != nil {
		return "", err
	}

	if filepath.IsAbs(path) {
		return "", fmt.Errorf("path %q must be relative", path)
	}
	cleanPath := filepath.Clean(path)
	// base is already absolute and Join cleans, so this is absolute too.
	full := filepath.Join(base, cleanPath)
	if !pathWithin(base, full) {
		return "", fmt.Errorf("path %q escapes stack directory", path)
	}
	return full, nil
}

// stackFileRel resolves path to a file inside the stack and returns it relative
// to the stack directory. A path that climbs out and back in ("../app/a.txt")
// resolves to the same file as its plain spelling, and one that lands on the
// stack directory itself ("../app") names no file at all, however it is spelled.
func (cm *ComposeManager) stackFileRel(stackDir, path string) (string, error) {
	base, err := cm.resolveStackRoot(stackDir)
	if err != nil {
		return "", err
	}
	full, err := cm.resolvePath(stackDir, path)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(base, full)
	if err != nil || rel == "." {
		return "", fmt.Errorf("path %q names the stack directory, not a file", path)
	}
	return rel, nil
}

func (cm *ComposeManager) resolveStackRoot(stackDir string) (string, error) {
	base, rel, err := cm.resolveStackRootRelative(stackDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, rel), nil
}

// resolveStackRootRelative returns the absolute stacks directory and the
// validated path below it so callers can use either a pathname or an open root.
func (cm *ComposeManager) resolveStackRootRelative(stackDir string) (string, string, error) {
	if filepath.IsAbs(stackDir) {
		return "", "", fmt.Errorf("stack path %q must be relative", stackDir)
	}
	base, err := filepath.Abs(cm.stacksDir)
	if err != nil {
		return "", "", fmt.Errorf("resolving stacks dir: %w", err)
	}
	rel, err := localComposePath(filepath.Join(base, filepath.Clean(stackDir)), base)
	if err != nil {
		return "", "", fmt.Errorf("stack path %q escapes stacks directory", stackDir)
	}
	return base, rel, nil
}

func pathWithin(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." && !filepath.IsAbs(rel))
}

// agentCredentialEnv names the variables the agent reads its own credentials
// from. They are stripped from the Compose and docker login child environment
// so a stack that interpolates ${TOKEN} (or passes a bare TOKEN through) can't
// pick up the agent's bearer secret. It must track the names read in
// internal/config/config.go Load and internal/config/enroll.go. The *_FILE
// entries are paths, not secrets, but stay aligned with the config names.
var agentCredentialEnv = map[string]bool{
	"TOKEN":                      true,
	"DD_AGENT_SECRET":            true,
	"TOKEN_HASH":                 true,
	"ENROLLMENT_TOKEN":           true,
	"ENROLL_CODE":                true,
	"TOKEN_FILE":                 true,
	"DD_AGENT_SECRET_FILE":       true,
	"TOKEN_HASH_FILE":            true,
	"ENROLLMENT_TOKEN_FILE":      true,
	"ENROLL_CODE_FILE":           true,
	"PORTWING_METRICS_AUTH_FILE": true,
}

// buildEnv constructs the subprocess environment: the process environment
// minus the agent's own credential variables, plus DOCKER_API_VERSION and
// DOCKER_HOST so compose commands target the correct daemon. Everything else
// (PATH, HOME, DOCKER_CONFIG, COMPOSE_*) passes through.
func (cm *ComposeManager) buildEnv() []string {
	parent := os.Environ()
	env := make([]string, 0, len(parent)+2)
	for _, entry := range parent {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || agentCredentialEnv[key] {
			continue
		}
		env = append(env, entry)
	}

	env = append(env, "DOCKER_API_VERSION="+strings.TrimPrefix(cm.apiVersion, "v"))

	// The config dir the agent inspects is the one the child reads, passed
	// explicitly: a relative DOCKER_CONFIG would otherwise resolve against the
	// stack directory in the child, and with HOME unset or relative the child
	// would pick a home the agent never checked.
	if dir := cm.dockerConfigDir(); dir != "" {
		env = withDockerConfig(env, dir)
	}

	if cm.dockerSocket != "" {
		env = append(env, "DOCKER_HOST=unix://"+cm.dockerSocket)
	}

	return env
}
