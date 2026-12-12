// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// guardFixture lays out STACKS_DIR/app plus an "outside" directory next to it.
// Returns the manager and the stack directory.
func guardFixture(t *testing.T, compose string, extra map[string]string) (*ComposeManager, string, string) {
	t.Helper()
	base := t.TempDir()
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

func TestGuardRefusesOutOfStackReferences(t *testing.T) {
	cases := []struct {
		name    string
		compose string // %OUT% is replaced by the outside directory
		extra   map[string]string
		link    string // in-dir symlink name pointing at the outside directory
		want    string // substring of the refusal
	}{
		{"env_file absolute", "services:\n  web:\n    image: x\n    env_file: %OUT%/secret.env\n", nil, "", `env_file of service "web"`},
		{"env_file dotdot", "services:\n  web:\n    image: x\n    env_file: ../../outside/secret.env\n", nil, "", `env_file of service "web"`},
		{"env_file symlink", "services:\n  web:\n    image: x\n    env_file: [link/secret.env]\n", nil, "link", `env_file of service "web"`},
		{"env_file long form", "services:\n  web:\n    image: x\n    env_file:\n      - path: %OUT%/secret.env\n        required: false\n", nil, "", `env_file of service "web"`},
		{"label_file absolute", "services:\n  web:\n    image: x\n    label_file: %OUT%/secret.env\n", nil, "", `label_file of service "web"`},
		{"label_file dotdot", "services:\n  web:\n    image: x\n    label_file: ../../outside/secret.env\n", nil, "", `label_file`},
		{"label_file symlink", "services:\n  web:\n    image: x\n    label_file: link/secret.env\n", nil, "link", `label_file`},
		{"build context absolute", "services:\n  web:\n    build: %OUT%\n", nil, "", `build.context of service "web"`},
		{"build context root", "services:\n  web:\n    build:\n      context: /\n", nil, "", `build.context`},
		{"build context dotdot", "services:\n  web:\n    build:\n      context: ../../outside\n", nil, "", `build.context`},
		{"build context symlink", "services:\n  web:\n    build:\n      context: link\n", nil, "link", `build.context`},
		{"dockerfile absolute", "services:\n  web:\n    build:\n      context: .\n      dockerfile: %OUT%/secret.env\n", nil, "", `build.dockerfile of service "web"`},
		{"dockerfile dotdot", "services:\n  web:\n    build:\n      context: .\n      dockerfile: ../../outside/secret.env\n", nil, "", `build.dockerfile`},
		{"dockerfile symlink", "services:\n  web:\n    build:\n      context: .\n      dockerfile: link/secret.env\n", nil, "link", `build.dockerfile`},
		{"additional_contexts map absolute", "services:\n  web:\n    build:\n      context: .\n      additional_contexts:\n        x: %OUT%\n", nil, "", `build.additional_contexts`},
		{"additional_contexts list dotdot", "services:\n  web:\n    build:\n      context: .\n      additional_contexts:\n        - x=../../outside\n", nil, "", `build.additional_contexts`},
		{"additional_contexts symlink", "services:\n  web:\n    build:\n      context: .\n      additional_contexts:\n        x: link\n", nil, "link", `build.additional_contexts`},
		{"secrets file absolute", "services:\n  web:\n    image: x\nsecrets:\n  s:\n    file: %OUT%/secret.env\n", nil, "", `secrets.s.file`},
		{"secrets file dotdot", "services:\n  web:\n    image: x\nsecrets:\n  s:\n    file: ../../outside/secret.env\n", nil, "", `secrets.s.file`},
		{"secrets file symlink", "services:\n  web:\n    image: x\nsecrets:\n  s:\n    file: link/secret.env\n", nil, "link", `secrets.s.file`},
		{"configs file absolute", "services:\n  web:\n    image: x\nconfigs:\n  c:\n    file: %OUT%/secret.env\n", nil, "", `configs.c.file`},
		{"configs file dotdot", "services:\n  web:\n    image: x\nconfigs:\n  c:\n    file: ../../outside/secret.env\n", nil, "", `configs.c.file`},
		{"configs file symlink", "services:\n  web:\n    image: x\nconfigs:\n  c:\n    file: link/secret.env\n", nil, "link", `configs.c.file`},
		{"extends file absolute", "services:\n  web:\n    extends:\n      file: %OUT%/x.yaml\n      service: a\n", nil, "", `extends.file of service "web"`},
		{"extends file dotdot", "services:\n  web:\n    extends:\n      file: ../../outside/x.yaml\n      service: a\n", nil, "", `extends.file`},
		{"extends file symlink", "services:\n  web:\n    extends:\n      file: link/x.yaml\n      service: a\n", nil, "link", `extends.file`},
		{"include string absolute", "include:\n  - %OUT%/x.yaml\n", nil, "", `include.path`},
		{"include path dotdot", "include:\n  - path: ../../outside/x.yaml\n", nil, "", `include.path`},
		{"include path symlink", "include:\n  - path: link/x.yaml\n", nil, "link", `include.path`},
		{"include project_directory absolute", "include:\n  - path: inc.yaml\n    project_directory: %OUT%\n", map[string]string{"inc.yaml": "services: {}\n"}, "", `include.project_directory`},
		{"include project_directory dotdot", "include:\n  - path: inc.yaml\n    project_directory: ../../outside\n", map[string]string{"inc.yaml": "services: {}\n"}, "", `include.project_directory`},
		{"include project_directory symlink", "include:\n  - path: inc.yaml\n    project_directory: link\n", map[string]string{"inc.yaml": "services: {}\n"}, "link", `include.project_directory`},
		{"include env_file absolute", "include:\n  - path: inc.yaml\n    env_file: %OUT%/secret.env\n", map[string]string{"inc.yaml": "services: {}\n"}, "", `include.env_file`},
		{"include env_file dotdot", "include:\n  - path: inc.yaml\n    env_file: [../../outside/secret.env]\n", map[string]string{"inc.yaml": "services: {}\n"}, "", `include.env_file`},
		{"include env_file symlink", "include:\n  - path: inc.yaml\n    env_file: link/secret.env\n", map[string]string{"inc.yaml": "services: {}\n"}, "link", `include.env_file`},
		{"env-expanded path", "services:\n  web:\n    image: x\n    env_file: ${CRED_DIR}/secret.env\n", map[string]string{".env.drydock": "CRED_DIR=%OUT%\n"}, "", `env_file of service "web"`},
		{"env-expanded default", "services:\n  web:\n    image: x\n    env_file: ${CRED_DIR:-/etc}/passwd\n", nil, "", `env_file`},
		{"nested include reference", "include:\n  - sub/inc.yaml\n", map[string]string{"sub/inc.yaml": "services:\n  web:\n    image: x\n    env_file: %OUT%/secret.env\n"}, "", `env_file of service "web"`},
		{"extended file reference", "services:\n  web:\n    extends:\n      file: base.yaml\n      service: a\n", map[string]string{"base.yaml": "services:\n  a:\n    image: x\n    env_file: %OUT%/secret.env\n"}, "", `env_file of service "a"`},
		{"COMPOSE_FILE from env", "services: {}\n", map[string]string{".env.drydock": "COMPOSE_FILE=%OUT%/x.yaml\n"}, "", `COMPOSE_FILE`},
		{"COMPOSE_ENV_FILES from env", "services: {}\n", map[string]string{".env.drydock": "COMPOSE_ENV_FILES=%OUT%/secret.env\n"}, "", `COMPOSE_ENV_FILES`},
		{"remote include https", "include:\n  - https://example.com/compose.yaml\n", nil, "", `remote source`},
		{"remote include oci", "include:\n  - path: oci://example.com/x:1\n", nil, "", `remote source`},
		{"remote include git", "include:\n  - path:\n      - git@github.com:o/r.git\n", nil, "", `remote source`},
		{"provider service", "services:\n  db:\n    provider:\n      type: awesome\n", nil, "", `service "db" uses a provider`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.link != "" && runtime.GOOS == "windows" {
				t.Skip("symlinks")
			}
			cm, stack, outside := guardFixture(t, "", nil)
			sub := func(s string) string { return strings.ReplaceAll(s, "%OUT%", outside) }
			if err := os.WriteFile(filepath.Join(stack, "compose.yaml"), []byte(sub(tc.compose)), 0o600); err != nil {
				t.Fatal(err)
			}
			for n, c := range tc.extra {
				p := filepath.Join(stack, n)
				_ = os.MkdirAll(filepath.Dir(p), 0o755)
				if err := os.WriteFile(p, []byte(sub(c)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.link != "" {
				if err := os.Symlink(outside, filepath.Join(stack, tc.link)); err != nil {
					t.Fatal(err)
				}
			}
			err := cm.guardComposeInputs(guardReq())
			if err == nil {
				t.Fatal("guard allowed the reference")
			}
			var inputErr *composeInputError
			if !errors.As(err, &inputErr) {
				t.Fatalf("not a composeInputError: %T", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q lacks %q", err, tc.want)
			}
			if strings.Contains(err.Error(), outside) || strings.Contains(err.Error(), "S=1") {
				t.Fatalf("error leaks path or contents: %q", err)
			}
		})
	}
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
  remote:
    build: https://github.com/o/r.git#main
  images:
    image: nginx
  linked:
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
	if err := cm.guardComposeInputs(guardReq()); err != nil {
		t.Fatalf("guard refused a stack-local config: %v", err)
	}
}

func TestGuardIgnoresUnparseableAndMissing(t *testing.T) {
	cm, _, _ := guardFixture(t, "services: [unterminated\n  :::\n", nil)
	if err := cm.guardComposeInputs(guardReq()); err != nil {
		t.Fatalf("parse error must be left to Compose: %v", err)
	}
	cm2 := &ComposeManager{stacksDir: t.TempDir()}
	if err := cm2.guardComposeInputs(guardReq()); err != nil {
		t.Fatalf("missing stack dir: %v", err)
	}
}

func TestGuardProcessEnvOverridesEnvFile(t *testing.T) {
	cm, _, outside := guardFixture(t, "services:\n  web:\n    image: x\n    env_file: ${GUARD_DIR}/secret.env\n", map[string]string{".env.drydock": "GUARD_DIR=.\n"})
	t.Setenv("GUARD_DIR", outside)
	if err := cm.guardComposeInputs(guardReq()); err == nil {
		t.Fatal("process env value outside the stack was allowed")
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
func TestGuardExtendsPathBases(t *testing.T) {
	const base = "services:\n  base:\n    image: x\n"
	cases := []struct {
		name    string
		compose string
		extra   map[string]string
		want    string // "" means the guard must allow it
	}{
		{
			"root extends.file resolves from the project directory",
			"services:\n  web:\n    extends:\n      file: sub/base.yaml\n      service: base\n",
			map[string]string{"sub/base.yaml": base},
			"",
		},
		{
			"extended file env_file resolves from the extended file directory",
			"services:\n  web:\n    extends:\n      file: sub/base.yaml\n      service: base\n",
			map[string]string{"sub/base.yaml": base + "    env_file: ../.env.web\n", ".env.web": "A=1\n"},
			"", // ../.env.web is the stack root's from sub/, but the stacks dir's from the project directory
		},
		{
			"extended file env_file refused when it leaves the stack from the extended file directory",
			"services:\n  web:\n    extends:\n      file: sub/base.yaml\n      service: base\n",
			map[string]string{"sub/base.yaml": base + "    env_file: ../../.env.web\n"},
			`env_file of service "base"`,
		},
		{
			"extended file build.context resolves from the extended file directory",
			"services:\n  web:\n    extends:\n      file: sub/base.yaml\n      service: base\n",
			map[string]string{"sub/base.yaml": base + "    build:\n      context: ..\n"},
			"",
		},
		{
			"extended file build.context refused when it leaves the stack from the extended file directory",
			"services:\n  web:\n    extends:\n      file: sub/base.yaml\n      service: base\n",
			map[string]string{"sub/base.yaml": base + "    build:\n      context: ../..\n"},
			`build.context of service "base"`,
		},
		{
			"nested extends.file resolves from the extended file directory",
			"services:\n  web:\n    extends:\n      file: sub/base.yaml\n      service: base\n",
			map[string]string{
				"sub/base.yaml":  "services:\n  base:\n    extends:\n      file: other.yaml\n      service: o\n",
				"sub/other.yaml": "services:\n  o:\n    image: x\n    env_file: ../.env.web\n",
				".env.web":       "A=1\n",
			},
			"", // other.yaml is sub/other.yaml, not the project directory's
		},
		{
			"nested extends.file refused when it leaves the stack from the extended file directory",
			"services:\n  web:\n    extends:\n      file: sub/base.yaml\n      service: base\n",
			map[string]string{"sub/base.yaml": "services:\n  base:\n    extends:\n      file: ../../other.yaml\n      service: o\n"},
			`extends.file of service "base"`,
		},
		{
			"nested extended file references are checked from its own directory",
			"services:\n  web:\n    extends:\n      file: sub/base.yaml\n      service: base\n",
			map[string]string{
				"sub/base.yaml":       "services:\n  base:\n    extends:\n      file: deep/other.yaml\n      service: o\n",
				"sub/deep/other.yaml": "services:\n  o:\n    image: x\n    env_file: ../../.env.web\n",
				".env.web":            "A=1\n",
			},
			"", // sub/deep/../../ is the stack root
		},
		{
			"nested extended file references refused when they leave the stack from its own directory",
			"services:\n  web:\n    extends:\n      file: sub/base.yaml\n      service: base\n",
			map[string]string{
				"sub/base.yaml":       "services:\n  base:\n    extends:\n      file: deep/other.yaml\n      service: o\n",
				"sub/deep/other.yaml": "services:\n  o:\n    image: x\n    env_file: ../../../.env.web\n",
			},
			`env_file of service "o"`,
		},
		{
			"included file extends.file resolves from the include project directory",
			"include:\n  - path: sub/inc.yaml\n    project_directory: .\n",
			map[string]string{"sub/inc.yaml": "services:\n  web:\n    extends:\n      file: ../base.yaml\n      service: base\n"},
			`extends.file of service "web"`, // ../base.yaml is the stacks dir's from the project directory
		},
		{
			"included file extends.file defaults to the included file directory",
			"include:\n  - sub/inc.yaml\n",
			map[string]string{"sub/inc.yaml": "services:\n  web:\n    extends:\n      file: ../base.yaml\n      service: base\n", "base.yaml": base},
			"",
		},
		{
			"COMPOSE_FILE in a subdirectory still resolves extends.file from the project directory",
			"services: {}\n",
			map[string]string{
				".env.drydock": "COMPOSE_FILE=sub/a.yaml\n",
				"sub/a.yaml":   "services:\n  web:\n    extends:\n      file: ../base.yaml\n      service: base\n",
			},
			`extends.file of service "web"`, // --project-directory is the stack, so ../base.yaml leaves it
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cm, _, _ := guardFixture(t, tc.compose, tc.extra)
			err := cm.guardComposeInputs(guardReq())
			if tc.want == "" {
				if err != nil {
					t.Fatalf("guard refused a stack-local reference: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("guard allowed the reference")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q lacks %q", err, tc.want)
			}
		})
	}
}
