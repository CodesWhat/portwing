// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/sandbox"
)

const sandboxRequiredRefusal = "refusing compose input: the Compose sandbox is required but unavailable"

// stubSandbox swaps the Landlock probe and the executable lookup.
func stubSandbox(t *testing.T, probeOK bool, abi int, exe string, exeErr error) {
	t.Helper()
	oldProbe, oldExe := sandboxProbe, sandboxExecutable
	sandboxProbe = func() (int, bool) {
		if !probeOK {
			return 0, false
		}
		return abi, true
	}
	sandboxExecutable = func() (string, error) { return exe, exeErr }
	t.Cleanup(func() { sandboxProbe, sandboxExecutable = oldProbe, oldExe })
}

// sandboxRig is a manager whose Compose binary and launcher are scripts that
// record what they were given into rec.
type sandboxRig struct {
	cm      *ComposeManager
	stacks  string
	rec     string
	compose string
	self    string
	tmpBase string
}

// fakeLauncherExecs is the line a fake launcher runs to report, as the real one
// does, that its next step is the exec.
const fakeLauncherExecs = "printf 'exec\\n' >&5\n"

func newSandboxRig(t *testing.T) *sandboxRig {
	t.Helper()
	// The fake launcher below stands in for the Compose run only: it can't load
	// a project, so the guard runs in process here. compose_load_test.go fakes
	// the loader itself.
	useInProcessGuard(t)
	r := &sandboxRig{stacks: t.TempDir(), rec: t.TempDir(), tmpBase: useTmpBase(t)}
	mkStack(t, filepath.Join(r.stacks, "app"))
	r.compose = filepath.Join(r.rec, "fake-compose")
	mkfile(t, r.compose, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+r.rec+"/compose-args'\nprintf '%s' \"$TMPDIR\" > '"+r.rec+"/compose-tmpdir'\nprintf '%s' \"${SSH_AUTH_SOCK-unset}\" > '"+r.rec+"/compose-ssh'\n"), 0o755)
	r.self = filepath.Join(r.rec, "fake-self")
	mkfile(t, r.self, []byte("#!/bin/sh\n"+
		"printf '%s\\n' \"$@\" > '"+r.rec+"/self-args'\n"+
		"cat <&3 > '"+r.rec+"/policy.json'\n"+
		"printf '%s' \"$TMPDIR\" > '"+r.rec+"/self-tmpdir'\n"+
		"printf '%s' \"$BUILDX_CONFIG\" > '"+r.rec+"/self-buildx'\n"+
		"printf '%s' \"$DOCKER_CONFIG\" > '"+r.rec+"/self-dockercfg'\n"+
		"cat \"$DOCKER_CONFIG/config.json\" > '"+r.rec+"/self-dockercfg-json' 2>/dev/null\n"+
		"printf '%s' \"${SSH_AUTH_SOCK-unset}\" > '"+r.rec+"/self-ssh'\n"+
		"printf '%s' \"${PORTWING_COMPOSE_EXEC_DEBUG-unset}\" > '"+r.rec+"/self-debug'\n"+
		"printf '%s' \"$DOCKER_HOST\" > '"+r.rec+"/self-dockerhost'\n"+
		"test -d /dev/fd/4 && echo yes > '"+r.rec+"/fd4-isdir'\n"+
		"test -p /dev/fd/5 && echo yes > '"+r.rec+"/fd5-ispipe'\n"+
		"test -f /dev/fd/6 && echo yes > '"+r.rec+"/fd6-isfile'\n"+
		fakeLauncherExecs+
		"test -d \"$TMPDIR\" && echo yes > '"+r.rec+"/tmpdir-existed'\n"), 0o755)
	// The fake launcher records the policy without executing Compose under Landlock.
	inspect := elfInspect
	elfInspect = func(path string) (elfLoaderInfo, error) {
		info, err := inspect(path)
		if filepath.Base(path) == "fake-compose" {
			info.script = false
		}
		return info, err
	}
	t.Cleanup(func() { elfInspect = inspect })
	r.cm = &ComposeManager{stacksDir: r.stacks, composeBin: r.compose}
	return r
}

func (r *sandboxRig) up(t *testing.T) *ComposeResponse {
	t.Helper()
	resp, err := r.cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	return resp
}

func (r *sandboxRig) read(t *testing.T, name string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.rec, name))
	if errors.Is(err, os.ErrNotExist) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b), true
}

func logLines(buf string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(buf), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

func TestWithSandboxScript(t *testing.T) {
	for _, mode := range []string{"auto", "required"} {
		t.Run(mode, func(t *testing.T) {
			r := newSandboxRig(t)
			wrapper := filepath.Join(r.rec, "docker-compose")
			mkfile(t, wrapper, []byte("#!/bin/sh\nexit 0\n"), 0o755)
			r.cm.composeBin = wrapper
			stubSandbox(t, true, 4, r.self, nil)
			r.cm.WithSandbox(mode)
			if info, ok := r.cm.SandboxInfo(); !ok || info.Active || !strings.Contains(info.Reason, "is a script") {
				t.Fatalf("SandboxInfo = %+v, %v", info, ok)
			}
			if resp := r.up(t); resp.Success != (mode == "auto") || (mode == "required" && !strings.Contains(resp.Error, sandboxRequiredRefusal)) {
				t.Fatalf("unexpected script result: %+v", resp)
			}
		})
	}
}

func TestWithSandboxStartup(t *testing.T) {
	cases := []struct {
		name       string
		mode       string
		probeOK    bool
		wantActive bool
		wantLevel  string
		wantText   []string
	}{
		{"auto available", "auto", true, true, "level=INFO", []string{"compose sandbox active", "landlock_abi=4"}},
		{"auto unavailable", "auto", false, false, "level=WARN", []string{"best effort", "Landlock is unavailable"}},
		{"required available", "required", true, true, "level=INFO", []string{"compose sandbox active", "landlock_abi=4"}},
		{"required unavailable", "required", false, false, "level=ERROR", []string{"required but unavailable", "compose operations are refused"}},
		{"off with landlock", "off", true, false, "level=WARN", []string{"disabled by COMPOSE_SANDBOX=off"}},
		{"off without landlock", "off", false, false, "level=WARN", []string{"disabled by COMPOSE_SANDBOX=off"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSandboxRig(t)
			stubSandbox(t, tc.probeOK, 4, r.self, nil)
			logs := captureSlog(t)
			r.cm.WithSandbox(tc.mode)

			lines := logLines(logs.String())
			if len(lines) != 1 {
				t.Fatalf("startup log lines = %d, want 1: %s", len(lines), logs)
			}
			if !strings.Contains(lines[0], tc.wantLevel) {
				t.Errorf("line %q lacks %s", lines[0], tc.wantLevel)
			}
			for _, want := range tc.wantText {
				if !strings.Contains(lines[0], want) {
					t.Errorf("line %q lacks %q", lines[0], want)
				}
			}
			info, ok := r.cm.SandboxInfo()
			if !ok || info.Mode != tc.mode || info.Active != tc.wantActive {
				t.Fatalf("SandboxInfo = %+v, %v", info, ok)
			}
			if tc.wantActive && info.ABI != 4 {
				t.Errorf("ABI = %d, want 4", info.ABI)
			}
			if !tc.wantActive && info.Reason == "" {
				t.Error("inactive sandbox reports no reason")
			}
		})
	}
}

// Landlock ABI 1 and 2 can't confine truncate. Auto still sandboxes, since
// reads are the exfiltration boundary, and says the confinement is partial;
// required wants ABI 3 or newer.
func TestWithSandboxABIFloor(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        string
		abi         int
		wantActive  bool
		wantPartial bool
		wantLevel   string
		wantText    string
	}{
		{"auto abi 1 is partial", "auto", 1, true, true, "level=WARN", "partial"},
		{"auto abi 2 is partial", "auto", 2, true, true, "level=WARN", "partial"},
		{"auto abi 3 is full", "auto", 3, true, false, "level=INFO", "compose sandbox active"},
		{"required abi 1 is unavailable", "required", 1, false, false, "level=ERROR", "required but unavailable"},
		{"required abi 2 is unavailable", "required", 2, false, false, "level=ERROR", "required but unavailable"},
		{"required abi 3 is active", "required", 3, true, false, "level=INFO", "compose sandbox active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSandboxRig(t)
			stubSandbox(t, true, tc.abi, r.self, nil)
			logs := captureSlog(t)
			r.cm.WithSandbox(tc.mode)

			info, _ := r.cm.SandboxInfo()
			if info.Active != tc.wantActive || info.Partial != tc.wantPartial || info.ABI != tc.abi {
				t.Fatalf("info = %+v", info)
			}
			if (info.Reason != "") != (tc.wantPartial || !tc.wantActive) {
				t.Errorf("reason = %q", info.Reason)
			}
			if tc.wantPartial && !strings.Contains(info.Reason, "truncate") {
				t.Errorf("partial reason %q doesn't say what isn't confined", info.Reason)
			}
			lines := logLines(logs.String())
			if len(lines) != 1 || !strings.Contains(lines[0], tc.wantLevel) || !strings.Contains(lines[0], tc.wantText) {
				t.Fatalf("log = %s, want one %s line with %q", logs, tc.wantLevel, tc.wantText)
			}
			if tc.wantPartial && !strings.Contains(lines[0], "landlock_abi="+string(rune('0'+tc.abi))) {
				t.Errorf("line %q lacks the ABI", lines[0])
			}
			if !tc.wantActive && tc.mode == "required" {
				if resp := r.up(t); resp.Success || resp.Error != sandboxRequiredRefusal {
					t.Errorf("resp = %+v, want the required refusal", resp)
				}
			}
		})
	}
}

func TestWithSandboxUnavailableReasons(t *testing.T) {
	t.Run("executable unresolved", func(t *testing.T) {
		r := newSandboxRig(t)
		stubSandbox(t, true, 3, "", errors.New("no /proc"))
		logs := captureSlog(t)
		r.cm.WithSandbox("auto")
		info, _ := r.cm.SandboxInfo()
		if info.Active || !strings.Contains(info.Reason, "executable can't be resolved") {
			t.Fatalf("info = %+v", info)
		}
		if info.ABI != 3 {
			t.Errorf("ABI = %d, want the probe's 3", info.ABI)
		}
		if n := len(logLines(logs.String())); n != 1 {
			t.Fatalf("log lines = %d: %s", n, logs)
		}
	})
	t.Run("executable not absolute", func(t *testing.T) {
		r := newSandboxRig(t)
		stubSandbox(t, true, 3, "portwing", nil)
		r.cm.WithSandbox("auto")
		if info, _ := r.cm.SandboxInfo(); info.Active || !strings.Contains(info.Reason, "not absolute") {
			t.Fatalf("info = %+v", info)
		}
	})
	t.Run("compose binary unresolved", func(t *testing.T) {
		r := newSandboxRig(t)
		stubSandbox(t, true, 3, r.self, nil)
		r.cm.composeBin = filepath.Join(r.rec, "no-such-compose")
		logs := captureSlog(t)
		r.cm.WithSandbox("auto")
		info, _ := r.cm.SandboxInfo()
		if info.Active || !strings.Contains(info.Reason, "compose binary can't be resolved") {
			t.Fatalf("info = %+v", info)
		}
		if lines := logLines(logs.String()); len(lines) != 1 || !strings.Contains(lines[0], "level=WARN") {
			t.Fatalf("logs = %s", logs)
		}
	})
	t.Run("empty mode is a no-op", func(t *testing.T) {
		r := newSandboxRig(t)
		stubSandbox(t, true, 3, r.self, nil)
		logs := captureSlog(t)
		r.cm.WithSandbox("")
		if _, ok := r.cm.SandboxInfo(); ok || logs.Len() != 0 {
			t.Fatalf("configured = %v, logs = %s", ok, logs)
		}
	})
}

func TestWithSandboxSweepsStaleTmpDirs(t *testing.T) {
	r := newSandboxRig(t)
	stubSandbox(t, false, 0, r.self, nil)
	root := filepath.Join(r.tmpBase, composeScratchDir)
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(root, composeOpPrefix+"old")
	if err := os.Mkdir(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	r.cm.WithSandbox("off")
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale temp dir survived startup: %v", err)
	}
}

func TestExecuteSandboxActiveRunsLauncher(t *testing.T) {
	r := newSandboxRig(t)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")

	resp := r.up(t)
	if !resp.Success {
		t.Fatalf("Execute failed: %s", resp.Error)
	}
	if _, ran := r.read(t, "compose-args"); ran {
		t.Fatal("compose ran directly instead of through the launcher")
	}

	args, ok := r.read(t, "self-args")
	if !ok {
		t.Fatal("launcher never ran")
	}
	got := strings.Split(strings.TrimSpace(args), "\n")
	// The launcher is handed the resolved executable, not a name to look up.
	if len(got) < 4 || got[0] != "compose-exec" || got[1] != "--" || got[2] != resolved(t, r.compose) {
		t.Fatalf("launcher argv = %q, want compose-exec -- <resolved compose> ...", got)
	}
	for _, want := range []string{"-p", "-f", "--project-directory", "up", "-d", "--remove-orphans"} {
		if !slices.Contains(got[3:], want) {
			t.Errorf("compose argv %q lacks %q", got[3:], want)
		}
	}

	raw, _ := r.read(t, "policy.json")
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var pol sandbox.Policy
	if err := dec.Decode(&pol); err != nil {
		t.Fatalf("policy on fd 3 isn't a Policy: %v\n%s", err, raw)
	}
	tmp, _ := r.read(t, "self-tmpdir")
	scratchRoot := filepath.Join(r.tmpBase, composeScratchDir)
	if filepath.Dir(tmp) != scratchRoot || !strings.HasPrefix(filepath.Base(tmp), composeOpPrefix) {
		t.Fatalf("TMPDIR = %q, want a scratch dir under %q", tmp, scratchRoot)
	}
	if buildx, _ := r.read(t, "self-buildx"); buildx != filepath.Join(tmp, "buildx") {
		t.Errorf("BUILDX_CONFIG = %q", buildx)
	}
	if cfg, _ := r.read(t, "self-dockercfg"); cfg != filepath.Join(tmp, "docker-config") {
		t.Errorf("DOCKER_CONFIG = %q, want the scratch config dir", cfg)
	}
	if cfgJSON, ok := r.read(t, "self-dockercfg-json"); !ok || strings.Contains(cfgJSON, "currentContext") {
		t.Errorf("scratch config.json = %q, %v", cfgJSON, ok)
	}
	if !slices.Equal(pol.ReadWrite, []string{"/dev/null", tmp}) {
		t.Errorf("ReadWrite = %v, want /dev/null and %s", pol.ReadWrite, tmp)
	}
	// The stack dir is the descriptor on fd 4, never a path in the policy.
	stack := filepath.Join(r.stacks, "app")
	for _, p := range pol.Read {
		if p == stack || p == resolved(t, stack) {
			t.Errorf("Read has the stack path %q; it should travel as a descriptor", p)
		}
	}
	if !slices.Equal(pol.ReadWriteFDs, []int{composeSandboxStackFD}) || len(pol.ReadFDs) != 0 {
		t.Errorf("ReadWriteFDs = %v, ReadFDs = %v, want [%d] and none", pol.ReadWriteFDs, pol.ReadFDs, composeSandboxStackFD)
	}
	if isDir, _ := r.read(t, "fd4-isdir"); !strings.Contains(isDir, "yes") {
		t.Error("descriptor 4 wasn't an open directory in the launcher")
	}
	if isPipe, _ := r.read(t, "fd5-ispipe"); !strings.Contains(isPipe, "yes") {
		t.Error("descriptor 5 wasn't the status pipe in the launcher")
	}
	if isFile, _ := r.read(t, "fd6-isfile"); !strings.Contains(isFile, "yes") {
		t.Error("descriptor 6 wasn't the approved executable in the launcher")
	}
	// The approved executables travel as descriptors the launcher builds its
	// execute rules from, not as paths it opens again.
	if slices.Contains(pol.ReadExec, resolved(t, r.compose)) || len(pol.ReadExecFDs) == 0 || pol.ReadExecFDs[0] != composeSandboxExecFDBase {
		t.Errorf("ReadExec = %v, ReadExecFDs = %v, want the compose binary as descriptor %d", pol.ReadExec, pol.ReadExecFDs, composeSandboxExecFDBase)
	}

	if existed, _ := r.read(t, "tmpdir-existed"); !strings.Contains(existed, "yes") {
		t.Error("temp dir didn't exist while the child ran")
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("temp dir survived the operation: %v", err)
	}
}

func TestExecuteSandboxRemovesTmpDirAfterFailure(t *testing.T) {
	r := newSandboxRig(t)
	mkfile(t, r.self, []byte("#!/bin/sh\nprintf '%s' \"$TMPDIR\" > '"+r.rec+"/self-tmpdir'\nexit 3\n"), 0o755)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("required")

	resp := r.up(t)
	if resp.Success {
		t.Fatal("a failing child reported success")
	}
	tmp, _ := r.read(t, "self-tmpdir")
	if tmp == "" {
		t.Fatal("launcher never ran")
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("temp dir survived a failed operation: %v", err)
	}
}

func TestExecuteSandboxInactiveIsUnchanged(t *testing.T) {
	cases := []struct {
		name    string
		mode    string
		probeOK bool
	}{
		{"off, landlock available", "off", true},
		{"off, landlock unavailable", "off", false},
		{"auto, landlock unavailable", "auto", false},
		{"never configured", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSandboxRig(t)
			stubSandbox(t, tc.probeOK, 4, r.self, nil)
			captureSlog(t)
			r.cm.WithSandbox(tc.mode)

			resp := r.up(t)
			if !resp.Success {
				t.Fatalf("Execute failed: %s", resp.Error)
			}
			if _, ran := r.read(t, "self-args"); ran {
				t.Fatal("launcher ran with the sandbox inactive")
			}
			args, ok := r.read(t, "compose-args")
			if !ok {
				t.Fatal("compose never ran")
			}
			got := strings.Split(strings.TrimSpace(args), "\n")
			if got[0] != "-p" || !slices.Contains(got, "up") || slices.Contains(got, "compose-exec") || slices.Contains(got, "--") {
				t.Fatalf("compose argv = %q", got)
			}
			if tmp, _ := r.read(t, "compose-tmpdir"); strings.Contains(tmp, composeScratchDir) {
				t.Errorf("TMPDIR = %q: the compose scratch dir was set with the sandbox inactive", tmp)
			}
			entries, err := os.ReadDir(r.tmpBase)
			if err != nil || len(entries) != 0 {
				t.Errorf("temp base = %v, %v: an inactive sandbox must not create a temp dir", entries, err)
			}
		})
	}
}

func TestExecuteSandboxRequiredUnavailableRefuses(t *testing.T) {
	r := newSandboxRig(t)
	stubSandbox(t, false, 0, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("required")

	resp := r.up(t)
	if resp.Success || resp.Error != sandboxRequiredRefusal {
		t.Fatalf("resp = %+v, want a refusal %q", resp, sandboxRequiredRefusal)
	}
	for _, f := range []string{"compose-args", "self-args"} {
		if _, ran := r.read(t, f); ran {
			t.Errorf("%s: a process started for a refused operation", f)
		}
	}
	if !strings.HasPrefix(resp.Error, "refusing compose input: ") {
		t.Error("refusal doesn't use the compose input refusal shape")
	}
}

// TestExecuteSandboxKeepsPidAndTimeout checks the extra exec layer keeps the
// pid supervision tracks, and that cancelling a run still ends it.
func TestExecuteSandboxKeepsPidAndTimeout(t *testing.T) {
	t.Run("pid survives the launcher's exec", func(t *testing.T) {
		r := newSandboxRig(t)
		mkfile(t, r.self, []byte("#!/bin/sh\n"+
			"echo $$ > '"+r.rec+"/pid-before'\n"+
			fakeLauncherExecs+
			"exec sh -c 'echo $$ > \""+r.rec+"/pid-after\"'\n"), 0o755)
		stubSandbox(t, true, 4, r.self, nil)
		captureSlog(t)
		r.cm.WithSandbox("auto")
		if resp := r.up(t); !resp.Success {
			t.Fatalf("Execute failed: %s", resp.Error)
		}
		before, _ := r.read(t, "pid-before")
		after, _ := r.read(t, "pid-after")
		if before == "" || before != after {
			t.Fatalf("pid before exec %q, after %q", before, after)
		}
	})

	t.Run("timeout kills the exec'd child and removes the temp dir", func(t *testing.T) {
		r := newSandboxRig(t)
		mkfile(t, r.self, []byte("#!/bin/sh\nprintf '%s' \"$TMPDIR\" > '"+r.rec+"/self-tmpdir'\nexec sleep 30\n"), 0o755)
		stubSandbox(t, true, 4, r.self, nil)
		captureSlog(t)
		r.cm.WithSandbox("auto")

		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		start := time.Now()
		resp, err := r.cm.Execute(ctx, ComposeRequest{StackName: "app", Operation: "up"})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Success || !resp.Cancelled {
			t.Fatalf("resp = %+v, want a cancelled failure", resp)
		}
		if d := time.Since(start); d > 20*time.Second {
			t.Fatalf("cancel took %v", d)
		}
		tmp, _ := r.read(t, "self-tmpdir")
		if tmp == "" {
			t.Fatal("launcher never ran")
		}
		if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
			t.Fatalf("temp dir survived the timeout: %v", err)
		}
	})
}

func TestHostInfoReportsSandbox(t *testing.T) {
	r := newSandboxRig(t)
	stubSandbox(t, true, 5, r.self, nil)
	captureSlog(t)

	if host := r.cm.HostInfo(); host.Sandbox != nil {
		t.Fatalf("unconfigured sandbox reported: %+v", host.Sandbox)
	}
	r.cm.WithSandbox("required")
	host := r.cm.HostInfo()
	if host.Sandbox == nil || *host.Sandbox != (ComposeSandboxInfo{Mode: "required", Active: true, ABI: 5}) {
		t.Fatalf("Sandbox = %+v", host.Sandbox)
	}
	b, err := json.Marshal(host)
	if err != nil {
		t.Fatal(err)
	}
	if want := `"sandbox":{"mode":"required","active":true,"abi":5}`; !strings.Contains(string(b), want) {
		t.Fatalf("json = %s, want %s", b, want)
	}

	off := newSandboxRig(t)
	captureSlog(t)
	off.cm.WithSandbox("off")
	b, _ = json.Marshal(off.cm.HostInfo())
	if want := `"sandbox":{"mode":"off","active":false,"reason":"COMPOSE_SANDBOX=off"}`; !strings.Contains(string(b), want) {
		t.Fatalf("json = %s, want %s", b, want)
	}
}

// SSH_AUTH_SOCK reaches the sandboxed Compose only with COMPOSE_SSH_AGENT=allow,
// and the agent socket is then the one extra socket the policy names.
func TestExecuteSandboxSSHAgent(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		wantSock bool
	}{{"", false}, {ComposeSSHAgentDeny, false}, {ComposeSSHAgentAllow, true}} {
		t.Run("mode "+tc.mode, func(t *testing.T) {
			r := newSandboxRig(t)
			agent := filepath.Join(r.rec, "agent.sock")
			mkfile(t, agent, nil, 0o600)
			docker := filepath.Join(r.rec, "docker.sock")
			mkfile(t, docker, nil, 0o600)
			r.cm.dockerSocket = docker
			t.Setenv("SSH_AUTH_SOCK", agent)
			stubSandbox(t, true, 9, r.self, nil)
			captureSlog(t)
			r.cm.WithSandbox("auto").WithSSHAgent(tc.mode)

			if resp := r.up(t); !resp.Success {
				t.Fatalf("Execute failed: %s", resp.Error)
			}
			got, _ := r.read(t, "self-ssh")
			if tc.wantSock && got != agent || !tc.wantSock && got != "unset" {
				t.Errorf("SSH_AUTH_SOCK in the child = %q, want agent %v", got, tc.wantSock)
			}
			raw, _ := r.read(t, "policy.json")
			var pol sandbox.Policy
			if err := json.Unmarshal([]byte(raw), &pol); err != nil {
				t.Fatal(err)
			}
			want := []string{docker}
			if tc.wantSock {
				want = append(want, agent)
			}
			if !slices.Equal(pol.UnixSockets, want) {
				t.Errorf("UnixSockets = %v, want %v", pol.UnixSockets, want)
			}
		})
	}
}

// A stack that builds from ${TMPDIR:-.} validated against the stack dir before,
// then built from the scratch dir. Now the guard sees the scratch dir and
// refuses it.
func TestExecuteSandboxGuardSeesTheScratchTMPDIR(t *testing.T) {
	r := newSandboxRig(t)
	mkfile(t, filepath.Join(r.stacks, "app", "compose.yaml"), []byte("services:\n  a:\n    build:\n      context: ${TMPDIR:-.}\n"), 0o600)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")

	resp := r.up(t)
	if resp.Success || !strings.Contains(resp.Error, "refusing compose input") {
		t.Fatalf("resp = %+v, want the TMPDIR build context refused", resp)
	}
	if _, ran := r.read(t, "self-args"); ran {
		t.Error("the launcher ran for a refused stack")
	}
	if entries, _ := os.ReadDir(filepath.Join(r.tmpBase, composeScratchDir)); len(entries) != 0 {
		t.Errorf("scratch dirs left behind: %v", entries)
	}
}

// Without a pinned stack directory the sandbox run refuses before any process
// starts.
func TestExecuteSandboxNeedsTheStackDescriptor(t *testing.T) {
	r := newSandboxRig(t)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")
	cmd := exec.Command(r.compose)
	op, err := newComposeOp("")
	if err != nil {
		t.Fatal(err)
	}
	defer op.Close()
	err = r.cm.runCompose(cmd, composeLaunch{op: op})
	if err == nil || cmd.Process != nil {
		t.Fatalf("err = %v, process started = %v", err, cmd.Process != nil)
	}
}

// launchFor builds the inputs runCompose needs for the rig's app stack: the
// pinned directory, its path and the Compose identity.
func (r *sandboxRig) launchFor(t *testing.T) (composeLaunch, func()) {
	t.Helper()
	op, err := newComposeOp("")
	if err != nil {
		t.Fatal(err)
	}
	stack, err := r.cm.pinStackDir(stackKey(t, r.stacks, "app"))
	if err != nil {
		op.Close()
		t.Fatal(err)
	}
	id, err := r.cm.verifyHostCompose()
	if err != nil {
		t.Fatal(err)
	}
	return composeLaunch{op: op, stack: stack, projectDir: filepath.Join(r.stacks, "app"), compose: id}, func() {
		_ = stack.Close()
		op.Close()
	}
}

// P2-1: a stack path swapped for a sibling between validation and launch is
// refused before anything starts.
func TestRunComposeRefusesASwappedStackDirectory(t *testing.T) {
	r := newSandboxRig(t)
	mkStack(t, filepath.Join(r.stacks, "sibling"))
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")
	l, done := r.launchFor(t)
	defer done()

	app := filepath.Join(r.stacks, "app")
	if err := os.Rename(app, app+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(r.stacks, "sibling"), app); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(r.compose)
	err := r.cm.runCompose(cmd, l)
	if err == nil || !strings.Contains(err.Error(), "stack directory changed") || cmd.Process != nil {
		t.Fatalf("err = %v, process started = %v, want a changed-directory refusal", err, cmd.Process != nil)
	}
	if _, ran := r.read(t, "self-args"); ran {
		t.Error("the launcher ran against a swapped stack directory")
	}
}

// P2-1 through Execute: the directory is pinned before the guard loads
// anything, so a stack that doesn't exist is refused as before.
func TestExecuteSandboxMissingStackIsRefused(t *testing.T) {
	r := newSandboxRig(t)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")
	resp, err := r.cm.Execute(t.Context(), ComposeRequest{StackName: "app", StackDir: "gone/never", Operation: "down"})
	if err != nil || resp.Success || !strings.Contains(resp.Error, "the stack directory does not exist") {
		t.Fatalf("resp = %+v, %v, want the missing stack refused", resp, err)
	}
	if _, ran := r.read(t, "self-args"); ran {
		t.Error("the launcher ran for a missing stack")
	}
}

// P2-5: the Compose that was approved is the one that launches, in both the
// sandboxed and direct paths.
func TestRunComposeRefusesAChangedComposeExecutable(t *testing.T) {
	replace := func(t *testing.T, r *sandboxRig) {
		t.Helper()
		next := r.compose + ".new"
		mkfile(t, next, []byte("#!/bin/sh\n# an upgrade\n"), 0o755)
		if err := os.Rename(next, r.compose); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("sandboxed", func(t *testing.T) {
		r := newSandboxRig(t)
		stubSandbox(t, true, 4, r.self, nil)
		captureSlog(t)
		r.cm.WithSandbox("auto")
		l, done := r.launchFor(t)
		defer done()
		replace(t, r)
		cmd := exec.Command(r.compose)
		err := r.cm.runCompose(cmd, l)
		if err == nil || !strings.Contains(err.Error(), "executable changed") || cmd.Process != nil {
			t.Fatalf("err = %v, process started = %v", err, cmd.Process != nil)
		}
	})
	t.Run("direct", func(t *testing.T) {
		r := newSandboxRig(t)
		id, err := r.cm.verifyHostCompose()
		if err != nil {
			t.Fatal(err)
		}
		replace(t, r)
		cmd := exec.Command(r.compose)
		err = r.cm.runCompose(cmd, composeLaunch{compose: id})
		if err == nil || !strings.Contains(err.Error(), "executable changed") || cmd.Process != nil {
			t.Fatalf("err = %v, process started = %v", err, cmd.Process != nil)
		}
	})
}

// replaceComposeBinary swaps the rig's Compose for a different file, the way an
// upgrade or an attacker would.
func (r *sandboxRig) replaceComposeBinary(t *testing.T) {
	t.Helper()
	next := r.compose + ".new"
	mkfile(t, next, []byte("#!/bin/sh\n# swapped during the journal sync\n"), 0o755)
	if err := os.Rename(next, r.compose); err != nil {
		t.Fatal(err)
	}
}

// The journal prepare (beforeStart) runs before the executable identity
// checks, so a binary swapped during its sync is refused rather than launched.
// The swap happens inside the hook, which is where the slow sync sits: with the
// old order the check had already passed and the swapped file would have run.
func TestRunComposeRunsBeforeStartBeforeTheIdentityChecks(t *testing.T) {
	t.Run("direct", func(t *testing.T) {
		r := newSandboxRig(t)
		id, err := r.cm.verifyHostCompose()
		if err != nil {
			t.Fatal(err)
		}
		var order []string
		started := false
		cmd := exec.Command(r.compose)
		err = r.cm.runCompose(cmd, composeLaunch{
			compose: id,
			beforeStart: func() error {
				order = append(order, "prepare")
				r.replaceComposeBinary(t)
				return nil
			},
			started: func() { started = true },
		})
		if err == nil || !strings.Contains(err.Error(), "executable changed") {
			t.Fatalf("err = %v, want the swapped executable refused", err)
		}
		if !slices.Equal(order, []string{"prepare"}) || started || cmd.Process != nil {
			t.Fatalf("order = %v, started = %v, process started = %v", order, started, cmd.Process != nil)
		}
	})
	t.Run("sandboxed", func(t *testing.T) {
		r := newSandboxRig(t)
		stubSandbox(t, true, 4, r.self, nil)
		captureSlog(t)
		r.cm.WithSandbox("auto")
		l, done := r.launchFor(t)
		defer done()
		var order []string
		started := false
		l.beforeStart = func() error {
			order = append(order, "prepare")
			r.replaceComposeBinary(t)
			return nil
		}
		l.started = func() { started = true }
		cmd := exec.Command(r.compose)
		err := r.cm.runCompose(cmd, l)
		if err == nil || !strings.Contains(err.Error(), "executable changed") {
			t.Fatalf("err = %v, want the swapped executable refused", err)
		}
		if !slices.Equal(order, []string{"prepare"}) || started || cmd.Process != nil {
			t.Fatalf("order = %v, started = %v, process started = %v", order, started, cmd.Process != nil)
		}
		if _, ran := r.read(t, "self-args"); ran {
			t.Error("the launcher ran after the executable changed")
		}
	})
}

// A refusal after the prepare leaves the journal applying, and the operation
// rolls back like any refused launch: the files come back, the operation
// directory is retired, and Compose never runs.
func TestExecuteRollsBackWhenAnExecutableChangesDuringThePrepare(t *testing.T) {
	files := map[string]string{"compose.yaml": "services:\n  b:\n    image: new\n", "conf/keep.txt": "new keep\n"}
	t.Run("direct", func(t *testing.T) {
		cm, stack, _ := guardFixture(t, "services:\n  a:\n    image: old\n", map[string]string{"conf/keep.txt": "old keep\n"})
		state := t.TempDir()
		cm.WithTxnDir(state)
		recordingCompose(t, cm)
		before := txnTreeSnapshot(t, stack)

		synced := false
		setTxnStep(t, func(step, _ string) {
			if step == "synced" && !synced {
				synced = true
				if err := os.WriteFile(cm.composeBin, []byte("#!/bin/sh\necho swapped during the sync, longer than before\n"), 0o755); err != nil {
					t.Error(err)
				}
			}
		})
		resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up", Files: files})
		if err != nil {
			t.Fatal(err)
		}
		if !synced {
			t.Fatal("the prepare never synced")
		}
		if resp.Success || resp.Output != "" || !strings.Contains(resp.Error, "changed") {
			t.Fatalf("resp = %+v, want the executable change refused before anything ran", resp)
		}
		requireSameTxnTree(t, txnTreeSnapshot(t, stack), before)
		if left := opDirs(t, state); len(left) != 0 {
			t.Fatalf("op dirs after the refused launch = %v", left)
		}
	})
	t.Run("sandboxed", func(t *testing.T) {
		r := newSandboxRig(t)
		stubSandbox(t, true, 4, r.self, nil)
		captureSlog(t)
		r.cm.WithSandbox("auto")
		state := t.TempDir()
		r.cm.WithTxnDir(state)
		stack := filepath.Join(r.stacks, "app")
		before := txnTreeSnapshot(t, stack)

		synced := false
		setTxnStep(t, func(step, _ string) {
			if step == "synced" && !synced {
				synced = true
				r.replaceComposeBinary(t)
			}
		})
		resp, err := r.cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up", Files: files})
		if err != nil {
			t.Fatal(err)
		}
		if !synced {
			t.Fatal("the prepare never synced")
		}
		if resp.Success || !strings.Contains(resp.Error, "changed") {
			t.Fatalf("resp = %+v, want the executable change refused", resp)
		}
		if _, ran := r.read(t, "self-args"); ran {
			t.Error("the launcher ran after the executable changed")
		}
		requireSameTxnTree(t, txnTreeSnapshot(t, stack), before)
		if left := opDirs(t, state); len(left) != 0 {
			t.Fatalf("op dirs after the refused launch = %v", left)
		}
	})
}

// The stack directory is checked again after the prepare, so one replaced
// during the sync is refused. The rollback works through the descriptor of the
// original directory: it restores the files there, wherever it was moved, and
// leaves the replacement alone.
func TestExecuteRollsBackWhenTheStackDirectoryIsReplacedDuringThePrepare(t *testing.T) {
	files := map[string]string{"compose.yaml": "services:\n  b:\n    image: new\n", "conf/new.txt": "new\n"}
	run := func(t *testing.T, cm *ComposeManager, stack string) *ComposeResponse {
		t.Helper()
		state := t.TempDir()
		cm.WithTxnDir(state)
		before := txnTreeSnapshot(t, stack)
		moved := stack + ".moved"
		var replacement map[string]string
		var steps []string
		setTxnStep(t, func(step, _ string) {
			steps = append(steps, step)
			if step != "synced" || replacement != nil {
				return
			}
			if err := os.Rename(stack, moved); err != nil {
				t.Error(err)
				return
			}
			mkStack(t, stack)
			mkfile(t, filepath.Join(stack, "theirs.txt"), []byte("theirs\n"), 0o600)
			replacement = txnTreeSnapshot(t, stack)
		})
		resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up", Files: files})
		if err != nil {
			t.Fatal(err)
		}
		if replacement == nil {
			t.Fatal("the prepare never synced")
		}
		if resp.Success || !strings.Contains(resp.Error, "stack directory changed") {
			t.Fatalf("resp = %+v, want the replaced directory refused", resp)
		}
		if slices.Contains(steps, "promote") {
			t.Fatalf("steps = %v, want no promotion", steps)
		}
		requireSameTxnTree(t, txnTreeSnapshot(t, moved), before)
		requireSameTxnTree(t, txnTreeSnapshot(t, stack), replacement)
		if left := opDirs(t, state); len(left) != 0 {
			t.Fatalf("op dirs after the refused launch = %v", left)
		}
		return resp
	}
	t.Run("direct", func(t *testing.T) {
		cm, stack, _ := guardFixture(t, "services:\n  a:\n    image: old\n", nil)
		recordingCompose(t, cm)
		if resp := run(t, cm, stack); resp.Output != "" {
			t.Errorf("Compose ran: %q", resp.Output)
		}
	})
	t.Run("sandboxed", func(t *testing.T) {
		r := newSandboxRig(t)
		stubSandbox(t, true, 4, r.self, nil)
		captureSlog(t)
		r.cm.WithSandbox("auto")
		run(t, r.cm, filepath.Join(r.stacks, "app"))
		if _, ran := r.read(t, "self-args"); ran {
			t.Error("the launcher ran against a replaced stack directory")
		}
	})
}

// An upgrade that lands while a request waits for the stack lock is judged by
// the version check: the check runs after the lock, on the binary that will
// launch.
func TestExecuteVersionCheckRunsAfterTheStackLock(t *testing.T) {
	orig := readBuildInfo
	readBuildInfo = func(r io.ReaderAt) (*debug.BuildInfo, error) {
		buf := make([]byte, 4096)
		n, _ := r.ReadAt(buf, 0)
		version := "v2.17.0"
		if strings.Contains(string(buf[:n]), "v2.14.1") {
			version = "v2.14.1"
		}
		return &debug.BuildInfo{Deps: []*debug.Module{{Path: composeGoModule, Version: version}}}, nil
	}
	t.Cleanup(func() { readBuildInfo = orig })
	r := newSandboxRig(t)
	r.cm.WithVersionCheck(ComposeVersionCheckRequire)

	key := stackKey(t, r.stacks, "app")
	unlock, err := r.cm.lockStackChain(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	respCh := make(chan *ComposeResponse, 1)
	go func() {
		resp, _ := r.cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up"})
		respCh <- resp
	}()
	// The swap waits for the request to be queued on the lock, so a check that
	// ran ahead of the lock has already seen the old binary.
	waitQueued(t, r.cm, key, 1)
	next := r.compose + ".new"
	mkfile(t, next, []byte("#!/bin/sh\n# built with v2.14.1\n"), 0o755)
	if err := os.Rename(next, r.compose); err != nil {
		t.Fatal(err)
	}
	unlock()
	resp := <-respCh
	if resp.Success || !strings.Contains(resp.Error, "v2.14.1") {
		t.Fatalf("resp = %+v, want the replaced Compose refused by the version check", resp)
	}
}

// P2-7: a Docker config source under STACKS_DIR (a request config dir that
// landed there through TMPDIR, say) is refused.
func TestRunComposeRefusesAStackControlledDockerConfig(t *testing.T) {
	r := newSandboxRig(t)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")
	l, done := r.launchFor(t)
	defer done()
	l.dockerConfig = filepath.Join(r.stacks, "app")
	cmd := exec.Command(r.compose)
	err := r.cm.runCompose(cmd, l)
	if err == nil || !strings.Contains(err.Error(), "Docker config dir is under STACKS_DIR") || cmd.Process != nil {
		t.Fatalf("err = %v, process started = %v", err, cmd.Process != nil)
	}
}

func TestRunComposeRefusesInvalidDockerConfig(t *testing.T) {
	r := newSandboxRig(t)
	stubSandbox(t, true, 4, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("required")
	l, done := r.launchFor(t)
	defer done()
	l.dockerConfig = t.TempDir()
	mkfile(t, filepath.Join(l.dockerConfig, "config.json"), []byte("{"), 0o600)

	cmd := exec.CommandContext(t.Context(), r.compose)
	err := r.cm.runCompose(cmd, l)
	if err == nil || !strings.Contains(err.Error(), "preparing the Compose docker config") || cmd.Process != nil {
		t.Fatalf("err = %v, process started = %v, want a Docker config refusal", err, cmd.Process != nil)
	}
}

func TestRunComposePolicySetupFailure(t *testing.T) {
	fault := errors.New("test policy setup failure")
	tests := []struct {
		name     string
		setFault func(t *testing.T)
		want     string
	}{
		{"encoding", func(t *testing.T) {
			old := marshalSandboxPolicy
			marshalSandboxPolicy = func(sandbox.Policy) ([]byte, error) { return nil, fault }
			t.Cleanup(func() { marshalSandboxPolicy = old })
		}, "encoding the Compose sandbox policy"},
		{"pipe creation", func(t *testing.T) {
			old := openComposeSandboxPipe
			openComposeSandboxPipe = func() (*os.File, *os.File, error) { return nil, nil, fault }
			t.Cleanup(func() { openComposeSandboxPipe = old })
		}, "opening the Compose sandbox policy pipe"},
		{"status pipe creation", func(t *testing.T) {
			old := openComposeSandboxPipe
			t.Cleanup(func() { openComposeSandboxPipe = old })
			calls := 0
			openComposeSandboxPipe = func() (*os.File, *os.File, error) {
				calls++
				if calls == 2 {
					return nil, nil, fault
				}
				return old()
			}
		}, "opening the Compose sandbox status pipe"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newSandboxRig(t)
			stubSandbox(t, true, 4, r.self, nil)
			captureSlog(t)
			r.cm.WithSandbox("required")
			l, done := r.launchFor(t)
			defer done()
			l.dockerConfig = t.TempDir()
			tc.setFault(t)

			cmd := exec.CommandContext(t.Context(), r.compose)
			err := r.cm.runCompose(cmd, l)
			if !errors.Is(err, fault) || !strings.Contains(err.Error(), tc.want) || cmd.Process != nil {
				t.Fatalf("err = %v, process started = %v, want wrapped %s error", err, cmd.Process != nil, tc.want)
			}
		})
	}
}

func TestWriteComposeSandboxPolicyLogsFailure(t *testing.T) {
	logs := captureSlog(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	writeComposeSandboxPolicy(w, []byte("{}"))
	if !strings.Contains(logs.String(), "compose sandbox policy write failed") {
		t.Fatalf("logs = %q, want the policy write failure", logs.String())
	}
}

// P2-8: COMPOSE_SSH_AGENT=deny holds in every mode, not only under an active
// sandbox, and the guard loads the project with the same environment.
func TestExecuteSSHAgentDeniedInEveryMode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    string
		probeOK bool
	}{
		{"auto, landlock unavailable", "auto", false},
		{"off", "off", true},
		{"never configured", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSandboxRig(t)
			agent := filepath.Join(r.rec, "agent.sock")
			t.Setenv("SSH_AUTH_SOCK", agent)
			stubSandbox(t, tc.probeOK, 9, r.self, nil)
			captureSlog(t)
			r.cm.WithSandbox(tc.mode).WithSSHAgent(ComposeSSHAgentDeny)

			if resp := r.up(t); !resp.Success {
				t.Fatalf("Execute failed: %s", resp.Error)
			}
			if _, ran := r.read(t, "self-args"); ran {
				t.Fatal("the launcher ran with the sandbox inactive")
			}
			if got, ok := r.read(t, "compose-ssh"); !ok || got != "unset" {
				t.Errorf("SSH_AUTH_SOCK in Compose = %q (ran %v), want it removed", got, ok)
			}
		})
	}

	t.Run("allow keeps it", func(t *testing.T) {
		r := newSandboxRig(t)
		agent := filepath.Join(r.rec, "agent.sock")
		t.Setenv("SSH_AUTH_SOCK", agent)
		stubSandbox(t, false, 9, r.self, nil)
		captureSlog(t)
		r.cm.WithSandbox("auto").WithSSHAgent(ComposeSSHAgentAllow)
		if resp := r.up(t); !resp.Success {
			t.Fatalf("Execute failed: %s", resp.Error)
		}
		if got, _ := r.read(t, "compose-ssh"); got != agent {
			t.Errorf("SSH_AUTH_SOCK in Compose = %q, want %q under allow", got, agent)
		}
	})

	// The guard sees the filtered environment: a build context interpolated from
	// SSH_AUTH_SOCK resolves to the stack under deny and out of it under allow.
	t.Run("the guard and Compose share the decision", func(t *testing.T) {
		for _, mode := range []string{ComposeSSHAgentDeny, ComposeSSHAgentAllow} {
			r := newSandboxRig(t)
			t.Setenv("SSH_AUTH_SOCK", "/etc")
			mkfile(t, filepath.Join(r.stacks, "app", "compose.yaml"), []byte("services:\n  a:\n    build:\n      context: ${SSH_AUTH_SOCK:-.}\n"), 0o600)
			stubSandbox(t, false, 9, r.self, nil)
			captureSlog(t)
			r.cm.WithSandbox("auto").WithSSHAgent(mode)
			resp := r.up(t)
			if mode == ComposeSSHAgentDeny && !resp.Success {
				t.Errorf("deny: Execute failed: %s", resp.Error)
			}
			if mode == ComposeSSHAgentAllow && (resp.Success || !strings.Contains(resp.Error, "refusing compose input")) {
				t.Errorf("allow: resp = %+v, want the outside context refused", resp)
			}
		}
	})
}

// P2-3: a stack-controlled executable refuses Compose in every mode, including
// auto on a host without Landlock, which otherwise falls back to running it.
func TestExecuteRefusesAStackControlledExecutableInEveryMode(t *testing.T) {
	for _, mode := range []string{"", "auto", "required", "off"} {
		t.Run("mode "+mode, func(t *testing.T) {
			r := newSandboxRig(t)
			stubSandbox(t, mode != "required", 4, r.self, nil)
			captureSlog(t)
			r.cm.WithSandbox(mode)
			r.cm.distrust = "docker resolves under STACKS_DIR (/stacks/bin/docker)"
			resp := r.up(t)
			if resp.Success || !strings.Contains(resp.Error, "STACKS_DIR") {
				t.Fatalf("resp = %+v, want a STACKS_DIR refusal", resp)
			}
			if _, ran := r.read(t, "compose-args"); ran {
				t.Error("Compose ran")
			}
			if _, ran := r.read(t, "self-args"); ran {
				t.Error("the launcher ran")
			}
		})
	}
}

// A stack-controlled executable found when the policy is built is a refusal
// too, never the quiet "unavailable" that auto mode runs through.
func TestWithSandboxStackControlledExecutableRefuses(t *testing.T) {
	for _, mode := range []string{"auto", "required"} {
		t.Run(mode, func(t *testing.T) {
			r := newSandboxRig(t)
			link := filepath.Join(r.rec, "linked-compose")
			if err := os.Symlink(filepath.Join(r.stacks, "app", "compose-bin"), link); err != nil {
				t.Fatal(err)
			}
			mkfile(t, filepath.Join(r.stacks, "app", "compose-bin"), []byte("#!/bin/sh\n"), 0o755)
			r.cm.composeBin = link
			stubSandbox(t, true, 9, r.self, nil)
			captureSlog(t)
			r.cm.WithSandbox(mode)
			info, _ := r.cm.SandboxInfo()
			if info.Active || !strings.Contains(info.Reason, "STACKS_DIR") {
				t.Fatalf("info = %+v, want inactive naming STACKS_DIR", info)
			}
			resp := r.up(t)
			if resp.Success || !strings.Contains(resp.Error, "STACKS_DIR") {
				t.Fatalf("resp = %+v, want a refusal in %s mode", resp, mode)
			}
			if _, ran := r.read(t, "compose-args"); ran {
				t.Error("Compose ran")
			}
		})
	}
}

// P2-4: a scratch root that overlaps STACKS_DIR refuses compose before the
// sweep or any operation touches it.
func TestWithSandboxRefusesAnOverlappingScratchRoot(t *testing.T) {
	for _, mode := range []string{"auto", "required"} {
		t.Run(mode, func(t *testing.T) {
			r := newSandboxRig(t)
			under := filepath.Join(r.stacks, "tmp")
			stale := filepath.Join(under, composeScratchDir, "op-stale")
			if err := os.MkdirAll(stale, 0o700); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-3 * time.Hour)
			_ = os.Chtimes(stale, old, old)
			composeTmpBase = func() string { return under }
			stubSandbox(t, true, 9, r.self, nil)
			captureSlog(t)
			r.cm.WithSandbox(mode)

			info, _ := r.cm.SandboxInfo()
			if info.Active || !strings.Contains(info.Reason, "overlap") {
				t.Fatalf("info = %+v, want inactive with an overlap reason", info)
			}
			if _, err := os.Lstat(stale); err != nil {
				t.Errorf("the startup sweep ran over the overlapping root: %v", err)
			}
			resp := r.up(t)
			if resp.Success || !strings.Contains(resp.Error, "overlap") {
				t.Fatalf("resp = %+v, want an overlap refusal", resp)
			}
			if _, ran := r.read(t, "compose-args"); ran {
				t.Error("Compose ran")
			}
		})
	}
	t.Run("off only skips the sweep", func(t *testing.T) {
		r := newSandboxRig(t)
		under := filepath.Join(r.stacks, "tmp")
		stale := filepath.Join(under, composeScratchDir, "op-stale")
		if err := os.MkdirAll(stale, 0o700); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-3 * time.Hour)
		_ = os.Chtimes(stale, old, old)
		composeTmpBase = func() string { return under }
		captureSlog(t)
		r.cm.WithSandbox("off")
		if _, err := os.Lstat(stale); err != nil {
			t.Errorf("the startup sweep ran over the overlapping root: %v", err)
		}
		if resp := r.up(t); !resp.Success {
			t.Fatalf("off mode refused: %s", resp.Error)
		}
	})
}

// P2-10: the launcher-only debug variable is out of the guard's environment as
// well as Compose's, and the debug decision reaches the launcher in the policy.
func TestExecuteSandboxDebugDecisionTravelsInThePolicy(t *testing.T) {
	r := newSandboxRig(t)
	t.Setenv(sandbox.DebugEnv, "/etc")
	// If the guard saw the variable this context would be /etc, outside the
	// stack, and the stack would be refused.
	mkfile(t, filepath.Join(r.stacks, "app", "compose.yaml"), []byte("services:\n  a:\n    build:\n      context: ${"+sandbox.DebugEnv+":-.}\n"), 0o600)
	stubSandbox(t, true, 9, r.self, nil)
	captureSlog(t)
	r.cm.WithSandbox("auto")
	if resp := r.up(t); !resp.Success {
		t.Fatalf("Execute failed: %s", resp.Error)
	}
	if got, _ := r.read(t, "self-debug"); got != "unset" {
		t.Errorf("the launcher got %s = %q, want it removed from the environment", sandbox.DebugEnv, got)
	}
	raw, _ := r.read(t, "policy.json")
	var pol sandbox.Policy
	if err := json.Unmarshal([]byte(raw), &pol); err != nil {
		t.Fatal(err)
	}
	if !pol.Debug {
		t.Errorf("policy = %s, want debug set from the agent's variable", raw)
	}

	// Without the variable the policy carries no debug flag.
	t.Setenv(sandbox.DebugEnv, "")
	if resp := r.up(t); !resp.Success {
		t.Fatalf("Execute failed: %s", resp.Error)
	}
	raw, _ = r.read(t, "policy.json")
	pol = sandbox.Policy{}
	_ = json.Unmarshal([]byte(raw), &pol)
	if pol.Debug {
		t.Errorf("policy = %s, want no debug for an empty variable", raw)
	}
}

func TestSandboxSockets(t *testing.T) {
	cm := &ComposeManager{}
	if got := cm.sandboxSockets(nil); !slices.Equal(got, []string{"/var/run/docker.sock"}) {
		t.Errorf("default = %v", got)
	}
	env := []string{"DOCKER_HOST=unix:///run/sock.sock", "SSH_AUTH_SOCK=/tmp/agent.sock"}
	if got := cm.sandboxSockets(env); !slices.Equal(got, []string{"/run/sock.sock"}) {
		t.Errorf("deny = %v, want only the docker socket", got)
	}
	cm.allowSSHAgent = true
	if got := cm.sandboxSockets(env); !slices.Equal(got, []string{"/run/sock.sock", "/tmp/agent.sock"}) {
		t.Errorf("allow = %v", got)
	}
	if got := cm.sandboxSockets([]string{"DOCKER_HOST=tcp://h:2375", "SSH_AUTH_SOCK=relative"}); len(got) != 0 {
		t.Errorf("tcp host and a relative agent path = %v, want none", got)
	}
}

// The launcher child's extra files land on descriptors 3, 4, 5, 6 and up, and
// the policy names the same numbers: the stack at 4, the status pipe at 5 (the
// descriptor the launcher opens before it reads the policy) and the verified
// executables from 6, with nothing shared between them.
func TestComposeLauncherFilesMatchPolicyNumbering(t *testing.T) {
	e := newPolicyEnv(t)
	cm, _, _ := e.pluginManager(t)
	pol, execs, err := cm.sandboxPolicy(sandboxPolicyArgs{stackFD: composeSandboxStackFD, execFDBase: composeSandboxExecFDBase})
	if err != nil {
		t.Fatal(err)
	}
	defer execs.close()
	pol.StatusFD = composeSandboxStatusFD
	if len(execs.files) < 2 {
		t.Fatalf("%d verified executables, want the layout exercised with several", len(execs.files))
	}

	dir := t.TempDir()
	open := func(name string) *os.File {
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	policy, stack, status := open("policy"), open("stack"), open("status")
	files := composeLauncherFiles(policy, stack, status, execs.files)

	// ExtraFiles[i] is descriptor 3+i in the child.
	fdMap := map[int]*os.File{}
	for i, f := range files {
		fdMap[3+i] = f
	}
	if len(fdMap) != 3+len(execs.files) {
		t.Fatalf("%d extra files, want %d", len(fdMap), 3+len(execs.files))
	}
	if fdMap[3] != policy {
		t.Error("descriptor 3 isn't the policy")
	}
	if fdMap[composeSandboxStackFD] != stack || !slices.Equal(pol.ReadWriteFDs, []int{composeSandboxStackFD}) {
		t.Errorf("descriptor %d isn't the stack, or the policy's read_write_fds %v doesn't name it", composeSandboxStackFD, pol.ReadWriteFDs)
	}
	if fdMap[composeSandboxStatusFD] != status || pol.StatusFD != composeSandboxStatusFD {
		t.Errorf("descriptor %d isn't the status pipe, or the policy's status_fd is %d", composeSandboxStatusFD, pol.StatusFD)
	}
	if len(pol.ReadExecFDs) != len(execs.files) {
		t.Fatalf("read_exec_fds %v for %d executables", pol.ReadExecFDs, len(execs.files))
	}
	for i, fd := range pol.ReadExecFDs {
		if fd != composeSandboxExecFDBase+i || fdMap[fd] != execs.files[i] {
			t.Errorf("read_exec_fds[%d] = %d, which isn't the verified executable %d (fd %d)", i, fd, i, composeSandboxExecFDBase+i)
		}
	}
	if composeSandboxExecFDBase != composeSandboxStatusFD+1 || composeSandboxStatusFD != composeSandboxStackFD+1 {
		t.Errorf("layout is stack %d, status %d, executables from %d, want consecutive descriptors", composeSandboxStackFD, composeSandboxStatusFD, composeSandboxExecFDBase)
	}
	if err := pol.Validate(); err != nil {
		t.Errorf("the policy the agent builds is rejected by its own validation: %v", err)
	}
}

func TestLauncherStatusRejectsBlankFailureMessage(t *testing.T) {
	sr, sw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sr.Close(); _ = sw.Close() })
	if _, err := sw.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	if err := sw.Close(); err != nil {
		t.Fatal(err)
	}
	out := make(chan launcherStatus, 1)
	readLauncherStatus(sr, composeLaunch{started: func() { t.Error("a malformed failure record confirmed the launch") }}, out)
	if res := <-out; res.confirmed || res.message != "its status pipe contained an empty failure message" {
		t.Fatalf("status = %+v, want a failure message", res)
	}
}

// The status pipe confirms a launch only when it held the exec marker and then
// closed cleanly. Everything else leaves the started hook unrun.
func TestLauncherStatusParsing(t *testing.T) {
	const marker = sandbox.ExecMarker
	for _, tc := range []struct {
		name      string
		data      string
		holdOpen  bool
		closeRead bool
		cancelled bool
		confirmed bool
		unmarked  bool
		message   string
	}{
		{name: "marker then end of file", data: marker, confirmed: true},
		{name: "end of file with nothing", unmarked: true},
		{name: "one byte of the marker", data: "e", unmarked: true},
		{name: "marker without its newline", data: "exec", unmarked: true},
		{name: "marker then a failure", data: marker + "13 permission denied\n", message: "permission denied"},
		{name: "failure without a marker", data: "13 permission denied\n", message: "permission denied"},
		{name: "marker then a blank failure", data: marker + "\n", message: "its status pipe contained an empty failure message"},
		{name: "read error", closeRead: true, message: "its status pipe could not be read"},
		{name: "marker but no end of file", data: marker, holdOpen: true},
		{name: "partial marker but no end of file", data: "exe", holdOpen: true},
		{name: "cancelled after the marker", data: marker, cancelled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sr, sw, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sr.Close(); _ = sw.Close() })
			if _, err := sw.WriteString(tc.data); err != nil {
				t.Fatal(err)
			}
			if tc.holdOpen {
				if err := sr.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
					t.Fatal(err)
				}
			} else if err := sw.Close(); err != nil {
				t.Fatal(err)
			}
			if tc.closeRead {
				if err := sr.Close(); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancelled {
				cancel()
			}
			started := 0
			out := make(chan launcherStatus, 1)
			readLauncherStatus(sr, composeLaunch{ctx: ctx, started: func() { started++ }}, out)
			res := <-out
			want := 0
			if tc.confirmed {
				want = 1
			}
			if res.confirmed != tc.confirmed || started != want || res.unmarked != tc.unmarked {
				t.Fatalf("status = %+v, started ran %d times, want confirmed %v and unmarked %v", res, started, tc.confirmed, tc.unmarked)
			}
			if (tc.message == "") != (res.message == "") || !strings.Contains(res.message, tc.message) {
				t.Fatalf("message = %q, want %q", res.message, tc.message)
			}
		})
	}
}
