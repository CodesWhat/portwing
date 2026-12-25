// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/sandbox"
)

// Which refusals may fall back to label mode, and when a run may be reported as
// one (compose_label.go).

// outsideEnvYAML is a compose file the guard refuses for its content.
const outsideEnvYAML = "services:\n  web:\n    image: x\n    env_file: ../shared.env\n"

func stackContainers(dir string) []ContainerJSON {
	return []ContainerJSON{{Labels: map[string]string{composeProjectLabel: "proj", composeWorkingDirLabel: dir}}}
}

// hookLister runs hook while label mode looks up the project, which is after
// the guard and before the launch.
type hookLister struct {
	containers []ContainerJSON
	hook       func()
}

func (h hookLister) ListContainers(context.Context, bool) ([]ContainerJSON, error) {
	if h.hook != nil {
		h.hook()
	}
	return h.containers, nil
}

// assertNotLabelMode is the shape of a response for an operation that must not
// be reported as having run by project label.
func assertNotLabelMode(t *testing.T, what string, resp *ComposeResponse) {
	t.Helper()
	if resp.Success || resp.LabelMode {
		t.Fatalf("%s: resp = %+v, want a plain failure", what, resp)
	}
	if strings.Contains(resp.Output, "ran by project label") || strings.Contains(resp.Error, "label mode") {
		t.Fatalf("%s: resp = %+v, mentions label mode", what, resp)
	}
}

// agentInStack puts the agent's own executable inside the app stack and turns
// the sandbox on with it. The script leaves self-args behind if it ever runs.
func agentInStack(t *testing.T, r *sandboxRig) string {
	t.Helper()
	body, err := os.ReadFile(r.self)
	if err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(r.stacks, "app")
	self := filepath.Join(app, "portwing")
	mkfile(t, self, body, 0o755)
	stubSandbox(t, true, 4, self, nil)
	r.cm.WithSandbox("auto")
	if info, _ := r.cm.SandboxInfo(); !info.Active {
		t.Fatalf("sandbox not active: %+v", info)
	}
	r.cm.lister = fakeLister{containers: stackContainers(app)}
	return app
}

func assertAgentRefused(t *testing.T, r *sandboxRig, op string) *ComposeResponse {
	t.Helper()
	resp, err := r.cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: op})
	if err != nil {
		t.Fatal(err)
	}
	assertNotLabelMode(t, op, resp)
	if !strings.Contains(resp.Error, "the agent executable") {
		t.Fatalf("%s: error = %q, want it to name the agent executable", op, resp.Error)
	}
	if args, ran := r.read(t, "self-args"); ran {
		t.Fatalf("%s: the executable inside the stack ran with %q", op, args)
	}
	return resp
}

// The confined guard's refusal of the agent's own executable stands for every
// operation, the label-mode ones included.
func TestStackControlledAgentIsNeverRunByLabel(t *testing.T) {
	r := newLoadRig(t)
	agentInStack(t, r.sandboxRig)
	logs := captureSlog(t)
	for _, op := range []string{"up", "down", "ps", "logs"} {
		resp := assertAgentRefused(t, r.sandboxRig, op)
		if !strings.Contains(resp.Error, "an executable Compose would run is under STACKS_DIR") {
			t.Fatalf("%s: error = %q, want the guard's refusal", op, resp.Error)
		}
	}
	if strings.Contains(logs.String(), "running by project label") {
		t.Fatalf("label mode was tried: %s", logs.String())
	}
}

// The launch checks the agent's executable itself, so it doesn't depend on the
// guard having looked. The guard here runs in process and doesn't.
func TestLaunchRefusesAStackControlledAgent(t *testing.T) {
	t.Run("up on a clean stack", func(t *testing.T) {
		r := newSandboxRig(t)
		agentInStack(t, r)
		assertAgentRefused(t, r, "up")
	})
	t.Run("label mode on a refused stack", func(t *testing.T) {
		r := newSandboxRig(t)
		app := agentInStack(t, r)
		mkfile(t, filepath.Join(app, "compose.yaml"), []byte(outsideEnvYAML), 0o644)
		for _, op := range []string{"down", "ps", "logs"} {
			assertAgentRefused(t, r, op)
		}
	})
}

// A label-mode plan whose Compose process never starts is a plain failure: no
// note and no label_mode on the audit record.
func TestLabelModeIsNotReportedWhenComposeNeverStarted(t *testing.T) {
	unstartable := []byte("#!/nonexistent/interpreter\n")
	direct := map[string]func(t *testing.T, cm *ComposeManager, stack string){
		"compose replaced before the launch": func(t *testing.T, cm *ComposeManager, stack string) {
			bin := cm.composeBin
			cm.lister = hookLister{containers: stackContainers(stack), hook: func() {
				if err := os.Remove(bin); err != nil {
					t.Error(err)
				}
				mkfile(t, bin, []byte("#!/bin/sh\nexit 0\n"), 0o755)
			}}
		},
		"compose can't be started": func(t *testing.T, cm *ComposeManager, _ string) {
			mkfile(t, cm.composeBin, unstartable, 0o755)
		},
	}
	for name, breakIt := range direct {
		t.Run("direct/"+name, func(t *testing.T) {
			cm, stack := refusedStack(t)
			cm.lister = fakeLister{containers: stackContainers(stack)}
			breakIt(t, cm, stack)
			resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "down"})
			if err != nil {
				t.Fatal(err)
			}
			assertNotLabelMode(t, name, resp)
		})
	}

	launcher := map[string]string{
		"ended before the exec":     "#!/bin/sh\nexit 1\n",
		"ended cleanly, no marker":  "#!/bin/sh\nexit 0\n",
		"reported a setup failure":  "#!/bin/sh\nprintf 'error: no landlock\\n' >&5\nexit 1\n",
		"reported an exec failure":  "#!/bin/sh\nprintf 'exec\\nerror: exec format error\\n' >&5\nexit 1\n",
		"launcher can't be started": string(unstartable),
	}
	for name, script := range launcher {
		t.Run("launcher/"+name, func(t *testing.T) {
			r := newSandboxRig(t)
			stubSandbox(t, true, 4, r.self, nil)
			captureSlog(t)
			r.cm.WithSandbox("auto")
			app := filepath.Join(r.stacks, "app")
			mkfile(t, filepath.Join(app, "compose.yaml"), []byte(outsideEnvYAML), 0o644)
			r.cm.lister = fakeLister{containers: stackContainers(app)}
			mkfile(t, r.self, []byte(script), 0o755)
			resp, err := r.cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "down"})
			if err != nil {
				t.Fatal(err)
			}
			assertNotLabelMode(t, name, resp)
		})
	}
}

// waitThenCancel cancels once the file at marker exists.
func waitThenCancel(t *testing.T, marker string, cancel context.CancelFunc) {
	t.Helper()
	go func() {
		defer cancel()
		for range 1000 {
			if _, err := os.Stat(marker); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Error("compose never started")
	}()
}

func assertCancelledLabelMode(t *testing.T, resp *ComposeResponse) {
	t.Helper()
	if resp.Success || !resp.Cancelled || !resp.LabelMode || !strings.HasPrefix(resp.Output, "compose input refused (") {
		t.Fatalf("resp = %+v, want a cancelled label-mode run with its note", resp)
	}
}

// An operation cancelled after Compose started did run by project label.
func TestLabelModeCancelledAfterTheStart(t *testing.T) {
	t.Run("direct", func(t *testing.T) {
		cm, stack := refusedStack(t)
		cm.lister = fakeLister{containers: stackContainers(stack)}
		marker := filepath.Join(t.TempDir(), "started")
		mkfile(t, cm.composeBin, []byte("#!/bin/sh\ntouch '"+marker+"'\nexec sleep 30\n"), 0o755)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		waitThenCancel(t, marker, cancel)
		resp, err := cm.Execute(ctx, ComposeRequest{StackName: "app", Operation: "stop"})
		if err != nil {
			t.Fatal(err)
		}
		assertCancelledLabelMode(t, resp)
	})

	launcherRig := func(t *testing.T, tail string) (*sandboxRig, string) {
		r := newSandboxRig(t)
		stubSandbox(t, true, 4, r.self, nil)
		captureSlog(t)
		r.cm.WithSandbox("auto")
		app := filepath.Join(r.stacks, "app")
		mkfile(t, filepath.Join(app, "compose.yaml"), []byte(outsideEnvYAML), 0o644)
		r.cm.lister = fakeLister{containers: stackContainers(app)}
		marker := filepath.Join(r.rec, "started")
		mkfile(t, r.self, []byte("#!/bin/sh\n"+fakeLauncherExecs+"exec 5>&-\ntouch '"+marker+"'\n"+tail), 0o755)
		return r, marker
	}

	t.Run("launcher", func(t *testing.T) {
		r, marker := launcherRig(t, "exec sleep 30\n")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		waitThenCancel(t, marker, cancel)
		resp, err := r.cm.Execute(ctx, ComposeRequest{StackName: "app", Operation: "stop"})
		if err != nil {
			t.Fatal(err)
		}
		assertCancelledLabelMode(t, resp)
	})
	t.Run("launcher, cancelled before the status was read", func(t *testing.T) {
		r, _ := launcherRig(t, "exec sleep 30\n")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		old := statusConfirmHook
		statusConfirmHook = cancel
		t.Cleanup(func() { statusConfirmHook = old })
		resp, err := r.cm.Execute(ctx, ComposeRequest{StackName: "app", Operation: "stop"})
		if err != nil {
			t.Fatal(err)
		}
		assertCancelledLabelMode(t, resp)
	})
}

// Under the sandbox, a stack the loader refuses runs through the same launcher
// with only -p, from an empty directory inside the operation's scratch dir.
func TestLabelModeThroughTheLauncher(t *testing.T) {
	for key, value := range map[string]string{
		"COMPOSE_FILE": "/tmp/decoy.yaml", "COMPOSE_PATH_SEPARATOR": ";", "COMPOSE_ENV_FILES": "/tmp/decoy.env",
		"COMPOSE_PROFILES": "decoy", "COMPOSE_PROJECT_NAME": "decoy", "COMPOSE_DISABLE_ENV_FILE": "false",
		"SSH_AUTH_SOCK": "/tmp/decoy.sock",
	} {
		t.Setenv(key, value)
	}
	r := newLoadRig(t)
	r.cm.lister = fakeLister{containers: stackContainers(r.stack)}
	mkfile(t, r.self, []byte("#!/bin/sh\n"+
		"if [ \"$4\" = compose-load ]; then\n"+
		"  cat >/dev/null\n"+
		"  printf '%s' '{\"refusal\":\"refusing compose input: env_file references a path outside the stack directory\"}'\n"+
		"  exit 0\n"+
		"fi\n"+
		"printf '%s\\n' \"$@\" > '"+r.rec+"/run-args'\n"+
		"pwd -P > '"+r.rec+"/run-cwd'\n"+
		"ls -A > '"+r.rec+"/run-ls'\n"+
		"env > '"+r.rec+"/run-env'\n"+
		"cat <&3 > '"+r.rec+"/run-policy.json'\n"+
		fakeLauncherExecs+
		"echo ran\n"), 0o755)

	resp, err := r.cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "down"})
	if err != nil {
		t.Fatal(err)
	}
	wantNote := "compose input refused (env_file references a path outside the stack directory); ran by project label only, so post_start and pre_stop hooks don't run"
	if !resp.Success || !resp.LabelMode || resp.Output != wantNote+"\nran\n" {
		t.Fatalf("resp = %+v", resp)
	}

	args, _ := r.read(t, "run-args")
	lines := logLines(args)
	if len(lines) != 7 || !slices.Equal(lines[:2], []string{"compose-exec", "--"}) || filepath.Base(lines[2]) != "fake-compose" ||
		!slices.Equal(lines[3:], []string{"-p", "proj", "down", "--remove-orphans"}) {
		t.Fatalf("launcher args = %q", lines)
	}

	rawEnv, _ := r.read(t, "run-env")
	env := envMapOf(logLines(rawEnv))
	for _, key := range append([]string{"SSH_AUTH_SOCK"}, labelScrubEnv...) {
		if v, ok := env[key]; ok {
			t.Errorf("%s=%q reached the label-mode child", key, v)
		}
	}
	if env["COMPOSE_DISABLE_ENV_FILE"] != "true" {
		t.Errorf("COMPOSE_DISABLE_ENV_FILE = %q", env["COMPOSE_DISABLE_ENV_FILE"])
	}

	scratch := filepath.Join(r.tmpBase, composeScratchDir)
	opDir := env["TMPDIR"]
	if filepath.Dir(opDir) != scratch || env["DOCKER_CONFIG"] != filepath.Join(opDir, "docker-config") {
		t.Fatalf("TMPDIR = %q, DOCKER_CONFIG = %q, want them under %q", opDir, env["DOCKER_CONFIG"], scratch)
	}
	resolvedScratch, err := filepath.EvalSymlinks(scratch)
	if err != nil {
		t.Fatal(err)
	}
	cwd, _ := r.read(t, "run-cwd")
	cwd = strings.TrimSpace(cwd)
	if filepath.Dir(cwd) != filepath.Join(resolvedScratch, filepath.Base(opDir)) || !strings.HasPrefix(filepath.Base(cwd), "label-cwd-") {
		t.Fatalf("working directory = %q, want a label-cwd dir inside %q", cwd, opDir)
	}
	if ls, ok := r.read(t, "run-ls"); !ok || strings.TrimSpace(ls) != "" {
		t.Errorf("working directory holds %q, want it empty", ls)
	}
	var pol sandbox.Policy
	raw, _ := r.read(t, "run-policy.json")
	if err := json.Unmarshal([]byte(raw), &pol); err != nil {
		t.Fatalf("policy %q: %v", raw, err)
	}
	if !slices.Contains(pol.ReadWrite, opDir) {
		t.Errorf("read_write = %q lacks the operation dir %q", pol.ReadWrite, opDir)
	}
	if entries, err := os.ReadDir(scratch); err != nil || len(entries) != 0 {
		t.Errorf("scratch left behind: %v, %v", entries, err)
	}
}

// A loader that can't be set up or started says nothing about the stack's files,
// so it doesn't fall back.
func TestLabelModeDoesNotStandInForABrokenLoader(t *testing.T) {
	r := newLoadRig(t)
	r.cm.lister = fakeLister{containers: stackContainers(r.stack)}
	r.loader(t, fakeLauncherExecs)
	old := marshalComposeLoadRequest
	marshalComposeLoadRequest = func(ComposeLoadRequest) ([]byte, error) { return nil, errors.New("test fault") }
	t.Cleanup(func() { marshalComposeLoadRequest = old })

	resp, err := r.cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "down"})
	if err != nil {
		t.Fatal(err)
	}
	assertNotLabelMode(t, "down", resp)
	if !strings.Contains(resp.Error, composeLoadFailed) {
		t.Fatalf("error = %q", resp.Error)
	}
	if args, ran := r.read(t, "load-args"); ran {
		t.Fatalf("the launcher ran with %q", args)
	}
}

func wantFinal(t *testing.T, err error, final bool) {
	t.Helper()
	var refused *composeInputError
	if !errors.As(err, &refused) {
		t.Fatalf("err = %v, want a compose input refusal", err)
	}
	if refused.final != final {
		t.Errorf("%q: final = %v, want %v", refused.msg, refused.final, final)
	}
}

// Every refusal the confined guard can return is either final or a verdict on
// the stack's files that label mode may stand in for.
func TestConfinedGuardRefusalFinality(t *testing.T) {
	call := func(t *testing.T, r *loadRig, req ComposeRequest, pin *os.File) error {
		t.Helper()
		_, err := r.cm.guardPlan(t.Context(), req, r.cm.buildEnv(), pin, nil)
		return err
	}
	app := ComposeRequest{StackName: "app", Operation: "down"}
	refusal := func(final bool) string {
		b, err := json.Marshal(ComposeLoadResponse{Refusal: "refusing compose input: the reason", Final: final})
		if err != nil {
			t.Fatal(err)
		}
		return "printf '%s' '" + string(b) + "'"
	}

	for name, tc := range map[string]struct {
		final bool
		err   func(t *testing.T, r *loadRig) error
	}{
		"stack directory not valid": {true, func(t *testing.T, r *loadRig) error {
			return call(t, r, ComposeRequest{StackName: "app", StackDir: "../x", Operation: "down"}, r.pin(t, "app"))
		}},
		"stack directory missing": {true, func(t *testing.T, r *loadRig) error {
			return call(t, r, ComposeRequest{StackName: "gone", Operation: "down"}, r.pin(t, "app"))
		}},
		"no pinned stack directory": {true, func(t *testing.T, r *loadRig) error {
			return call(t, r, app, nil)
		}},
		"pinned stack directory moved": {true, func(t *testing.T, r *loadRig) error {
			pin := r.pin(t, "app")
			if err := os.Rename(r.stack, r.stack+"-old"); err != nil {
				t.Fatal(err)
			}
			mkStack(t, r.stack)
			return call(t, r, app, pin)
		}},
		"agent executable under STACKS_DIR": {true, func(t *testing.T, r *loadRig) error {
			r.cm.sandbox.self = filepath.Join(r.stack, "portwing")
			return call(t, r, app, r.pin(t, "app"))
		}},
		"loader policy can't be built": {true, func(t *testing.T, r *loadRig) error {
			old := elfInspect
			elfInspect = func(string) (elfLoaderInfo, error) { return elfLoaderInfo{}, errors.New("test fault") }
			t.Cleanup(func() { elfInspect = old })
			return call(t, r, app, r.pin(t, "app"))
		}},
		"loader can't be started": {true, func(t *testing.T, r *loadRig) error {
			mkfile(t, r.self, []byte("#!/nonexistent/interpreter\n"), 0o755)
			return call(t, r, app, r.pin(t, "app"))
		}},
		"the loader's final refusal": {true, func(t *testing.T, r *loadRig) error {
			r.loader(t, refusal(true))
			return call(t, r, app, r.pin(t, "app"))
		}},
		"the loader's refusal of the files": {false, func(t *testing.T, r *loadRig) error {
			r.loader(t, refusal(false))
			return call(t, r, app, r.pin(t, "app"))
		}},
		"loader failed": {false, func(t *testing.T, r *loadRig) error {
			r.loader(t, "exit 1")
			return call(t, r, app, r.pin(t, "app"))
		}},
		"loader wrote too much": {false, func(t *testing.T, r *loadRig) error {
			r.loader(t, "head -c 2000000 /dev/zero")
			return call(t, r, app, r.pin(t, "app"))
		}},
		"loader wrote nonsense": {false, func(t *testing.T, r *loadRig) error {
			r.loader(t, "echo nonsense")
			return call(t, r, app, r.pin(t, "app"))
		}},
		"loader's plan rejected": {false, func(t *testing.T, r *loadRig) error {
			r.loader(t, r.planJSON("", []string{"/etc/hosts"}, nil))
			return call(t, r, app, r.pin(t, "app"))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newLoadRig(t)
			wantFinal(t, tc.err(t, r), tc.final)
		})
	}

	t.Run("stack directory gone when the plan is checked", func(t *testing.T) {
		gone := filepath.Join(t.TempDir(), "gone")
		_, err := validateLoadPlan(&ComposeLoadPlan{ProjectDir: gone, Files: []string{filepath.Join(gone, "compose.yaml")}}, gone, gone, "", false, nil)
		wantFinal(t, err, true)
	})
}

// The guard itself, which the loader also runs, marks the same refusals, and the
// loader's response carries the mark back.
func TestGuardLoadRefusalFinality(t *testing.T) {
	cm, stack, _ := guardFixture(t, outsideEnvYAML, nil)
	stacks := filepath.Dir(stack)
	// The load asks for the project name before it reads what the files
	// reference, so without one it panics and never reaches their refusal.
	named := func(*composeGuard, []string) (string, error) { return "p", nil }
	for _, tc := range []struct {
		name  string
		dir   string
		final bool
	}{
		{"stack directory not valid", "../x", true},
		{"stack directory missing", "gone", true},
		{"content of the files", "app", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := cm.guardLoad(t.Context(), tc.dir, "", nil, nil, false, named)
			wantFinal(t, err, tc.final)
			if strings.Contains(err.Error(), composeLoadFailed) {
				t.Fatalf("err = %v, want the guard's own refusal", err)
			}
			resp, err := RunComposeLoad(t.Context(), loadRequestJSON(t, ComposeLoadRequest{StacksDir: stacks, StackDir: tc.dir, ProjectName: "p"}), []string{"PATH=/usr/bin"})
			if err != nil || resp.Refusal == "" || resp.Final != tc.final {
				t.Fatalf("response = %+v, %v; want a refusal with final %v", resp, err, tc.final)
			}
			if tc.dir == "app" && !strings.Contains(resp.Refusal, "env_file") {
				t.Fatalf("refusal = %q, want it to be about the env_file", resp.Refusal)
			}
		})
	}
	t.Run("confined stack directory missing", func(t *testing.T) {
		_, err := cm.guardLoad(t.Context(), "gone", "", nil, nil, true, named)
		wantFinal(t, err, true)
	})
	t.Run("stacks directory can't be opened", func(t *testing.T) {
		gone := &ComposeManager{stacksDir: filepath.Join(stacks, "no-such-dir")}
		_, err := gone.guardLoad(t.Context(), "app", "", nil, nil, false, named)
		wantFinal(t, err, true)
	})
}

// Compose v1 searches for a compose file even with -p, so it can't run by label.
func TestLabelModeNeedsComposeV2(t *testing.T) {
	for _, tc := range []struct {
		version string
		runs    bool
	}{
		{"docker-compose version 1.29.2, build 5becea4c", false},
		{"Docker Compose version v2.40.3", true},
		{"Docker Compose version dev", true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			cm, stack := refusedStack(t)
			cm.lister = fakeLister{containers: stackContainers(stack)}
			cm.isV2, cm.versionIDSet = false, true
			old := composeVersionProbe
			t.Cleanup(func() { composeVersionProbe = old })
			composeVersionProbe = func(context.Context, string, []string, ...string) (string, error) {
				return tc.version, nil
			}
			resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "down"})
			if err != nil {
				t.Fatal(err)
			}
			if resp.Success != tc.runs || resp.LabelMode != tc.runs {
				t.Fatalf("resp = %+v, want run by label = %v", resp, tc.runs)
			}
			if !tc.runs && !strings.Contains(resp.Error, "needs Compose v2 or later") {
				t.Fatalf("error = %q", resp.Error)
			}
		})
	}
}
