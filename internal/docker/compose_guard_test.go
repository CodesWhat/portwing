// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// guardFixture lays out STACKS_DIR/app plus an "outside" directory next to it.
// outside holds secret.env and x.yaml (a compose file defining service a).
// Returns the manager, the stack directory and the outside directory. The
// Compose variables that steer discovery are cleared for the test.
func guardFixture(t *testing.T, compose string, extra map[string]string) (*ComposeManager, string, string) {
	t.Helper()
	for _, k := range []string{"COMPOSE_FILE", "COMPOSE_PATH_SEPARATOR", "COMPOSE_ENV_FILES", "COMPOSE_DISABLE_ENV_FILE", "COMPOSE_PROJECT_NAME", "COMPOSE_PROFILES"} {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	base := t.TempDir()
	// The loader reads HOME for "~"; pin it so no test depends on the real one.
	t.Setenv("HOME", filepath.Join(base, "home"))
	stacks := filepath.Join(base, "stacks")
	stack := filepath.Join(stacks, "app")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{stack, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.env"), []byte("S=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "x.yaml"), []byte("services:\n  a:\n    image: x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		p := filepath.Join(stack, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("compose.yaml", compose)
	for n, c := range extra {
		write(n, c)
	}
	return &ComposeManager{stacksDir: stacks, composeBin: "docker", isV2: true}, stack, outside
}

func guardReq() ComposeRequest { return ComposeRequest{Operation: "up", StackName: "app"} }

// runGuard runs the guard the way Execute does: with the manager's process
// environment and the given project name.
func runGuard(t *testing.T, cm *ComposeManager, req ComposeRequest, projectName string) (*composePlan, error) {
	t.Helper()
	return cm.guardComposeInputs(t.Context(), req, cm.buildEnv(), func(string, []string) (string, error) { return projectName, nil })
}

type guardCase struct {
	name    string
	compose string            // compose.yaml; %OUT% is the outside directory, %STACK% the stack
	files   map[string]string // other stack files, same substitution
	links   map[string]string // symlink name -> target, same substitution
	env     map[string]string // process environment, same substitution
	project string            // project name the subprocess gets ("" lets the files name it)
	want    string            // substring of the refusal; "" means the guard must allow it
}

func (tc guardCase) run(t *testing.T) {
	t.Helper()
	if len(tc.links) > 0 && runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	cm, stack, outside := guardFixture(t, "", nil)
	if _, linked := tc.links["compose.yaml"]; linked {
		if err := os.Remove(filepath.Join(stack, "compose.yaml")); err != nil {
			t.Fatal(err)
		}
	}
	sub := func(s string) string {
		return strings.NewReplacer("%OUT%", outside, "%STACK%", stack).Replace(s)
	}
	for k, v := range tc.env {
		t.Setenv(k, sub(v))
	}
	write := func(name, content string) {
		p := filepath.Join(stack, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(sub(content)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, linked := tc.links["compose.yaml"]; !linked {
		write("compose.yaml", tc.compose)
	}
	for n, c := range tc.files {
		write(n, c)
	}
	for n, target := range tc.links {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(stack, n)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(sub(target), filepath.Join(stack, n)); err != nil {
			t.Fatal(err)
		}
	}
	_, err := runGuard(t, cm, guardReq(), tc.project)
	if tc.want == "" {
		if err != nil {
			t.Fatalf("guard refused a stack-local config: %v", err)
		}
		return
	}
	if err == nil {
		t.Fatal("guard allowed the reference")
	}
	var inputErr *composeInputError
	if !errors.As(err, &inputErr) {
		t.Fatalf("not a composeInputError: %T", err)
	}
	if !strings.HasPrefix(err.Error(), "refusing compose input: ") {
		t.Fatalf("error %q lacks the refusal prefix", err)
	}
	if !strings.Contains(err.Error(), tc.want) {
		t.Fatalf("error %q lacks %q", err, tc.want)
	}
	if strings.Contains(err.Error(), outside) || strings.Contains(err.Error(), stack) || strings.Contains(err.Error(), "S=1") {
		t.Fatalf("error leaks a path or contents: %q", err)
	}
}

func runGuardCases(t *testing.T, cases []guardCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, tc.run)
	}
}

func TestGuardRefusesOutOfStackReferences(t *testing.T) {
	const svc = "services:\n  web:\n    image: x\n"
	inc := map[string]string{"inc.yaml": "services: {}\n"}
	link := map[string]string{"link": "%OUT%"}
	runGuardCases(t, []guardCase{
		{name: "env_file absolute", compose: svc + "    env_file: %OUT%/secret.env\n", want: `env_file of service "web"`},
		{name: "env_file dotdot", compose: svc + "    env_file: ../../outside/secret.env\n", want: `env_file of service "web"`},
		{name: "env_file symlink", compose: svc + "    env_file: [link/secret.env]\n", links: link, want: `env_file of service "web"`},
		{name: "env_file long form", compose: svc + "    env_file:\n      - path: %OUT%/secret.env\n        required: false\n", want: `env_file of service "web"`},
		{name: "label_file absolute", compose: svc + "    label_file: %OUT%/secret.env\n", want: `label_file of service "web"`},
		{name: "label_file dotdot", compose: svc + "    label_file: ../../outside/secret.env\n", want: `label_file`},
		{name: "label_file symlink", compose: svc + "    label_file: link/secret.env\n", links: link, want: `label_file`},
		{name: "build context absolute", compose: "services:\n  web:\n    build: %OUT%\n", want: `build.context of service "web"`},
		{name: "build context root", compose: "services:\n  web:\n    build:\n      context: /\n", want: `build.context`},
		{name: "build context dotdot", compose: "services:\n  web:\n    build:\n      context: ../../outside\n", want: `build.context`},
		{name: "build context symlink", compose: "services:\n  web:\n    build:\n      context: link\n", links: link, want: `build.context`},
		{name: "dockerfile absolute", compose: "services:\n  web:\n    build:\n      context: .\n      dockerfile: %OUT%/secret.env\n", want: `build.dockerfile of service "web"`},
		{name: "dockerfile dotdot", compose: "services:\n  web:\n    build:\n      context: .\n      dockerfile: ../../outside/secret.env\n", want: `build.dockerfile`},
		{name: "dockerfile symlink", compose: "services:\n  web:\n    build:\n      context: .\n      dockerfile: link/secret.env\n", links: link, want: `build.dockerfile`},
		{name: "additional_contexts map absolute", compose: "services:\n  web:\n    build:\n      context: .\n      additional_contexts:\n        x: %OUT%\n", want: `build.additional_contexts`},
		{name: "additional_contexts list dotdot", compose: "services:\n  web:\n    build:\n      context: .\n      additional_contexts:\n        - x=../../outside\n", want: `build.additional_contexts`},
		{name: "additional_contexts symlink", compose: "services:\n  web:\n    build:\n      context: .\n      additional_contexts:\n        x: link\n", links: link, want: `build.additional_contexts`},
		{name: "secrets file absolute", compose: svc + "secrets:\n  s:\n    file: %OUT%/secret.env\n", want: `secrets.s.file`},
		{name: "secrets file dotdot", compose: svc + "secrets:\n  s:\n    file: ../../outside/secret.env\n", want: `secrets.s.file`},
		{name: "secrets file symlink", compose: svc + "secrets:\n  s:\n    file: link/secret.env\n", links: link, want: `secrets.s.file`},
		{name: "configs file absolute", compose: svc + "configs:\n  c:\n    file: %OUT%/secret.env\n", want: `configs.c.file`},
		{name: "configs file dotdot", compose: svc + "configs:\n  c:\n    file: ../../outside/secret.env\n", want: `configs.c.file`},
		{name: "configs file symlink", compose: svc + "configs:\n  c:\n    file: link/secret.env\n", links: link, want: `configs.c.file`},
		{name: "extends file absolute", compose: "services:\n  web:\n    extends:\n      file: %OUT%/x.yaml\n      service: a\n", want: `extends.file`},
		{name: "extends file dotdot", compose: "services:\n  web:\n    extends:\n      file: ../../outside/x.yaml\n      service: a\n", want: `extends.file`},
		{name: "extends file symlink", compose: "services:\n  web:\n    extends:\n      file: link/x.yaml\n      service: a\n", links: link, want: `extends.file`},
		{name: "include string absolute", compose: "include:\n  - %OUT%/x.yaml\n", want: `include.path`},
		{name: "include path dotdot", compose: "include:\n  - path: ../../outside/x.yaml\n", want: `include.path`},
		{name: "include path symlink", compose: "include:\n  - path: link/x.yaml\n", links: link, want: `include.path`},
		{name: "include project_directory absolute", compose: "include:\n  - path: inc.yaml\n    project_directory: %OUT%\n", files: inc, want: `include.project_directory`},
		{name: "include project_directory dotdot", compose: "include:\n  - path: inc.yaml\n    project_directory: ../../outside\n", files: inc, want: `include.project_directory`},
		{name: "include project_directory symlink", compose: "include:\n  - path: inc.yaml\n    project_directory: link\n", files: inc, links: link, want: `include.project_directory`},
		{name: "include env_file absolute", compose: "include:\n  - path: inc.yaml\n    env_file: %OUT%/secret.env\n", files: inc, want: `include.env_file`},
		{name: "include env_file dotdot", compose: "include:\n  - path: inc.yaml\n    env_file: [../../outside/secret.env]\n", files: inc, want: `include.env_file`},
		{name: "include env_file symlink", compose: "include:\n  - path: inc.yaml\n    env_file: link/secret.env\n", files: inc, links: link, want: `include.env_file`},
		{name: "env-expanded path", compose: svc + "    env_file: ${CRED_DIR}/secret.env\n", files: map[string]string{".env.drydock": "CRED_DIR=%OUT%\n"}, want: `env_file of service "web"`},
		{name: "env-expanded default", compose: svc + "    env_file: ${CRED_DIR:-/etc}/passwd\n", want: `env_file`},
		{name: "process env overrides the env file", compose: svc + "    env_file: ${GUARD_DIR}/secret.env\n", files: map[string]string{".env.drydock": "GUARD_DIR=.\n"}, env: map[string]string{"GUARD_DIR": "%OUT%"}, want: `env_file of service "web"`},
		{name: "nested include reference", compose: "include:\n  - sub/inc.yaml\n", files: map[string]string{"sub/inc.yaml": svc + "    env_file: %OUT%/secret.env\n"}, want: `env_file of service "web"`},
		{name: "extended file reference", compose: "services:\n  web:\n    extends:\n      file: base.yaml\n      service: a\n", files: map[string]string{"base.yaml": "services:\n  a:\n    image: x\n    env_file: %OUT%/secret.env\n"}, want: `env_file of service "web"`},
		{name: "COMPOSE_FILE from env file", compose: "services: {}\n", files: map[string]string{".env.drydock": "COMPOSE_FILE=%OUT%/x.yaml\n"}, want: `COMPOSE_FILE`},
		{name: "COMPOSE_FILE from process env", compose: "services: {}\n", env: map[string]string{"COMPOSE_FILE": "compose.yaml:%OUT%/x.yaml"}, want: `COMPOSE_FILE`},
		{name: "COMPOSE_FILE remote", compose: "services: {}\n", env: map[string]string{"COMPOSE_FILE": "oci://example.com/x:1", "COMPOSE_PATH_SEPARATOR": ";"}, want: `remote source`},
		{name: "remote include https", compose: "include:\n  - https://example.com/compose.yaml\n", want: `remote source`},
		{name: "remote include oci", compose: "include:\n  - path: oci://example.com/x:1\n", want: `remote source`},
		{name: "remote include git", compose: "include:\n  - path:\n      - git@github.com:o/r.git\n", want: `remote source`},
		{name: "provider service", compose: "services:\n  db:\n    provider:\n      type: awesome\n", want: `service "db" uses a provider`},
		{name: "service behind a profile", compose: svc + "    profiles: [debug]\n    env_file: %OUT%/secret.env\n", want: `env_file of service "web"`},
		{name: "develop watch path", compose: svc + "    develop:\n      watch:\n        - path: %OUT%\n          action: sync\n          target: /x\n", want: `develop.watch of service "web"`},
		{name: "unparseable file", compose: "services: [unterminated\n  :::\n", want: `could not be loaded`},
		{name: "empty compose file", compose: "", want: `could not be loaded`},
	})
}

func TestGuardAllowsInStackReferences(t *testing.T) {
	compose := `include:
  - sub/inc.yaml
  - path: [inc2.yaml]
    project_directory: sub
    env_file: [.env.inc]
services:
  web:
    build:
      context: ./app
      dockerfile: docker/Dockerfile
      additional_contexts:
        a: ./app
        b: docker-image://alpine
        c: service:other
        d: https://example.com/ctx.tar
      ssh:
        - default
        - key=./keys/id
    env_file:
      - .env.web
      - path: ./cfg/web.env
        required: false
    label_file: labels.env
    volumes:
      - /etc:/host-etc:ro
      - ../../outside:/x
    extends:
      file: base.yaml
      service: base
  other:
    build: ./app
  remote:
    build: https://github.com/o/r.git#main
  images:
    image: nginx
  linked:
    image: x
    env_file: ${DIR}/web.env
secrets:
  s:
    file: ./secrets/s.txt
  e:
    environment: HOME
configs:
  c:
    file: cfg/c.conf
`
	extra := map[string]string{
		".env.drydock": "DIR=cfg\n",
		"sub/inc.yaml": "services:\n  inc:\n    image: x\n    env_file: ../.env.web\n",
		"inc2.yaml":    "services: {}\n",
		".env.inc":     "A=1\n",
		"base.yaml":    "services:\n  base:\n    image: x\n    env_file: .env.web\n",
		".env.web":     "A=1\n",
		"cfg/web.env":  "A=1\n",
		"labels.env":   "a=b\n",
		"app/docker/x": "",
	}
	cm, stack, _ := guardFixture(t, compose, extra)
	// In-dir symlink pointing at another in-dir directory is fine.
	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(stack, "cfg"), filepath.Join(stack, "cfglink")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runGuard(t, cm, guardReq(), ""); err != nil {
		t.Fatalf("guard refused a stack-local config: %v", err)
	}
}

// TestGuardFailsClosed pins that nothing the guard can't load or can't bound
// is waved through.
func TestGuardFailsClosed(t *testing.T) {
	t.Run("missing stack directory", func(t *testing.T) {
		cm := &ComposeManager{stacksDir: t.TempDir()}
		if _, err := runGuard(t, cm, guardReq(), ""); err == nil || !strings.Contains(err.Error(), "does not exist") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("stack path escapes the stacks directory", func(t *testing.T) {
		cm := &ComposeManager{stacksDir: t.TempDir()}
		req := guardReq()
		req.StackDir = "../x"
		if _, err := runGuard(t, cm, req, ""); err == nil || !strings.Contains(err.Error(), "not valid") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no compose file", func(t *testing.T) {
		cm, stack, _ := guardFixture(t, "services: {}\n", nil)
		if err := os.Remove(filepath.Join(stack, "compose.yaml")); err != nil {
			t.Fatal(err)
		}
		if _, err := runGuard(t, cm, guardReq(), ""); err == nil || !strings.Contains(err.Error(), "no compose file") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("compose file is a directory", func(t *testing.T) {
		cm, stack, _ := guardFixture(t, "services: {}\n", nil)
		_ = os.Remove(filepath.Join(stack, "compose.yaml"))
		if err := os.Mkdir(filepath.Join(stack, "compose.yaml"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := runGuard(t, cm, guardReq(), ""); err == nil {
			t.Fatal("a directory named compose.yaml was loaded")
		}
	})
	t.Run("compose file over the size limit", func(t *testing.T) {
		huge := strings.Repeat("# padding padding padding\n", 400_000) + "services: {}\n"
		cm, _, _ := guardFixture(t, huge, nil)
		if _, err := runGuard(t, cm, guardReq(), ""); err == nil || !strings.Contains(err.Error(), "size limit") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("env file over the size limit", func(t *testing.T) {
		cm, _, _ := guardFixture(t, "services: {}\n", map[string]string{".env": strings.Repeat("# padding padding padding\n", 400_000)})
		if _, err := runGuard(t, cm, guardReq(), ""); err == nil || !strings.Contains(err.Error(), "size limit") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("invalid project name", func(t *testing.T) {
		cm, _, _ := guardFixture(t, "services: {}\n", nil)
		if _, err := runGuard(t, cm, guardReq(), "Not Valid"); err == nil {
			t.Fatal("an invalid project name was accepted")
		}
	})
	t.Run("COMPOSE_DISABLE_ENV_FILE is not a boolean", func(t *testing.T) {
		cm, _, _ := guardFixture(t, "services: {}\n", nil)
		t.Setenv("COMPOSE_DISABLE_ENV_FILE", "maybe")
		if _, err := runGuard(t, cm, guardReq(), ""); err == nil {
			t.Fatal("a bad COMPOSE_DISABLE_ENV_FILE was accepted")
		}
	})
	t.Run("env file is a directory", func(t *testing.T) {
		cm, _, _ := guardFixture(t, "services: {}\n", nil)
		t.Setenv("COMPOSE_ENV_FILES", "cfgdir")
		if err := os.Mkdir(filepath.Join(cm.stacksDir, "app", "cfgdir"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := runGuard(t, cm, guardReq(), ""); err == nil {
			t.Fatal("a directory was accepted as an env file")
		}
	})
	t.Run("canceled context", func(t *testing.T) {
		cm, _, _ := guardFixture(t, "services: {}\n", nil)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := cm.guardComposeInputs(ctx, guardReq(), cm.buildEnv(), func(string, []string) (string, error) { return "", nil }); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
	t.Run("an include graph with too many directories", func(t *testing.T) {
		var compose strings.Builder
		compose.WriteString("include:\n")
		files := map[string]string{}
		for i := range guardMaxBases + 5 {
			fmt.Fprintf(&compose, "  - d%d/inc.yaml\n", i)
			files[fmt.Sprintf("d%d/inc.yaml", i)] = "services: {}\n"
		}
		cm, _, _ := guardFixture(t, compose.String(), files)
		if _, err := runGuard(t, cm, guardReq(), ""); err == nil || !strings.Contains(err.Error(), "too large") {
			t.Fatalf("err = %v", err)
		}
	})
}

// TestGuardFindingClasses holds one case per class of disagreement an outside
// review found between the old hand-written walker and Compose. Each case
// asserts what Compose does: allow it when everything stays in the stack
// directory, refuse it when something leaves.
func TestGuardFindingClasses(t *testing.T) {
	const svc = "services:\n  web:\n    image: x\n"
	// A twelve-level include chain in one directory, ending in a service.
	chain := func(tail string) (string, map[string]string) {
		files := map[string]string{}
		for i := 1; i <= 12; i++ {
			if i < 12 {
				files[fmt.Sprintf("inc%d.yaml", i)] = fmt.Sprintf("include:\n  - inc%d.yaml\n", i+1)
			} else {
				files[fmt.Sprintf("inc%d.yaml", i)] = svc + tail
			}
		}
		return "include:\n  - inc1.yaml\n", files
	}
	chainOut, chainOutFiles := chain("    env_file: %OUT%/secret.env\n")
	chainIn, chainInFiles := chain("    env_file: .env.web\n")
	pad := strings.Repeat("# padding padding padding\n", 200_000) // 5.2 MB

	t.Run("multi-document files", func(t *testing.T) {
		runGuardCases(t, []guardCase{
			{name: "env_file added in document two", compose: svc + "---\nservices:\n  web:\n    env_file: %OUT%/secret.env\n", want: `env_file of service "web"`},
			{name: "in-stack env_file added in document two", compose: svc + "---\nservices:\n  web:\n    env_file: .env.web\n"},
		})
	})
	t.Run("deep include chain", func(t *testing.T) {
		runGuardCases(t, []guardCase{
			{name: "reference at the end of the chain", compose: chainOut, files: chainOutFiles, want: `env_file of service "web"`},
			{name: "chain that stays in the stack", compose: chainIn, files: chainInFiles},
		})
	})
	t.Run("a file over 4 MiB", func(t *testing.T) {
		runGuardCases(t, []guardCase{
			{name: "services after the comments", compose: pad + svc + "    env_file: %OUT%/secret.env\n", want: `env_file of service "web"`},
			{name: "in-stack file the same size", compose: pad + svc + "    env_file: .env.web\n"},
		})
	})
	t.Run("stack directory without its own compose file", func(t *testing.T) {
		cm, stack, _ := guardFixture(t, svc, nil)
		if err := os.Mkdir(filepath.Join(stack, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		req := ComposeRequest{Operation: "up", StackName: "sub", StackDir: "app/sub"}
		if _, err := runGuard(t, cm, req, ""); err == nil || !strings.Contains(err.Error(), "no compose file") {
			t.Fatalf("a stack with no base file borrowed its parent's compose.yaml: %v", err)
		}
	})
	t.Run("merge keys and aliases", func(t *testing.T) {
		runGuardCases(t, []guardCase{
			{name: "merge key sequence of aliases", compose: "x-base: &base\n  env_file: %OUT%/secret.env\nservices:\n  web:\n    image: x\n    <<: [*base]\n", want: `env_file of service "web"`},
			{name: "alias to a sequence", compose: "x-files: &files [\"%OUT%/secret.env\"]\nservices:\n  web:\n    image: x\n    env_file: *files\n", want: `env_file of service "web"`},
			{name: "in-stack merge key sequence", compose: "x-base: &base\n  env_file: .env.web\nservices:\n  web:\n    image: x\n    <<: [*base]\n"},
		})
	})
	t.Run("include env", func(t *testing.T) {
		inc := svc + "    env_file: ${P}/secret.env\n"
		runGuardCases(t, []guardCase{
			{name: "variable from the include's own .env", compose: "include:\n  - sub/inc.yaml\n", files: map[string]string{"sub/inc.yaml": inc, "sub/.env": "P=%OUT%\n"}, want: `env_file of service "web"`},
			{name: "in-stack variable from the include's own .env", compose: "include:\n  - sub/inc.yaml\n", files: map[string]string{"sub/inc.yaml": inc, "sub/.env": "P=cfg\n"}},
			{name: "variable from an include env_file", compose: "include:\n  - path: sub/inc.yaml\n    env_file: sub/vars.env\n", files: map[string]string{"sub/inc.yaml": inc, "sub/vars.env": "P=%OUT%\n"}, want: `env_file of service "web"`},
		})
	})
	t.Run("include path list with different depths", func(t *testing.T) {
		// Every file of an entry resolves against the first file's directory,
		// not its own.
		entry := "include:\n  - path:\n      - a.yaml\n      - deep/b.yaml\n"
		a := map[string]string{"a.yaml": "services:\n  a:\n    image: x\n"}
		runGuardCases(t, []guardCase{
			{name: "second file reaches up from its own directory", compose: entry, files: map[string]string{"a.yaml": a["a.yaml"], "deep/b.yaml": svc + "    env_file: ../x.env\n"}, want: `env_file of service "web"`},
			{name: "second file stays in the stack", compose: entry, files: map[string]string{"a.yaml": a["a.yaml"], "deep/b.yaml": svc + "    env_file: x.env\n"}},
		})
	})
	t.Run("same file from two project directories", func(t *testing.T) {
		inc := svc + "    env_file: ../out.env\n"
		two := "include:\n  - path: inc.yaml\n    project_directory: sub\n  - path: inc.yaml\n    project_directory: .\n"
		one := "include:\n  - path: inc.yaml\n    project_directory: sub\n"
		runGuardCases(t, []guardCase{
			{name: "second project directory leaves the stack", compose: two, files: map[string]string{"inc.yaml": inc, "sub/.keep": ""}, want: `env_file of service "web"`},
			{name: "only the project directory that stays in", compose: one, files: map[string]string{"inc.yaml": inc, "sub/.keep": ""}},
		})
	})
	t.Run("override merge before build paths", func(t *testing.T) {
		base := "services:\n  web:\n    build:\n      context: .\n      dockerfile: Dockerfile\n"
		runGuardCases(t, []guardCase{
			{name: "override changes only dockerfile", compose: base, files: map[string]string{"compose.override.yaml": "services:\n  web:\n    build:\n      dockerfile: ../../outside/secret.env\n"}, want: `build.dockerfile of service "web"`},
			{name: "override changes only context", compose: "services:\n  web:\n    build:\n      context: sub\n      dockerfile: Dockerfile\n", files: map[string]string{"compose.override.yaml": "services:\n  web:\n    build:\n      context: ../../outside\n"}, want: `build.context of service "web"`},
			{name: "override that stays in the stack", compose: base, files: map[string]string{"compose.override.yaml": "services:\n  web:\n    build:\n      dockerfile: docker/Dockerfile\n"}},
		})
	})
	t.Run("list-form additional_contexts from a variable", func(t *testing.T) {
		build := "services:\n  web:\n    build:\n      context: .\n      additional_contexts:\n        - x=${CTXDIR}\n"
		runGuardCases(t, []guardCase{
			{name: "variable outside", compose: build, files: map[string]string{".env.drydock": "CTXDIR=%OUT%\n"}, want: `build.additional_contexts of service "web"`},
			{name: "variable inside", compose: build, files: map[string]string{".env.drydock": "CTXDIR=cfg\n"}},
		})
	})
	t.Run("escaped dollar and double interpolation", func(t *testing.T) {
		runGuardCases(t, []guardCase{
			{name: "$$HOME is a literal directory name", compose: svc + "    env_file: $$HOME/secret.env\n"},
			{name: "a value that holds ${HOME} is not expanded again", compose: svc + "    env_file: ${GUARD_LIT}\n", env: map[string]string{"GUARD_LIT": "${HOME}/secret.env"}},
		})
	})
	t.Run("COMPOSE_PROJECT_NAME in a path", func(t *testing.T) {
		// ../${name}/x leaves the stack unless the project is named for it.
		compose := svc + "    env_file: ../${COMPOSE_PROJECT_NAME}/secret.env\n"
		runGuardCases(t, []guardCase{
			{name: "name from -p", compose: compose, project: "app"},
			{name: "name from the file", compose: "name: app\n" + compose},
			{name: "another name", compose: "name: other\n" + compose, want: `env_file of service "web"`},
			{name: "-p wins over the file", compose: "name: app\n" + compose, project: "other", want: `env_file of service "web"`},
		})
	})
	t.Run("COMPOSE_ENV_FILES and COMPOSE_DISABLE_ENV_FILE", func(t *testing.T) {
		compose := svc + "    env_file: ${DIR}/x.env\n"
		withDefault := svc + "    env_file: ${DIR:-cfg}/x.env\n"
		vars := map[string]string{".env": "DIR=%OUT%\n", ".env.alt": "DIR=cfg\n"}
		runGuardCases(t, []guardCase{
			{name: "default .env is read", compose: compose, files: vars, want: `env_file of service "web"`},
			{name: "COMPOSE_ENV_FILES replaces .env", compose: compose, files: vars, env: map[string]string{"COMPOSE_ENV_FILES": ".env.alt"}},
			{name: "COMPOSE_ENV_FILES entries are read in order", compose: compose, files: vars, env: map[string]string{"COMPOSE_ENV_FILES": ".env.alt,.env"}, want: `env_file of service "web"`},
			{name: "COMPOSE_ENV_FILES outside", compose: compose, files: vars, env: map[string]string{"COMPOSE_ENV_FILES": "%OUT%/secret.env"}, want: `COMPOSE_ENV_FILES`},
			{name: "COMPOSE_ENV_FILES is only read from the process environment", compose: compose, files: map[string]string{".env.drydock": "COMPOSE_ENV_FILES=%OUT%/secret.env\nDIR=cfg\n"}},
			{name: "COMPOSE_DISABLE_ENV_FILE skips .env", compose: withDefault, files: vars, env: map[string]string{"COMPOSE_DISABLE_ENV_FILE": "true"}},
			{name: "COMPOSE_DISABLE_ENV_FILE false keeps .env", compose: withDefault, files: vars, env: map[string]string{"COMPOSE_DISABLE_ENV_FILE": "false"}, want: `env_file of service "web"`},
			{name: ".env.drydock wins over COMPOSE_ENV_FILES", compose: compose, files: map[string]string{".env.drydock": "DIR=cfg\n", ".env.alt": "DIR=%OUT%\n"}, env: map[string]string{"COMPOSE_ENV_FILES": ".env.alt"}},
			{name: ".env.drydock wins over COMPOSE_DISABLE_ENV_FILE", compose: compose, files: map[string]string{".env.drydock": "DIR=%OUT%\n"}, env: map[string]string{"COMPOSE_DISABLE_ENV_FILE": "true"}, want: `env_file of service "web"`},
		})
	})
	t.Run("BOM in a dotenv file", func(t *testing.T) {
		compose := svc + "    env_file: ${DIR}/x.env\n"
		runGuardCases(t, []guardCase{
			{name: "BOM before the first variable", compose: compose, files: map[string]string{".env": "\ufeffDIR=%OUT%\n"}, want: `env_file of service "web"`},
			{name: "BOM, in-stack value", compose: compose, files: map[string]string{".env": "\ufeffDIR=cfg\n"}},
		})
	})
	t.Run("scheme-less git references", func(t *testing.T) {
		runGuardCases(t, []guardCase{
			{name: "github.com include", compose: "include:\n  - github.com/o/r\n", files: map[string]string{"github.com/o/r/compose.yaml": "services: {}\n"}, want: `remote source`},
			{name: ".git include", compose: "include:\n  - o/r.git\n", files: map[string]string{"o/r.git/compose.yaml": "services: {}\n"}, want: `remote source`},
			{name: "github.com extends", compose: "services:\n  web:\n    extends:\n      file: github.com/o/r/compose.yaml\n      service: a\n", want: `remote source`},
		})
	})
	t.Run("OCI extends", func(t *testing.T) {
		runGuardCases(t, []guardCase{
			{name: "oci extends file", compose: "services:\n  web:\n    extends:\n      file: oci://example.com/x:1\n      service: a\n", want: `remote source`},
		})
	})
	t.Run("build.ssh", func(t *testing.T) {
		build := "services:\n  web:\n    build:\n      context: .\n      ssh:\n"
		runGuardCases(t, []guardCase{
			{name: "key outside", compose: build + "        - key=%OUT%/secret.env\n", want: `build.ssh of service "web"`},
			{name: "key dotdot", compose: build + "        - key=../../outside/secret.env\n", want: `build.ssh of service "web"`},
			{name: "agent forwarding without a path", compose: build + "        - default\n"},
			{name: "key in the stack", compose: build + "        - key=./keys/id\n"},
		})
	})
	t.Run("pre_start hooks and jobs", func(t *testing.T) {
		runGuardCases(t, []guardCase{
			{name: "pre_start env_file", compose: svc + "    pre_start:\n      - command: [\"true\"]\n        env_file: %OUT%/secret.env\n", want: `env_file of service "web"`},
			{name: "pre_start env_file in the stack", compose: svc + "    pre_start:\n      - command: [\"true\"]\n        env_file: .env.web\n"},
			{name: "job env_file", compose: "jobs:\n  j:\n    image: x\n    triggers:\n      manual: true\n    env_file: %OUT%/secret.env\n", want: `env_file of job "j"`},
			{name: "job build context", compose: "jobs:\n  j:\n    triggers:\n      manual: true\n    build:\n      context: ../../outside\n", want: `build.context of job "j"`},
		})
	})
	t.Run("symlinked compose files", func(t *testing.T) {
		runGuardCases(t, []guardCase{
			{name: "included file links outside", compose: "include:\n  - inc.yaml\n", links: map[string]string{"inc.yaml": "%OUT%/x.yaml"}, want: `include.path`},
			{name: "included file links inside", compose: "include:\n  - inc.yaml\n", files: map[string]string{"real.yaml": "services: {}\n"}, links: map[string]string{"inc.yaml": "%STACK%/real.yaml"}},
			{name: "extended file links outside", compose: "services:\n  web:\n    extends:\n      file: base.yaml\n      service: a\n", links: map[string]string{"base.yaml": "%OUT%/x.yaml"}, want: `extends.file`},
			{name: "compose chain ends inside", files: map[string]string{"real.yaml": "services: {}\n"}, links: map[string]string{"compose.yaml": "alias.yaml", "alias.yaml": "%STACK%/real.yaml"}},
			{name: "compose chain ends outside", links: map[string]string{"compose.yaml": "alias.yaml", "alias.yaml": "%OUT%/x.yaml"}, want: "COMPOSE_FILE"},
			{name: "compose chain loops", links: map[string]string{"compose.yaml": "alias.yaml", "alias.yaml": "compose.yaml"}, want: "COMPOSE_FILE"},
			{name: "base compose file links outside", compose: "", links: map[string]string{"compose.yaml": "%OUT%/x.yaml"}, want: `COMPOSE_FILE`},
			{name: "relative extends from a file reached through a link stays in the stack", compose: "include:\n  - link/inc.yaml\n", files: map[string]string{"real/inc.yaml": "services:\n  web:\n    extends:\n      file: ../base.yaml\n      service: base\n", "base.yaml": "services:\n  base:\n    image: x\n"}, links: map[string]string{"link": "%STACK%/real"}},
		})
	})
	t.Run("symlink then dot-dot", func(t *testing.T) {
		// Compose cleans a joined path lexically, so link/.. is the stack
		// directory whatever link points at. The model holds the cleaned path.
		out := map[string]string{"link": "%OUT%"}
		runGuardCases(t, []guardCase{
			{name: "link/.. collapses to the stack", compose: "services:\n  web:\n    build:\n      context: link/../app\n", links: out},
			{name: "dockerfile link/..", compose: "services:\n  web:\n    build:\n      context: .\n      dockerfile: link/../Dockerfile\n", links: out},
			{name: "dir/../link still leaves", compose: "services:\n  web:\n    build:\n      context: app/../link\n", links: out, want: `build.context of service "web"`},
		})
	})
	t.Run("tilde prefix", func(t *testing.T) {
		runGuardCases(t, []guardCase{
			{name: "~team.env is a file in the stack", compose: svc + "    env_file: ~team.env\n"},
			{name: "~/ is the home directory", compose: svc + "    env_file: ~/secret.env\n", env: map[string]string{"HOME": "%OUT%"}, want: `env_file of service "web"`},
			{name: "~/ extends.file is the home directory", compose: "services:\n  web:\n    extends:\n      file: ~/x.yaml\n      service: a\n", env: map[string]string{"HOME": "%OUT%"}, want: `extends.file`},
		})
	})
}

func TestGuardPlan(t *testing.T) {
	cm, stack, _ := guardFixture(t, "services:\n  web:\n    image: x\n", map[string]string{
		"compose.override.yml": "services:\n  web:\n    environment: {A: b}\n",
		"compose.yml":          "services:\n  stale:\n    image: x\n",
		".env.drydock":         "A=1\n",
		".env":                 "B=2\n",
	})
	plan, err := runGuard(t, cm, guardReq(), "app-1")
	if err != nil {
		t.Fatal(err)
	}
	want := composePlan{
		projectDir:  stack,
		projectName: "app-1",
		files:       []string{filepath.Join(stack, "compose.yaml"), filepath.Join(stack, "compose.override.yml")},
		envFiles:    []string{filepath.Join(stack, ".env.drydock")},
		explicit:    true,
	}
	if fmt.Sprint(*plan) != fmt.Sprint(want) {
		t.Fatalf("plan = %+v\nwant   %+v", *plan, want)
	}

	req := guardReq()
	req.ClearEnvFile = true
	plan, err = runGuard(t, cm, req, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.envFiles) != 1 || plan.envFiles[0] != filepath.Join(stack, ".env") {
		t.Fatalf("clearEnvFile falls back to .env, got %v", plan.envFiles)
	}

	t.Setenv("COMPOSE_FILE", "compose.yml:compose.yaml")
	plan, err = runGuard(t, cm, guardReq(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.files) != 2 || plan.files[0] != filepath.Join(stack, "compose.yml") {
		t.Fatalf("COMPOSE_FILE not honored: %v", plan.files)
	}
	t.Setenv("COMPOSE_FILE", "")
	if err := os.Unsetenv("COMPOSE_FILE"); err != nil {
		t.Fatal(err)
	}

	// COMPOSE_FILE and COMPOSE_PATH_SEPARATOR from the stack's own env file.
	if err := os.WriteFile(filepath.Join(stack, ".env.drydock"), []byte("COMPOSE_PATH_SEPARATOR=;\nCOMPOSE_FILE=compose.yml;compose.yaml\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan, err = runGuard(t, cm, guardReq(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.files) != 2 || plan.files[1] != filepath.Join(stack, "compose.yaml") {
		t.Fatalf("COMPOSE_FILE from the env file not honored: %v", plan.files)
	}
}

// TestExecuteRefusalStartsNoProcess proves a refusal returns before any
// subprocess (compose or docker login) starts.
func TestExecuteRefusalStartsNoProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	for _, withAuth := range []bool{false, true} {
		cm, _, outside := guardFixture(t, "services: {}\n", nil)
		marker := filepath.Join(t.TempDir(), "ran")
		bin := filepath.Join(t.TempDir(), "fake-compose")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cm.composeBin, cm.isV2 = bin, false
		compose := "services:\n  web:\n    image: x\n    env_file: " + outside + "/secret.env\n"
		req := guardReq()
		req.Files = map[string]string{"compose.yaml": compose}
		if withAuth {
			req.RegistryAuth = &RegistryAuth{Server: "registry.example.com", Username: "u", Password: "p"}
		}
		for _, op := range []string{"up", "down", "pull", "restart", "start", "stop", "ps", "logs"} {
			req.Operation = op
			resp, err := cm.Execute(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Success || !strings.Contains(resp.Error, "refusing compose input") {
				t.Fatalf("%s: resp = %+v", op, resp)
			}
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("a process started despite the refusal")
		}

		// The same request without the bad reference does reach the binary.
		req.Files = map[string]string{"compose.yaml": "services:\n  web:\n    image: x\n"}
		req.RegistryAuth = nil
		req.Operation = "up"
		resp, err := cm.Execute(t.Context(), req)
		if err != nil || !resp.Success {
			t.Fatalf("clean stack: %+v %v", resp, err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatal("fake compose never ran for the clean stack")
		}
	}
}

// TestGuardExtendsPathBases pins which directory each extends-related path
// resolves against, as compose-go v2.17.0 does it: extends.file against the
// working directory of the load that reads the declaring file (loader/extends.go
// getExtendsBaseFromFile via localResourceLoader.abs, loader/loader.go), and
// the paths inside an extended service against the extended file's own
// directory (loadExtendsBase -> paths.ResolveRelativePaths with the file's
// directory). The layout is chosen so the two readings give different verdicts.
// The guard loads the project with compose-go itself, so the verdicts are the
// loader's. A service that extends another carries the extended service's
// paths, so refusals name the extending service.
func TestGuardExtendsPathBases(t *testing.T) {
	const base = "services:\n  base:\n    image: x\n"
	const web = "services:\n  web:\n    extends:\n      file: sub/base.yaml\n      service: base\n"
	// A refusal where Compose itself would fail to open the file anyway.
	const refused = "refusing compose input"
	runGuardCases(t, []guardCase{
		{
			name:    "root extends.file resolves from the project directory",
			compose: web,
			files:   map[string]string{"sub/base.yaml": base},
		},
		{
			name:    "extended file env_file resolves from the extended file directory",
			compose: web,
			files:   map[string]string{"sub/base.yaml": base + "    env_file: ../.env.web\n", ".env.web": "A=1\n"},
			// ../.env.web is the stack root's from sub/, but the stacks dir's from the project directory
		},
		{
			name:    "extended file env_file refused when it leaves the stack from the extended file directory",
			compose: web,
			files:   map[string]string{"sub/base.yaml": base + "    env_file: ../../.env.web\n"},
			want:    `env_file of service "web"`,
		},
		{
			name:    "extended file build.context resolves from the extended file directory",
			compose: web,
			files:   map[string]string{"sub/base.yaml": base + "    build:\n      context: ..\n"},
		},
		{
			name:    "extended file build.context refused when it leaves the stack from the extended file directory",
			compose: web,
			files:   map[string]string{"sub/base.yaml": base + "    build:\n      context: ../..\n"},
			want:    `build.context of service "web"`,
		},
		{
			name:    "nested extends.file resolves from the extended file directory",
			compose: web,
			files: map[string]string{
				"sub/base.yaml":  "services:\n  base:\n    extends:\n      file: other.yaml\n      service: o\n",
				"sub/other.yaml": "services:\n  o:\n    image: x\n    env_file: ../.env.web\n",
				".env.web":       "A=1\n",
			},
			// other.yaml is sub/other.yaml, not the project directory's
		},
		{
			name:    "nested extends.file refused when it leaves the stack from the extended file directory",
			compose: web,
			files:   map[string]string{"sub/base.yaml": "services:\n  base:\n    extends:\n      file: ../../other.yaml\n      service: o\n"},
			want:    refused,
		},
		{
			name:    "nested extended file references are checked from its own directory",
			compose: web,
			files: map[string]string{
				"sub/base.yaml":       "services:\n  base:\n    extends:\n      file: deep/other.yaml\n      service: o\n",
				"sub/deep/other.yaml": "services:\n  o:\n    image: x\n    env_file: ../../.env.web\n",
				".env.web":            "A=1\n",
			},
			// sub/deep/../../ is the stack root
		},
		{
			name:    "nested extended file references refused when they leave the stack from its own directory",
			compose: web,
			files: map[string]string{
				"sub/base.yaml":       "services:\n  base:\n    extends:\n      file: deep/other.yaml\n      service: o\n",
				"sub/deep/other.yaml": "services:\n  o:\n    image: x\n    env_file: ../../../.env.web\n",
			},
			want: `env_file of service "web"`,
		},
		{
			name:    "included file extends.file resolves from the include project directory",
			compose: "include:\n  - path: sub/inc.yaml\n    project_directory: .\n",
			files:   map[string]string{"sub/inc.yaml": "services:\n  web:\n    extends:\n      file: ../base.yaml\n      service: base\n"},
			want:    refused, // ../base.yaml is the stacks dir's from the project directory
		},
		{
			name:    "included file extends.file defaults to the included file directory",
			compose: "include:\n  - sub/inc.yaml\n",
			files:   map[string]string{"sub/inc.yaml": "services:\n  web:\n    extends:\n      file: ../base.yaml\n      service: base\n", "base.yaml": base},
		},
		{
			name:    "COMPOSE_FILE in a subdirectory still resolves extends.file from the project directory",
			compose: "services: {}\n",
			files: map[string]string{
				".env.drydock": "COMPOSE_FILE=sub/a.yaml\n",
				"sub/a.yaml":   "services:\n  web:\n    extends:\n      file: ../base.yaml\n      service: base\n",
			},
			want: refused, // --project-directory is the stack, so ../base.yaml leaves it
		},
	})
}

// TestExecutePassesTheValidatedPlan checks the subprocess gets exactly the
// files the guard validated.
func TestExecutePassesTheValidatedPlan(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	cm, stack, _ := guardFixture(t, "services:\n  web:\n    image: x\n", map[string]string{".env.drydock": "A=1\n"})
	// A compose.yaml in the parent of the stack must not be picked up.
	if err := os.WriteFile(filepath.Join(cm.stacksDir, "compose.yaml"), []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(t.TempDir(), "args")
	bin := filepath.Join(t.TempDir(), "fake-compose")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+argsFile+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cm.composeBin, cm.isV2 = bin, false
	resp, err := cm.Execute(t.Context(), guardReq())
	if err != nil || !resp.Success {
		t.Fatalf("resp = %+v, err = %v", resp, err)
	}
	data, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSpace(string(data)), "\n")
	for _, want := range [][]string{
		{"-f", filepath.Join(stack, "compose.yaml")},
		{"--env-file", filepath.Join(stack, ".env.drydock")},
		{"--project-directory", stack},
	} {
		found := false
		for i := 0; i+1 < len(args); i++ {
			if args[i] == want[0] && args[i+1] == want[1] {
				found = true
			}
		}
		if !found {
			t.Errorf("args %q lack %q", args, want)
		}
	}
}

// TestExecuteRefusedUpdateKeepsThePreviousStack is the atomic-write contract: a
// request the guard refuses leaves the stack as it was.
func TestExecuteRefusedUpdateKeepsThePreviousStack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	const good = "services:\n  web:\n    image: good\n"
	snapshot := func(dir string) map[string]string {
		t.Helper()
		out := map[string]string{}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()
		err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := fs.ReadFile(root.FS(), p)
			out["/"+p] = string(data)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	newManager := func(t *testing.T) (*ComposeManager, string, string) {
		cm, stack, outside := guardFixture(t, good, map[string]string{".env.drydock": "OLD=1\n", "keep/notes.txt": "notes\n"})
		bin := filepath.Join(t.TempDir(), "fake-compose")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cm.composeBin, cm.isV2 = bin, false
		return cm, stack, outside
	}

	for name, mutate := range map[string]func(*ComposeRequest){
		"files and env vars": func(r *ComposeRequest) { r.EnvVars = map[string]string{"NEW": "1"} },
		"clearEnvFile":       func(r *ComposeRequest) { r.ClearEnvFile = true },
		"registry auth": func(r *ComposeRequest) {
			r.RegistryAuth = &RegistryAuth{Server: "registry.example.com", Username: "u", Password: "p"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cm, stack, outside := newManager(t)
			before := snapshot(stack)
			req := guardReq()
			req.Files = map[string]string{
				"compose.yaml":       "services:\n  web:\n    image: bad\n    env_file: " + outside + "/secret.env\n",
				"keep/notes.txt":     "overwritten\n",
				"new/deep/file.conf": "new\n",
			}
			mutate(&req)
			resp, err := cm.Execute(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Success || !strings.Contains(resp.Error, "refusing compose input") {
				t.Fatalf("resp = %+v", resp)
			}
			after := snapshot(stack)
			if fmt.Sprint(before) != fmt.Sprint(after) {
				t.Fatalf("a refused update changed the stack\nbefore %v\nafter  %v", before, after)
			}
			if _, err := os.Stat(filepath.Join(stack, "new")); err == nil {
				t.Fatal("a directory the refused update created is still there")
			}
			if left := stagedTempFiles(t, stack); len(left) != 0 {
				t.Fatalf("leftover staging files: %v", left)
			}
		})
	}

	t.Run("an accepted update lands and leaves no backups", func(t *testing.T) {
		cm, stack, _ := newManager(t)
		req := guardReq()
		req.Files = map[string]string{"compose.yaml": "services:\n  web:\n    image: better\n", "keep/notes.txt": "updated\n", "new/file.conf": "new\n"}
		req.ClearEnvFile = true
		resp, err := cm.Execute(t.Context(), req)
		if err != nil || !resp.Success {
			t.Fatalf("resp = %+v, err = %v", resp, err)
		}
		got := snapshot(stack)
		want := map[string]string{
			"/compose.yaml":   "services:\n  web:\n    image: better\n",
			"/keep/notes.txt": "updated\n",
			"/new/file.conf":  "new\n",
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("stack = %v, want %v", got, want)
		}
		if left := stagedTempFiles(t, stack); len(left) != 0 {
			t.Fatalf("leftover staging files: %v", left)
		}
	})
}

// TestStackLockChain pins the keys Execute locks: the stack and each ancestor
// below STACKS_DIR, root-first, never STACKS_DIR itself.
func TestStackLockChain(t *testing.T) {
	base := t.TempDir()
	cm := &ComposeManager{stacksDir: base}
	canon, err := canonicalStackLockPath(base)
	if err != nil {
		t.Fatal(err)
	}
	for stackDir, want := range map[string][]string{
		"app":     {"app"},
		"a/b":     {"a", "a/b"},
		"a/b/c/d": {"a", "a/b", "a/b/c", "a/b/c/d"},
	} {
		key, err := cm.validateRequest(ComposeRequest{Operation: "up", StackName: "s", StackDir: stackDir})
		if err != nil {
			t.Fatal(err)
		}
		var wantKeys []string
		for _, w := range want {
			wantKeys = append(wantKeys, filepath.Join(canon, w))
		}
		if got := cm.stackLockChain(key); fmt.Sprint(got) != fmt.Sprint(wantKeys) {
			t.Errorf("chain(%s) = %v, want %v", stackDir, got, wantKeys)
		}
	}
	if got := cm.stackLockChain("/elsewhere/entirely"); len(got) != 1 {
		t.Errorf("a key outside STACKS_DIR locks only itself, got %v", got)
	}
}
