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

// stackHarness builds a stack with a fake compose that prints its argv, one
// argument per line, and returns a runner plus the .env.drydock path.
func stackHarness(t *testing.T) (run func(ComposeRequest) (*ComposeResponse, []string), envPath string) {
	t.Helper()
	dir := t.TempDir()
	stack := filepath.Join(dir, "app")
	if err := os.Mkdir(stack, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stack, "compose.yaml"), []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(dir, "fake-compose.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cm := &ComposeManager{stacksDir: dir, composeBin: scriptPath}
	run = func(req ComposeRequest) (*ComposeResponse, []string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		resp, err := cm.Execute(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		return resp, strings.Split(strings.TrimSpace(resp.Output), "\n")
	}
	return run, filepath.Join(stack, ".env.drydock")
}

// TestRedeployWithClearEnvFileDropsStaleEnvFile covers PAR2-ENV-STALE: omitted
// envVars keep the previous file, clearEnvFile removes it and skips --env-file.
func TestRedeployWithClearEnvFileDropsStaleEnvFile(t *testing.T) {
	run, envPath := stackHarness(t)

	resp, first := run(ComposeRequest{Operation: "up", StackName: "app", EnvVars: map[string]string{"DB_PASSWORD": "hunter2"}})
	if !resp.Success {
		t.Fatalf("Execute failed: %+v", resp)
	}
	if !containsArg(first, "--env-file") {
		t.Fatalf("first deploy argv lacks --env-file: %v", first)
	}
	if _, err := os.Stat(envPath); err != nil {
		t.Fatalf("first deploy should write .env.drydock: %v", err)
	}

	resp, second := run(ComposeRequest{Operation: "up", StackName: "app", ClearEnvFile: true})
	if !resp.Success {
		t.Fatalf("Execute failed: %+v", resp)
	}
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Errorf(".env.drydock still on disk after clearEnvFile (stat err=%v)", err)
	}
	if containsArg(second, "--env-file") {
		t.Errorf("clearEnvFile run still passes --env-file: %v", second)
	}
}

func TestRedeployWithoutClearEnvFileKeepsEnvFile(t *testing.T) {
	run, envPath := stackHarness(t)

	run(ComposeRequest{Operation: "up", StackName: "app", EnvVars: map[string]string{"DB_PASSWORD": "hunter2"}})
	resp, second := run(ComposeRequest{Operation: "up", StackName: "app"})
	if !resp.Success {
		t.Fatalf("Execute failed: %+v", resp)
	}
	if _, err := os.Stat(envPath); err != nil {
		t.Errorf(".env.drydock should be kept when clearEnvFile is omitted: %v", err)
	}
	if !containsArg(second, "--env-file") {
		t.Errorf("redeploy without clearEnvFile should still pass --env-file: %v", second)
	}
}

func TestClearEnvFileWithoutExistingFileSucceeds(t *testing.T) {
	run, envPath := stackHarness(t)

	resp, argv := run(ComposeRequest{Operation: "up", StackName: "app", ClearEnvFile: true})
	if !resp.Success {
		t.Fatalf("clearEnvFile with no file should succeed: %+v", resp)
	}
	if containsArg(argv, "--env-file") {
		t.Errorf("unexpected --env-file: %v", argv)
	}
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Errorf("env file should not exist (stat err=%v)", err)
	}
}

func TestClearEnvFileWithEnvVarsRejected(t *testing.T) {
	run, envPath := stackHarness(t)

	resp, _ := run(ComposeRequest{Operation: "up", StackName: "app", ClearEnvFile: true, EnvVars: map[string]string{"A": "b"}})
	if resp.Success || !strings.Contains(resp.Error, "mutually exclusive") {
		t.Fatalf("expected mutual-exclusion rejection, got %+v", resp)
	}
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Errorf("rejected request must not write the env file (stat err=%v)", err)
	}
}

func TestClearEnvFileWithEnvDrydockFileRejected(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		wantErr bool
	}{
		{"plain", map[string]string{".env.drydock": "A=b"}, true},
		{"dot slash", map[string]string{"./.env.drydock": "A=b"}, true},
		{"dotdot", map[string]string{"sub/../.env.drydock": "A=b"}, true},
		{"unrelated file", map[string]string{"compose.yaml": "services: {}"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run, envPath := stackHarness(t)
			resp, _ := run(ComposeRequest{Operation: "up", StackName: "app", ClearEnvFile: true, Files: tt.files})
			if tt.wantErr {
				if resp.Success || !strings.Contains(resp.Error, "clearEnvFile conflicts with files") {
					t.Fatalf("expected conflict rejection, got %+v", resp)
				}
			} else if !resp.Success {
				t.Fatalf("unrelated file should stay valid: %+v", resp)
			}
			if _, err := os.Stat(envPath); !os.IsNotExist(err) {
				t.Errorf("env file should not exist (stat err=%v)", err)
			}
		})
	}
}

func TestRemoveEnvFileErrorPaths(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T) (stacksDir string)
		req     ComposeRequest
		wantErr string // empty means nil error
	}{
		{
			name:    "stack dir escaping the stacks root is rejected",
			setup:   func(t *testing.T) string { return t.TempDir() },
			req:     ComposeRequest{StackName: "app", StackDir: "../x"},
			wantErr: "escapes stacks directory",
		},
		{
			name:  "missing stacks directory is not an error",
			setup: func(t *testing.T) string { return filepath.Join(t.TempDir(), "does-not-exist") },
			req:   ComposeRequest{StackName: "app"},
		},
		{
			name: "stacks directory that is a regular file fails to open",
			setup: func(t *testing.T) string {
				f := filepath.Join(t.TempDir(), "stacks-file")
				if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				return f
			},
			req:     ComposeRequest{StackName: "app"},
			wantErr: "opening stacks directory",
		},
		{
			name: "non-empty .env.drydock directory is refused",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				env := filepath.Join(dir, "app", ".env.drydock")
				if err := os.MkdirAll(env, 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(env, "child"), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				return dir
			},
			req:     ComposeRequest{StackName: "app"},
			wantErr: "is a directory",
		},
		{
			name: "empty .env.drydock directory is refused, not deleted",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				if err := os.MkdirAll(filepath.Join(dir, "app", ".env.drydock"), 0o750); err != nil {
					t.Fatal(err)
				}
				return dir
			},
			req:     ComposeRequest{StackName: "app"},
			wantErr: "is a directory",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cm := &ComposeManager{stacksDir: tt.setup(t)}
			err := cm.removeEnvFile(tt.req)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected nil, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

// A clearEnvFile failure must surface as a failed response before compose runs.
func TestClearEnvFileRemoveFailureReturnsErrorResponse(t *testing.T) {
	run, envPath := stackHarness(t)
	if err := os.Mkdir(envPath, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(envPath, "child"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	resp, _ := run(ComposeRequest{Operation: "up", StackName: "app", ClearEnvFile: true})
	if resp.Success || !strings.Contains(resp.Error, "clearing env file:") {
		t.Fatalf("expected clearing env file failure, got %+v", resp)
	}
	if resp.Output != "" {
		t.Errorf("compose must not run after a failed clear, output=%q", resp.Output)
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
