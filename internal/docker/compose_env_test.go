// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Not parallel: t.Setenv.
func TestBuildEnvStripsAgentCredentials(t *testing.T) {
	sentinels := map[string]string{}
	i := 0
	for key := range agentCredentialEnv {
		i++
		val := "sentinel-" + strings.ToLower(key) + "-" + string(rune('a'+i))
		sentinels[key] = val
		t.Setenv(key, val)
	}
	t.Setenv("PORTWING_TEST_KEEP", "1")

	env := (&ComposeManager{dockerSocket: "/x.sock", apiVersion: "v1.45"}).buildEnv()

	have := map[string]bool{}
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if agentCredentialEnv[key] {
			t.Errorf("env still carries %s", key)
		}
		for _, v := range sentinels {
			if strings.Contains(entry, v) {
				t.Errorf("env entry %q leaks a credential value", key)
			}
		}
		have[entry] = true
	}
	for _, want := range []string{"PORTWING_TEST_KEEP=1", "DOCKER_HOST=unix:///x.sock", "DOCKER_API_VERSION=1.45"} {
		if !have[want] {
			t.Errorf("env is missing %s", want)
		}
	}
}

// buildEnv sizes its slice from the process environment, and a slice capacity
// below zero panics, so an empty or near-empty environment has to still work.
// Not parallel: it clears the process environment and restores it on cleanup.
func TestBuildEnvWithEmptyProcessEnvironment(t *testing.T) {
	saved := os.Environ()
	t.Cleanup(func() {
		os.Clearenv()
		for _, entry := range saved {
			if key, val, ok := strings.Cut(entry, "="); ok {
				_ = os.Setenv(key, val)
			}
		}
	})
	os.Clearenv()

	env := (&ComposeManager{dockerSocket: "/x.sock", apiVersion: "v1.45", trust: dockerTrust{configDir: "/cfg"}}).buildEnv()
	want := []string{"DOCKER_API_VERSION=1.45", "DOCKER_CONFIG=/cfg", "DOCKER_HOST=unix:///x.sock"}
	if len(env) != len(want) || env[0] != want[0] || env[1] != want[1] || env[2] != want[2] {
		t.Fatalf("env = %q, want %q", env, want)
	}
}

// Not parallel: t.Setenv.
func TestBuildEnvStripsMetricsCredentialFile(t *testing.T) {
	t.Setenv("PORTWING_METRICS_AUTH_FILE", "/run/secrets/portwing_metrics_auth")

	for _, entry := range (&ComposeManager{apiVersion: "v1.45"}).buildEnv() {
		if strings.HasPrefix(entry, "PORTWING_METRICS_AUTH_FILE=") {
			t.Fatalf("env still carries %q", entry)
		}
	}
}

// Not parallel: t.Setenv and PATH.
func TestExecuteChildEnvOmitsAgentCredentials(t *testing.T) {
	dir := t.TempDir()
	stackDir := filepath.Join(dir, "app")
	if err := os.MkdirAll(stackDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const composeYAML = "services:\n  web:\n    image: nginx:stable\n"
	if err := os.WriteFile(filepath.Join(stackDir, "docker-compose.yml"), []byte(composeYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	envPath := filepath.Join(binDir, "env")
	fakeDocker := filepath.Join(binDir, "docker")
	script := "#!/bin/sh\nenv > \"$PORTWING_TEST_ENV\"\n"
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PORTWING_TEST_ENV", envPath)
	t.Setenv("PATH", binDir+string(filepath.ListSeparator)+os.Getenv("PATH"))
	t.Setenv("TOKEN", "sentinel-bearer")

	cm := &ComposeManager{stacksDir: dir, composeBin: fakeDocker}
	resp, err := cm.Execute(t.Context(), ComposeRequest{
		StackName: "app",
		Operation: "ps",
		Files:     map[string]string{"docker-compose.yml": composeYAML},
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !resp.Success {
		t.Fatalf("Execute = %+v, want success", resp)
	}
	raw, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sentinel-bearer") {
		t.Errorf("compose child saw the agent credential:\n%s", raw)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "TOKEN=") {
			t.Errorf("compose child env has %q", line)
		}
	}
}

// The names are spelled out here, not read from agentCredentialEnv, so
// dropping or renaming an entry in compose.go fails this test. They mirror the
// credential variables internal/config/config.go Load and enroll.go read, each
// with its *_FILE twin, plus the metrics auth file path.
// Not parallel: t.Setenv.
func TestBuildEnvStripsLiteralCredentialNames(t *testing.T) {
	names := []string{
		"TOKEN", "DD_AGENT_SECRET", "TOKEN_HASH", "ENROLLMENT_TOKEN", "ENROLL_CODE",
		"TOKEN_FILE", "DD_AGENT_SECRET_FILE", "TOKEN_HASH_FILE", "ENROLLMENT_TOKEN_FILE", "ENROLL_CODE_FILE",
		"PORTWING_METRICS_AUTH_FILE",
	}
	for _, name := range names {
		t.Setenv(name, "sentinel-"+name)
	}
	t.Setenv("PORTWING_TEST_KEEP", "1")

	env := (&ComposeManager{dockerSocket: "/x.sock", apiVersion: "v1.45"}).buildEnv()

	kept := false
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if slices.Contains(names, key) {
			t.Errorf("env still carries %s", key)
		}
		if entry == "PORTWING_TEST_KEEP=1" {
			kept = true
		}
	}
	if !kept {
		t.Error("env dropped PORTWING_TEST_KEEP")
	}
	if len(agentCredentialEnv) != len(names) {
		t.Errorf("agentCredentialEnv has %d entries, the literal list has %d: add the new name to both", len(agentCredentialEnv), len(names))
	}
}
