// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	applog "github.com/codeswhat/portwing/internal/log"
	"github.com/codeswhat/portwing/internal/sandbox"
)

// Values of COMPOSE_SANDBOX.
const (
	ComposeSandboxAuto     = "auto"
	ComposeSandboxRequired = "required"
	ComposeSandboxOff      = "off"
)

// Seams for tests.
var (
	sandboxProbe           = sandbox.Probe
	sandboxExecutable      = os.Executable
	marshalSandboxPolicy   = func(p sandbox.Policy) ([]byte, error) { return json.Marshal(p) }
	openComposeSandboxPipe = os.Pipe
)

// ComposeSandboxInfo is the Compose sandbox state reported in capabilities.
// Active is whether compose operations run under the Landlock launcher. ABI is
// the kernel's Landlock ABI when the probe succeeded. Partial is set when the
// sandbox is active but the kernel's ABI is below sandbox.FullConfinementABI:
// reads are confined but truncating an existing file outside the policy isn't.
// Reason says why the sandbox isn't active, why it is partial, or that it was
// switched off.
type ComposeSandboxInfo struct {
	Mode    string `json:"mode"`
	Active  bool   `json:"active"`
	Partial bool   `json:"partial,omitempty"`
	ABI     int    `json:"abi,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// composeSandbox is the resolved sandbox state of a manager. The zero value
// (never configured, as in tests that build a manager directly) runs compose
// unsandboxed and refuses nothing.
type composeSandbox struct {
	configured bool
	info       ComposeSandboxInfo
	self       string
	// refusal is why compose operations are refused whatever the mode, such as a
	// scratch root that overlaps STACKS_DIR. Empty means none.
	refusal string
}

// WithSandbox sets COMPOSE_SANDBOX ("auto", "required" or "off"; empty leaves
// the sandbox unconfigured), resolves whether Landlock can be used, logs one
// startup line and removes stale compose temp dirs left by an earlier run. It
// returns cm for chaining and is meant to be called once, before serving.
//
// The sandbox is available when the Landlock probe succeeds, the agent's own
// executable path resolves (the launcher is `<self> compose-exec`) and the
// policy can be built for the detected Compose binary. Landlock ABI 1 and 2
// confine reads but not truncate, so below ABI 3 (kernel 6.2) "auto" runs the
// sandbox and reports it partial, and "required" treats it as unavailable.
func (cm *ComposeManager) WithSandbox(mode string) *ComposeManager {
	if mode == "" {
		return cm
	}

	info := ComposeSandboxInfo{Mode: mode}
	var self string
	// A scratch root that overlaps STACKS_DIR is a configuration the operator
	// has to fix: it is checked before the sweep touches anything or an
	// operation creates a scratch dir. With the sandbox off no scratch is used,
	// so it only skips the sweep.
	if err := scratchOverlapsStacks(cm.stacksDir); err != nil {
		if mode == ComposeSandboxOff {
			info.Reason = "COMPOSE_SANDBOX=off"
			slog.Warn("compose sandbox disabled by COMPOSE_SANDBOX=off; Compose can read any file the agent can")
			cm.sandbox = composeSandbox{configured: true, info: info}
			return cm
		}
		info.Reason = err.Error()
		slog.Error("compose refused: the scratch root overlaps STACKS_DIR", "reason", applog.Sanitize(info.Reason))
		cm.sandbox = composeSandbox{configured: true, info: info, refusal: info.Reason}
		return cm
	}
	sweepComposeTmpDirs(time.Now())
	if mode == ComposeSandboxOff {
		info.Reason = "COMPOSE_SANDBOX=off"
		slog.Warn("compose sandbox disabled by COMPOSE_SANDBOX=off; Compose can read any file the agent can")
		cm.sandbox = composeSandbox{configured: true, info: info}
		return cm
	}

	abi, ok := sandboxProbe()
	switch {
	case !ok:
		info.Reason = "Landlock is unavailable: the kernel is older than 5.13 or Landlock is disabled in the LSM list"
	default:
		info.ABI = abi
		exe, err := sandboxExecutable()
		if err != nil {
			info.Reason = fmt.Sprintf("the agent executable can't be resolved: %v", err)
		} else if !filepath.IsAbs(exe) {
			info.Reason = fmt.Sprintf("the agent executable path %q is not absolute", exe)
		} else if err := cm.probeSandboxPolicy(); err != nil {
			if errors.Is(err, errStackControlled) {
				// Not a reason to run without the sandbox: refuse in every mode.
				info.Reason = err.Error()
				cm.distrust = err.Error()
			} else {
				info.Reason = strings.TrimPrefix(err.Error(), sandbox.ErrUnavailable.Error()+": ")
			}
		} else if abi < sandbox.FullConfinementABI && mode == ComposeSandboxRequired {
			info.Reason = fmt.Sprintf("Landlock ABI %d can't confine truncate; COMPOSE_SANDBOX=required needs ABI %d (kernel 6.2)", abi, sandbox.FullConfinementABI)
		} else {
			self = exe
			info.Active = true
			if abi < sandbox.FullConfinementABI {
				info.Partial = true
				info.Reason = fmt.Sprintf("partial: Landlock ABI %d confines reads and writes but not truncate, so an existing file outside the stack can still be truncated (full confinement needs ABI %d, kernel 6.2)", abi, sandbox.FullConfinementABI)
			}
		}
	}

	switch {
	case info.Active && info.Partial:
		slog.Warn("compose sandbox active but partial: reads are confined, truncate is not", "mode", mode, "landlock_abi", info.ABI, "full_abi", sandbox.FullConfinementABI)
	case info.Active:
		slog.Info("compose sandbox active: Compose runs under a Landlock filesystem sandbox", "mode", mode, "landlock_abi", info.ABI)
	case mode == ComposeSandboxRequired:
		slog.Error("compose sandbox required but unavailable; compose operations are refused", "mode", mode, "reason", info.Reason)
	default:
		slog.Warn("compose sandbox unavailable: the Compose file boundary is best effort", "mode", mode, "reason", info.Reason)
	}
	cm.sandbox = composeSandbox{configured: true, info: info, self: self}
	return cm
}

// probeSandboxPolicy builds the sandbox policy once, with no operation behind
// it, to learn whether it can be built at all. The executables it opened are
// closed again.
func (cm *ComposeManager) probeSandboxPolicy() error {
	_, execs, err := cm.sandboxPolicy(sandboxPolicyArgs{})
	execs.close()
	return err
}

// SandboxInfo returns the Compose sandbox state, and false when the sandbox was
// never configured.
func (cm *ComposeManager) SandboxInfo() (ComposeSandboxInfo, bool) {
	return cm.sandbox.info, cm.sandbox.configured
}

// checkSandbox returns the refusal for a compose operation under
// COMPOSE_SANDBOX=required when the sandbox is unavailable, and in any mode when
// the sandbox's own configuration is refused (see composeSandbox.refusal).
func (cm *ComposeManager) checkSandbox() error {
	if cm.sandbox.refusal != "" {
		return refuse("Compose is refused: " + cm.sandbox.refusal)
	}
	if cm.sandbox.configured && cm.sandbox.info.Mode == ComposeSandboxRequired && !cm.sandbox.info.Active {
		return refuse("the Compose sandbox is required but unavailable")
	}
	return nil
}

// WithSSHAgent sets COMPOSE_SSH_AGENT ("allow" or "deny"; anything else is
// deny). SSH_AUTH_SOCK is removed from the environment the input guard and
// Compose run with unless it is "allow", whatever the sandbox state: a stack
// asking for build SSH forwarding can't reach the agent's own SSH agent when
// the sandbox is off or unavailable either. It returns cm for chaining.
func (cm *ComposeManager) WithSSHAgent(mode string) *ComposeManager {
	cm.allowSSHAgent = mode == ComposeSSHAgentAllow
	return cm
}

// Values of COMPOSE_SSH_AGENT.
const (
	ComposeSSHAgentAllow = "allow"
	ComposeSSHAgentDeny  = "deny"
)

// sandboxSockets lists the pathname Unix sockets Compose may connect to, from
// the environment it will run with: the Docker daemon socket DOCKER_HOST names
// (the default socket when it is unset) and, only when COMPOSE_SSH_AGENT=allow,
// the SSH agent socket. Kernels with Landlock ABI 9 or newer enforce the list.
func (cm *ComposeManager) sandboxSockets(env []string) []string {
	var dockerHost, sshSock string
	for _, entry := range env {
		if v, ok := strings.CutPrefix(entry, "DOCKER_HOST="); ok {
			dockerHost = v
		}
		if v, ok := strings.CutPrefix(entry, "SSH_AUTH_SOCK="); ok {
			sshSock = v
		}
	}
	var socks []string
	switch {
	case dockerHost == "":
		socks = append(socks, "/var/run/docker.sock")
	case strings.HasPrefix(dockerHost, "unix://"):
		socks = append(socks, strings.TrimPrefix(dockerHost, "unix://"))
	}
	if cm.allowSSHAgent && filepath.IsAbs(sshSock) {
		socks = append(socks, sshSock)
	}
	return socks
}

// withoutSSHAgent returns env without SSH_AUTH_SOCK.
func withoutSSHAgent(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		if !strings.HasPrefix(entry, "SSH_AUTH_SOCK=") {
			out = append(out, entry)
		}
	}
	return out
}

// composeLaunch is what runCompose needs besides the command.
type composeLaunch struct {
	// op is the operation's scratch dir; nil when the sandbox is off for this
	// operation.
	op *composeOp
	// stack is the pinned stack directory (see pinStackDir) and projectDir the
	// path the guard validated and Compose is given. Both are used under the
	// sandbox.
	stack      *os.File
	projectDir string
	// dockerConfig is the request's own Docker config dir ("" for the
	// operator's); the child gets a minimal copy of it.
	dockerConfig string
	// compose is the Compose identity the operation's version check approved.
	compose composeBinaryID
	// docker is the docker CLI identity the operation decided to trust, nil when
	// the manager never pinned docker. The launch refuses if the file changed.
	docker *composeBinaryID
	// beforeStart is the slow durable work the launch waits on (the journal
	// prepare, which syncs the stack), and refuses the launch with its error. It
	// runs before the executable identity checks and the sandbox policy's
	// descriptor opens, so the trust verification is the last thing before the
	// start and no slow I/O sits between verifying an executable and running it.
	// A refusal after it, an executable that changed during the sync included,
	// fails the launch like any other, and started never runs.
	//
	// started runs after a direct start or after the sandbox launcher's status
	// pipe held the exec marker and then reached a clean EOF. A launcher killed
	// between writing the marker and the exec reads the same way and counts as
	// started. A pipe that closes without the marker, a failure reported on it or
	// cancellation before confirmation keeps started from running. ctx is the
	// request's cancellation context.
	//
	// In plugin mode the confirmation covers docker's exec, not the plugin's: the
	// docker-compose plugin is exec'd by docker after the status pipe has closed,
	// and only then does Landlock apply to it. A plugin replaced in the window
	// that remains, from the policy opening it to docker exec'ing it, fails after
	// the journal is promoted, the same as any Compose failure after launch. That
	// is the documented limit, next to the killed-after-the-marker case above.
	beforeStart func() error
	started     func()
	// ran runs when the Compose process started, whether or not the run was
	// cancelled before the launcher's status was read. started is the journal's
	// hook and doesn't run then.
	ran func()
	ctx context.Context
}

// beforeLaunch runs beforeStart.
func (l composeLaunch) beforeLaunch() error {
	if l.beforeStart == nil {
		return nil
	}
	return l.beforeStart()
}

// checkStackUnmoved refuses when the stack path no longer reaches the pinned
// directory. runCompose checks on entry, to skip a pointless sync, and again
// right before the start, because the directory can be replaced while
// beforeStart syncs it. The refusal there fails the launch, so the update rolls
// back. A replacement between this check and the exec isn't caught.
func (l composeLaunch) checkStackUnmoved() error {
	if l.stack == nil {
		return nil
	}
	return pinnedDirIs(l.stack, l.projectDir)
}

// onStart is the start hook of the process group on the direct path: ran and
// started run once the process has started.
func (l composeLaunch) onStart() func(int) {
	if l.started == nil && l.ran == nil {
		return nil
	}
	return func(int) {
		l.markRan()
		if l.started != nil {
			l.started()
		}
	}
}

// markRan runs ran.
func (l composeLaunch) markRan() {
	if l.ran != nil {
		l.ran()
	}
}

// runCompose runs cmd in its own process group. Without a scratch dir the
// sandbox is off for this operation. Otherwise it goes through the launcher
// (`<self> compose-exec -- <docker or compose> <argv>`), which execs the
// executable resolved for the policy rather than a PATH lookup of its own.
// Descriptor 3 is the operation's policy and descriptor 4 the pinned stack
// directory, which was opened before the guard ran, so the grant is the
// directory that was validated. The launcher execs in place, so the pid the
// process-group supervision tracks is the Compose process's own. The caller
// closes the scratch dir once this returns, which is after the child and its
// group are gone.
//
// Both ways, it refuses when the Compose executable is no longer the one the
// version check approved or the stack path no longer reaches the pinned
// directory, and under the sandbox when the Docker config or the agent's own
// executable comes from STACKS_DIR.
func (cm *ComposeManager) runCompose(cmd *exec.Cmd, l composeLaunch) error {
	// The path the guard validated and Compose is given still reaches the
	// directory that was pinned before the guard ran.
	if err := l.checkStackUnmoved(); err != nil {
		return err
	}
	if l.op == nil {
		// The journal sync goes first: a binary swapped while it runs is caught
		// by the identity checks below, which sit right before the start.
		if err := l.beforeLaunch(); err != nil {
			return err
		}
		if err := cm.verifyComposeIdentity(l.compose); err != nil {
			return err
		}
		// The docker CLI runs as the file pinned at startup, checked now.
		if cm.composeBin == "docker" {
			docker, pinned := "", false
			if l.docker != nil {
				if err := verifyDockerID(*l.docker); err != nil {
					return err
				}
				docker, pinned = l.docker.path, true
			} else {
				var err error
				if docker, pinned, err = cm.dockerLaunchPath(); err != nil {
					return err
				}
			}
			if pinned {
				cmd.Path, cmd.Err = docker, nil
			}
		}
		if err := l.checkStackUnmoved(); err != nil {
			return err
		}
		return runInProcessGroupWith(cmd, l.onStart())
	}
	if l.stack == nil {
		return errors.New("the Compose sandbox needs the pinned stack directory")
	}
	// The journal sync goes before the policy opens the verified executables, so
	// the verification isn't followed by slow I/O. See composeLaunch.beforeStart
	// for the plugin-mode limit that remains.
	if err := l.beforeLaunch(); err != nil {
		return err
	}

	pol, execs, err := cm.sandboxPolicy(sandboxPolicyArgs{
		scratch: l.op.dir,
		stackFD: composeSandboxStackFD,
		sockets: cm.sandboxSockets(cmd.Env),
		compose: &l.compose,
		docker:  l.docker,

		execFDBase: composeSandboxExecFDBase,
	})
	if err != nil {
		return fmt.Errorf("building the Compose sandbox policy: %w", err)
	}
	// The verified executables stay open until the child is gone: the launcher
	// builds their execute rules from the descriptors it inherits.
	defer execs.close()
	pol.Debug = os.Getenv(sandbox.DebugEnv) != ""
	pol.StatusFD = composeSandboxStatusFD
	dockerConfig := l.dockerConfig
	if dockerConfig == "" {
		dockerConfig = cm.dockerConfigDir()
	}
	if cm.stackControlled(cm.sandbox.self) {
		return refuseFinal("the agent executable is under STACKS_DIR")
	}
	if cm.stackControlled(dockerConfig) {
		return refuse("the Docker config dir is under STACKS_DIR")
	}
	if hop := cm.stackTouchedChain(filepath.Join(dockerConfig, "config.json")); hop != "" {
		return refuse(fmt.Sprintf("the Docker config.json resolves through %s, which a stack can write", hop))
	}
	if err := l.op.writeDockerConfig(dockerConfig, execs); err != nil {
		return fmt.Errorf("preparing the Compose docker config: %w", err)
	}
	data, err := marshalSandboxPolicy(pol)
	if err != nil {
		return fmt.Errorf("encoding the Compose sandbox policy: %w", err)
	}
	r, w, err := openComposeSandboxPipe()
	if err != nil {
		return fmt.Errorf("opening the Compose sandbox policy pipe: %w", err)
	}
	defer func() { _ = r.Close() }()
	// The write runs apart from the child so a policy larger than the pipe
	// buffer can't block before the launcher starts reading. It ends when the
	// data is written or the read end closes.
	go writeComposeSandboxPolicy(w, data)
	// The launcher reports on a status pipe: a marker right before its exec, or
	// a setup or exec failure. It marks the write end close-on-exec, so the
	// marker followed by a clean EOF is the launch signal. A clean EOF without
	// the marker is a launcher that ended before the exec.
	sr, sw, err := openComposeSandboxPipe()
	if err != nil {
		return fmt.Errorf("opening the Compose sandbox status pipe: %w", err)
	}
	defer func() { _ = sr.Close() }()
	swOpen := true
	defer func() {
		if swOpen {
			_ = sw.Close()
		}
	}()
	cmd.ExtraFiles = composeLauncherFiles(r, l.stack, sw, execs.files)
	cmd.Args = append([]string{cm.sandbox.self, "compose-exec", "--", execs.program()}, cmd.Args[1:]...)
	cmd.Path = cm.sandbox.self
	if err := l.checkStackUnmoved(); err != nil {
		return err
	}
	// Record the group so a restarted agent's sweep keeps this scratch while
	// Compose is still building. The parent's copy of the status pipe's write
	// end closes now, so the read ends when the launcher's does.
	var confirmed chan launcherStatus
	err = runInProcessGroupWith(cmd, func(pid int) {
		l.op.recordOwner(pid)
		swOpen = false
		_ = sw.Close()
		confirmed = make(chan launcherStatus, 1)
		go readLauncherStatus(sr, l, confirmed)
	})
	if confirmed == nil {
		return err
	}
	// The process and its group are gone, so every write end is closed. The
	// deadline is only for a holder that escaped the group.
	_ = sr.SetReadDeadline(time.Now().Add(composeStatusDrain))
	res := <-confirmed
	if res.message != "" {
		if err != nil {
			return fmt.Errorf("the Compose sandbox launcher failed before it ran Compose: %s: %w", res.message, err)
		}
		return fmt.Errorf("the Compose sandbox launcher failed before it ran Compose: %s", res.message)
	}
	if res.unmarked && l.ctxErr() == nil {
		// The pipe closed without the marker: the launcher was killed, or
		// otherwise ended, before its exec.
		if err != nil {
			return fmt.Errorf("the Compose sandbox launcher ended before it ran Compose: %w", err)
		}
		return errors.New("the Compose sandbox launcher ended before it ran Compose")
	}
	if err != nil {
		return err
	}
	if !res.confirmed {
		// Nothing says Compose started: the run was cancelled before the exec was
		// confirmed, or the status pipe never closed within the drain. A process
		// that returned success doesn't make it one, and the update was never
		// promoted, so reporting success would only be followed by its rollback.
		if cerr := l.ctxErr(); cerr != nil {
			return fmt.Errorf("the run was cancelled before the Compose sandbox launcher confirmed that Compose started: %w", cerr)
		}
		return errors.New("the Compose sandbox launcher did not confirm that Compose started: its status pipe did not close")
	}
	return nil
}

// composeLauncherFiles is the launcher child's extra files. The first lands on
// descriptor 3, where the launcher reads its policy, the second on descriptor 4
// (composeSandboxStackFD), the stack directory, the third on descriptor 5
// (composeSandboxStatusFD), the status pipe, and the verified executables
// follow from composeSandboxExecFDBase.
func composeLauncherFiles(policy, stack, status *os.File, execs []*os.File) []*os.File {
	return append([]*os.File{policy, stack, status}, execs...)
}

// composeStatusDrain bounds how long the read of the launcher's status pipe
// can outlast the process group.
var composeStatusDrain = 2 * time.Second

// launcherStatus is what came over the launcher's status pipe. message is a
// failure. confirmed is the explicit confirmation that Compose started: the
// exec marker and then a clean end of file, read before the run was cancelled,
// with the launch's started hook run. unmarked is a clean end of file with
// neither the marker nor a failure. A read that hit its deadline, or ended
// after cancellation, has no message and isn't confirmed.
type launcherStatus struct {
	message   string
	confirmed bool
	unmarked  bool
}

// statusConfirmHook runs after the status pipe has been read to its end and
// before the confirmation is decided, a variable so tests can land a
// cancellation in that window.
var statusConfirmHook = func() {}

// ctxErr is the launch's context error, nil when there is no context.
func (l composeLaunch) ctxErr() error {
	if l.ctx == nil {
		return nil
	}
	return l.ctx.Err()
}

// readLauncherStatus reads the status pipe to its end, and confirms the launch
// on the exec marker followed by a clean end of file when the run has not been
// cancelled, then runs the launch's started hook. runCompose waits for the
// result before it returns, so what the hook changes is the caller's again by
// then.
func readLauncherStatus(sr *os.File, l composeLaunch, out chan<- launcherStatus) {
	data, err := io.ReadAll(io.LimitReader(sr, 4<<10))
	statusConfirmHook()
	marked, msg := parseLauncherStatus(data, err)
	ran := marked && msg == "" && err == nil
	if ran {
		l.markRan()
	}
	confirmed := ran && l.ctxErr() == nil
	if confirmed && l.started != nil {
		l.started()
	}
	out <- launcherStatus{message: msg, confirmed: confirmed, unmarked: !marked && msg == "" && err == nil}
}

// parseLauncherStatus splits what the status pipe held into whether it began
// with the exec marker and a failure message, "" for none. A marker cut short
// is neither. A read that failed, other than on the drain deadline, is a
// failure too.
func parseLauncherStatus(data []byte, err error) (marked bool, message string) {
	rest, marked := bytes.CutPrefix(data, []byte(sandbox.ExecMarker))
	if len(rest) > 0 && (marked || !strings.HasPrefix(sandbox.ExecMarker, string(rest))) {
		line := strings.TrimSpace(string(rest))
		if _, after, ok := strings.Cut(line, " "); ok {
			line = after
		}
		msg := applog.Sanitize(line)
		if strings.TrimSpace(msg) == "" {
			return marked, "its status pipe contained an empty failure message"
		}
		return marked, msg
	}
	if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
		return marked, "its status pipe could not be read: " + err.Error()
	}
	return marked, ""
}

func writeComposeSandboxPolicy(w *os.File, data []byte) {
	defer func() { _ = w.Close() }()
	if _, err := w.Write(data); err != nil {
		slog.Debug("compose sandbox policy write failed", "error", applog.Sanitize(err.Error()))
	}
}
