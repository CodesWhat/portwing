// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/consts"
	"github.com/compose-spec/compose-go/v2/interpolation"
	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/paths"
	"github.com/compose-spec/compose-go/v2/tree"
	"github.com/compose-spec/compose-go/v2/types"
)

const (
	// guardMaxFileBytes is the largest compose or env file the guard will load.
	// Anything bigger is refused rather than read in part.
	guardMaxFileBytes = 8 << 20
	// guardMaxBases bounds the include and extends directories the guard tracks
	// while it works out which files the loader opened.
	guardMaxBases = 256

	// guardMaxLstatPath is the length at which a path can no longer be Lstat'd
	// on any supported OS (Linux PATH_MAX is 4096 with the NUL).
	guardMaxLstatPath = 4096
)

// composeInputError is the refusal the compose input guard returns. Execute
// reports it the way it reports any other validation failure: success=false
// with the message in the response, before any Compose process starts. final
// marks a refusal that doesn't come from what the stack's files say: it is
// about the executables, the sandbox or the stack directory itself, so it must
// not fall back to label mode.
type composeInputError struct {
	msg   string
	final bool
	// unread is the failed read behind a refusal that is therefore no verdict
	// on the stack's files (see readFailed). Recovery leaves such an update
	// undecided. Execute refuses it like any other.
	unread error
}

func (e *composeInputError) Error() string { return e.msg }

func refuse(reason string) error {
	return &composeInputError{msg: "refusing compose input: " + reason}
}

// refuseFinal is refuse for a refusal label mode must not stand in for.
func refuseFinal(reason string) error {
	return &composeInputError{msg: "refusing compose input: " + reason, final: true}
}

// refuseRead is refuse after a read that failed, keeping cause when it was the
// system's failure and not something the files say.
func refuseRead(reason string, cause error) error {
	e := &composeInputError{msg: "refusing compose input: " + reason}
	if readFailed(cause) {
		e.unread = cause
	}
	return e
}

// readFailed reports whether err is the system failing to give an answer
// (permissions, descriptors, memory, a bad disk) instead of an answer about
// what the stack holds, which every retry would get again: a name that isn't
// there, is too long or holds a NUL, a directory, socket or FIFO where a file
// belongs, or a path that loops or runs through a file.
func readFailed(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case syscall.ENOENT, syscall.ELOOP, syscall.ENOTDIR, syscall.EISDIR, syscall.ENAMETOOLONG,
		syscall.EINVAL, syscall.ENXIO, syscall.EOPNOTSUPP:
		return false
	}
	return true
}

// markUnread records cause, a read that failed, on what the guard concluded
// without it: the refusal in err, else the plan.
func markUnread(plan *composePlan, err, cause error) {
	var refused *composeInputError
	switch {
	case cause == nil:
	case errors.As(err, &refused):
		refused.unread = cause
	case plan != nil:
		plan.unread = cause
	}
}

// refuseOutside is the refusal for a path key that resolves outside the stack
// directory. what and name say which service or job declared it ("" for none).
func refuseOutside(key, what, name string) error {
	if name == "" {
		return refuse(fmt.Sprintf("%s references a path outside the stack directory", key))
	}
	return refuse(fmt.Sprintf("%s of %s %q references a path outside the stack directory", key, what, name))
}

// composePlan is what the Compose subprocess is told to run, as validated by
// the guard: the exact compose files (-f) and env files (--env-file), so
// Compose can't discover or select different ones, and the project name (-p)
// and directory the validation was done with.
type composePlan struct {
	projectDir  string
	projectName string // "" means the compose files name the project
	files       []string
	// envFiles is empty on purpose when the stack has no env file: the
	// subprocess is then told not to discover a default one (commandFor).
	envFiles []string
	// explicit is set on a plan the guard produced. buildCommand then passes
	// files and envFiles as given, including an empty envFiles, instead of
	// looking for .env.drydock itself.
	explicit bool
	// labelMode marks the plan label mode produced for a refused stack (see
	// compose_label.go): Compose gets only -p, runs in cwd, and reads no file.
	// note is the line put before its output.
	labelMode bool
	cwd       string
	note      string
	// unread is a read that failed on the way to this plan, so something may be
	// missing from what was checked. Execute runs it, recovery doesn't take it
	// as a verdict.
	unread error
}

// childEnv is the environment the subprocess gets for this plan. A plan with
// no env files has none on purpose, and the CLI would otherwise fall back to
// the project directory's .env, which the guard never validated, so default env
// file discovery is switched off for the child.
func (p *composePlan) childEnv(env []string) []string {
	if p.labelMode {
		return labelModeEnv(env)
	}
	if !p.explicit || len(p.envFiles) > 0 {
		return env
	}
	prefix := consts.ComposeDisableDefaultEnvFile + "="
	out := make([]string, 0, len(env))
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			out = append(out, entry)
		}
	}
	return append(out, prefix+"true")
}

// guardInputs is the guard Execute runs. It is a variable only so the
// integration build can swap it for a plan that skips the guard, which lets the
// Landlock sandbox's integration test prove the kernel refuses what the guard
// would have stopped first. Nothing outside compose_integration_hooks.go (built
// only with the integration tag) assigns it, so a release binary always runs
// the guard.
var guardInputs = (*ComposeManager).guardPlan

type composeNameFor = func(guard *composeGuard, files []string) (string, error)

// guardComposeInputs loads the project the way the Compose subprocess will and
// refuses it when anything it would read or build from lies outside the stack
// directory, before any Compose process starts. On success it returns the
// plan the subprocess must run. nameFor works out the -p value ("" lets the
// compose files name the project) from the validated compose files.
//
// Compose reads every file a project references with the agent's own
// filesystem access, so those reads never pass through the Docker API policy.
// A stack could otherwise pull agent-local files into a container (an
// env_file under the agent's credentials directory) or hand the daemon the
// agent's filesystem (build.context "/").
//
// The guard doesn't re-implement Compose's loader. It runs compose-go v2.17.0,
// the version the bundled Compose CLI is built against, over the same files,
// project directory, env files, process environment, project name and
// profiles the subprocess gets, and checks the resolved model: absolute,
// cleaned paths after include, extends and override merge, with symlinks
// resolved on the final path. env_file and label_file contents are not
// resolved into the model, and nothing read from a file reaches the refusal.
//
// Checked: service and job env_file, label_file, build.context, a local
// build.dockerfile, local build.additional_contexts, build.ssh key paths,
// develop.watch paths, the same fields of pre_start hooks, top-level secrets
// and configs files, the compose and env files themselves, and the files,
// project directories and env files that include and extends name. A service
// with a provider is refused. Remote includes, extends and COMPOSE_FILE
// entries are refused: only the local resource loader is registered, and git
// and OCI references are rejected before anything is fetched.
//
// A remote build context is the daemon's to fetch, but it doesn't excuse the
// build's other local inputs: additional_contexts, an absolute dockerfile and
// SSH key paths (each comma-separated member) are checked, cwd:// and
// oci-layout:// values count as local paths, and a local cache_from or cache_to
// (type=local src= or dest=) is refused.
//
// Deliberately not checked: bind mount sources (they reach the daemon through
// the Docker API, where Sockguard's policy applies), the remote context itself,
// and image-only services.
// build.ssh entries without a path forward an SSH agent (the default one is
// the agent process's own SSH_AUTH_SOCK). That is a separate question from
// file containment, so only explicit key paths are checked here.
//
// Every operation loads the project, so every operation is guarded. Any load
// error, size cap or loader panic is a refusal with a generic reason.
func (cm *ComposeManager) guardComposeInputs(ctx context.Context, req ComposeRequest, env []string, nameFor func([]string) (string, error)) (*composePlan, error) {
	return cm.guardComposeInputsPinned(ctx, req, env, nil, func(_ *composeGuard, files []string) (string, error) {
		return nameFor(files)
	})
}

// guardComposeInputsPinned uses the directory Execute opened where it can be
// named by descriptor. The sandboxed loader opens only its permitted stack.
func (cm *ComposeManager) guardComposeInputsPinned(ctx context.Context, req ComposeRequest, env []string, stack *os.File, nameFor composeNameFor) (*composePlan, error) {
	var drydock string
	var unread error
	if !req.ClearEnvFile {
		p, err := cm.statRootedEnvFile(effectiveStackDir(req))
		switch {
		case err == nil:
			drydock = p
		case readFailed(err):
			unread = err
		}
	}
	plan, err := cm.guardLoad(ctx, effectiveStackDir(req), drydock, env, stack, false, nameFor)
	markUnread(plan, err, unread)
	return plan, err
}

func (cm *ComposeManager) guardLoad(ctx context.Context, stackDir, drydock string, env []string, pinned *os.File, confined bool, nameFor composeNameFor) (plan *composePlan, err error) {
	stacksDir, stackPath, err := cm.resolveStackRootRelative(stackDir)
	if err != nil {
		return nil, refuseFinal("the stack directory is not valid")
	}
	stackAbs := filepath.Join(stacksDir, stackPath)
	loadDir := stackAbs
	if pinned != nil {
		if path := pinnedLoadDir(pinned); path != "" {
			loadDir = path
		}
	}
	g := &composeGuard{projectDir: loadDir, real: stackAbs, classic: classicBuilder(env)}
	// Deferred before the recover below, so it sees that refusal too.
	defer func() { markUnread(plan, err, g.unread) }()
	if confined {
		g.root = g.evalSymlinks(loadDir)
		g.stack, err = os.OpenRoot(g.root)
	} else {
		g.stacksDir = stacksDir
		g.physicalStacks = g.evalSymlinks(g.stacksDir)
		g.stacks, err = os.OpenRoot(g.physicalStacks)
		if err != nil {
			return nil, refuseFinal("the stacks directory could not be opened")
		}
		defer func() { _ = g.stacks.Close() }()
		if loadDir != stackAbs {
			g.root = g.evalSymlinks(loadDir)
			g.stack, err = os.OpenRoot(loadDir)
		} else {
			scope := composeGuard{projectDir: g.stacksDir, root: g.physicalStacks, stack: g.stacks}
			links := 0
			rel, resolveErr := scope.resolve(".", stackPath, false, &links)
			if resolveErr != nil {
				return nil, refuseFinal("the stack directory does not exist or is outside the stacks directory")
			}
			g.root = filepath.Join(g.physicalStacks, rel)
			g.stack, err = g.stacks.OpenRoot(rel)
		}
	}
	if err != nil {
		return nil, refuseFinal("the stack directory does not exist")
	}
	defer func() { _ = g.stack.Close() }()
	if guardLoadHook != nil {
		guardLoadHook()
	}

	defer func() {
		// compose-go decodes untrusted YAML. A panic in it is a refusal, not a
		// crashed agent.
		if r := recover(); r != nil {
			plan, err = nil, refuse("the compose project could not be loaded")
		}
	}()

	envMap := envMapOf(env)
	envFiles, err := g.selectEnvFiles(g.load(drydock), envMap)
	if err != nil {
		return nil, err
	}

	// A plan with no env files tells the child not to discover one (childEnv),
	// so the guard loads the project with that same setting: an interpolation
	// of COMPOSE_DISABLE_ENV_FILE then resolves identically in both.
	if len(envFiles) == 0 {
		envMap[consts.ComposeDisableDefaultEnvFile] = "true"
	}

	po, err := cli.NewProjectOptions(nil, cli.WithEnv(envSliceOf(envMap)), cli.WithWorkingDirectory(g.projectDir))
	if err != nil {
		return nil, refuse("the compose project could not be loaded")
	}
	po.EnvFiles = envFiles
	if err := cli.WithDotEnv(po); err != nil {
		return nil, refuseRead("an env file could not be read", err)
	}

	files, err := g.selectComposeFiles(po.Environment)
	if err != nil {
		return nil, err
	}
	po.ConfigPaths = files

	// The project name comes from the files just validated, so a file the
	// guard did not select is never read for it.
	projectName, err := nameFor(g, files)
	if err != nil {
		return nil, err
	}

	for _, opt := range []cli.ProjectOptionsFn{
		// Every service, so a service gated behind a profile is checked before
		// "up <service>" can start it.
		cli.WithProfiles([]string{"*"}),
		cli.WithName(projectName),
		cli.WithoutEnvironmentResolution,
		cli.WithoutLabelsResolution,
		cli.WithLoadOptions(g.observeDeclarations),
	} {
		if err := opt(po); err != nil {
			return nil, refuseRead("the compose project could not be loaded", err)
		}
	}

	project, loadErr := po.LoadProject(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A declaration the loader choked on can be the very thing that's out of
	// bounds, so the more specific reason wins over "could not be loaded".
	if g.violation != nil {
		return nil, g.violation
	}
	if err := g.checkOpenedFiles(); err != nil {
		return nil, err
	}
	if loadErr != nil {
		return nil, refuseRead("the compose project could not be loaded", loadErr)
	}
	if err := g.checkProject(project); err != nil {
		return nil, err
	}
	return &composePlan{
		projectDir:  stackAbs,
		projectName: projectName,
		files:       g.reportAll(files),
		envFiles:    g.reportAll(envFiles),
		explicit:    true,
	}, nil
}

// guardLoadHook, when set, runs in guardLoad once the guard has chosen where it
// reads from and before it reads anything. Tests use it to change the stack's
// pathname while the guard runs. Nothing outside tests assigns it.
var guardLoadHook func()

// guardReadlink reads a link in a stack, a variable so tests can fail it the
// way a bad disk does.
var guardReadlink = (*os.Root).Readlink

type composeGuard struct {
	// projectDir is the stack directory the guard reads through: the lexical
	// stack directory, as --project-directory gets it, or the pinned descriptor's
	// /proc path.
	projectDir string
	// real is the stack's own path when projectDir is a descriptor path ("" or
	// equal to projectDir otherwise). The plan reports paths under it.
	real string
	// root is projectDir with symlinks resolved: the containment boundary.
	root           string
	stack          *os.Root
	stacksDir      string
	physicalStacks string
	stacks         *os.Root

	// classic is set when the docker CLI will build with the classic builder
	// (DOCKER_BUILDKIT=0) instead of BuildKit. Buildx's own inputs, such as a
	// cwd:// Dockerfile, are not read then.
	classic bool

	// violation is the first out-of-bounds declaration seen while loading.
	violation error
	// refs are the relative include and extends declarations seen while
	// loading, kept to work out afterwards which files the loader opened.
	refs []guardRef
	// unread is the first of the guard's own reads that failed (see
	// readFailed). Several are swallowed where they happen, and whatever was
	// concluded without them is no verdict on the files.
	unread error
}

func (g *composeGuard) note(err error) {
	if g.unread == nil && readFailed(err) {
		g.unread = err
	}
}

func (g *composeGuard) evalSymlinks(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		g.note(err)
		return path
	}
	return resolved
}

type refKind int

const (
	refIncludePath refKind = iota
	refIncludeDir
	refIncludeEnv
	refExtendsFile
)

func (k refKind) key() string {
	switch k {
	case refIncludePath:
		return "include.path"
	case refIncludeDir:
		return "include.project_directory"
	case refIncludeEnv:
		return "include.env_file"
	default:
		return "extends.file"
	}
}

type guardRef struct {
	kind  refKind
	value string
}

var errOutsideComposeStack = errors.New("path outside the compose stack")

func (g *composeGuard) relative(p string) (string, error) {
	return localComposePath(p, g.projectDir, g.root, g.real)
}

// load maps a path under the stack's own path to the same location under the
// directory the guard reads through. Other paths are returned as they are.
func (g *composeGuard) load(p string) string {
	return rebase(p, g.real, g.projectDir)
}

// report maps a path under the directory the guard read through back to the
// stack's own path, for the plan Compose is run with.
func (g *composeGuard) report(p string) string {
	return rebase(p, g.projectDir, g.real)
}

func (g *composeGuard) reportAll(paths []string) []string {
	if len(paths) == 0 || g.real == "" || g.real == g.projectDir {
		return paths
	}
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = g.report(p)
	}
	return out
}

// rebase returns p moved from under from to under to, or p unchanged when it
// isn't under from or either root is empty.
func rebase(p, from, to string) string {
	if p == "" || from == "" || to == "" || from == to || !filepath.IsAbs(p) {
		return p
	}
	rel, err := localComposePath(p, from)
	if err != nil {
		return p
	}
	return filepath.Join(to, rel)
}

func localComposePath(p string, bases ...string) (string, error) {
	for _, base := range bases {
		rel, err := filepath.Rel(base, p)
		if err == nil && filepath.IsLocal(rel) {
			return rel, nil
		}
	}
	return "", errOutsideComposeStack
}

// resolve checks each existing component within the open stack. For a missing
// suffix it still validates containment of the existing prefix. Readlink lets
// us accept absolute symlinks into the stack even though os.Root rejects them
// when following them automatically.
func (g *composeGuard) resolve(base, path string, allowMissing bool, links *int) (string, error) {
	if len(path) >= guardMaxLstatPath {
		return "", errOutsideComposeStack
	}
	for path != "" {
		var part string
		part, path, _ = strings.Cut(path, string(filepath.Separator))
		switch part {
		case "", ".":
			continue
		case "..":
			if base == "." {
				return "", errOutsideComposeStack
			}
			base = filepath.Dir(base)
			continue
		}
		next := filepath.Join(base, part)
		info, err := g.stack.Lstat(next)
		if allowMissing && errors.Is(err, os.ErrNotExist) {
			rest := filepath.Join(next, path)
			if !filepath.IsLocal(rest) {
				return "", errOutsideComposeStack
			}
			return rest, nil
		}
		if err != nil {
			g.note(err)
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			base = next
			continue
		}
		(*links)++
		if *links > 40 {
			return "", errOutsideComposeStack
		}
		target, err := guardReadlink(g.stack, next)
		if err != nil {
			g.note(err)
			return "", err
		}
		if filepath.IsAbs(target) {
			target, err = g.absoluteLinkPath(target)
			if err != nil {
				return "", err
			}
			base = "."
		}
		base, err = g.resolve(base, target, false, links)
		if err != nil {
			return "", errOutsideComposeStack
		}
	}
	return base, nil
}

// absoluteLinkPath keeps the spelling after the root prefix. Cleaning it
// would apply ".." before following other symlinks in the link target.
func (g *composeGuard) absoluteLinkPath(target string) (string, error) {
	sep := string(filepath.Separator)
	for _, base := range []string{g.projectDir, g.root, g.real} {
		if base == "" {
			continue
		}
		if target == base {
			return ".", nil
		}
		if rel, ok := strings.CutPrefix(target, strings.TrimSuffix(base, sep)+sep); ok {
			return rel, nil
		}
	}
	return "", errOutsideComposeStack
}

func (g *composeGuard) within(p string) bool {
	rel, err := g.relative(p)
	if err != nil {
		return false
	}
	links := 0
	_, err = g.resolve(".", rel, true, &links)
	return err == nil
}

func (g *composeGuard) stat(p string) (os.FileInfo, error) {
	rel, err := g.relative(p)
	if err != nil {
		return nil, err
	}
	links := 0
	resolved, err := g.resolve(".", rel, false, &links)
	if err != nil {
		return nil, err
	}
	info, err := g.stack.Stat(resolved)
	g.note(err)
	return info, err
}

func (g *composeGuard) lstat(p string) (os.FileInfo, error) {
	rel, err := g.relative(p)
	if err != nil {
		return nil, err
	}
	if rel == "." {
		if g.stacks != nil && (g.real == "" || g.real == g.projectDir) && p == g.projectDir && p != g.root {
			rel, err := localComposePath(p, g.stacksDir, g.physicalStacks)
			if err != nil {
				return nil, err
			}
			return g.noted(g.stacks.Lstat(rel))
		}
		return g.noted(g.stack.Lstat(rel))
	}
	links := 0
	parent, err := g.resolve(".", filepath.Dir(rel), false, &links)
	if err != nil {
		return nil, err
	}
	return g.noted(g.stack.Lstat(filepath.Join(parent, filepath.Base(rel))))
}

func (g *composeGuard) noted(info os.FileInfo, err error) (os.FileInfo, error) {
	g.note(err)
	return info, err
}

func (g *composeGuard) regularFileWithinCap(p string) bool {
	info, err := g.stat(p)
	return err == nil && info.Mode().IsRegular() && info.Size() <= guardMaxFileBytes
}

// selectEnvFiles picks the env files Compose reads, the way the subprocess
// does: the stack's .env.drydock when buildCommand passes it, else the
// COMPOSE_ENV_FILES list from the process environment (when it names at least
// one file), else nothing when COMPOSE_DISABLE_ENV_FILE is true, else the
// project directory's .env. The returned paths are absolute and are passed to
// the subprocess as --env-file. When the list is empty the subprocess is told
// not to look for a default env file itself (see composePlan.envFiles).
func (g *composeGuard) selectEnvFiles(drydock string, env map[string]string) ([]string, error) {
	var (
		files []string
		key   = "env file"
	)
	// The CLI splits COMPOSE_ENV_FILES on commas and drops empty entries, so
	// "," is an empty list, and an empty list means the default rules below,
	// the same as an unset variable.
	var listed []string
	for _, f := range strings.Split(env["COMPOSE_ENV_FILES"], ",") {
		if f == "" {
			continue
		}
		if !filepath.IsAbs(f) {
			f = filepath.Join(g.projectDir, f)
		}
		listed = append(listed, g.load(f))
	}
	switch {
	case drydock != "":
		files = []string{drydock}
	case len(listed) > 0:
		key = "COMPOSE_ENV_FILES"
		files = listed
	default:
		if v, ok := env[consts.ComposeDisableDefaultEnvFile]; ok {
			disabled, err := strconv.ParseBool(v)
			if err != nil {
				return nil, refuse(consts.ComposeDisableDefaultEnvFile + " is not a boolean")
			}
			if disabled {
				return nil, nil
			}
		}
		def := filepath.Join(g.projectDir, ".env")
		if info, err := g.stat(def); errors.Is(err, errOutsideComposeStack) || (err == nil && !info.IsDir()) {
			files = []string{def}
		}
	}
	for _, f := range files {
		if !g.within(f) {
			return nil, refuse(key + " references a path outside the stack directory")
		}
		if !g.regularFileWithinCap(f) {
			return nil, refuse(key + " is not a readable file within the size limit")
		}
	}
	return files, nil
}

// selectComposeFiles picks the compose files the subprocess loads: the
// COMPOSE_FILE list (process environment or env files) resolved against the
// project directory, else the project directory's own default base file and
// override file. Compose's upward search for a default file is deliberately
// not followed: a stack with no compose file in its own directory is refused,
// and the files returned here are passed to the subprocess with -f so it
// can't find a different one.
func (g *composeGuard) selectComposeFiles(env types.Mapping) ([]string, error) {
	var files []string
	if v := env[consts.ComposeFilePath]; v != "" {
		sep := env[consts.ComposePathSeparator]
		if sep == "" {
			sep = string(os.PathListSeparator)
		}
		for _, f := range strings.Split(v, sep) {
			switch {
			case f == "":
				continue
			case f == "-" || isRemoteRef(f):
				return nil, refuse("COMPOSE_FILE references a remote source")
			case !filepath.IsAbs(f):
				f = filepath.Join(g.projectDir, f)
			}
			files = append(files, g.load(filepath.Clean(f)))
		}
	} else {
		for _, group := range [][]string{composeBaseFiles, composeOverrideFiles} {
			for _, name := range group {
				if info, err := g.stat(filepath.Join(g.projectDir, name)); errors.Is(err, errOutsideComposeStack) || (err == nil && !info.IsDir()) {
					files = append(files, filepath.Join(g.projectDir, name))
					break
				}
			}
		}
	}
	if len(files) == 0 {
		return nil, refuse("the stack directory has no compose file")
	}
	for _, f := range files {
		if !g.within(f) {
			return nil, refuse("COMPOSE_FILE references a path outside the stack directory")
		}
		if !g.regularFileWithinCap(f) {
			return nil, refuse("a compose file is not a readable file within the size limit")
		}
	}
	return files, nil
}

// observeDeclarations hooks the loader's interpolation step, which sees every
// include and extends declaration in every file it opens, after variable
// substitution and before the loader acts on it. That is the only point
// before the loader reads an included file or its env files. Remote
// references and absolute paths outside the stack directory are refused
// there. Relative values depend on the directory of the file that declares
// them, which the hook doesn't see, so they are recorded and checked once the
// load is done (checkOpenedFiles).
func (g *composeGuard) observeDeclarations(o *loader.Options) {
	if o.Interpolate == nil {
		o.Interpolate = &interpolation.Options{}
	}
	if o.Interpolate.TypeCastMapping == nil {
		o.Interpolate.TypeCastMapping = map[tree.Path]interpolation.Cast{}
	}
	list := tree.PathMatchList
	for path, kind := range map[tree.Path]refKind{
		tree.NewPath("include", list):                                  refIncludePath,
		tree.NewPath("include", list, "path"):                          refIncludePath,
		tree.NewPath("include", list, "path", list):                    refIncludePath,
		tree.NewPath("include", list, "project_directory"):             refIncludeDir,
		tree.NewPath("include", list, "env_file"):                      refIncludeEnv,
		tree.NewPath("include", list, "env_file", list):                refIncludeEnv,
		tree.NewPath("services", tree.PathMatchAll, "extends", "file"): refExtendsFile,
		tree.NewPath("jobs", tree.PathMatchAll, "extends", "file"):     refExtendsFile,
	} {
		o.Interpolate.TypeCastMapping[path] = func(value string) (any, error) {
			if err := g.observe(kind, value); err != nil {
				if g.violation == nil {
					g.violation = err
				}
				return nil, err
			}
			return value, nil
		}
	}
}

func (g *composeGuard) observe(kind refKind, value string) error {
	if value == "" || (kind == refIncludeEnv && value == "/dev/null") {
		return nil
	}
	if kind != refIncludeDir && isRemoteRef(value) {
		return refuse(strings.SplitN(kind.key(), ".", 2)[0] + " references a remote source")
	}
	if filepath.IsAbs(value) {
		if !g.within(value) {
			return refuseOutside(kind.key(), "", "")
		}
		return nil
	}
	// "~" and "~/x" are the agent's home for extends.file and a literal
	// directory name for the rest. Both readings must stay inside.
	if home := paths.ExpandUser(value); home != value && !g.within(home) {
		return refuseOutside(kind.key(), "", "")
	}
	g.refs = append(g.refs, guardRef{kind: kind, value: value})
	return nil
}

// checkOpenedFiles works out where the relative include and extends
// declarations point, to refuse any that open a file or directory outside the
// stack directory. A relative value resolves against the project directory of
// the file that declares it: the stack directory for the stack's own files, the
// including entry's directory for an included file, the extended file's
// directory for an extended one. Those directories are each the stack
// directory or the directory of a file reached from it, so every value is
// tried against the stack directory and the directory of every file found so
// far, to a fixed point. A candidate that lands outside counts only when
// something exists there or we cannot safely check it within the configured
// stacks directory. This allows "../base.yaml" from a subdirectory when the
// other candidate is missing in the stacks directory.
func (g *composeGuard) checkOpenedFiles() error {
	bases := []string{g.projectDir}
	seen := map[string]bool{g.projectDir: true}
	add := func(dir string) {
		if !seen[dir] {
			seen[dir] = true
			bases = append(bases, dir)
			// compose-go drops the error from its lookup of an included
			// project's default .env. Look again so a failed one is noted.
			_, _ = g.stat(filepath.Join(dir, ".env"))
		}
	}
	var outside, matched []bool
	if g.stacks == nil {
		outside = make([]bool, len(g.refs))
		matched = make([]bool, len(g.refs))
	}
	for {
		before := len(bases)
		for i, ref := range g.refs {
			for _, base := range bases[:before] {
				cand := filepath.Join(base, ref.value)
				if !g.within(cand) {
					// A confined load cannot access an alternate candidate outside
					// the stack. If it needs that file, the loader returns an error.
					if g.stacks == nil {
						outside[i] = true
						continue
					}
					if g.real != g.projectDir {
						rel, err := filepath.Rel(g.projectDir, cand)
						if err != nil {
							return refuseOutside(ref.kind.key(), "", "")
						}
						cand = filepath.Join(g.real, rel)
					}
					rel, err := localComposePath(cand, g.stacksDir, g.physicalStacks)
					if err != nil {
						return refuseOutside(ref.kind.key(), "", "")
					}
					if _, err := g.noted(g.stacks.Lstat(rel)); !errors.Is(err, os.ErrNotExist) {
						return refuseOutside(ref.kind.key(), "", "")
					}
					continue
				}
				info, err := g.stat(cand)
				switch {
				case err != nil:
				case matched != nil && ref.kind == refIncludeEnv && info.Mode().IsRegular():
					// Relative include env files must exist for Compose to load.
					// The confined loader checks the actual path it opens.
					matched[i] = true
				case ref.kind == refIncludeDir && info.IsDir():
					if matched != nil {
						matched[i] = true
					}
					add(cand)
				case (ref.kind == refIncludePath || ref.kind == refExtendsFile) && info.Mode().IsRegular():
					if matched != nil {
						matched[i] = true
					}
					if info.Size() > guardMaxFileBytes {
						return refuse("a compose file is larger than the size limit")
					}
					add(filepath.Dir(cand))
				}
			}
		}
		if len(bases) > guardMaxBases {
			return refuse("the include and extends graph is too large")
		}
		if len(bases) == before {
			for i, candidate := range outside {
				if candidate && !matched[i] {
					return refuseOutside(g.refs[i].kind.key(), "", "")
				}
			}
			return nil
		}
	}
}

// checkProject walks the resolved project model.
func (g *composeGuard) checkProject(p *types.Project) error {
	services := p.AllServices()
	for _, name := range sortedKeys(services) {
		svc := services[name]
		if svc.Provider != nil {
			return refuse(fmt.Sprintf("service %q uses a provider", name))
		}
		if err := g.checkContainer("service", name, svc.ContainerSpec); err != nil {
			return err
		}
		for _, hook := range svc.PreStart {
			if err := g.checkContainer("service", name, hook.ContainerSpec); err != nil {
				return err
			}
		}
		if err := g.checkBuild("service", name, svc.Build); err != nil {
			return err
		}
		if svc.Develop != nil {
			for _, watch := range svc.Develop.Watch {
				if err := g.checkPath("develop.watch", "service", name, watch.Path); err != nil {
					return err
				}
			}
		}
	}
	jobs := p.AllJobs()
	for _, name := range sortedKeys(jobs) {
		job := jobs[name]
		if err := g.checkContainer("job", name, job.ContainerSpec); err != nil {
			return err
		}
		if err := g.checkBuild("job", name, job.Build); err != nil {
			return err
		}
	}
	for _, name := range sortedKeys(p.Secrets) {
		if err := g.checkPath("secrets."+name+".file", "", "", p.Secrets[name].File); err != nil {
			return err
		}
	}
	for _, name := range sortedKeys(p.Configs) {
		if err := g.checkPath("configs."+name+".file", "", "", p.Configs[name].File); err != nil {
			return err
		}
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// checkPath refuses an absolute path outside the stack directory. The loader
// has already made every path of the model absolute and cleaned.
func (g *composeGuard) checkPath(key, what, name, p string) error {
	if p == "" || g.within(p) {
		return nil
	}
	return refuseOutside(key, what, name)
}

func (g *composeGuard) checkContainer(what, name string, spec types.ContainerSpec) error {
	for _, f := range spec.EnvFiles {
		if err := g.checkFilePath("env_file", what, name, f.Path); err != nil {
			return err
		}
	}
	for _, f := range spec.LabelFiles {
		if err := g.checkFilePath("label_file", what, name, f); err != nil {
			return err
		}
	}
	return nil
}

// checkFilePath is checkPath for a file Compose opens with the absolute
// spelling the model keeps. The guard cleans a path lexically before it
// resolves symlinks, but the kernel resolves ".." after the link before it, so
// a symlink followed by ".." names a different file for each. That path is
// refused as ambiguous.
func (g *composeGuard) checkFilePath(key, what, name, p string) error {
	if dotDotAfterSymlink(p, g.lstat) {
		return refuse(fmt.Sprintf("%s of %s %q has a path with a symlink followed by \"..\", which is ambiguous", key, what, name))
	}
	return g.checkPath(key, what, name, p)
}

// dotDotAfterSymlink reports whether any ".." in the absolute path p would
// step up from a symlink, going by the path's own spelling.
func dotDotAfterSymlink(p string, lstat func(string) (os.FileInfo, error)) bool {
	if !filepath.IsAbs(p) {
		return false
	}
	vol := filepath.VolumeName(p)
	rest := strings.TrimPrefix(p, vol)
	if !hasDotDotComponent(rest) {
		return false
	}
	sep := string(filepath.Separator)
	// kept is the text of the path kept so far, spelled as given, and ends
	// holds where each kept component stops in it. One buffer and one offset
	// per component keep the memory linear in the path's length.
	kept := make([]byte, 0, len(p))
	kept = append(kept, vol...)
	ends := make([]int, 0, 16)
	for rest != "" {
		var elem string
		elem, rest, _ = strings.Cut(rest, sep)
		switch elem {
		case "", ".":
		case "..":
			if len(ends) == 0 {
				continue
			}
			top := kept[:ends[len(ends)-1]]
			ends = ends[:len(ends)-1]
			// A path past the OS limit can't be a symlink: Lstat fails on it.
			if len(top) < guardMaxLstatPath {
				if info, err := lstat(string(top)); (err == nil && info.Mode()&os.ModeSymlink != 0) || errors.Is(err, errOutsideComposeStack) {
					return true
				}
			}
			if len(ends) == 0 {
				kept = kept[:len(vol)]
			} else {
				kept = kept[:ends[len(ends)-1]]
			}
		default:
			kept = append(kept, sep...)
			kept = append(kept, elem...)
			ends = append(ends, len(kept))
		}
	}
	return false
}

// hasDotDotComponent reports whether any component of p is "..". It doesn't
// allocate.
func hasDotDotComponent(p string) bool {
	sep := string(filepath.Separator)
	for p != "" {
		var elem string
		elem, p, _ = strings.Cut(p, sep)
		if elem == ".." {
			return true
		}
	}
	return false
}

// buildRef is how Compose and Buildx read one build context value.
type buildRef struct {
	// path is the local directory the value names, "" when the daemon or
	// another build resolves it.
	path string
	// dockerfileBase is set when a relative dockerfile is joined onto path.
	dockerfileBase bool
	// unresolved marks a plain relative value the loader should have made
	// absolute, so its meaning is unknown.
	unresolved bool
}

// classifyBuildRef sorts a build context value the way Compose v5's bake
// path does (localBuildPaths): cwd:// and oci-layout:// name local
// directories, service:, target: and docker-image: name another build or an
// image, and URLs and git references are fetched by the daemon. Anything else
// is a local path.
func (g *composeGuard) classifyBuildRef(v string) buildRef {
	switch {
	case strings.HasPrefix(v, "cwd://"):
		return buildRef{path: g.absFromProject(strings.TrimPrefix(v, "cwd://")), dockerfileBase: true}
	case strings.HasPrefix(v, "oci-layout://"):
		return buildRef{path: g.absFromProject(ociLayoutPath(strings.TrimPrefix(v, "oci-layout://")))}
	case strings.HasPrefix(v, types.ServicePrefix), strings.HasPrefix(v, "target:"), strings.HasPrefix(v, "docker-image:"), isRemoteRef(v):
		return buildRef{}
	}
	return buildRef{path: v, unresolved: true}
}

// absFromProject resolves a relative local value against the project
// directory, which is where the subprocess runs.
func (g *composeGuard) absFromProject(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(g.projectDir, p)
}

func (g *composeGuard) checkBuild(what, name string, b *types.BuildConfig) error {
	if b == nil {
		return nil
	}
	var ctxRef buildRef
	switch ctx := b.Context; {
	case ctx == "":
		ctxRef = buildRef{path: g.projectDir, dockerfileBase: true}
	case filepath.IsAbs(ctx):
		ctxRef = buildRef{path: ctx, dockerfileBase: true}
	default:
		// The loader leaves only remote forms and the Buildx cwd:// and
		// oci-layout:// schemes unresolved. A remote context is the daemon's to
		// fetch, but the other inputs below are still read by the agent.
		ctxRef = g.classifyBuildRef(ctx)
		if ctxRef.unresolved {
			return refuseOutside("build.context", what, name)
		}
	}
	if ctxRef.path != "" {
		if err := g.checkPath("build.context", what, name, ctxRef.path); err != nil {
			return err
		}
	}
	// The loader doesn't resolve dockerfile: Compose joins it onto the context.
	if df := b.Dockerfile; df != "" && b.DockerfileInline == "" {
		switch {
		case filepath.IsAbs(df):
			if err := g.checkPath("build.dockerfile", what, name, df); err != nil {
				return err
			}
		case ctxRef.path != "" && ctxRef.dockerfileBase:
			if err := g.checkPath("build.dockerfile", what, name, filepath.Join(ctxRef.path, df)); err != nil {
				return err
			}
		case ctxRef.path == "" && !g.classic && strings.HasPrefix(df, "cwd://"):
			// A remote context leaves a relative Dockerfile to the remote, but
			// Compose forwards a cwd:// one and Buildx reads it from the working
			// directory. The classic builder has no such scheme.
			if err := g.checkPath("build.dockerfile", what, name, g.absFromProject(strings.TrimPrefix(df, "cwd://"))); err != nil {
				return err
			}
		}
	}
	for _, k := range sortedKeys(b.AdditionalContexts) {
		v := b.AdditionalContexts[k]
		if v == "" {
			continue
		}
		ref := buildRef{path: v}
		if !filepath.IsAbs(v) {
			ref = g.classifyBuildRef(v)
			if ref.unresolved {
				return refuseOutside("build.additional_contexts", what, name)
			}
		}
		if ref.path != "" {
			if err := g.checkPath("build.additional_contexts", what, name, ref.path); err != nil {
				return err
			}
		}
	}
	for _, key := range b.SSH {
		// Compose hands each comma-separated member to Buildx as its own path.
		for _, member := range strings.Split(key.Path, ",") {
			if member == "" {
				continue
			}
			if err := g.checkPath("build.ssh", what, name, g.absFromProject(member)); err != nil {
				return err
			}
		}
	}
	for _, c := range []struct{ key, attr string }{{"build.cache_from", "src"}, {"build.cache_to", "dest"}} {
		list := b.CacheFrom
		if c.attr == "dest" {
			list = b.CacheTo
		}
		for _, entry := range list {
			if localCacheEntry(entry, c.attr) {
				return refuse(fmt.Sprintf("%s of %s %q uses a local cache directory (type=local %s=), which the stack guard can't confine", c.key, what, name, c.attr))
			}
		}
	}
	return nil
}

var (
	// Unanchored on purpose: Buildx and Compose test the text after the last
	// separator with the unanchored reference.DigestRegexp and TagRegexp, so a
	// suffix that merely contains a tag ("v1!", "two words") is stripped, and the
	// directory they open is the shorter one.
	ociDigestSuffix = regexp.MustCompile(`[A-Za-z][A-Za-z0-9]*(?:[-_+.][A-Za-z][A-Za-z0-9]*)*:[0-9a-fA-F]{32,}`)
	ociTagSuffix    = regexp.MustCompile(`[\w][\w.-]{0,127}`)
)

// ociLayoutPath strips the optional ":tag" and "@digest" from an oci-layout://
// value, leaving the directory path, the way Compose v5.8.1 does.
func ociLayoutPath(p string) string {
	if i := strings.LastIndex(p, "@"); i >= 0 && ociDigestSuffix.MatchString(p[i+1:]) {
		p = p[:i]
	}
	if i := strings.LastIndex(p, ":"); i >= 0 && !isWindowsDrivePath(p, i) && ociTagSuffix.MatchString(p[i+1:]) {
		p = p[:i]
	}
	return p
}

func isWindowsDrivePath(p string, colon int) bool {
	if colon != 1 || len(p) < 3 || (p[2] != '/' && p[2] != '\\') {
		return false
	}
	c := p[0]
	return ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}

// classicBuilder reports whether env makes the docker CLI build with the
// classic builder. The CLI uses the classic builder only when DOCKER_BUILDKIT
// is set to a value strconv.ParseBool reads as false. An unset, empty or
// unparsable value leaves BuildKit (an unparsable one fails the build), so
// those keep Buildx's inputs checked.
func classicBuilder(env []string) bool {
	v := envMapOf(env)["DOCKER_BUILDKIT"]
	if v == "" {
		return false
	}
	enabled, err := strconv.ParseBool(v)
	return err == nil && !enabled
}

// localCacheEntry reports whether a cache_from or cache_to entry is a local
// cache with the given attribute (src for imports, dest for exports). Entries
// are CSV like Buildx reads them. An entry that doesn't parse is treated as
// local when it says so, rather than trusted.
//
// Buildx keeps the last "type", so "type=local,dest=cache,type=registry,ref=x"
// is a registry cache and the dest is never used. The type is read twice, as
// written and with the padding Buildx's older parsers trimmed (" type"), and
// either reading that ends up local counts. Any non-empty occurrence of the
// attribute counts, so a repeated "dest=" can't hide an earlier one.
func localCacheEntry(entry, attr string) bool {
	r := csv.NewReader(strings.NewReader(entry))
	r.LazyQuotes = true
	fields, err := r.Read()
	if err != nil {
		fields = strings.Split(entry, ",")
	}
	var exactType, trimmedType string
	var hasAttr bool
	for _, f := range fields {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, "\" \t")
		if strings.ToLower(k) == "type" {
			exactType = v
		}
		switch strings.ToLower(strings.Trim(k, "\" \t")) {
		case "type":
			trimmedType = v
		case attr:
			hasAttr = hasAttr || v != ""
		}
	}
	return hasAttr && (strings.EqualFold(exactType, "local") || strings.EqualFold(trimmedType, "local"))
}

// isRemoteRef reports whether v names something Compose fetches rather than
// reads from disk: a URL or git or OCI reference. It mirrors the references
// the Compose CLI's git and OCI loaders accept for include, extends and
// COMPOSE_FILE, including the scheme-less github.com form and a ".git"
// suffix, so a value the CLI would fetch is never mistaken for a local path.
func isRemoteRef(v string) bool {
	lower := strings.ToLower(v)
	if strings.Contains(lower, "://") || strings.HasPrefix(lower, "git@") || strings.HasPrefix(lower, "github.com/") {
		return true
	}
	base, _, _ := strings.Cut(lower, "#")
	return strings.HasSuffix(base, ".git")
}

func envMapOf(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			m[k] = v
		}
	}
	return m
}

func envSliceOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}
