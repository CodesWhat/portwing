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

	applog "github.com/codeswhat/portwing/internal/log"
	"github.com/codeswhat/portwing/internal/sandbox"
)

// The input guard loads the project with compose-go, and compose-go opens every
// file a relative include or extends names before the guard can judge the path.
// Run in the agent, that read happens with the agent's own access. When the
// Compose sandbox is active the load runs instead in a child that is already
// confined: `<self> compose-exec -- <self> compose-load`. The launcher applies
// Landlock and then execs, so the whole new process is inside the domain.
// Restricting a thread of the agent would not do it, because Landlock confines
// only the calling thread and Go runs goroutines on others.

const (
	// composeLoadMaxOutput bounds what the loader may write to stdout.
	composeLoadMaxOutput = 1 << 20
	// composeLoadMaxRequest bounds the request the loader reads from stdin.
	composeLoadMaxRequest = 1 << 20
	// composeLoadMaxStderr bounds the loader's stderr kept for the debug log.
	composeLoadMaxStderr = 8 << 10
	// composeLoadMaxRefusal bounds a refusal message taken from the loader.
	composeLoadMaxRefusal = 512

	composeLoadFailed = "the compose project could not be loaded"
	refusalPrefix     = "refusing compose input: "
)

// confinedGuard is the guard run when the Compose sandbox is active. It is a
// variable so tests that fake the launcher with a script can run the guard in
// process instead.
var confinedGuard = (*ComposeManager).guardConfined

var marshalComposeLoadRequest = func(req ComposeLoadRequest) ([]byte, error) { return json.Marshal(req) }

// ComposeLoadRequest is the JSON `portwing compose-load` reads from stdin: what
// the guard needs besides the process environment, which the loader gets as its
// own. Everything the loader can't look up without opening the stacks directory
// (its confinement grants only the stack directory) is worked out by the agent
// and passed here.
type ComposeLoadRequest struct {
	// StacksDir is the absolute STACKS_DIR and StackDir the stack's directory
	// relative to it.
	StacksDir string `json:"stacksDir"`
	StackDir  string `json:"stackDir"`
	// EnvFile is the stack's .env.drydock, an absolute path, or "" when the
	// request cleared it or the stack has none.
	EnvFile string `json:"envFile,omitempty"`
	// ProjectName is the -p value for a stack whose files declare no name. The
	// agent works it out up front because it can involve a Docker API call.
	// NameError is the failure of that lookup, which only counts when no file
	// declares a name, as it would in process.
	ProjectName string `json:"projectName,omitempty"`
	NameError   string `json:"nameError,omitempty"`
}

// ComposeLoadPlan is the guard's validated plan, as the loader reports it.
type ComposeLoadPlan struct {
	ProjectDir  string   `json:"projectDir"`
	ProjectName string   `json:"projectName"`
	Files       []string `json:"files"`
	EnvFiles    []string `json:"envFiles"`
}

// ComposeLoadResponse is the one JSON object `portwing compose-load` writes to
// stdout: a plan, or the guard's refusal.
type ComposeLoadResponse struct {
	Plan    *ComposeLoadPlan `json:"plan,omitempty"`
	Refusal string           `json:"refusal,omitempty"`
	// Final marks a refusal as final (see composeInputError).
	Final bool `json:"final,omitempty"`
	// Undecided says a read failed on the way to the plan or the refusal, so
	// neither is a verdict on the files (see readFailed). The loader always sets
	// it. One that doesn't is from before it existed, which the agent can run
	// after its executable was replaced without a restart, and its answer is no
	// verdict either.
	Undecided *bool `json:"undecided,omitempty"`
}

// errLoaderUnread is the cause the agent records for a loader answer that
// recovery must not take as a verdict.
var errLoaderUnread = errors.New("the compose loader could not read everything it needed, or did not say")

// RunComposeLoad is the body of `portwing compose-load`. It reads one
// ComposeLoadRequest from in and runs the input guard with env as the
// environment, and reports the plan or the refusal. A request it can't decode
// is an error, and the caller treats it as a failed load.
func RunComposeLoad(ctx context.Context, in io.Reader, env []string) (ComposeLoadResponse, error) {
	req, err := decodeComposeLoadRequest(in)
	if err != nil {
		return ComposeLoadResponse{}, err
	}

	cm := &ComposeManager{stacksDir: req.StacksDir}
	nameFor := func(guard *composeGuard, files []string) (string, error) {
		declared, err := guard.declaresName(files)
		if err != nil {
			return "", err
		}
		switch {
		case declared:
			return "", nil
		case req.NameError != "":
			return "", errors.New(req.NameError)
		}
		return req.ProjectName, nil
	}
	plan, err := cm.guardLoad(ctx, req.StackDir, req.EnvFile, env, nil, true, nameFor)
	if err != nil {
		var refused *composeInputError
		ok := errors.As(err, &refused)
		undecided := ok && refused.unread != nil
		return ComposeLoadResponse{Refusal: boundRefusal(err.Error()), Final: ok && refused.final, Undecided: &undecided}, nil
	}
	undecided := plan.unread != nil
	return ComposeLoadResponse{Undecided: &undecided, Plan: &ComposeLoadPlan{
		ProjectDir:  plan.projectDir,
		ProjectName: plan.projectName,
		Files:       plan.files,
		EnvFiles:    plan.envFiles,
	}}, nil
}

// boundRefusal makes one of the guard's own refusals fit what the agent takes
// (see loadRefusal). The guard quotes names from the compose file in its
// messages, so an oversized or odd name would make a true refusal read as a
// loader failure, which recovery leaves pending forever. The prefix stays, a
// cut lands on a character boundary with "..." in place of the rest, control
// characters (a newline, a NUL) are dropped and bytes that aren't UTF-8 become
// U+FFFD before the cut, so the message is under the limit as the agent reads
// it back. Any other message (the failed name lookup the agent passed in, which
// it compares whole) is left as it is.
func boundRefusal(msg string) string {
	if !strings.HasPrefix(msg, refusalPrefix) {
		return msg
	}
	return boundLog(msg, composeLoadMaxRefusal)
}

// decodeComposeLoadRequest reads exactly one request object from in and checks
// the two fields every later path is built from.
func decodeComposeLoadRequest(in io.Reader) (ComposeLoadRequest, error) {
	var req ComposeLoadRequest
	dec := json.NewDecoder(io.LimitReader(in, composeLoadMaxRequest))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return ComposeLoadRequest{}, fmt.Errorf("invalid request: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return ComposeLoadRequest{}, errors.New("invalid request: unexpected data after the JSON object")
	}
	if !filepath.IsAbs(req.StacksDir) || req.StackDir == "" {
		return ComposeLoadRequest{}, errors.New("invalid request: stacksDir must be absolute and stackDir set")
	}
	return req, nil
}

// guardPlan is the guard Execute runs: the load happens in the confined child
// when the Compose sandbox is active for this operation, and in process
// otherwise (the sandbox is off, unavailable under auto, or not configured).
// stack is the pinned stack directory Execute opened (see pinStackDir): the
// confined child inherits it, and the in-process guard reads through it where
// the OS can open a directory by descriptor.
func (cm *ComposeManager) guardPlan(ctx context.Context, req ComposeRequest, env []string, stack *os.File, nameFor composeNameFor) (*composePlan, error) {
	if !cm.sandbox.info.Active {
		return cm.guardComposeInputsPinned(ctx, req, env, stack, nameFor)
	}
	return confinedGuard(cm, ctx, req, env, stack, nameFor)
}

// guardConfined is guardComposeInputs run by a child under the Compose sandbox.
// env is the environment the guard loads the project with, and it is the
// loader's process environment. stack is the pinned stack directory the loader
// inherits, and it must still be the directory the stack path reaches. nameFor
// is unused: it reads compose files and may call the Docker API, neither of
// which the loader may do, so the name is worked out here for the loader to
// apply once the files are known.
func (cm *ComposeManager) guardConfined(ctx context.Context, req ComposeRequest, env []string, stack *os.File, _ composeNameFor) (*composePlan, error) {
	stackDir := effectiveStackDir(req)
	stacksAbs, stackRel, err := cm.resolveStackRootRelative(stackDir)
	if err != nil {
		return nil, refuseFinal("the stack directory is not valid")
	}
	stackAbs := filepath.Join(stacksAbs, stackRel)
	root := evalSymlinksOrSelf(stackAbs)
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return nil, refuseFinal("the stack directory does not exist")
	}
	if stack == nil {
		return nil, refuseFinal("the Compose sandbox needs the pinned stack directory")
	}

	lreq := ComposeLoadRequest{StacksDir: stacksAbs, StackDir: stackDir}
	// unread is a failed read behind what the loader is told or answers.
	var unread error
	if !req.ClearEnvFile {
		p, err := cm.statRootedEnvFile(stackDir)
		switch {
		case err == nil:
			lreq.EnvFile = p
		case readFailed(err):
			unread = err
		}
	}
	name, adopted, nameErr := cm.undeclaredProjectName(ctx, stackDir, stackAbs)
	lreq.ProjectName = name
	if nameErr != nil {
		lreq.NameError = nameErr.Error()
	}

	// The loader is granted the descriptor, so the path the plan is validated
	// against has to still reach it when the loader starts.
	if err := pinnedDirIs(stack, stackAbs); err != nil {
		return nil, err
	}
	out, err := cm.runComposeLoad(ctx, lreq, stack, env)
	if cerr := ctx.Err(); cerr != nil {
		return nil, cerr
	}
	if errors.Is(err, errStackControlled) {
		return nil, refuseFinal("Compose is refused: " + err.Error())
	}
	if err != nil {
		slog.Debug("compose load failed", "stack", applog.Sanitize(req.StackName), "error", applog.Sanitize(err.Error()))
		failed := failedLoad(err)
		// Only a loader that ran can have failed on the stack's files, so only
		// that one may fall back to label mode.
		var ran loaderFailure
		failed.refusal.final = !errors.As(err, &ran)
		return nil, failed
	}
	resp, err := parseComposeLoadResponse(out)
	if err != nil {
		slog.Debug("compose load output rejected", "stack", applog.Sanitize(req.StackName), "error", applog.Sanitize(err.Error()))
		return nil, failedLoad(err)
	}
	if unread == nil && (resp.Undecided == nil || *resp.Undecided) {
		unread = errLoaderUnread
	}
	if resp.Plan == nil {
		rerr := loadRefusal(resp.Refusal, nameErr)
		var refused *composeInputError
		if resp.Final && errors.As(rerr, &refused) {
			refused.final = true
		}
		markUnread(nil, rerr, unread)
		return nil, rerr
	}
	plan, err := validateLoadPlan(resp.Plan, stackAbs, root, name, nameErr != nil, stack)
	if err != nil {
		// A plan the agent won't accept is loader output it can't use: Execute
		// refuses it, and recovery takes it as no judgement on the files.
		var refused *composeInputError
		if errors.As(err, &refused) {
			return nil, &composeLoaderError{refusal: refused, cause: errors.New("the loader's plan is not one the agent accepts")}
		}
		return nil, err
	}
	markUnread(plan, nil, unread)
	if adopted && plan.projectName == name {
		if _, seen := cm.adoptionLogged.LoadOrStore(stackAbs, struct{}{}); !seen {
			slog.Info("adopting existing compose project for stack deployed by an earlier Portwing version",
				"stack_dir", applog.Sanitize(stackDir), "project", applog.Sanitize(name))
		}
	}
	return plan, nil
}

// undeclaredProjectName is the project name for a stack whose files declare
// none: the legacy basename name when a deployment from an earlier Portwing
// version is running, else the derived one (projectNameGiven, minus the log,
// which belongs to a plan that uses the name). adopted says it is the legacy
// name. The error is the failed Docker lookup, to be raised only if the files
// turn out not to declare a name.
func (cm *ComposeManager) undeclaredProjectName(ctx context.Context, stackDir, projectDir string) (name string, adopted bool, err error) {
	legacy := legacyProjectName(projectDir)
	adopt, err := cm.hasLegacyDeployment(ctx, projectDir, legacy)
	if err != nil {
		return "", false, fmt.Errorf("checking for existing deployment: %w", err)
	}
	if adopt {
		return legacy, true, nil
	}
	return deriveProjectName(stackDir), false, nil
}

// composeLoaderError is the refusal Execute reports when the confined loader
// failed without refusing anything: the child was killed or exited non-zero,
// ran out of memory, or wrote output (or a "refusal" that isn't the guard's
// own) the agent can't use. It is a *composeInputError to Execute, which
// fails closed, and errors.As finds that refusal through Unwrap. Recovery
// tells the two apart (see guardInterrupted): a loader that failed has not
// judged the files.
type composeLoaderError struct {
	refusal *composeInputError
	cause   error
}

func (e *composeLoaderError) Error() string { return e.refusal.Error() }
func (e *composeLoaderError) Unwrap() error { return e.refusal }

// failedLoad is the error for a confined loader that failed, as opposed to one
// that refused.
func failedLoad(cause error) *composeLoaderError {
	return &composeLoaderError{refusal: &composeInputError{msg: refusalPrefix + composeLoadFailed}, cause: cause}
}

// loadRefusal turns the loader's refusal into the error Execute reports. A
// message that isn't one of the guard's own refusals (or is oversized) is not
// repeated, and counts as a loader failure. The failed name lookup the agent
// passed in comes back as itself.
func loadRefusal(msg string, nameErr error) error {
	switch {
	case nameErr != nil && msg == nameErr.Error():
		return nameErr
	case strings.HasPrefix(msg, refusalPrefix) && len(msg) <= composeLoadMaxRefusal && !strings.ContainsAny(msg, "\n\r\x00"):
		return &composeInputError{msg: msg}
	}
	return failedLoad(errors.New("the loader's refusal is not a guard refusal"))
}

// parseComposeLoadResponse decodes exactly one response object carrying either
// a plan or a refusal.
func parseComposeLoadResponse(out []byte) (ComposeLoadResponse, error) {
	var resp ComposeLoadResponse
	dec := json.NewDecoder(bytes.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&resp); err != nil {
		return resp, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return resp, errors.New("unexpected data after the JSON object")
	}
	if (resp.Plan == nil) == (resp.Refusal == "") {
		return resp, errors.New("the response has neither or both of plan and refusal")
	}
	return resp, nil
}

// validateLoadPlan rebuilds the composePlan from the loader's plan without
// trusting its paths: the project directory must be the stack directory, every
// file must be an absolute, clean path that resolves inside it, and the project
// name must be the one the agent supplied or empty (a file declared one). A
// name lookup that failed leaves no name to accept.
func validateLoadPlan(p *ComposeLoadPlan, stackAbs, root, name string, nameFailed bool, pinned *os.File) (*composePlan, error) {
	bad := func() error { return refuse(composeLoadFailed) }
	if p.ProjectDir != stackAbs {
		return nil, bad()
	}
	if p.ProjectName != "" && (nameFailed || p.ProjectName != name) {
		return nil, bad()
	}
	if len(p.Files) == 0 || len(p.Files) > guardMaxBases || len(p.EnvFiles) > guardMaxBases {
		return nil, bad()
	}
	loadDir := root
	if pinned != nil {
		if path := pinnedLoadDir(pinned); path != "" {
			loadDir = path
		}
	}
	stack, err := os.OpenRoot(loadDir)
	if err != nil {
		return nil, refuseFinal(composeLoadFailed)
	}
	defer func() { _ = stack.Close() }()
	g := &composeGuard{projectDir: stackAbs, root: root, stack: stack}
	for _, f := range append(append([]string(nil), p.Files...), p.EnvFiles...) {
		if !filepath.IsAbs(f) || filepath.Clean(f) != f || !g.within(f) {
			return nil, bad()
		}
	}
	return &composePlan{
		projectDir:  stackAbs,
		projectName: p.ProjectName,
		files:       p.Files,
		envFiles:    p.EnvFiles,
		explicit:    true,
	}, nil
}

// loadSandboxPolicy is the confinement of the loader: execute on the agent's
// own executable and the loader files it needs (matched to the executable's ELF
// class and machine, see loaderFiles), read on the stack directory (the
// inherited descriptor), /dev/null and, for a dynamic executable, the dynamic
// loader's config files. It has no write grant and no socket. Env files the
// guard accepts are inside the stack, so they are covered by the stack grant;
// the ones it refuses are refused before anything opens them. It refuses,
// wrapping errStackControlled, when the agent's executable is under STACKS_DIR,
// as written or resolved: a stack could have replaced it.
func (cm *ComposeManager) loadSandboxPolicy(stackFD int) (sandbox.Policy, error) {
	self := cm.sandbox.self
	bins := []string{self}
	if resolved, err := filepath.EvalSymlinks(self); err == nil && resolved != self {
		bins = append(bins, resolved)
	}
	for _, b := range bins {
		if cm.stackControlled(b) {
			return sandbox.Policy{}, fmt.Errorf("%w: the agent executable %s", errStackControlled, b)
		}
	}
	loaderExec, loaderRead, err := loaderFiles(bins)
	if err != nil {
		return sandbox.Policy{}, fmt.Errorf("%w: %w", sandbox.ErrUnavailable, err)
	}
	var pol sandbox.Policy
	pol.ReadExec = uniquePaths(append(bins, loaderExec...))
	pol.Read = uniquePaths(append(existingPaths(rootedAll([]string{"/dev/null"})), loaderRead...))
	pol.ReadFDs = []int{stackFD}
	pol.Debug = os.Getenv(sandbox.DebugEnv) != ""
	return pol, nil
}

// loaderFailure is the failure of a loader that did start. Any other error from
// runComposeLoad is one of the sandbox or the agent's executable.
type loaderFailure struct{ error }

// runComposeLoad runs the loader under the launcher and returns what it wrote
// to stdout. Descriptor 3 is the policy and descriptor 4 the pinned stack
// directory Execute opened, as for the Compose run. env is the environment the
// guard loads with. A non-zero exit, output over composeLoadMaxOutput or a
// failure to start is an error.
func (cm *ComposeManager) runComposeLoad(ctx context.Context, lreq ComposeLoadRequest, stack *os.File, env []string) ([]byte, error) {
	pol, err := cm.loadSandboxPolicy(composeSandboxStackFD)
	if err != nil {
		return nil, fmt.Errorf("building the compose loader policy: %w", err)
	}
	policy, err := marshalSandboxPolicy(pol)
	if err != nil {
		return nil, fmt.Errorf("encoding the compose loader policy: %w", err)
	}
	request, err := marshalComposeLoadRequest(lreq)
	if err != nil {
		return nil, fmt.Errorf("encoding the compose loader request: %w", err)
	}
	r, w, err := openComposeSandboxPipe()
	if err != nil {
		return nil, fmt.Errorf("opening the compose loader policy pipe: %w", err)
	}
	defer func() { _ = r.Close() }()
	go writeComposeSandboxPolicy(w, policy)

	self := cm.sandbox.self
	cmd := exec.CommandContext(ctx, self, "compose-exec", "--", self, "compose-load") // #nosec G204 -- the agent's own resolved executable.
	cmd.Env = env
	cmd.Stdin = bytes.NewReader(request)
	stdout := &boundedWriter{limiter: newOutputLimiter(composeLoadMaxOutput)}
	stderr := &boundedWriter{limiter: newOutputLimiter(composeLoadMaxStderr)}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// The first extra file lands on descriptor 3, where the launcher reads its
	// policy, and the second on descriptor 4, the stack directory.
	cmd.ExtraFiles = []*os.File{r, stack}

	if err := runInProcessGroup(cmd); err != nil {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.buf.String()))
		if cmd.Process != nil {
			err = loaderFailure{err}
		}
		return nil, err
	}
	if stdout.limiter.isTruncated() {
		return nil, loaderFailure{fmt.Errorf("the loader wrote more than %d bytes", composeLoadMaxOutput)}
	}
	return stdout.buf.Bytes(), nil
}
