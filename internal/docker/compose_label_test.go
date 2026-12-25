// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// labelRecorder installs a compose binary that prints its argv, its working
// directory, what that directory holds and the Compose variables it was given.
func labelRecorder(t *testing.T, cm *ComposeManager) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	bin := filepath.Join(t.TempDir(), "fake-compose")
	script := `#!/bin/sh
for a in "$@"; do printf 'ARG %s\n' "$a"; done
printf 'CWD=%s\n' "$(pwd -P)"
printf 'LS=%s\n' "$(ls -A | tr '\n' ' ')"
printf 'DISABLE=%s\n' "${COMPOSE_DISABLE_ENV_FILE-unset}"
printf 'FILE=%s\n' "${COMPOSE_FILE-unset}"
printf 'SEP=%s\n' "${COMPOSE_PATH_SEPARATOR-unset}"
printf 'ENVFILES=%s\n' "${COMPOSE_ENV_FILES-unset}"
printf 'PROFILES=%s\n' "${COMPOSE_PROFILES-unset}"
printf 'PROJECT=%s\n' "${COMPOSE_PROJECT_NAME-unset}"
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cm.composeBin, cm.isV2 = bin, false
}

// refusedStack is a stack whose env_file points outside the stack directory, so
// the guard refuses it.
func refusedStack(t *testing.T) (*ComposeManager, string) {
	t.Helper()
	cm, stack, _ := guardFixture(t, "services:\n  web:\n    image: x\n    env_file: ../shared.env\n", nil)
	cm.lister = fakeLister{}
	labelRecorder(t, cm)
	return cm, stack
}

func argLines(output string) []string {
	var args []string
	for _, l := range strings.Split(output, "\n") {
		if a, ok := strings.CutPrefix(l, "ARG "); ok {
			args = append(args, a)
		}
	}
	return args
}

func outputValue(output, key string) string {
	for _, l := range strings.Split(output, "\n") {
		if v, ok := strings.CutPrefix(l, key+"="); ok {
			return v
		}
	}
	return "<missing>"
}

func TestLabelModeRunsARefusedStackByItsLabels(t *testing.T) {
	cm, stack := refusedStack(t)
	cm.lister = fakeLister{containers: []ContainerJSON{
		{Labels: map[string]string{composeProjectLabel: "legacy-app", composeWorkingDirLabel: stack}},
	}}
	// Variables that would make Compose load a file or switch project, set on the
	// agent: none may reach the child.
	t.Setenv("COMPOSE_FILE", "/tmp/decoy.yaml")
	t.Setenv("COMPOSE_PATH_SEPARATOR", ";")
	t.Setenv("COMPOSE_ENV_FILES", "/tmp/decoy.env")
	t.Setenv("COMPOSE_PROFILES", "decoy")
	t.Setenv("COMPOSE_PROJECT_NAME", "decoy")

	want := "legacy-app"
	cases := []struct {
		req  ComposeRequest
		args []string
	}{
		{ComposeRequest{Operation: "down"}, []string{"-p", want, "down", "--remove-orphans"}},
		{ComposeRequest{Operation: "stop", Services: []string{"web"}}, []string{"-p", want, "stop", "web"}},
		{ComposeRequest{Operation: "start"}, []string{"-p", want, "start"}},
		{ComposeRequest{Operation: "restart"}, []string{"-p", want, "restart"}},
		{ComposeRequest{Operation: "ps"}, []string{"-p", want, "ps", "--format", "json"}},
		{ComposeRequest{Operation: "logs", Tail: 7}, []string{"-p", want, "logs", "--tail", "7"}},
	}
	resolved, err := filepath.EvalSymlinks(stack)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		req := tc.req
		req.StackName = "app"
		resp, err := cm.Execute(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if !resp.Success || !resp.LabelMode {
			t.Fatalf("%s: resp = %+v", req.Operation, resp)
		}
		if got := argLines(resp.Output); strings.Join(got, "\x00") != strings.Join(tc.args, "\x00") {
			t.Fatalf("%s: argv = %q, want %q", req.Operation, got, tc.args)
		}
		for _, a := range argLines(resp.Output) {
			if a == "-f" || a == "--project-directory" || a == "--env-file" {
				t.Fatalf("%s: label mode passed %s", req.Operation, a)
			}
		}
		cwd := outputValue(resp.Output, "CWD")
		if cwd == "<missing>" || cwd == resolved || strings.HasPrefix(cwd, resolved+string(filepath.Separator)) {
			t.Fatalf("%s: cwd = %q, want an empty dir outside the stack %q", req.Operation, cwd, resolved)
		}
		if ls := strings.TrimSpace(outputValue(resp.Output, "LS")); ls != "" {
			t.Fatalf("%s: cwd holds %q, want it empty", req.Operation, ls)
		}
		if _, err := os.Stat(cwd); err == nil {
			t.Fatalf("%s: the working directory %s outlived the operation", req.Operation, cwd)
		}
		for key, want := range map[string]string{
			"DISABLE": "true", "FILE": "unset", "SEP": "unset", "ENVFILES": "unset", "PROFILES": "unset", "PROJECT": "unset",
		} {
			if got := outputValue(resp.Output, key); got != want {
				t.Fatalf("%s: %s = %q, want %q", req.Operation, key, got, want)
			}
		}
		hasNote := strings.HasPrefix(resp.Output, "compose input refused (") && strings.Contains(strings.SplitN(resp.Output, "\n", 2)[0], "ran by project label only")
		if req.Operation == "ps" && hasNote {
			t.Fatalf("ps output must stay parseable, got a note: %q", resp.Output)
		}
		if req.Operation != "ps" && !hasNote {
			t.Fatalf("%s: no label-mode note in %q", req.Operation, resp.Output)
		}
	}
}

func TestLabelModeUsesTheProjectOfTheStacksContainers(t *testing.T) {
	cm, stack := refusedStack(t)
	cm.lister = fakeLister{containers: []ContainerJSON{
		{Labels: map[string]string{composeProjectLabel: "legacy-app", composeWorkingDirLabel: stack + "/"}},
		{Labels: map[string]string{composeProjectLabel: "other", composeWorkingDirLabel: "/srv/elsewhere"}},
	}}
	resp, err := cm.Execute(t.Context(), ComposeRequest{Operation: "ps", StackName: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if got := argLines(resp.Output); !resp.Success || len(got) < 2 || got[0] != "-p" || got[1] != "legacy-app" {
		t.Fatalf("resp = %+v, argv %q", resp, got)
	}
}

func TestLabelModeStillRefusesUpPullAndWrites(t *testing.T) {
	cm, _ := refusedStack(t)
	marker := filepath.Join(t.TempDir(), "ran")
	bin := filepath.Join(t.TempDir(), "touch-compose")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cm.composeBin = bin

	cases := map[string]ComposeRequest{
		"up":                  {Operation: "up"},
		"pull":                {Operation: "pull"},
		"down with files":     {Operation: "down", Files: map[string]string{"extra.yaml": "services: {}\n"}},
		"stop with env vars":  {Operation: "stop", EnvVars: map[string]string{"A": "1"}},
		"ps clearing the env": {Operation: "ps", ClearEnvFile: true},
		"logs with auth":      {Operation: "logs", RegistryAuth: &RegistryAuth{Server: "registry.example.com", Username: "u", Password: "p"}},
	}
	for name, req := range cases {
		req.StackName = "app"
		resp, err := cm.Execute(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.Success || resp.LabelMode || !strings.Contains(resp.Error, "refusing compose input") || strings.Contains(resp.Error, "label mode") {
			t.Fatalf("%s: resp = %+v", name, resp)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a process started for a request that must stay refused")
	}
}

func TestLabelModeDoesNotFallBackOnOtherErrors(t *testing.T) {
	t.Run("an error that is not a guard refusal", func(t *testing.T) {
		cm, _ := refusedStack(t)
		old := guardInputs
		defer func() { guardInputs = old }()
		guardInputs = func(*ComposeManager, context.Context, ComposeRequest, []string, *os.File, composeNameFor) (*composePlan, error) {
			return nil, errors.New("the loader fell over")
		}
		resp, err := cm.Execute(t.Context(), ComposeRequest{Operation: "down", StackName: "app"})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Success || resp.LabelMode || resp.Error != "the loader fell over" || resp.Output != "" {
			t.Fatalf("resp = %+v", resp)
		}
	})
	t.Run("a refusal after the request was cancelled", func(t *testing.T) {
		cm, _ := refusedStack(t)
		old := guardInputs
		defer func() { guardInputs = old }()
		ctx, cancel := context.WithCancel(t.Context())
		guardInputs = func(*ComposeManager, context.Context, ComposeRequest, []string, *os.File, composeNameFor) (*composePlan, error) {
			cancel()
			return nil, refuse("an env_file references a path outside the stack directory")
		}
		resp, err := cm.Execute(ctx, ComposeRequest{Operation: "down", StackName: "app"})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Success || resp.LabelMode || !strings.Contains(resp.Error, "refusing compose input") {
			t.Fatalf("resp = %+v", resp)
		}
	})
	t.Run("a container listing that fails", func(t *testing.T) {
		cm, _ := refusedStack(t)
		cm.lister = fakeLister{err: errors.New("daemon unreachable")}
		resp, err := cm.Execute(t.Context(), ComposeRequest{Operation: "down", StackName: "app"})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Success || resp.LabelMode || resp.Output != "" || !strings.Contains(resp.Error, "daemon unreachable") {
			t.Fatalf("resp = %+v", resp)
		}
	})
}

func TestLabelModeRefusesAnAmbiguousOrCollidingProject(t *testing.T) {
	derived := deriveProjectName("app")
	cases := map[string]struct {
		containers func(stack string) []ContainerJSON
		message    string
	}{
		"two projects under one directory": {
			containers: func(stack string) []ContainerJSON {
				return []ContainerJSON{
					{Labels: map[string]string{composeProjectLabel: "one", composeWorkingDirLabel: stack}},
					{Labels: map[string]string{composeProjectLabel: "two", composeWorkingDirLabel: stack}},
				}
			},
			message: "2 Compose projects",
		},
		"another stack's container in the project": {
			containers: func(stack string) []ContainerJSON {
				return []ContainerJSON{
					{Labels: map[string]string{composeProjectLabel: "one", composeWorkingDirLabel: stack}},
					{Labels: map[string]string{composeProjectLabel: "one", composeWorkingDirLabel: "/srv/other"}},
				}
			},
			message: "used by another stack",
		},
		"the derived name is another stack's project": {
			containers: func(string) []ContainerJSON {
				return []ContainerJSON{{Labels: map[string]string{composeProjectLabel: derived, composeWorkingDirLabel: "/srv/other"}}}
			},
			message: "no containers of this stack",
		},
		"a project container with no working directory": {
			containers: func(stack string) []ContainerJSON {
				return []ContainerJSON{
					{Labels: map[string]string{composeProjectLabel: derived, composeWorkingDirLabel: stack}},
					{Labels: map[string]string{composeProjectLabel: derived}},
				}
			},
			message: "used by another stack",
		},
		"a label that is not a project name": {
			containers: func(stack string) []ContainerJSON {
				return []ContainerJSON{{Labels: map[string]string{composeProjectLabel: "--file=/etc/passwd", composeWorkingDirLabel: stack}}}
			},
			message: "not a valid Compose project name",
		},
	}
	for name, tc := range cases {
		cm, stack := refusedStack(t)
		cm.lister = fakeLister{containers: tc.containers(stack)}
		resp, err := cm.Execute(t.Context(), ComposeRequest{Operation: "down", StackName: "app"})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Success || resp.LabelMode || !strings.Contains(resp.Error, "refusing compose input") || !strings.Contains(resp.Error, tc.message) {
			t.Fatalf("%s: resp = %+v", name, resp)
		}
	}
}

func TestLabelProjectName(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real", "app")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(filepath.Join(root, "real"), link); err != nil {
		t.Fatal(err)
	}
	labelled := func(project, dir string) ContainerJSON {
		return ContainerJSON{Labels: map[string]string{composeProjectLabel: project, composeWorkingDirLabel: dir}}
	}
	tests := []struct {
		name       string
		containers []ContainerJSON
		want       string
		wantErr    string
	}{
		{"none refuses, no derived name", nil, "", "no containers of this stack"},
		{"unlabelled containers are ignored", []ContainerJSON{{Labels: nil}, {Labels: map[string]string{"x": "y"}}}, "", "no containers of this stack"},
		{"the derived name's project in another directory is not picked", []ContainerJSON{labelled(deriveProjectName("team/app"), "/elsewhere")}, "", "no containers of this stack"},
		{"exact working dir", []ContainerJSON{labelled("proj", real)}, "proj", ""},
		{"trailing slash", []ContainerJSON{labelled("proj", real+"/")}, "proj", ""},
		{"dot-dot", []ContainerJSON{labelled("proj", filepath.Join(real, "..", "app"))}, "proj", ""},
		{"through a symlink", []ContainerJSON{labelled("proj", filepath.Join(link, "app"))}, "proj", ""},
		{"several containers of one project", []ContainerJSON{labelled("proj", real), labelled("proj", real)}, "proj", ""},
		{"a sibling with the same basename is not this stack", []ContainerJSON{labelled("app", filepath.Join(root, "real", "other", "app"))}, "", "no containers of this stack"},
		{"two projects", []ContainerJSON{labelled("a", real), labelled("b", real)}, "", "2 Compose projects"},
		{"collision", []ContainerJSON{labelled("proj", real), labelled("proj", "/elsewhere")}, "", "used by another stack"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cm := &ComposeManager{lister: fakeLister{containers: tt.containers}}
			got, err := cm.labelProjectName(t.Context(), real)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("got %q, %v, want %q", got, err, tt.want)
			}
		})
	}

	t.Run("a stack directory that is gone still resolves", func(t *testing.T) {
		gone := filepath.Join(root, "gone", "app")
		cm := &ComposeManager{lister: fakeLister{containers: []ContainerJSON{labelled("proj", gone)}}}
		if got, err := cm.labelProjectName(t.Context(), gone); err != nil || got != "proj" {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("no lister", func(t *testing.T) {
		if _, err := (&ComposeManager{}).labelProjectName(t.Context(), real); err == nil {
			t.Fatal("a manager that can't list containers must refuse")
		}
	})
	t.Run("lister error", func(t *testing.T) {
		cm := &ComposeManager{lister: fakeLister{err: errors.New("boom")}}
		if _, err := cm.labelProjectName(t.Context(), real); err == nil {
			t.Fatal("expected the listing error")
		}
	})
}

func TestLabelModeEnvAndEligibility(t *testing.T) {
	env := labelModeEnv([]string{
		"PATH=/bin", "DOCKER_HOST=unix:///agent.sock", "DOCKER_CONTEXT=agent", "COMPOSE_FILE=a", "COMPOSE_PATH_SEPARATOR=;", "COMPOSE_ENV_FILES=b",
		"COMPOSE_PROFILES=c", "COMPOSE_PROJECT_NAME=d", "COMPOSE_DISABLE_ENV_FILE=false", "COMPOSE_PARALLEL_LIMIT=2",
	})
	if got, want := strings.Join(env, " "), "PATH=/bin DOCKER_HOST=unix:///agent.sock DOCKER_CONTEXT=agent COMPOSE_PARALLEL_LIMIT=2 COMPOSE_DISABLE_ENV_FILE=true"; got != want {
		t.Fatalf("env = %q, want %q", got, want)
	}

	for _, op := range []string{"down", "stop", "start", "restart", "ps", "logs"} {
		if !labelModeEligible(ComposeRequest{Operation: op}) {
			t.Fatalf("%s should be eligible", op)
		}
	}
	for _, op := range []string{"up", "pull", "build", ""} {
		if labelModeEligible(ComposeRequest{Operation: op}) {
			t.Fatalf("%q must not be eligible", op)
		}
	}

	// commandFor refuses an operation label mode may not run, whatever the plan.
	cm := &ComposeManager{composeBin: "docker", isV2: true}
	if _, err := cm.commandFor(t.Context(), ComposeRequest{Operation: "up", StackName: "app"}, &composePlan{labelMode: true, projectName: "p"}); err == nil {
		t.Fatal("commandFor built an up command in label mode")
	}
	if _, err := cm.commandFor(t.Context(), ComposeRequest{Operation: "down", StackName: "app"}, &composePlan{labelMode: true}); err == nil {
		t.Fatal("commandFor built a label-mode command with no project")
	}
	if _, err := cm.commandFor(t.Context(), ComposeRequest{Operation: "down", StackName: "app", RemoveVolumes: true}, &composePlan{labelMode: true, projectName: "p"}); err == nil {
		t.Fatal("commandFor built a label-mode down --volumes")
	}
}

func TestLabelCwdUnderTheSandboxLivesInTheOperationDir(t *testing.T) {
	cm := &ComposeManager{stacksDir: filepath.Join(t.TempDir(), "stacks")}
	op, err := newComposeOp(cm.stacksDir)
	if err != nil {
		t.Fatal(err)
	}
	defer op.Close()
	cwd, cleanup, err := cm.labelCwd(op)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if filepath.Dir(cwd) != op.dir {
		t.Fatalf("cwd %q is not directly inside the operation dir %q", cwd, op.dir)
	}
	if entries, err := os.ReadDir(cwd); err != nil || len(entries) != 0 {
		t.Fatalf("cwd entries = %v, %v", entries, err)
	}
	if info, err := os.Stat(cwd); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("cwd mode = %v, %v", info, err)
	}
}

// countingCompose installs a compose binary that records each invocation in a
// file, returned so a test can prove no process started.
func countingCompose(t *testing.T, cm *ComposeManager) string {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "ran")
	bin := filepath.Join(t.TempDir(), "counting-compose")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$@\" >> '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cm.composeBin, cm.isV2 = bin, false
	return marker
}

// A legacy basename project name shared by two stack directories, where the
// other stack's containers are gone but its named volumes remain: the container
// collision check passes, so down --volumes would delete the other stack's
// volumes. Label mode refuses it before Compose starts.
func TestLabelModeNeverRemovesVolumes(t *testing.T) {
	cm, stack := refusedStack(t)
	// Only this stack has containers in the shared project; the other stack's
	// volumes carry the same project label but no container lists them.
	cm.lister = fakeLister{containers: []ContainerJSON{
		{Labels: map[string]string{composeProjectLabel: "app", composeWorkingDirLabel: stack}},
	}}
	marker := countingCompose(t, cm)

	resp, err := cm.Execute(t.Context(), ComposeRequest{Operation: "down", StackName: "app", RemoveVolumes: true})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || resp.LabelMode || !strings.Contains(resp.Error, "refusing compose input") || !strings.Contains(resp.Error, "never removes volumes") {
		t.Fatalf("resp = %+v", resp)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("compose started for a label-mode down --volumes")
	}

	// Without --volumes the same request runs: down leaves volumes alone.
	resp, err = cm.Execute(t.Context(), ComposeRequest{Operation: "down", StackName: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Success || !resp.LabelMode {
		t.Fatalf("down without volumes: resp = %+v", resp)
	}
	if out, err := os.ReadFile(marker); err != nil || strings.Contains(string(out), "--volumes") || !strings.Contains(string(out), "-p app down --remove-orphans") {
		t.Fatalf("compose ran %q, %v", out, err)
	}
}

// A refused stack deployed under a top-level name: has containers labelled with
// that name. With none left there is nothing to find it by, and the name
// Portwing would derive for the directory is a guess that is either wrong or
// another project's. Label mode refuses instead of running under it.
func TestLabelModeDoesNotGuessTheProjectName(t *testing.T) {
	t.Run("no containers refuses even when the derived name is free", func(t *testing.T) {
		cm, _ := refusedStack(t)
		marker := countingCompose(t, cm)
		resp, err := cm.Execute(t.Context(), ComposeRequest{Operation: "down", StackName: "app"})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Success || resp.LabelMode || !strings.Contains(resp.Error, "no containers of this stack were found") {
			t.Fatalf("resp = %+v", resp)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("compose started with no containers to act on")
		}
	})
	t.Run("an unrelated project with the derived name is not touched", func(t *testing.T) {
		cm, _ := refusedStack(t)
		cm.lister = fakeLister{containers: []ContainerJSON{
			{Labels: map[string]string{composeProjectLabel: deriveProjectName("app"), composeWorkingDirLabel: "/srv/unrelated"}},
		}}
		marker := countingCompose(t, cm)
		resp, err := cm.Execute(t.Context(), ComposeRequest{Operation: "down", StackName: "app"})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Success || resp.LabelMode || !strings.Contains(resp.Error, "no containers of this stack were found") {
			t.Fatalf("resp = %+v", resp)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("compose started against another stack's project")
		}
	})
	t.Run("a custom top-level name comes from the labels", func(t *testing.T) {
		cm, stack := refusedStack(t)
		cm.lister = fakeLister{containers: []ContainerJSON{
			{Labels: map[string]string{composeProjectLabel: "custom-name", composeWorkingDirLabel: stack}},
		}}
		resp, err := cm.Execute(t.Context(), ComposeRequest{Operation: "ps", StackName: "app"})
		if err != nil {
			t.Fatal(err)
		}
		got := argLines(resp.Output)
		if !resp.Success || !resp.LabelMode || len(got) < 2 || got[0] != "-p" || got[1] != "custom-name" || got[1] == deriveProjectName("app") {
			t.Fatalf("resp = %+v, argv %q", resp, got)
		}
	})
}

// The note echoes the guard's refusal, which can name a service or network
// from the stack's own files. It is cut to the size the loader's refusals are
// held to and drops control characters, so it can't carry a long string or an
// escape sequence into the response.
func TestLabelModeNoteBoundsAndCleansTheRefusal(t *testing.T) {
	stack := t.TempDir()
	cm := &ComposeManager{lister: fakeLister{containers: []ContainerJSON{
		{Labels: map[string]string{composeProjectLabel: "proj", composeWorkingDirLabel: stack}},
	}}}
	refused := &composeInputError{msg: "refusing compose input: service \"a\x1b[31m\nb\r\x00\" " + strings.Repeat("x", 4096)}
	plan, err := cm.labelModePlan(t.Context(), ComposeRequest{Operation: "down", StackName: "app"}, refused, stack, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(plan.note, "\x1b\n\r\x00") {
		t.Fatalf("note carries a control character: %q", plan.note)
	}
	if len(plan.note) > composeLoadMaxRefusal+256 {
		t.Fatalf("note is %d bytes, want it bounded near %d", len(plan.note), composeLoadMaxRefusal)
	}
	if !strings.HasPrefix(plan.note, "compose input refused (service") || !strings.HasSuffix(plan.note, "...); ran by project label only, so post_start and pre_stop hooks don't run") {
		t.Fatalf("note = %q", plan.note)
	}

	short := &composeInputError{msg: "refusing compose input: env_file references a path outside the stack directory"}
	plan, err = cm.labelModePlan(t.Context(), ComposeRequest{Operation: "down", StackName: "app"}, short, stack, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := "compose input refused (env_file references a path outside the stack directory); ran by project label only, so post_start and pre_stop hooks don't run"; plan.note != want {
		t.Fatalf("note = %q, want %q", plan.note, want)
	}
}
