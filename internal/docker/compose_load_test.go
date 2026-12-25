// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/sandbox"
)

// useInProcessGuard makes the active-sandbox guard run in process, for tests
// whose fake launcher can't load a project.
func useInProcessGuard(t *testing.T) {
	t.Helper()
	old := confinedGuard
	confinedGuard = func(cm *ComposeManager, ctx context.Context, req ComposeRequest, env []string, _ *os.File, nameFor composeNameFor) (*composePlan, error) {
		return cm.guardComposeInputsPinned(ctx, req, env, nil, nameFor)
	}
	t.Cleanup(func() { confinedGuard = old })
}

// useConfinedGuard makes the active-sandbox guard run the real child path.
func useConfinedGuard(t *testing.T) {
	t.Helper()
	old := confinedGuard
	confinedGuard = (*ComposeManager).guardConfined
	t.Cleanup(func() { confinedGuard = old })
}

// loadRig is a sandbox rig with the sandbox active and a fake launcher that
// records what it was given and then runs body, a shell snippet.
type loadRig struct {
	*sandboxRig
	stack string
}

func newLoadRig(t *testing.T) *loadRig {
	t.Helper()
	r := newSandboxRig(t)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")
	if info, _ := r.cm.SandboxInfo(); !info.Active {
		t.Fatalf("sandbox not active: %+v", info)
	}
	useConfinedGuard(t)
	inspect := elfInspect
	elfInspect = func(path string) (elfLoaderInfo, error) {
		info, err := inspect(path)
		if filepath.Base(path) == filepath.Base(r.self) {
			info.script = false
		}
		return info, err
	}
	t.Cleanup(func() { elfInspect = inspect })
	return &loadRig{sandboxRig: r, stack: filepath.Join(r.stacks, "app")}
}

// loader replaces the fake launcher with one that records its arguments, the
// policy on descriptor 3, whether descriptor 4 is a directory and the request on
// stdin, then runs body.
func (r *loadRig) loader(t *testing.T, body string) {
	t.Helper()
	mkfile(t, r.self, []byte("#!/bin/sh\n"+
		"printf '%s\\n' \"$@\" > '"+r.rec+"/load-args'\n"+
		"cat <&3 > '"+r.rec+"/load-policy.json'\n"+
		"test -d /dev/fd/4 && echo yes > '"+r.rec+"/load-fd4'\n"+
		"cat > '"+r.rec+"/load-request.json'\n"+
		body+"\n"), 0o755)
}

// pin opens the stack directory the way Execute does, for a guard call.
func (r *sandboxRig) pin(t *testing.T, name string) *os.File {
	t.Helper()
	key, err := r.cm.validateRequest(ComposeRequest{StackName: name, Operation: "up"})
	if err != nil {
		t.Fatalf("validateRequest: %v", err)
	}
	f, err := r.cm.pinStackDir(key)
	if err != nil {
		t.Fatalf("pinStackDir: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func (r *loadRig) guard(t *testing.T, ctx context.Context) (*composePlan, error) {
	t.Helper()
	req := ComposeRequest{StackName: "app", Operation: "up"}
	return r.cm.guardPlan(ctx, req, r.cm.buildEnv(), r.pin(t, "app"), func(*composeGuard, []string) (string, error) {
		t.Error("the confined path must not read compose files in the agent")
		return "", nil
	})
}

// planJSON is a loader response with the stack's own compose file.
func (r *loadRig) planJSON(name string, files, envFiles []string) string {
	resp := ComposeLoadResponse{Undecided: new(bool), Plan: &ComposeLoadPlan{ProjectDir: r.stack, ProjectName: name, Files: files, EnvFiles: envFiles}}
	b, _ := json.Marshal(resp)
	return "printf '%s' '" + string(b) + "'"
}

func (r *loadRig) composeFile() string { return filepath.Join(r.stack, "compose.yaml") }

func wantInputRefusal(t *testing.T, err error, msg string) {
	t.Helper()
	var refused *composeInputError
	if !errors.As(err, &refused) {
		t.Fatalf("err = %v, want a compose input refusal", err)
	}
	if refused.msg != msg {
		t.Errorf("refusal = %q, want %q", refused.msg, msg)
	}
}

func TestComposeLoadJSONRoundTrip(t *testing.T) {
	req := ComposeLoadRequest{StacksDir: "/srv/stacks", StackDir: "a/b", EnvFile: "/srv/stacks/a/b/.env.drydock", ProjectName: "a-b-1234567890", NameError: "checking for existing deployment: boom"}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var gotReq ComposeLoadRequest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&gotReq); err != nil || !reflect.DeepEqual(gotReq, req) {
		t.Fatalf("request round trip = %+v, %v", gotReq, err)
	}

	for _, resp := range []ComposeLoadResponse{
		{Plan: &ComposeLoadPlan{ProjectDir: "/s/app", ProjectName: "", Files: []string{"/s/app/compose.yaml"}, EnvFiles: []string{"/s/app/.env"}}},
		{Refusal: "refusing compose input: env file references a path outside the stack directory"},
	} {
		data, err := json.Marshal(resp)
		if err != nil {
			t.Fatal(err)
		}
		got, err := parseComposeLoadResponse(data)
		if err != nil || !reflect.DeepEqual(got, resp) {
			t.Fatalf("response round trip = %+v, %v; want %+v", got, err, resp)
		}
	}
}

func TestGuardConfinedRunsTheLoaderUnderTheLauncher(t *testing.T) {
	for _, tc := range []struct {
		name     string
		declared bool
	}{{"a file declares a name", true}, {"no file declares a name", false}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLoadRig(t)
			derived := deriveProjectName("app")
			name := derived
			if tc.declared {
				name = ""
			}
			r.loader(t, r.planJSON(name, []string{r.composeFile()}, nil))

			plan, err := r.guard(t, t.Context())
			if err != nil {
				t.Fatalf("guard: %v", err)
			}
			want := &composePlan{projectDir: r.stack, projectName: name, files: []string{r.composeFile()}, explicit: true}
			if !reflect.DeepEqual(plan, want) {
				t.Errorf("plan = %+v, want %+v", plan, want)
			}

			args, _ := r.read(t, "load-args")
			if got, want := logLines(args), []string{"compose-exec", "--", r.self, "compose-load"}; !slices.Equal(got, want) {
				t.Errorf("launcher args = %q, want %q", got, want)
			}
			if _, ok := r.read(t, "load-fd4"); !ok {
				t.Error("descriptor 4 is not the stack directory")
			}

			var pol sandbox.Policy
			raw, _ := r.read(t, "load-policy.json")
			if err := json.Unmarshal([]byte(raw), &pol); err != nil {
				t.Fatalf("policy %q: %v", raw, err)
			}
			if !slices.Contains(pol.ReadExec, r.self) {
				t.Errorf("read_exec = %q lacks the agent executable", pol.ReadExec)
			}
			if len(pol.ReadWrite) != 0 || len(pol.UnixSockets) != 0 {
				t.Errorf("policy grants writes or sockets: %+v", pol)
			}
			if !slices.Equal(pol.ReadFDs, []int{composeSandboxStackFD}) {
				t.Errorf("read_fds = %v, want [%d]", pol.ReadFDs, composeSandboxStackFD)
			}

			var req ComposeLoadRequest
			raw, _ = r.read(t, "load-request.json")
			if err := json.Unmarshal([]byte(raw), &req); err != nil {
				t.Fatalf("request %q: %v", raw, err)
			}
			if req.StackDir != "app" || req.StacksDir != r.stacks || req.ProjectName != derived || req.EnvFile != "" || req.NameError != "" {
				t.Errorf("request = %+v", req)
			}
		})
	}
}

func TestGuardConfinedPassesTheDrydockEnvFileAndNameError(t *testing.T) {
	r := newLoadRig(t)
	env := filepath.Join(r.stack, ".env.drydock")
	mkfile(t, env, []byte("A=1\n"), 0o600)
	r.cm.lister = failingLister{}
	r.loader(t, r.planJSON("", []string{r.composeFile()}, []string{env}))

	if _, err := r.guard(t, t.Context()); err != nil {
		t.Fatalf("guard: %v", err)
	}
	var req ComposeLoadRequest
	raw, _ := r.read(t, "load-request.json")
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	if req.EnvFile != env {
		t.Errorf("envFile = %q, want %q", req.EnvFile, env)
	}
	if !strings.Contains(req.NameError, "checking for existing deployment") || req.ProjectName != "" {
		t.Errorf("name lookup = %q, %q", req.ProjectName, req.NameError)
	}

	// The loader reporting that failure back is the error itself, not a refusal.
	r.loader(t, `printf '%s' '{"refusal":"`+req.NameError+`"}'`)
	_, err := r.guard(t, t.Context())
	var refused *composeInputError
	if err == nil || errors.As(err, &refused) || err.Error() != req.NameError {
		t.Errorf("err = %v, want the lookup failure", err)
	}

	// A plan with a name when the lookup failed has nothing to be named by.
	r.loader(t, r.planJSON("app-0123456789", []string{r.composeFile()}, nil))
	_, err = r.guard(t, t.Context())
	wantInputRefusal(t, err, refusalPrefix+composeLoadFailed)

	// ClearEnvFile drops the env file from the request.
	r.loader(t, r.planJSON("", []string{r.composeFile()}, nil))
	if _, err := r.cm.guardPlan(t.Context(), ComposeRequest{StackName: "app", Operation: "up", ClearEnvFile: true}, r.cm.buildEnv(), r.pin(t, "app"), nil); err != nil {
		t.Fatal(err)
	}
	raw, _ = r.read(t, "load-request.json")
	req = ComposeLoadRequest{}
	if err := json.Unmarshal([]byte(raw), &req); err != nil || req.EnvFile != "" {
		t.Errorf("envFile with clearEnvFile = %q, %v", req.EnvFile, err)
	}
}

type failingLister struct{}

func (failingLister) ListContainers(context.Context, bool) ([]ContainerJSON, error) {
	return nil, errors.New("daemon down")
}

func TestGuardConfinedRejectsAChildPlanOutsideTheStack(t *testing.T) {
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "other.yaml")
	mkfile(t, outside, []byte("services: {}\n"), 0o600)

	r := newLoadRig(t)
	link := filepath.Join(r.stack, "escape.yaml")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	in := r.composeFile()
	bad := refusalPrefix + composeLoadFailed

	plans := map[string]ComposeLoadPlan{
		"project dir elsewhere":     {ProjectDir: outsideDir, Files: []string{in}},
		"file outside":              {ProjectDir: r.stack, Files: []string{outside}},
		"file outside after others": {ProjectDir: r.stack, Files: []string{in, "/etc/hosts"}},
		"file through a symlink":    {ProjectDir: r.stack, Files: []string{link}},
		"relative file":             {ProjectDir: r.stack, Files: []string{"compose.yaml"}},
		"unclean file":              {ProjectDir: r.stack, Files: []string{r.stack + "/../app/compose.yaml"}},
		"env file outside":          {ProjectDir: r.stack, Files: []string{in}, EnvFiles: []string{outside}},
		"no files":                  {ProjectDir: r.stack},
		"name nobody asked for":     {ProjectDir: r.stack, ProjectName: "evil", Files: []string{in}},
	}
	for name, p := range plans {
		t.Run(name, func(t *testing.T) {
			b, _ := json.Marshal(ComposeLoadResponse{Plan: &p})
			r.loader(t, "printf '%s' '"+string(b)+"'")
			plan, err := r.guard(t, t.Context())
			if plan != nil {
				t.Errorf("plan = %+v, want none", plan)
			}
			wantInputRefusal(t, err, bad)
		})
	}
}

func TestGuardConfinedLoaderFailuresAreRefusals(t *testing.T) {
	bad := refusalPrefix + composeLoadFailed
	longRefusal := refusalPrefix + strings.Repeat("x", composeLoadMaxRefusal)
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"exit 1", "echo boom >&2; exit 1", bad},
		{"exit 1 with a valid plan", "printf '%s' '{}'; exit 1", bad},
		{"no output", "true", bad},
		{"not json", "printf 'hello'", bad},
		{"neither plan nor refusal", "printf '%s' '{}'", bad},
		{"both plan and refusal", `printf '%s' '{"plan":{"projectDir":"/x","projectName":"","files":["/x/c"],"envFiles":null},"refusal":"refusing compose input: x"}'`, bad},
		{"unknown field", `printf '%s' '{"refusal":"refusing compose input: x","extra":1}'`, bad},
		{"trailing data", `printf '%s' '{"refusal":"refusing compose input: x"} {}'`, bad},
		{"output over 1 MiB", "head -c 2000000 /dev/zero | tr '\\0' x", bad},
		{"output exactly past the cap", "head -c " + fmt.Sprint(composeLoadMaxOutput+1) + " /dev/zero | tr '\\0' ' '", bad},
		{"a refusal", `printf '%s' '{"refusal":"refusing compose input: include.path references a path outside the stack directory"}'`, "refusing compose input: include.path references a path outside the stack directory"},
		{"a refusal that isn't the guard's", `printf '%s' '{"refusal":"read /etc/shadow: nope"}'`, bad},
		{"an oversized refusal", `printf '%s' '{"refusal":"` + longRefusal + `"}'`, bad},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLoadRig(t)
			r.loader(t, tc.body)
			plan, err := r.guard(t, t.Context())
			if plan != nil {
				t.Errorf("plan = %+v, want none", plan)
			}
			wantInputRefusal(t, err, tc.want)
		})
	}
}

func TestGuardConfinedKillsALoaderThatOutlivesTheContext(t *testing.T) {
	r := newLoadRig(t)
	r.loader(t, "sleep 30")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := r.guard(t, ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the context's", err)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("took %v: the loader wasn't killed", d)
	}
}

func TestGuardConfinedRefusesWhenTheStackCannotBeOpened(t *testing.T) {
	r := newLoadRig(t)
	r.loader(t, "true")
	_, err := r.cm.guardPlan(t.Context(), ComposeRequest{StackName: "missing", Operation: "up"}, r.cm.buildEnv(), nil, nil)
	wantInputRefusal(t, err, refusalPrefix+"the stack directory does not exist")
	_, err = r.cm.guardPlan(t.Context(), ComposeRequest{StackName: "../x", Operation: "up"}, r.cm.buildEnv(), nil, nil)
	wantInputRefusal(t, err, refusalPrefix+"the stack directory is not valid")
	if _, ok := r.read(t, "load-args"); ok {
		t.Error("the loader ran for a stack that doesn't exist")
	}
}

func TestGuardConfinedNeedsThePinnedStackDirectory(t *testing.T) {
	r := newLoadRig(t)
	r.loader(t, "true")
	_, err := r.cm.guardPlan(t.Context(), ComposeRequest{StackName: "app", Operation: "up"}, r.cm.buildEnv(), nil, nil)
	wantInputRefusal(t, err, refusalPrefix+"the Compose sandbox needs the pinned stack directory")
	if _, ok := r.read(t, "load-args"); ok {
		t.Error("the loader ran without a pinned stack directory")
	}
}

func TestGuardConfinedRefusesAnAgentExecutableUnderTheStacksDir(t *testing.T) {
	r := newLoadRig(t)
	r.loader(t, "true")
	r.cm.sandbox.self = filepath.Join(r.stacks, "app", "portwing")
	_, err := r.guard(t, t.Context())
	var refused *composeInputError
	if !errors.As(err, &refused) || !strings.Contains(refused.msg, "under STACKS_DIR") {
		t.Fatalf("err = %v, want a refusal naming STACKS_DIR", err)
	}
	if _, ok := r.read(t, "load-args"); ok {
		t.Error("the loader ran although the agent executable is stack-controlled")
	}
}

func TestGuardPlanInactiveRunsInProcess(t *testing.T) {
	for _, mode := range []string{"off", "", "auto-unavailable"} {
		t.Run(mode, func(t *testing.T) {
			r := newSandboxRig(t)
			useConfinedGuard(t)
			switch mode {
			case "auto-unavailable":
				stubSandbox(t, false, 0, r.self, nil)
				captureSlog(t)
				r.cm.WithSandbox("auto")
			case "off":
				stubSandbox(t, true, 4, r.self, nil)
				captureSlog(t)
				r.cm.WithSandbox("off")
			}
			if r.cm.sandbox.info.Active {
				t.Fatal("sandbox is active")
			}
			// A launcher that would leave a trace if it were run.
			mkfile(t, r.self, []byte("#!/bin/sh\necho ran > '"+r.rec+"/load-ran'\n"), 0o755)

			var named []string
			plan, err := r.cm.guardPlan(t.Context(), ComposeRequest{StackName: "app", Operation: "up"}, r.cm.buildEnv(), r.pin(t, "app"), func(_ *composeGuard, files []string) (string, error) {
				named = files
				return "p", nil
			})
			if err != nil {
				t.Fatalf("guard: %v", err)
			}
			stack := filepath.Join(r.stacks, "app")
			if plan.projectDir != stack || plan.projectName != "p" || !plan.explicit || !slices.Equal(plan.files, []string{filepath.Join(stack, "compose.yaml")}) || !sameBaseNames(named, plan.files) {
				t.Errorf("plan = %+v, named %v", plan, named)
			}
			if _, ok := r.read(t, "load-ran"); ok {
				t.Error("the launcher ran in a mode where the sandbox is inactive")
			}
		})
	}
}

func TestExecuteGuardHookStillReplacesTheConfinedGuard(t *testing.T) {
	r := newLoadRig(t)
	r.loader(t, `if [ "$4" = compose-load ]; then echo ran > '`+r.rec+`/load-ran'; exit 1; fi`+"\n"+fakeLauncherExecs)
	orig := guardInputs
	guardInputs = func(cm *ComposeManager, ctx context.Context, req ComposeRequest, _ []string, _ *os.File, _ composeNameFor) (*composePlan, error) {
		return &composePlan{projectDir: filepath.Join(cm.stacksDir, "app")}, nil
	}
	t.Cleanup(func() { guardInputs = orig })
	if resp := r.up(t); !resp.Success {
		t.Fatalf("Execute: %s", resp.Error)
	}
	if _, ok := r.read(t, "load-ran"); ok {
		t.Error("the loader ran although the guard hook replaced the guard")
	}
}

func loadRequestJSON(t *testing.T, req ComposeLoadRequest) *bytes.Reader {
	t.Helper()
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(b)
}

func TestRunComposeLoad(t *testing.T) {
	stacks := t.TempDir()
	stack := filepath.Join(stacks, "app")
	mkfile(t, filepath.Join(stack, "compose.yaml"), []byte("services:\n  web:\n    image: nginx\n"), 0o600)
	env := []string{"PATH=/usr/bin"}
	base := ComposeLoadRequest{StacksDir: stacks, StackDir: "app", ProjectName: "app-0123456789"}

	t.Run("a valid stack gives a plan", func(t *testing.T) {
		resp, err := RunComposeLoad(t.Context(), loadRequestJSON(t, base), env)
		if err != nil || resp.Refusal != "" || resp.Plan == nil {
			t.Fatalf("resp = %+v, %v", resp, err)
		}
		want := ComposeLoadPlan{ProjectDir: stack, ProjectName: "app-0123456789", Files: []string{filepath.Join(stack, "compose.yaml")}}
		if !reflect.DeepEqual(*resp.Plan, want) {
			t.Errorf("plan = %+v, want %+v", *resp.Plan, want)
		}
	})

	t.Run("a nested include can reference a common file in the same stack", func(t *testing.T) {
		nested := filepath.Join(stacks, "nested")
		mkfile(t, filepath.Join(nested, "compose.yaml"), []byte("include: [parts/web.yaml]\n"), 0o600)
		mkfile(t, filepath.Join(nested, "parts", "web.yaml"), []byte("include: [../common.yaml]\n"), 0o600)
		mkfile(t, filepath.Join(nested, "common.yaml"), []byte("services:\n  web:\n    image: nginx\n"), 0o600)
		req := base
		req.StackDir = "nested"
		resp, err := RunComposeLoad(t.Context(), loadRequestJSON(t, req), env)
		if err != nil || resp.Refusal != "" || resp.Plan == nil {
			t.Fatalf("resp = %+v, %v", resp, err)
		}
	})

	t.Run("a declared name wins and the lookup failure is dropped", func(t *testing.T) {
		named := filepath.Join(stacks, "named")
		mkfile(t, filepath.Join(named, "compose.yaml"), []byte("name: mine\nservices: {}\n"), 0o600)
		req := base
		req.StackDir, req.NameError = "named", "checking for existing deployment: boom"
		resp, err := RunComposeLoad(t.Context(), loadRequestJSON(t, req), env)
		if err != nil || resp.Plan == nil || resp.Plan.ProjectName != "" {
			t.Fatalf("resp = %+v, %v", resp, err)
		}
	})

	t.Run("an undeclared name with a failed lookup is a refusal", func(t *testing.T) {
		req := base
		req.NameError = "checking for existing deployment: boom"
		resp, err := RunComposeLoad(t.Context(), loadRequestJSON(t, req), env)
		if err != nil || resp.Plan != nil || resp.Refusal != req.NameError {
			t.Fatalf("resp = %+v, %v", resp, err)
		}
	})

	t.Run("the env file is the one the agent passed", func(t *testing.T) {
		envFile := filepath.Join(stack, ".env.drydock")
		mkfile(t, envFile, []byte("A=1\n"), 0o600)
		req := base
		req.EnvFile = envFile
		resp, err := RunComposeLoad(t.Context(), loadRequestJSON(t, req), env)
		if err != nil || resp.Plan == nil || !slices.Equal(resp.Plan.EnvFiles, []string{envFile}) {
			t.Fatalf("resp = %+v, %v", resp, err)
		}
		req.EnvFile = filepath.Join(stacks, "outside.env")
		mkfile(t, req.EnvFile, []byte("A=1\n"), 0o600)
		resp, err = RunComposeLoad(t.Context(), loadRequestJSON(t, req), env)
		if err != nil || resp.Plan != nil || !strings.HasPrefix(resp.Refusal, refusalPrefix) {
			t.Fatalf("an env file outside the stack: resp = %+v, %v", resp, err)
		}
	})

	t.Run("an include outside the stack is a refusal", func(t *testing.T) {
		mkfile(t, filepath.Join(stacks, "outside.yaml"), []byte("services: {}\n"), 0o600)
		inc := filepath.Join(stacks, "inc")
		mkfile(t, filepath.Join(inc, "compose.yaml"), []byte("include:\n  - ../outside.yaml\n"), 0o600)
		req := base
		req.StackDir = "inc"
		resp, err := RunComposeLoad(t.Context(), loadRequestJSON(t, req), env)
		if err != nil || resp.Plan != nil || resp.Refusal != refusalPrefix+"include.path references a path outside the stack directory" {
			t.Fatalf("resp = %+v, %v", resp, err)
		}
	})

	for name, in := range map[string]string{
		"not json":         "nope",
		"empty":            "",
		"unknown field":    `{"stacksDir":"` + stacks + `","stackDir":"app","extra":1}`,
		"trailing data":    `{"stacksDir":"` + stacks + `","stackDir":"app"} {}`,
		"relative stacks":  `{"stacksDir":"stacks","stackDir":"app"}`,
		"no stack dir":     `{"stacksDir":"` + stacks + `"}`,
		"stack dir escape": `{"stacksDir":"` + stacks + `","stackDir":"../x"}`,
	} {
		t.Run("bad request "+name, func(t *testing.T) {
			resp, err := RunComposeLoad(t.Context(), strings.NewReader(in), env)
			if name == "stack dir escape" {
				if err != nil || resp.Plan != nil || !strings.HasPrefix(resp.Refusal, refusalPrefix) {
					t.Fatalf("resp = %+v, %v", resp, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("resp = %+v, want an error", resp)
			}
		})
	}
}

// sameBaseNames reports whether a and b name the same files in order, ignoring
// the directory: the project name pre-scan reads the compose files through the
// pinned stack directory where the OS has a path for it, so it is handed those
// paths and the plan names the stack's own.
func sameBaseNames(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if filepath.Base(a[i]) != filepath.Base(b[i]) {
			return false
		}
	}
	return true
}
