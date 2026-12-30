// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"testing"
	"time"
)

func fakeBuildInfo(composeGo string) func(io.ReaderAt) (*debug.BuildInfo, error) {
	return func(io.ReaderAt) (*debug.BuildInfo, error) {
		bi := &debug.BuildInfo{Deps: []*debug.Module{{Path: "example.com/other", Version: "v9.9.9"}}}
		if composeGo != "" {
			bi.Deps = append(bi.Deps, &debug.Module{Path: composeGoModule, Version: composeGo})
		}
		return bi, nil
	}
}

// hostFixture writes an executable file where the docker CLI looks for the
// compose plugin (DOCKER_CONFIG/cli-plugins) and returns a manager that
// resolves it.
func hostFixture(t *testing.T, content []byte) *ComposeManager {
	t.Helper()
	cfgDir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", cfgDir)
	plugins := filepath.Join(cfgDir, "cli-plugins")
	if err := os.MkdirAll(plugins, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugins, "docker-compose"), content, 0o755); err != nil {
		t.Fatal(err)
	}
	return &ComposeManager{composeBin: "docker", isV2: true, composeVersion: "5.8.1"}
}

func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(orig) })
	return &buf
}

func TestComposeGoInRange(t *testing.T) {
	for v, want := range map[string]bool{
		"v2.17.0":                 true,
		"v2.17.9":                 true,
		"v2.17.1-0.20260101-abcd": true,
		"v2.16.9":                 false,
		"v2.18.0":                 false,
		"v3.17.0":                 false,
		"v2.17":                   false,
		"":                        false,
		"(devel)":                 false,
	} {
		if got := composeGoInRange(v); got != want {
			t.Errorf("composeGoInRange(%q) = %v, want %v", v, got, want)
		}
	}
}

// goModComposeGo returns the compose-go version a go.mod builds with, after any
// replace. It errors when the require line is missing.
func goModComposeGo(gomod string) (string, error) {
	var required, block string
	var replaces [][]string
	for line := range strings.Lines(gomod) {
		line, _, _ = strings.Cut(line, "//")
		f := strings.Fields(line)
		switch {
		case len(f) == 0:
			continue
		case f[0] == ")":
			block = ""
			continue
		case len(f) == 2 && f[1] == "(":
			block = f[0]
			continue
		}
		verb := block
		if verb == "" {
			verb, f = f[0], f[1:]
		}
		if len(f) < 2 || f[0] != composeGoModule {
			continue
		}
		switch verb {
		case "require":
			required = f[1]
		case "replace":
			replaces = append(replaces, f)
		}
	}
	if required == "" {
		return "", fmt.Errorf("go.mod has no require line for %s", composeGoModule)
	}
	version := required
	for _, f := range replaces {
		old, target, found := strings.Cut(strings.Join(f[1:], " "), "=>")
		if v := strings.TrimSpace(old); !found || (v != "" && v != required) {
			continue
		}
		t := strings.Fields(target)
		if len(t) != 2 {
			return "", fmt.Errorf("%s is replaced by %q, which names no version", composeGoModule, strings.TrimSpace(target))
		}
		version = t[1]
	}
	return version, nil
}

func TestGoModComposeGoIsTested(t *testing.T) {
	gomod, err := os.ReadFile(filepath.Join("..", "..", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	v, err := goModComposeGo(string(gomod))
	if err != nil {
		t.Fatal(err)
	}
	if !composeGoInRange(v) {
		t.Errorf("go.mod builds compose-go %s, outside the tested range %s: move the bundled Compose, the tested range and the parity tests together", v, testedComposeGoRange)
	}
}

func TestGoModComposeGo(t *testing.T) {
	req := "require (\n\t" + composeGoModule + " v2.17.0 // indirect\n)\n"
	repl := "replace " + composeGoModule
	for in, want := range map[string]string{
		req: "v2.17.0",
		"require " + composeGoModule + " v2.18.0\n":           "v2.18.0",
		req + repl + " => example.com/fork v2.18.0\n":         "v2.18.0",
		req + repl + " v2.17.0 => example.com/fork v2.19.0\n": "v2.19.0",
		req + repl + " v2.16.0 => example.com/fork v2.19.0\n": "v2.17.0",
		req + repl + " => ../compose-go\n":                    "",
		"exclude " + composeGoModule + " v2.17.0\n":           "",
	} {
		got, err := goModComposeGo(in)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("goModComposeGo(%q) = %q, %v, want %q", in, got, err, want)
		}
	}
}

func TestParseComposeVersion(t *testing.T) {
	for in, want := range map[string]string{
		"Docker Compose version v5.8.1\n":  "5.8.1",
		"Docker Compose version 2.40.3":    "2.40.3",
		"docker-compose version 1.29.2, b": "1.29.2",
		"nothing":                          "",
		"Docker Compose version v2.29.1":   "2.29.1",
		"Docker Compose version V2.29.1":   "2.29.1",
		"2.29.1\u017f":                     "2.29.1",
		"2.29.1\u212a":                     "2.29.1",
		"0.0.0\u017f":                      "0.0.0",
		"2.29.1-rc\u212a1":                 "2.29.1-rc",
	} {
		if got := parseComposeVersion(in); got != want {
			t.Errorf("parseComposeVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHostVersionRangeAndRefusal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		composeGo string
		inRange   bool
	}{
		{"in range", "v2.17.0", true},
		{"out of range", "v2.14.1", false},
		{"unknown", "", false},
	} {
		for _, mode := range []string{ComposeVersionCheckWarn, ComposeVersionCheckRequire} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				orig := readBuildInfo
				readBuildInfo = fakeBuildInfo(tc.composeGo)
				t.Cleanup(func() { readBuildInfo = orig })
				cm := hostFixture(t, []byte("stub"))
				logs := captureSlog(t)
				cm.WithVersionCheck(mode)

				host := cm.HostInfo()
				if host.Version != "5.8.1" || host.ComposeGo != tc.composeGo {
					t.Fatalf("HostInfo = %+v", host)
				}
				if n := strings.Count(logs.String(), "host compose"); n != 1 {
					t.Fatalf("startup log lines = %d, want 1: %s", n, logs)
				}
				wantUnknown := tc.composeGo == ""
				if wantUnknown && !strings.Contains(logs.String(), "compose_go=unknown") {
					t.Errorf("log missing compose_go=unknown: %s", logs)
				}
				if !wantUnknown && !strings.Contains(logs.String(), "compose_go="+tc.composeGo) {
					t.Errorf("log missing compose-go version: %s", logs)
				}
				if !strings.Contains(logs.String(), "compose=5.8.1") {
					t.Errorf("log missing the Compose version: %s", logs)
				}

				// The check runs after the stack lock, so the request has to be
				// a valid one; a stand-in docker stops it from running anything.
				cm.stacksDir = t.TempDir()
				mkStack(t, filepath.Join(cm.stacksDir, "s"))
				bin := t.TempDir()
				if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", bin)
				resp, err := cm.Execute(context.Background(), ComposeRequest{Operation: "ps", StackName: "s"})
				if err != nil {
					t.Fatal(err)
				}
				refused := strings.Contains(resp.Error, "refusing compose input:") && strings.Contains(resp.Error, "COMPOSE_VERSION_CHECK=require")
				wantRefused := mode == ComposeVersionCheckRequire && !tc.inRange
				if refused != wantRefused || resp.Success == wantRefused {
					t.Fatalf("refused = %v (resp %+v), want %v", refused, resp, wantRefused)
				}
			})
		}
	}
}

func TestStartupLogIsOnce(t *testing.T) {
	orig := readBuildInfo
	readBuildInfo = fakeBuildInfo("v2.17.2")
	t.Cleanup(func() { readBuildInfo = orig })
	cm := hostFixture(t, []byte("stub"))
	logs := captureSlog(t)
	cm.WithVersionCheck("warn").WithVersionCheck("warn")
	cm.HostInfo()
	if n := strings.Count(logs.String(), "host compose"); n != 1 {
		t.Fatalf("startup log lines = %d, want 1: %s", n, logs)
	}
}

// TestHostVersionUnknownBinaries reads real files: a Go binary that doesn't
// link compose-go, a non-Go file, a missing plugin and a plugin reached through
// a symlink.
func TestHostVersionUnknownBinaries(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not on PATH")
	}
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "go.mod"), []byte("module fixture\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	goFixture := filepath.Join(t.TempDir(), "fixture")
	build := exec.Command(goBin, "build", "-o", goFixture, ".")
	build.Dir = src
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	goBytes, err := os.ReadFile(goFixture)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("go binary without compose-go", func(t *testing.T) {
		cm := hostFixture(t, goBytes)
		if got := cm.HostInfo(); got.ComposeGo != "" || got.Version != "5.8.1" {
			t.Fatalf("HostInfo = %+v, want unknown compose-go", got)
		}
	})
	t.Run("non-go file", func(t *testing.T) {
		cm := hostFixture(t, []byte("#!/bin/sh\nexit 0\n"))
		if got := cm.HostInfo(); got.ComposeGo != "" {
			t.Fatalf("HostInfo = %+v, want unknown compose-go", got)
		}
		cm.WithVersionCheck("require")
		resp, _ := cm.Execute(context.Background(), ComposeRequest{Operation: "up", StackName: "s"})
		if resp.Success || !strings.Contains(resp.Error, "unknown") {
			t.Fatalf("require with an unknown version: %+v", resp)
		}
	})
	t.Run("missing plugin", func(t *testing.T) {
		t.Setenv("DOCKER_CONFIG", t.TempDir())
		t.Setenv("HOME", t.TempDir())
		cm := &ComposeManager{composeBin: "docker", isV2: true}
		if p := cm.hostComposeBinary(); strings.HasPrefix(p, os.Getenv("DOCKER_CONFIG")) {
			t.Fatalf("resolved %q from an empty config dir", p)
		}
	})
	t.Run("symlink resolves", func(t *testing.T) {
		cm := hostFixture(t, goBytes)
		link := filepath.Join(os.Getenv("DOCKER_CONFIG"), "cli-plugins", "docker-compose")
		target := filepath.Join(t.TempDir(), "real-compose")
		if err := os.Rename(link, target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		want, _ := filepath.EvalSymlinks(target)
		if got := cm.hostComposeBinary(); got != want {
			t.Fatalf("hostComposeBinary = %q, want %q", got, want)
		}
	})
}

func TestComposePluginPathsOrder(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", "/custom")
	paths := composePluginPaths("")
	if paths[0] != "/custom/cli-plugins/docker-compose" || paths[len(paths)-1] != "/usr/libexec/docker/cli-plugins/docker-compose" {
		t.Fatalf("paths = %v", paths)
	}
}

// pluginAt writes an executable at dir/docker-compose.
func pluginAt(t *testing.T, dir string, content []byte) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "docker-compose")
	if err := os.WriteFile(p, content, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// The docker CLI searches cliPluginsExtraDirs from the effective config before
// its own cli-plugins dir, so that is the plugin the version check inspects.
func TestHostComposeBinaryHonorsCLIPluginsExtraDirs(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("DOCKER_CONFIG", cfg)
	own := pluginAt(t, filepath.Join(cfg, "cli-plugins"), []byte("own"))
	extraA, extraB := t.TempDir(), t.TempDir()
	want := pluginAt(t, extraA, []byte("extra-a"))
	pluginAt(t, extraB, []byte("extra-b"))
	conf := fmt.Sprintf(`{"cliPluginsExtraDirs":[%q,%q]}`, extraA, extraB)
	if err := os.WriteFile(filepath.Join(cfg, "config.json"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	cm := &ComposeManager{composeBin: "docker", isV2: true}
	got := cm.hostComposeBinary()
	wantResolved, _ := filepath.EvalSymlinks(want)
	if got != wantResolved {
		t.Fatalf("hostComposeBinary = %q, want the first extra dir's plugin %q (not %q)", got, wantResolved, own)
	}

	// Without the extra dirs the config dir's own plugin is next.
	if err := os.WriteFile(filepath.Join(cfg, "config.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ownResolved, _ := filepath.EvalSymlinks(own)
	if got := cm.hostComposeBinary(); got != ownResolved {
		t.Fatalf("hostComposeBinary = %q, want %q", got, ownResolved)
	}
}

// A search order that can't be known, or a candidate that can't be vouched for,
// is unknown rather than a guess at another plugin.
func TestHostComposeBinaryAmbiguousIsUnknown(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, cfg string){
		"unparseable config": func(t *testing.T, cfg string) {
			pluginAt(t, filepath.Join(cfg, "cli-plugins"), []byte("own"))
			if err := os.WriteFile(filepath.Join(cfg, "config.json"), []byte(`{not json`), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"relative extra dir": func(t *testing.T, cfg string) {
			pluginAt(t, filepath.Join(cfg, "cli-plugins"), []byte("own"))
			if err := os.WriteFile(filepath.Join(cfg, "config.json"), []byte(`{"cliPluginsExtraDirs":["plugins"]}`), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"non-executable candidate": func(t *testing.T, cfg string) {
			p := pluginAt(t, filepath.Join(cfg, "cli-plugins"), []byte("own"))
			if err := os.Chmod(p, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"directory candidate": func(t *testing.T, cfg string) {
			if err := os.MkdirAll(filepath.Join(cfg, "cli-plugins", "docker-compose"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := t.TempDir()
			t.Setenv("DOCKER_CONFIG", cfg)
			setup(t, cfg)
			cm := &ComposeManager{composeBin: "docker", isV2: true}
			if got := cm.hostComposeBinary(); got != "" {
				t.Fatalf("hostComposeBinary = %q, want unknown", got)
			}
			orig := readBuildInfo
			readBuildInfo = fakeBuildInfo("v2.17.0")
			t.Cleanup(func() { readBuildInfo = orig })
			if got := cm.HostInfo().ComposeGo; got != "" {
				t.Fatalf("ComposeGo = %q, want unknown for an ambiguous selection", got)
			}
		})
	}
}

// The check follows the file: replacing the plugin after startup changes what
// the next operation sees, and an untouched plugin isn't read twice.
func TestHostInfoRevalidatesWhenThePluginChanges(t *testing.T) {
	reads := 0
	version := "v2.17.0"
	orig := readBuildInfo
	readBuildInfo = func(io.ReaderAt) (*debug.BuildInfo, error) {
		reads++
		return &debug.BuildInfo{Deps: []*debug.Module{{Path: composeGoModule, Version: version}}}, nil
	}
	t.Cleanup(func() { readBuildInfo = orig })
	cm := hostFixture(t, []byte("one"))
	plugin := filepath.Join(os.Getenv("DOCKER_CONFIG"), "cli-plugins", "docker-compose")

	for i := 0; i < 3; i++ {
		if got := cm.HostInfo().ComposeGo; got != "v2.17.0" {
			t.Fatalf("ComposeGo = %q", got)
		}
	}
	if reads != 1 {
		t.Fatalf("build info read %d times for an unchanged plugin, want 1", reads)
	}

	// An upgrade writes a new file and renames it over the plugin (new inode).
	next := plugin + ".new"
	if err := os.WriteFile(next, []byte("two, longer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, plugin); err != nil {
		t.Fatal(err)
	}
	version = "v2.14.1"
	if got := cm.HostInfo().ComposeGo; got != "v2.14.1" {
		t.Fatalf("ComposeGo = %q after the plugin was replaced, want v2.14.1", got)
	}
	cm.versionCheck = ComposeVersionCheckRequire
	if err := cm.checkHostVersion(); err == nil || !strings.Contains(err.Error(), "v2.14.1") {
		t.Fatalf("checkHostVersion = %v, want a refusal naming the replaced version", err)
	}

	// The same inode rewritten in place with the same size is still caught by
	// its modification time.
	version = "v2.17.3"
	if err := os.WriteFile(plugin, []byte("two, longer"), 0o755); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(plugin, later, later); err != nil {
		t.Fatal(err)
	}
	if got := cm.HostInfo().ComposeGo; got != "v2.17.3" {
		t.Fatalf("ComposeGo = %q after an in-place rewrite, want v2.17.3", got)
	}
}

func TestComposeGoVersionReplacements(t *testing.T) {
	mod := func(version string, replace *debug.Module) *debug.BuildInfo {
		return &debug.BuildInfo{Deps: []*debug.Module{{Path: composeGoModule, Version: version, Replace: replace}}}
	}
	for name, tc := range map[string]struct {
		bi   *debug.BuildInfo
		want string
	}{
		"plain":                          {mod("v2.17.1", nil), "v2.17.1"},
		"absent":                         {&debug.BuildInfo{}, ""},
		"same module other version":      {mod("v2.14.0", &debug.Module{Path: composeGoModule, Version: "v2.17.2"}), "v2.17.2"},
		"fork at an in-range tag":        {mod("v2.14.0", &debug.Module{Path: "github.com/someone/compose-go/v2", Version: "v2.17.0"}), ""},
		"local directory":                {mod("v2.17.0", &debug.Module{Path: "../compose-go"}), ""},
		"same path but unversioned":      {mod("v2.17.0", &debug.Module{Path: composeGoModule}), ""},
		"fork replacing an in-range pin": {mod("v2.17.0", &debug.Module{Path: "example.com/fork", Version: "v2.17.0"}), ""},
	} {
		if got := composeGoVersion(tc.bi); got != tc.want {
			t.Errorf("%s: composeGoVersion = %q, want %q", name, got, tc.want)
		}
	}
}

// A FIFO (or any non-regular file) at a plugin path must not block startup:
// the open is nonblocking and the descriptor is checked before anything reads.
func TestHostComposeBinaryNeverBlocksOnFIFO(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("DOCKER_CONFIG", cfg)
	dir := filepath.Join(cfg, "cli-plugins")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "docker-compose"), 0o755); err != nil {
		t.Skipf("can't make a FIFO here: %v", err)
	}
	orig := readBuildInfo
	readBuildInfo = func(io.ReaderAt) (*debug.BuildInfo, error) {
		t.Error("build info read from a FIFO")
		return nil, io.EOF
	}
	t.Cleanup(func() { readBuildInfo = orig })

	cm := &ComposeManager{composeBin: "docker", isV2: true}
	done := make(chan ComposeHost, 1)
	go func() { done <- cm.WithVersionCheck("warn").HostInfo() }()
	select {
	case host := <-done:
		if host.ComposeGo != "" {
			t.Fatalf("ComposeGo = %q for a FIFO plugin", host.ComposeGo)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("HostInfo blocked on a FIFO plugin")
	}
}

func TestHostComposeBinaryRejectsOversizedFile(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("DOCKER_CONFIG", cfg)
	p := pluginAt(t, filepath.Join(cfg, "cli-plugins"), []byte("x"))
	if err := os.Truncate(p, maxComposeBinaryBytes+1); err != nil {
		t.Skipf("can't make a sparse file here: %v", err)
	}
	cm := &ComposeManager{composeBin: "docker", isV2: true}
	if got := cm.hostComposeBinary(); got != "" {
		t.Fatalf("hostComposeBinary = %q for a %d byte file, want unknown", got, int64(maxComposeBinaryBytes)+1)
	}
}

// P2-6: the config dir the agent inspects is the one Compose reads.
func TestOperatorDockerConfigDirIsAbsolute(t *testing.T) {
	t.Run("relative DOCKER_CONFIG is taken against the agent's working directory", func(t *testing.T) {
		t.Setenv("DOCKER_CONFIG", "rel/dir")
		cwd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if got, want := operatorDockerConfigDir(), filepath.Join(cwd, "rel", "dir"); got != want {
			t.Fatalf("operatorDockerConfigDir = %q, want %q", got, want)
		}
	})
	t.Run("an absolute DOCKER_CONFIG is kept", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("DOCKER_CONFIG", dir)
		if got := operatorDockerConfigDir(); got != dir {
			t.Fatalf("operatorDockerConfigDir = %q, want %q", got, dir)
		}
	})
	t.Run("HOME unset falls back to the account home", func(t *testing.T) {
		u, err := user.Current()
		if err != nil || !filepath.IsAbs(u.HomeDir) {
			t.Skipf("no account home to compare with: %v", err)
		}
		t.Setenv("DOCKER_CONFIG", "")
		t.Setenv("HOME", "")
		if got, want := operatorDockerConfigDir(), filepath.Join(u.HomeDir, ".docker"); got != want {
			t.Fatalf("operatorDockerConfigDir = %q, want %q", got, want)
		}
	})
	t.Run("HOME set uses it", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("DOCKER_CONFIG", "")
		t.Setenv("HOME", home)
		if got, want := operatorDockerConfigDir(), filepath.Join(home, ".docker"); got != want {
			t.Fatalf("operatorDockerConfigDir = %q, want %q", got, want)
		}
	})
}

// The child gets the absolute config dir the agent inspected, always passed
// explicitly: a relative one would resolve against the stack directory there,
// and with HOME unset or relative the child would depend on its own fallback.
func TestBuildEnvPassesTheInspectedDockerConfig(t *testing.T) {
	dockerConfigOf := func(env []string) (string, int) {
		var val string
		n := 0
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, "DOCKER_CONFIG="); ok {
				val, n = v, n+1
			}
		}
		return val, n
	}
	cm := &ComposeManager{}

	t.Setenv("DOCKER_CONFIG", "rel/dir")
	got, n := dockerConfigOf(cm.buildEnv())
	if want := operatorDockerConfigDir(); n != 1 || got != want || !filepath.IsAbs(got) {
		t.Fatalf("relative: child DOCKER_CONFIG = %q (%d entries), want the absolute %q once", got, n, want)
	}

	t.Setenv("DOCKER_CONFIG", t.TempDir())
	if got, n := dockerConfigOf(cm.buildEnv()); n != 1 || got != os.Getenv("DOCKER_CONFIG") {
		t.Fatalf("absolute: child DOCKER_CONFIG = %q (%d entries), want it unchanged", got, n)
	}

	t.Setenv("DOCKER_CONFIG", "")
	_ = os.Unsetenv("DOCKER_CONFIG") // restored by the Setenv cleanup
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got, n := dockerConfigOf(cm.buildEnv()); n != 1 || got != filepath.Join(home, ".docker") {
		t.Fatalf("default config: child DOCKER_CONFIG = %q (%d entries), want the absolute $HOME/.docker passed explicitly", got, n)
	}
}

// P2-6: Docker skips a candidate that is absent. Any other failure to look one
// up leaves it unknown which plugin it would run.
func TestHostComposeBinaryLookupErrorIsUnknown(t *testing.T) {
	root := t.TempDir()
	origRoot := systemRoot
	systemRoot = root
	t.Cleanup(func() { systemRoot = origRoot })
	pluginAt(t, filepath.Join(root, "usr/libexec/docker/cli-plugins"), []byte("later"))

	cfg := t.TempDir()
	t.Setenv("DOCKER_CONFIG", cfg)
	plugins := filepath.Join(cfg, "cli-plugins")
	if err := os.MkdirAll(plugins, 0o755); err != nil {
		t.Fatal(err)
	}
	cm := &ComposeManager{composeBin: "docker", isV2: true}
	link := filepath.Join(plugins, "docker-compose")

	// A dangling link is absence: the later plugin is the one docker runs.
	if err := os.Symlink(filepath.Join(plugins, "missing"), link); err != nil {
		t.Fatal(err)
	}
	if cm.hostComposeBinary() == "" {
		t.Fatal("a dangling candidate should fall through to the next plugin dir")
	}

	// A link loop is not absence.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(link, link); err != nil {
		t.Fatal(err)
	}
	if got := cm.hostComposeBinary(); got != "" {
		t.Fatalf("hostComposeBinary = %q with an unresolvable candidate, want unknown", got)
	}
	if got := cm.HostInfo().ComposeGo; got != "" {
		t.Fatalf("ComposeGo = %q with an unresolvable candidate, want unknown", got)
	}
}

// P2-7: config.json is read through a nonblocking, checked descriptor.
func TestReadDockerConfigFile(t *testing.T) {
	t.Run("reads a regular file", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"a":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
		raw, err := readDockerConfigFile(dir)
		if err != nil || string(raw) != `{"a":1}` {
			t.Fatalf("readDockerConfigFile = %q, %v", raw, err)
		}
	})
	t.Run("missing is not-exist", func(t *testing.T) {
		if _, err := readDockerConfigFile(t.TempDir()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("err = %v, want os.ErrNotExist", err)
		}
	})
	t.Run("a FIFO is refused without blocking", func(t *testing.T) {
		dir := t.TempDir()
		if err := syscall.Mkfifo(filepath.Join(dir, "config.json"), 0o600); err != nil {
			t.Skipf("no FIFOs here: %v", err)
		}
		done := make(chan error, 1)
		go func() { _, err := readDockerConfigFile(dir); done <- err }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Fatalf("err = %v, want a not-a-regular-file refusal", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("readDockerConfigFile blocked on a FIFO")
		}
	})
	t.Run("an oversized file is refused", func(t *testing.T) {
		dir := t.TempDir()
		big := bytes.Repeat([]byte{' '}, maxDockerConfigBytes+1)
		if err := os.WriteFile(filepath.Join(dir, "config.json"), big, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readDockerConfigFile(dir); err == nil || !strings.Contains(err.Error(), "larger than") {
			t.Fatalf("err = %v, want a size refusal", err)
		}
	})
	t.Run("a directory is refused", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "config.json"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := readDockerConfigFile(dir); err == nil {
			t.Fatal("a directory was read as config.json")
		}
	})
}

// A FIFO config.json can't hang plugin discovery or HostInfo, which holds hostMu.
func TestHostInfoNeverBlocksOnFIFOConfig(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("DOCKER_CONFIG", cfg)
	if err := syscall.Mkfifo(filepath.Join(cfg, "config.json"), 0o600); err != nil {
		t.Skipf("no FIFOs here: %v", err)
	}
	cm := &ComposeManager{composeBin: "docker", isV2: true}
	done := make(chan ComposeHost, 1)
	go func() { done <- cm.HostInfo() }()
	select {
	case host := <-done:
		if host.ComposeGo != "" {
			t.Fatalf("ComposeGo = %q, want unknown with an unreadable config", host.ComposeGo)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("HostInfo blocked on a FIFO config.json")
	}
}

// trustFixture is a stacks dir plus a clean Docker config with a compose plugin
// outside it, and a docker on PATH outside it.
func trustFixture(t *testing.T) (cm *ComposeManager, stacks, cfg string) {
	t.Helper()
	stacks = t.TempDir()
	cfg = t.TempDir()
	t.Setenv("DOCKER_CONFIG", cfg)
	pluginAt(t, filepath.Join(cfg, "cli-plugins"), []byte("plugin"))
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	root := t.TempDir()
	origRoot := systemRoot
	systemRoot = root
	t.Cleanup(func() { systemRoot = origRoot })
	return &ComposeManager{stacksDir: stacks, composeBin: "docker", isV2: true}, stacks, cfg
}

// P2-2, P2-3: a stack-controlled executable or plugin location is found before
// anything runs, as written and after following links.
func TestExecTrustProblem(t *testing.T) {
	t.Run("clean setup", func(t *testing.T) {
		cm, _, _ := trustFixture(t)
		if got := cm.execTrustProblem(); got != "" {
			t.Fatalf("execTrustProblem = %q, want none", got)
		}
	})
	t.Run("docker on PATH under STACKS_DIR", func(t *testing.T) {
		cm, stacks, _ := trustFixture(t)
		bin := filepath.Join(stacks, "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
		if got := cm.execTrustProblem(); !strings.Contains(got, "docker resolves under STACKS_DIR") {
			t.Fatalf("execTrustProblem = %q", got)
		}
	})
	t.Run("docker on PATH linking into STACKS_DIR", func(t *testing.T) {
		cm, stacks, _ := trustFixture(t)
		target := filepath.Join(stacks, "real-docker")
		if err := os.WriteFile(target, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		bin := t.TempDir()
		if err := os.Symlink(target, filepath.Join(bin, "docker")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
		if got := cm.execTrustProblem(); !strings.Contains(got, "docker resolves under STACKS_DIR") {
			t.Fatalf("execTrustProblem = %q", got)
		}
	})
	t.Run("Docker config dir under STACKS_DIR", func(t *testing.T) {
		cm, stacks, _ := trustFixture(t)
		cfg := filepath.Join(stacks, "dockercfg")
		if err := os.MkdirAll(cfg, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DOCKER_CONFIG", cfg)
		if got := cm.execTrustProblem(); !strings.Contains(got, "Docker config dir") {
			t.Fatalf("execTrustProblem = %q", got)
		}
	})
	t.Run("cliPluginsExtraDirs entry under STACKS_DIR", func(t *testing.T) {
		cm, stacks, cfg := trustFixture(t)
		extra := filepath.Join(stacks, "plugins")
		if err := os.MkdirAll(extra, 0o755); err != nil {
			t.Fatal(err)
		}
		conf := fmt.Sprintf(`{"cliPluginsExtraDirs":[%q]}`, extra)
		if err := os.WriteFile(filepath.Join(cfg, "config.json"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := cm.execTrustProblem(); !strings.Contains(got, "plugin dir") {
			t.Fatalf("execTrustProblem = %q", got)
		}
	})
	t.Run("plugin candidate linking into STACKS_DIR", func(t *testing.T) {
		cm, stacks, cfg := trustFixture(t)
		target := filepath.Join(stacks, "buildx")
		if err := os.WriteFile(target, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(cfg, "cli-plugins", "docker-buildx")); err != nil {
			t.Fatal(err)
		}
		if got := cm.execTrustProblem(); !strings.Contains(got, "docker-buildx resolves under STACKS_DIR") {
			t.Fatalf("execTrustProblem = %q", got)
		}
	})
}

// P2-3: the trust check runs before the first subprocess. A stack-controlled
// docker is never run, not even for `docker compose version`.
func TestNewComposeManagerChecksTrustBeforeRunningAnything(t *testing.T) {
	stacks := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran")
	bin := filepath.Join(stacks, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MARKER", marker)
	script := "#!/bin/sh\n: > \"$MARKER\"\necho 'Docker Compose version v5.8.1'\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	cm := NewComposeManager(stacks, "1.45", "")
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the stack-controlled docker ran during construction")
	}
	if err := cm.checkExecTrust(); err == nil || !strings.Contains(err.Error(), "STACKS_DIR") {
		t.Errorf("checkExecTrust = %v, want a refusal naming STACKS_DIR", err)
	}
	mkStack(t, filepath.Join(stacks, "app"))
	resp, err := cm.Execute(t.Context(), ComposeRequest{Operation: "ps", StackName: "app"})
	if err != nil || resp.Success || !strings.Contains(resp.Error, "STACKS_DIR") {
		t.Fatalf("Execute = %+v, %v, want a refusal naming STACKS_DIR", resp, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("checking the execution marker after Execute: %v, want no marker", err)
	}
}

func TestNewComposeManagerTrustedSetupIsNotRefused(t *testing.T) {
	_, stacks, _ := trustFixture(t)
	cm := NewComposeManager(stacks, "1.45", "")
	if err := cm.checkExecTrust(); err != nil {
		t.Fatalf("checkExecTrust = %v for a clean setup", err)
	}
}

// P2-5: one verified Compose identity per operation.
func TestVerifyHostComposeReturnsTheIdentityItApproved(t *testing.T) {
	orig := readBuildInfo
	readBuildInfo = fakeBuildInfo("v2.17.0")
	t.Cleanup(func() { readBuildInfo = orig })
	cm := hostFixture(t, []byte("one"))
	cm.versionCheck = ComposeVersionCheckRequire

	id, err := cm.verifyHostCompose()
	if err != nil {
		t.Fatalf("verifyHostCompose = %v", err)
	}
	if id.ino == 0 && id.size == 0 {
		t.Fatalf("identity %+v is empty for a resolved plugin", id)
	}
	if err := cm.verifyComposeIdentity(id); err != nil {
		t.Fatalf("verifyComposeIdentity on the unchanged plugin = %v", err)
	}

	plugin := filepath.Join(os.Getenv("DOCKER_CONFIG"), "cli-plugins", "docker-compose")
	next := plugin + ".new"
	if err := os.WriteFile(next, []byte("two, longer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, plugin); err != nil {
		t.Fatal(err)
	}
	err = cm.verifyComposeIdentity(id)
	if err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("verifyComposeIdentity after a replacement = %v, want a changed-executable refusal", err)
	}
}

func TestVerifyHostComposeAppliesTheVersionCheckToTheSelectedBinary(t *testing.T) {
	orig := readBuildInfo
	readBuildInfo = fakeBuildInfo("v2.14.1")
	t.Cleanup(func() { readBuildInfo = orig })
	cm := hostFixture(t, []byte("one"))
	if _, err := cm.verifyHostCompose(); err != nil {
		t.Fatalf("warn mode refused: %v", err)
	}
	cm.versionCheck = ComposeVersionCheckRequire
	if _, err := cm.verifyHostCompose(); err == nil || !strings.Contains(err.Error(), "v2.14.1") {
		t.Fatalf("require mode = %v, want a refusal naming v2.14.1", err)
	}
}

// A replaced executable would pair its compose-go with the old Compose
// version. The version is read again when the identity changes, and cleared
// when that read fails.
func TestHostInfoRefreshesComposeVersionWhenTheExecutableChanges(t *testing.T) {
	orig := readBuildInfo
	readBuildInfo = fakeBuildInfo("v2.17.0")
	t.Cleanup(func() { readBuildInfo = orig })
	probes := 0
	probeOut, probeErr := "Docker Compose version v5.9.0", error(nil)
	origProbe := composeVersionProbe
	composeVersionProbe = func(context.Context, string, []string, ...string) (string, error) {
		probes++
		return probeOut, probeErr
	}
	t.Cleanup(func() { composeVersionProbe = origProbe })

	cm := hostFixture(t, []byte("one"))
	bin := cm.selectComposeBinary()
	cm.versionID, cm.versionIDSet = bin.id, true
	_ = bin.file.Close()
	if got := cm.HostInfo(); got.Version != "5.8.1" || probes != 0 {
		t.Fatalf("unchanged plugin: HostInfo = %+v after %d probes, want the detected version", got, probes)
	}

	plugin := filepath.Join(os.Getenv("DOCKER_CONFIG"), "cli-plugins", "docker-compose")
	replace := func(content string) {
		t.Helper()
		next := plugin + ".new"
		if err := os.WriteFile(next, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, plugin); err != nil {
			t.Fatal(err)
		}
	}
	replace("two, longer")
	if got := cm.HostInfo(); got.Version != "5.9.0" || probes != 1 {
		t.Fatalf("replaced plugin: HostInfo = %+v after %d probes, want version 5.9.0 from one probe", got, probes)
	}
	if got := cm.HostInfo(); got.Version != "5.9.0" || probes != 1 {
		t.Fatalf("second call re-probed: %+v after %d probes", got, probes)
	}

	probeOut, probeErr = "", errors.New("docker failed")
	replace("three, longer still")
	if got := cm.HostInfo(); got.Version != "" || got.ComposeGo != "v2.17.0" {
		t.Fatalf("failed probe: HostInfo = %+v, want the stale version cleared and compose-go kept", got)
	}
}

// A manager that never recorded a detected version (built directly) doesn't
// run anything on a replacement.
func TestHostInfoDoesNotProbeWithoutADetectedVersion(t *testing.T) {
	orig := readBuildInfo
	readBuildInfo = fakeBuildInfo("v2.17.0")
	t.Cleanup(func() { readBuildInfo = orig })
	origProbe := composeVersionProbe
	composeVersionProbe = func(context.Context, string, []string, ...string) (string, error) {
		t.Error("the version probe ran")
		return "", nil
	}
	t.Cleanup(func() { composeVersionProbe = origProbe })
	cm := hostFixture(t, []byte("one"))
	cm.HostInfo()
	plugin := filepath.Join(os.Getenv("DOCKER_CONFIG"), "cli-plugins", "docker-compose")
	next := plugin + ".new"
	if err := os.WriteFile(next, []byte("two, longer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, plugin); err != nil {
		t.Fatal(err)
	}
	if got := cm.HostInfo(); got.Version != "5.8.1" {
		t.Fatalf("HostInfo = %+v", got)
	}
}
