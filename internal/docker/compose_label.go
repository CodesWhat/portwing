// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/compose-spec/compose-go/v2/consts"

	applog "github.com/codeswhat/portwing/internal/log"
)

// Label mode runs a Compose operation on a stack the input guard refused,
// without handing Compose any of the stack's files. Compose is given only
// "-p <project>", so it rebuilds the project from the labels on the containers,
// networks and volumes it created and never loads a model: no compose file, no
// env_file, no interpolation. That lets an operator stop, inspect and remove a
// stack whose files reference something outside the stack directory (a stack
// deployed by an earlier Portwing, or one edited by hand) without the guard
// having to read them first. Nothing that creates or changes a container is
// allowed: up and pull stay refused. The labels carry no lifecycle hooks, so
// post_start and pre_stop don't run. A final refusal (see composeInputError)
// never falls back here.

// labelModeOps are the operations label mode may run. Each acts on containers
// that already exist and loads no project model when given -p and no file.
var labelModeOps = map[string]bool{
	"down":    true,
	"stop":    true,
	"start":   true,
	"restart": true,
	"ps":      true,
	"logs":    true,
}

// labelScrubEnv are the Compose variables that select files, env files,
// profiles or the project, removed from a label-mode child's environment. An
// explicit COMPOSE_FILE makes Compose load that file even under -p.
var labelScrubEnv = []string{
	"COMPOSE_FILE",
	"COMPOSE_PATH_SEPARATOR",
	"COMPOSE_ENV_FILES",
	"COMPOSE_PROFILES",
	"COMPOSE_PROJECT_NAME",
}

// labelModeEligible reports whether a refused request may fall back to label
// mode: a teardown or read operation that carries nothing to write. A request
// with files, env vars, an env file removal or registry credentials is an
// update, and an update stays refused.
func labelModeEligible(req ComposeRequest) bool {
	return labelModeOps[req.Operation] &&
		len(req.Files) == 0 && len(req.EnvVars) == 0 &&
		!req.ClearEnvFile && req.RegistryAuth == nil
}

// labelModeEnv is env without the variables Compose reads files or the project
// from, and with the default .env file switched off.
func labelModeEnv(env []string) []string {
	drop := make(map[string]bool, len(labelScrubEnv)+1)
	for _, k := range labelScrubEnv {
		drop[k] = true
	}
	drop[consts.ComposeDisableDefaultEnvFile] = true
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if !drop[key] {
			out = append(out, entry)
		}
	}
	return append(out, consts.ComposeDisableDefaultEnvFile+"=true")
}

// composeProjectNamePattern is what Compose accepts as a project name. A name
// read from a container label must match before it reaches -p.
var composeProjectNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// workingDirIs reports whether a com.docker.compose.project.working_dir label
// names the stack directory, lexically or after resolving symlinks.
func workingDirIs(label, want, wantResolved string) bool {
	if label == "" {
		return false
	}
	dir := filepath.Clean(label)
	return dir == want || evalSymlinksOrSelf(dir) == wantResolved
}

// labelProjectName works out the -p value for a stack by what the daemon
// knows, never by reading the stack's files. It is the project of the containers
// whose working_dir label is the stack directory. With none it refuses: a name
// derived from the directory is only a guess, wrong for a stack deployed under a
// top-level `name:` and possibly another project's, so there is nothing safe to act
// on. It also refuses when the stack's containers belong to more than one
// project, and when any container of the chosen project belongs to a different
// directory, so a request can't act on another stack's project.
func (cm *ComposeManager) labelProjectName(ctx context.Context, projectDir string) (string, error) {
	if cm.lister == nil {
		return "", errors.New("the stack's containers can't be listed to check the project name")
	}
	containers, err := cm.lister.ListContainers(ctx, true)
	if err != nil {
		return "", fmt.Errorf("listing containers to find the project: %w", err)
	}
	want := filepath.Clean(projectDir)
	wantResolved := evalSymlinksOrSelf(want)

	projects := map[string]bool{}
	for _, c := range containers {
		project := c.Labels[composeProjectLabel]
		if project != "" && workingDirIs(c.Labels[composeWorkingDirLabel], want, wantResolved) {
			projects[project] = true
		}
	}
	var name string
	switch len(projects) {
	case 0:
		return "", errors.New("no containers of this stack were found, so there is nothing to act on by label")
	case 1:
		for p := range projects {
			name = p
		}
	default:
		return "", fmt.Errorf("%d Compose projects are labelled with this stack directory", len(projects))
	}
	if !composeProjectNamePattern.MatchString(name) {
		return "", errors.New("the project name on the stack's containers is not a valid Compose project name")
	}

	for _, c := range containers {
		if c.Labels[composeProjectLabel] == name && !workingDirIs(c.Labels[composeWorkingDirLabel], want, wantResolved) {
			return "", errors.New("the project name is used by another stack")
		}
	}
	return name, nil
}

// labelModePlan is the plan that runs req by project label only. cwd is an empty
// private directory the child runs in, so there is no compose.yaml or .env for it
// to find. refused is the guard's refusal that this stands in for.
func (cm *ComposeManager) labelModePlan(ctx context.Context, req ComposeRequest, refused *composeInputError, projectDir, cwd string) (*composePlan, error) {
	// Label mode never removes volumes. down --volumes deletes every volume
	// labelled with the project, and a project name shared with another stack
	// directory would take that stack's data. The collision check below only sees
	// containers, so volumes the other stack kept after its containers went are
	// invisible to it. Without --volumes down leaves volumes alone.
	if req.RemoveVolumes {
		return nil, errors.New("label mode never removes volumes; fix the compose file the guard refused and run down with volumes again")
	}
	// Compose v1 loads a compose file even with -p, and looks for one in the
	// parent directories.
	if major, ok := composePluginMajor(cm.HostInfo().Version); ok && major < 2 {
		return nil, errors.New("it needs Compose v2 or later")
	}
	name, err := cm.labelProjectName(ctx, projectDir)
	if err != nil {
		return nil, err
	}
	// The refusal can name a service or network from the stack's own files. It is
	// cut to the size the loader's refusals are held to and loses its control
	// characters, so the note can't carry a long or escape-laden string into the
	// response.
	reason := applog.SanitizeField(strings.TrimPrefix(refused.msg, "refusing compose input: "), composeLoadMaxRefusal)
	return &composePlan{
		projectDir:  projectDir,
		projectName: name,
		explicit:    true,
		labelMode:   true,
		cwd:         cwd,
		note:        fmt.Sprintf("compose input refused (%s); ran by project label only, so post_start and pre_stop hooks don't run", reason),
	}, nil
}

// labelCwd returns the empty private directory a label-mode child runs in, and
// a func that removes it. Under the sandbox it is a fresh directory inside the
// operation's scratch dir, which the policy already grants; otherwise it is the
// scratch dir of an operation of its own.
func (cm *ComposeManager) labelCwd(op *composeOp) (string, func(), error) {
	if op != nil {
		dir, err := os.MkdirTemp(op.dir, "label-cwd-")
		if err != nil {
			return "", nil, fmt.Errorf("creating the label-mode working directory: %w", err)
		}
		return dir, func() {}, nil
	}
	own, err := newComposeOp(cm.stacksDir)
	if err != nil {
		return "", nil, err
	}
	return own.dir, own.Close, nil
}
