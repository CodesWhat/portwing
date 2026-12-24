// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/compose-spec/compose-go/v2/consts"
)

// labelFuzzStackMarker and labelFuzzLinkMarker at the start of a fuzzed path
// stand for the stack directory and for the same directory reached through a
// symlink. Without them the fuzzer would have to guess a temporary path before
// any matching code ran.
const (
	labelFuzzStackMarker = "@S"
	labelFuzzLinkMarker  = "@L"
)

// labelFuzzLister lists a fixed set of containers. It lives here because
// ClusterFuzzLite builds this file without its sibling test files.
type labelFuzzLister []ContainerJSON

func (l labelFuzzLister) ListContainers(context.Context, bool) ([]ContainerJSON, error) {
	return l, nil
}

// FuzzLabelProjectName gives label mode's project resolution up to three
// containers with arbitrary project and working_dir labels, and a stack
// directory spelled arbitrarily. Whatever the daemon reports about its
// containers is outside the agent's control, so the resolution must hold for
// any label set:
//
//   - it never panics;
//   - a name it returns is a valid Compose project name, belongs to a container
//     whose working_dir is the stack directory by workingDirIs (the comparison
//     production uses), and no container of that project has another directory;
//   - two projects on the stack directory, a project with a container in another
//     directory (or with none recorded), no matching container, and a name
//     Compose would not accept always refuse;
//   - the order the daemon lists the containers in changes nothing;
//   - the plan built from a refusal bounds and cleans the refusal it echoes;
//   - on Compose v1 there is no plan, whatever the labels say.
//
// It also runs labelModeEnv over arbitrary variables: none of the scrubbed
// COMPOSE_* variables survives, DOCKER_HOST and every other entry does, and
// COMPOSE_DISABLE_ENV_FILE=true comes last.
func FuzzLabelProjectName(f *testing.F) {
	world, err := filepath.EvalSymlinks(f.TempDir())
	if err != nil {
		f.Fatal(err)
	}
	stack := filepath.Join(world, "real", "app")
	if err := os.MkdirAll(stack, 0o750); err != nil {
		f.Fatal(err)
	}
	link := filepath.Join(world, "link")
	linked := os.Symlink(filepath.Join(world, "real"), link) == nil

	expand := func(s string) string {
		if rest, ok := strings.CutPrefix(s, labelFuzzStackMarker); ok {
			return stack + rest
		}
		if rest, ok := strings.CutPrefix(s, labelFuzzLinkMarker); ok {
			return filepath.Join(link, "app") + rest
		}
		return s
	}

	// stackArg, then three (project, working_dir) pairs, a refusal, two env entries.
	seeds := [][]string{
		{"", "proj", "@S", "", "", "", "", "env_file references a path outside the stack directory", "PATH=/bin", "DOCKER_HOST=unix:///x.sock"},
		{"", "proj", "@S/", "", "", "", "", "r", "A=1", "B=2"},
		{"", "proj", "@S/.", "", "", "", "", "r", "A=1", "B=2"},
		{"", "proj", "@S/../app", "", "", "", "", "r", "A=1", "B=2"},
		{"", "proj", "@L", "", "", "", "", "r", "A=1", "B=2"},
		{"@L/", "proj", "@S", "", "", "", "", "r", "A=1", "B=2"},
		{"@S/", "proj", "@S", "proj", "@S", "proj", "@S", "r", "A=1", "B=2"},
		{"", "proj", "@S", "other", "@S", "", "", "r", "A=1", "B=2"},
		{"", "proj", "@S", "proj", "/elsewhere", "", "", "r", "A=1", "B=2"},
		{"", "proj", "@S", "proj", "", "", "", "r", "A=1", "B=2"},
		{"", "proj", "@S", "other", "/elsewhere", "", "", "r", "A=1", "B=2"},
		{"", "", "@S", "", "", "", "", "r", "A=1", "B=2"},
		{"", "proj", "", "", "", "", "", "r", "A=1", "B=2"},
		{"", "Proj", "@S", "", "", "", "", "r", "A=1", "B=2"},
		{"", "-proj", "@S", "", "", "", "", "r", "A=1", "B=2"},
		{"", "pro j", "@S", "", "", "", "", "r", "A=1", "B=2"},
		{"", "proj\x00", "@S", "", "", "", "", "r", "A=1", "B=2"},
		{"", "proj", "@S\x00", "", "", "", "", "r", "A=1", "B=2"},
		{"", "pröj", "@S", "", "", "", "", "r", "A=1", "B=2"},
		{"", "proj", "@S/é", "", "", "", "", "r", "A=1", "B=2"},
		{"", "proj", "@S/../..", "proj", "@S", "", "", "r", "A=1", "B=2"},
		{"/", "proj", "/", "", "", "", "", "r", "A=1", "B=2"},
		{".", "proj", ".", "", "", "", "", "r", "A=1", "B=2"},
		{"", "proj", "@S", "", "", "", "", "boom\x1b[31m\ninjected\r\x00" + strings.Repeat("x", 2000), "COMPOSE_FILE=a", "COMPOSE_DISABLE_ENV_FILE=false"},
		{"", "proj", "@S", "", "", "", "", "r", "COMPOSE_PROJECT_NAME", "DOCKER_HOST=unix:///y.sock"},
		{"", "proj", "@S", "", "", "", "", "r", "COMPOSE_ENV_FILES=x", "COMPOSE_PROFILES="},
		{"", "proj", "@S", "", "", "", "", "r", "COMPOSE_PATH_SEPARATOR=;", "COMPOSE_FILEX=1"},
	}
	for _, s := range seeds {
		f.Add(s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9])
	}

	f.Fuzz(func(t *testing.T, stackArg, p1, d1, p2, d2, p3, d3, refusal, env1, env2 string) {
		if !linked && (strings.HasPrefix(stackArg, labelFuzzLinkMarker) || strings.HasPrefix(d1, labelFuzzLinkMarker) ||
			strings.HasPrefix(d2, labelFuzzLinkMarker) || strings.HasPrefix(d3, labelFuzzLinkMarker)) {
			t.Skip("symlinks are not available")
		}
		projectDir := expand(stackArg)
		if projectDir == "" {
			projectDir = stack
		}
		var containers []ContainerJSON
		for _, pair := range [][2]string{{p1, d1}, {p2, d2}, {p3, d3}} {
			if pair[0] == "" && pair[1] == "" {
				containers = append(containers, ContainerJSON{})
				continue
			}
			containers = append(containers, ContainerJSON{Labels: map[string]string{
				composeProjectLabel:    pair[0],
				composeWorkingDirLabel: expand(pair[1]),
			}})
		}

		// HostInfo returns the cached host when no binary is selected.
		cm := &ComposeManager{lister: labelFuzzLister(containers), hostSet: true, host: ComposeHost{Version: "2.29.0"}}
		got, err := cm.labelProjectName(context.Background(), projectDir)

		want := filepath.Clean(projectDir)
		wantResolved := evalSymlinksOrSelf(want)
		onStack := func(c ContainerJSON) bool {
			return workingDirIs(c.Labels[composeWorkingDirLabel], want, wantResolved)
		}
		projects := map[string]bool{}
		for _, c := range containers {
			if p := c.Labels[composeProjectLabel]; p != "" && onStack(c) {
				projects[p] = true
			}
		}
		var only string
		for p := range projects {
			only = p
		}
		collides := func(name string) bool {
			for _, c := range containers {
				if c.Labels[composeProjectLabel] == name && !onStack(c) {
					return true
				}
			}
			return false
		}

		if err != nil {
			if got != "" {
				t.Fatalf("refused with %v but returned the name %q", err, got)
			}
			if len(projects) == 1 && composeProjectNamePattern.MatchString(only) && !collides(only) {
				t.Fatalf("refused (%v) a project %q that is the stack's alone, dir %q", err, only, projectDir)
			}
		} else {
			switch {
			case len(projects) != 1:
				t.Fatalf("returned %q for %d projects on the stack directory %q", got, len(projects), projectDir)
			case !projects[got]:
				t.Fatalf("returned %q, which is not the project of a container on %q", got, projectDir)
			case !composeProjectNamePattern.MatchString(got):
				t.Fatalf("returned %q, which Compose would not accept as a project name", got)
			case collides(got):
				t.Fatalf("returned %q though a container of that project is not on %q", got, projectDir)
			}
		}

		// The daemon's listing order is arbitrary.
		reversed := slices.Clone(containers)
		slices.Reverse(reversed)
		got2, err2 := (&ComposeManager{lister: labelFuzzLister(reversed)}).labelProjectName(context.Background(), projectDir)
		if (err == nil) != (err2 == nil) || got != got2 {
			t.Fatalf("order changed the result: %q, %v then %q, %v", got, err, got2, err2)
		}

		// The plan echoes the guard's refusal, cut and cleaned.
		refused := &composeInputError{msg: "refusing compose input: " + refusal}
		plan, perr := cm.labelModePlan(context.Background(), ComposeRequest{Operation: "down", StackName: "app"}, refused, projectDir, "")
		if (perr == nil) != (err == nil) {
			t.Fatalf("labelModePlan error %v disagrees with the name lookup error %v", perr, err)
		}
		if perr == nil {
			if plan.projectName != got || !plan.labelMode || !plan.explicit {
				t.Fatalf("plan = %+v, want label mode on project %q", plan, got)
			}
			reason, ok := strings.CutPrefix(plan.note, "compose input refused (")
			reason, ok2 := strings.CutSuffix(reason, "); ran by project label only, so post_start and pre_stop hooks don't run")
			if !ok || !ok2 {
				t.Fatalf("note %q lost its frame", plan.note)
			}
			if n := utf8.RuneCountInString(reason); n > composeLoadMaxRefusal+len("...") {
				t.Fatalf("note reason is %d runes, want at most %d", n, composeLoadMaxRefusal+len("..."))
			}
			if strings.IndexFunc(reason, unicode.IsControl) >= 0 {
				t.Fatalf("note reason %q carries a control character", reason)
			}
		}

		// Compose v1 loads a compose file even under -p, so it gets no plan.
		old := &ComposeManager{lister: cm.lister, hostSet: true, host: ComposeHost{Version: "1.29.2"}}
		if v1, verr := old.labelModePlan(context.Background(), ComposeRequest{Operation: "down", StackName: "app"}, refused, projectDir, ""); v1 != nil || verr == nil {
			t.Fatalf("label mode planned %+v on Compose v1 (%v)", v1, verr)
		}

		// labelModeEnv over arbitrary variables.
		env := []string{env1, "DOCKER_HOST=unix:///agent.sock", env2, "COMPOSE_FILE=x", "PATH=/bin", "COMPOSE_PROFILES=y"}
		out := labelModeEnv(env)
		last := consts.ComposeDisableDefaultEnvFile + "=true"
		if len(out) == 0 || out[len(out)-1] != last {
			t.Fatalf("env %q does not end with %q", out, last)
		}
		kept := out[:len(out)-1]
		scrubbed := append(slices.Clone(labelScrubEnv), consts.ComposeDisableDefaultEnvFile)
		for _, entry := range kept {
			for _, name := range scrubbed {
				if entry == name || strings.HasPrefix(entry, name+"=") {
					t.Fatalf("env kept the scrubbed variable in %q", entry)
				}
			}
		}
		if !slices.Contains(kept, "DOCKER_HOST=unix:///agent.sock") {
			t.Fatalf("env dropped DOCKER_HOST: %q", out)
		}
		var wantKept []string
		for _, entry := range env {
			key, _, _ := strings.Cut(entry, "=")
			if !slices.Contains(scrubbed, key) {
				wantKept = append(wantKept, entry)
			}
		}
		if !slices.Equal(kept, wantKept) {
			t.Fatalf("env kept %q, want %q", kept, wantKept)
		}
	})
}
