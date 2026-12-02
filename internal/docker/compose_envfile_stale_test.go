// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRedeployWithoutEnvVarsDropsStaleEnvFile documents PAR2-ENV-STALE.
//
// Execute writes .env.drydock only when the request carries envVars, nothing
// ever removes it, and buildCommand passes it as --env-file whenever it exists.
// A redeploy that sends no variables therefore keeps applying the previous
// deploy's plaintext values and leaves them on disk.
//
// Neither api/openapi.yaml nor the API reference says what an omitted envVars
// means, and TestExecuteEnvironmentWithoutComposeFiles pins "keep" on purpose.
// This test asserts the "clear" reading, which is what the roadmap item wants,
// so it stays skipped until the wire signal for "cleared" versus "unchanged"
// is agreed with Drydock. Remove the Skip when that fix lands.
func TestRedeployWithoutEnvVarsDropsStaleEnvFile(t *testing.T) {
	t.Skip("PAR2-ENV-STALE: a redeploy without envVars keeps .env.drydock and --env-file; blocked on agreeing the cleared-vs-unchanged signal with Drydock")

	dir := t.TempDir()
	stack := filepath.Join(dir, "app")
	if err := os.Mkdir(stack, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stack, "compose.yaml"), []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The fake compose prints its argv, one argument per line.
	scriptPath := filepath.Join(dir, "fake-compose.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cm := &ComposeManager{stacksDir: dir, composeBin: scriptPath}
	envPath := filepath.Join(stack, ".env.drydock")

	run := func(req ComposeRequest) []string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		resp, err := cm.Execute(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if !resp.Success {
			t.Fatalf("Execute failed: %+v", resp)
		}
		return strings.Split(strings.TrimSpace(resp.Output), "\n")
	}

	first := run(ComposeRequest{Operation: "up", StackName: "app", EnvVars: map[string]string{"DB_PASSWORD": "hunter2"}})
	if !containsArg(first, "--env-file") {
		t.Fatalf("first deploy argv lacks --env-file: %v", first)
	}
	if _, err := os.Stat(envPath); err != nil {
		t.Fatalf("first deploy should write .env.drydock: %v", err)
	}

	second := run(ComposeRequest{Operation: "up", StackName: "app"})
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Errorf(".env.drydock still on disk after a redeploy with no envVars (stat err=%v)", err)
	}
	if containsArg(second, "--env-file") {
		t.Errorf("redeploy with no envVars still passes --env-file: %v", second)
	}
}

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}
