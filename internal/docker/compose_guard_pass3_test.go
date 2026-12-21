// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// recordingCompose installs a compose binary that prints each argument and the
// value of COMPOSE_DISABLE_ENV_FILE, and returns the argv and that value of the
// last run from a response's output.
func recordingCompose(t *testing.T, cm *ComposeManager) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	bin := filepath.Join(t.TempDir(), "fake-compose")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf 'ARG %s\\n' \"$a\"; done\nprintf 'DISABLE=%s\\n' \"${COMPOSE_DISABLE_ENV_FILE-unset}\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cm.composeBin, cm.isV2 = bin, false
}

func hasLine(output, line string) bool {
	for _, l := range strings.Split(output, "\n") {
		if l == line {
			return true
		}
	}
	return false
}

func TestValidateRequestRefusesTheStacksDirectoryAsAStack(t *testing.T) {
	cm := lockChainManager(t)
	if err := os.Symlink(".", filepath.Join(cm.stacksDir, "loop")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{".", "p/..", "loop"} {
		resp, err := cm.Execute(t.Context(), ComposeRequest{Operation: "up", StackName: "s", StackDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Success || !strings.Contains(resp.Error, "the stacks directory itself") {
			t.Fatalf("StackDir %q: resp = %+v", dir, resp)
		}
	}
	resp, err := cm.Execute(t.Context(), ComposeRequest{Operation: "up", StackName: "."})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || !strings.Contains(resp.Error, "the stacks directory itself") {
		t.Fatalf("StackName \".\": resp = %+v", resp)
	}
	if n := lockEntries(cm); n != 0 {
		t.Fatalf("a refused request took %d lock entries", n)
	}
}

func TestGuardEmptyComposeEnvFilesListFollowsTheCLI(t *testing.T) {
	t.Run("falls back to the default .env", func(t *testing.T) {
		cm, stack, _ := guardFixture(t, "services:\n  web:\n    image: x\n", map[string]string{".env": "A=1\n"})
		t.Setenv("COMPOSE_ENV_FILES", ",")
		plan, err := runGuard(t, cm, guardReq(), "app-1")
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.envFiles) != 1 || plan.envFiles[0] != filepath.Join(stack, ".env") {
			t.Fatalf("envFiles = %v, want the stack's .env", plan.envFiles)
		}
		if got := plan.childEnv([]string{"A=b"}); len(got) != 1 {
			t.Fatalf("a plan with an env file changed the child's environment: %v", got)
		}
	})

	t.Run("no env file at all stops the child from discovering one", func(t *testing.T) {
		cm, stack, _ := guardFixture(t, "services:\n  web:\n    image: x\n", nil)
		recordingCompose(t, cm)
		t.Setenv("COMPOSE_ENV_FILES", ",,")
		plan, err := runGuard(t, cm, guardReq(), "app-1")
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.envFiles) != 0 {
			t.Fatalf("envFiles = %v, want none", plan.envFiles)
		}
		env := plan.childEnv([]string{"COMPOSE_DISABLE_ENV_FILE=false", "A=b"})
		if strings.Join(env, " ") != "A=b COMPOSE_DISABLE_ENV_FILE=true" {
			t.Fatalf("child env = %v", env)
		}

		// A .env that appears after validation is not read.
		resp, err := cm.Execute(t.Context(), guardReq())
		if err != nil || !resp.Success {
			t.Fatalf("Execute: %+v %v", resp, err)
		}
		if !hasLine(resp.Output, "DISABLE=true") || strings.Contains(resp.Output, "--env-file") {
			t.Fatalf("child output = %q", resp.Output)
		}
		if err := os.WriteFile(filepath.Join(stack, ".env"), []byte("A=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		resp, err = cm.Execute(t.Context(), guardReq())
		if err != nil || !resp.Success {
			t.Fatalf("Execute: %+v %v", resp, err)
		}
		if !hasLine(resp.Output, "ARG "+filepath.Join(stack, ".env")) || !hasLine(resp.Output, "DISABLE=unset") {
			t.Fatalf("a present .env is passed explicitly, got %q", resp.Output)
		}
	})
}

func TestProjectNameScanUsesTheValidatedFiles(t *testing.T) {
	t.Run("an unused malformed compose.yaml beside a COMPOSE_FILE release.yaml", func(t *testing.T) {
		cm, _, _ := guardFixture(t, "name: [unterminated\n", map[string]string{
			"release.yaml": "name: custom\nservices:\n  web:\n    image: x\n",
		})
		recordingCompose(t, cm)
		t.Setenv("COMPOSE_FILE", "release.yaml")
		resp, err := cm.Execute(t.Context(), guardReq())
		if err != nil || !resp.Success {
			t.Fatalf("Execute: %+v %v", resp, err)
		}
		// release.yaml names the project, so no -p; compose.yaml never counted.
		if hasLine(resp.Output, "ARG -p") {
			t.Fatalf("passed -p although release.yaml names the project: %q", resp.Output)
		}
	})

	t.Run("a name set past the old 4 MiB scan limit is found", func(t *testing.T) {
		cm, stack, _ := guardFixture(t, "services:\n  web:\n    image: x\n", nil)
		recordingCompose(t, cm)
		pad := strings.Repeat("# padding padding padding padding padding padding\n", 100_000) // ~5 MiB
		if err := os.WriteFile(filepath.Join(stack, "compose.yaml"), []byte(pad+"name: late\nservices:\n  web:\n    image: x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		resp, err := cm.Execute(t.Context(), guardReq())
		if err != nil || !resp.Success {
			t.Fatalf("Execute: %+v %v", resp, err)
		}
		if hasLine(resp.Output, "ARG -p") {
			t.Fatalf("passed -p although the file names the project: %q", resp.Output)
		}
	})

	t.Run("an over-limit file is refused, not scanned in part", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "big.yaml")
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(guardMaxFileBytes + 1); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		_, err = declaresNameInFiles(dir, dir, []string{path})
		if err == nil || !strings.HasPrefix(err.Error(), "refusing compose input: ") {
			t.Fatalf("err = %v, want a refusal", err)
		}
	})

	t.Run("errors are generic", func(t *testing.T) {
		cm, stack, outside := guardFixture(t, "services: {}\n", map[string]string{
			"release.yaml": "services:\n  web: [unterminated\nSECRETVALUE: 1\n",
		})
		t.Setenv("COMPOSE_FILE", "release.yaml")
		resp, err := cm.Execute(t.Context(), guardReq())
		if err != nil {
			t.Fatal(err)
		}
		if resp.Success || !strings.HasPrefix(resp.Error, "refusing compose input: ") {
			t.Fatalf("resp = %+v", resp)
		}
		for _, leak := range []string{"SECRETVALUE", "unterminated", "line ", "yaml:", stack, outside} {
			if strings.Contains(resp.Error, leak) {
				t.Fatalf("error leaks %q: %q", leak, resp.Error)
			}
		}
	})
}

func TestProjectNameScanUsesTheStackRoot(t *testing.T) {
	base := t.TempDir()
	stack := filepath.Join(base, "app")
	if err := os.Mkdir(stack, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(stack, "compose.yaml")
	if err := os.WriteFile(file, []byte("name: custom\nservices: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	for _, tc := range []struct {
		name, base, stack, file string
		wantName                bool
		wantError               bool
	}{
		{"nested stack", base, stack, file, true, false},
		{"missing stacks directory", filepath.Join(base, "missing"), stack, file, false, true},
		{"relative project directory", base, "app", file, false, true},
		{"different project directory", base, outside, file, false, true},
		{"missing project directory", base, filepath.Join(base, "missing"), file, false, true},
		{"missing file in stack", base, stack, filepath.Join(stack, "missing.yaml"), false, true},
		{"file in a different directory", base, stack, filepath.Join(outside, "compose.yaml"), false, true},
		{"path names a directory", base, stack, stack, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := declaresNameInFiles(tc.base, tc.stack, []string{tc.file})
			if got != tc.wantName || (err != nil) != tc.wantError {
				t.Fatalf("declared = %t, err = %v, want declared %t, error %t", got, err, tc.wantName, tc.wantError)
			}
		})
	}
}

func TestClearEnvFileRefusesADirectoryTarget(t *testing.T) {
	run, envPath := stackHarness(t)
	if err := os.Mkdir(envPath, 0o750); err != nil {
		t.Fatal(err)
	}
	resp, _ := run(ComposeRequest{Operation: "up", StackName: "app", ClearEnvFile: true})
	if resp.Success || !strings.Contains(resp.Error, "is a directory") {
		t.Fatalf("resp = %+v", resp)
	}
	if info, err := os.Stat(envPath); err != nil || !info.IsDir() {
		t.Fatalf("the directory was removed: %v", err)
	}
}

func TestGuardBuildInputsPass3(t *testing.T) {
	const remote = "services:\n  web:\n    build:\n      context: https://example.com/team/repo.git\n"
	runGuardCases(t, []guardCase{
		// A remote primary context no longer skips the other local inputs.
		{name: "remote context allowed", compose: remote},
		{name: "remote context, additional context outside", compose: remote + "      additional_contexts:\n        fixtures: %OUT%\n", want: `build.additional_contexts of service "web"`},
		{name: "remote context, additional context inside", compose: remote + "      additional_contexts:\n        fixtures: ./sub\n"},
		{name: "remote context, absolute dockerfile outside", compose: remote + "      dockerfile: %OUT%/secret.env\n", want: `build.dockerfile of service "web"`},
		{name: "remote context, relative dockerfile is the remote's", compose: remote + "      dockerfile: ../../outside/Dockerfile\n"},
		{name: "remote context, ssh key outside", compose: remote + "      ssh:\n        - key=%OUT%/secret.env\n", want: `build.ssh of service "web"`},

		// SSH values are comma lists of paths.
		{name: "ssh comma list leaves on a later member", compose: "services:\n  web:\n    build:\n      context: .\n      ssh:\n        - key=./id_a,%OUT%/secret.env\n", want: `build.ssh of service "web"`},
		{name: "ssh comma list stays inside", compose: "services:\n  web:\n    build:\n      context: .\n      ssh:\n        - key=./id_a,./id_b\n"},

		// Buildx's local schemes are local paths.
		{name: "cwd context outside", compose: "services:\n  web:\n    build:\n      context: cwd://%OUT%\n", want: `build.context of service "web"`},
		{name: "cwd context dotdot", compose: "services:\n  web:\n    build:\n      context: cwd://../../outside\n", want: `build.context of service "web"`},
		{name: "cwd context inside", compose: "services:\n  web:\n    build:\n      context: cwd://sub\n"},
		{name: "cwd additional context outside", compose: "services:\n  web:\n    build:\n      context: .\n      additional_contexts:\n        x: cwd://%OUT%\n", want: `build.additional_contexts of service "web"`},
		{name: "oci-layout additional context outside", compose: "services:\n  web:\n    build:\n      context: .\n      additional_contexts:\n        x: oci-layout://%OUT%\n", want: `build.additional_contexts of service "web"`},
		{name: "oci-layout additional context with a tag outside", compose: "services:\n  web:\n    build:\n      context: .\n      additional_contexts:\n        x: oci-layout://%OUT%:latest\n", want: `build.additional_contexts of service "web"`},
		{name: "oci-layout additional context with a digest outside", compose: "services:\n  web:\n    build:\n      context: .\n      additional_contexts:\n        x: oci-layout://%OUT%@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n", want: `build.additional_contexts of service "web"`},
		{name: "oci-layout additional context relative dotdot", compose: "services:\n  web:\n    build:\n      context: .\n      additional_contexts:\n        x: oci-layout://../../outside:v1\n", want: `build.additional_contexts of service "web"`},
		{name: "oci-layout additional context inside", compose: "services:\n  web:\n    build:\n      context: .\n      additional_contexts:\n        x: oci-layout://./layout:v1\n"},
		{name: "service and image additional contexts", compose: "services:\n  base:\n    build: .\n  web:\n    build:\n      context: .\n      additional_contexts:\n        a: service:base\n        b: docker-image://alpine\n"},

		// Local caches read and write the agent's filesystem.
		{name: "local cache_from outside", compose: "services:\n  web:\n    build:\n      context: .\n      cache_from:\n        - type=local,src=%OUT%/cache\n", want: `build.cache_from of service "web"`},
		{name: "local cache_from inside", compose: "services:\n  web:\n    build:\n      context: .\n      cache_from:\n        - type=local,src=./cache\n", want: `build.cache_from of service "web"`},
		{name: "local cache_to outside", compose: "services:\n  web:\n    build:\n      context: .\n      cache_to:\n        - type=local,dest=%OUT%/cache,mode=max\n", want: `build.cache_to of service "web"`},
		{name: "local cache_to quoted and uppercase", compose: "services:\n  web:\n    build:\n      context: .\n      cache_to:\n        - 'TYPE=local,\"dest\"=%OUT%/cache'\n", want: `build.cache_to of service "web"`},
		{name: "job local cache_from", compose: "jobs:\n  j:\n    triggers:\n      manual: true\n    build:\n      context: .\n      cache_from:\n        - type=local,src=./cache\n", want: `build.cache_from of job "j"`},
		{name: "registry and inline caches allowed", compose: "services:\n  web:\n    build:\n      context: .\n      cache_from:\n        - type=registry,ref=example.com/app:cache\n        - example.com/app:latest\n      cache_to:\n        - type=inline\n"},
	})
}

func TestGuardRefusesAbsoluteFilePathsWithASymlinkBeforeDotDot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	links := map[string]string{"link": "%OUT%/sub"}
	files := map[string]string{"real/ok.env": "A=1\n", "ok.env": "A=1\n"}
	for _, key := range []string{"env_file", "label_file"} {
		runGuardCases(t, []guardCase{
			{
				name:    key + " symlink then dotdot",
				compose: "services:\n  web:\n    image: x\n    " + key + ": %STACK%/link/../secret.env\n",
				links:   links, files: files, want: `has a path with a symlink followed by ".."`,
			},
			{
				name:    key + " symlink, a directory, then two dotdots",
				compose: "services:\n  web:\n    image: x\n    " + key + ": %STACK%/link/deeper/../../secret.env\n",
				links:   links, files: files, want: `has a path with a symlink followed by ".."`,
			},
			{
				name:    key + " plain directory then dotdot is not ambiguous",
				compose: "services:\n  web:\n    image: x\n    " + key + ": %STACK%/real/../ok.env\n",
				links:   links, files: files,
			},
			{
				name:    key + " symlink without dotdot",
				compose: "services:\n  web:\n    image: x\n    " + key + ": %STACK%/real/ok.env\n",
				links:   links, files: files,
			},
		})
	}
}
