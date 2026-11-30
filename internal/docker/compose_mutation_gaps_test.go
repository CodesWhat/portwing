// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A request with no files and no env vars has nothing to stage, so Execute must
// not enter writeStackFiles. That function creates the stacks directory, so a
// stacks directory that never existed is the observable difference.
func TestExecuteWithoutFilesOrEnvVarsStagesNothing(t *testing.T) {
	t.Parallel()

	for name, req := range map[string]ComposeRequest{
		"nil files, no env vars":   {StackName: "app", Operation: "ps"},
		"empty env vars, no files": {StackName: "app", Operation: "ps", EnvVars: map[string]string{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stacksDir := filepath.Join(t.TempDir(), "stacks")
			bin := filepath.Join(t.TempDir(), "compose-noop.sh")
			if err := os.WriteFile(bin, []byte("#!/usr/bin/env sh\nexit 0\n"), 0o755); err != nil { //nolint:gosec // test script must be executable
				t.Fatal(err)
			}
			cm := &ComposeManager{stacksDir: stacksDir, composeBin: bin}

			if _, err := cm.Execute(t.Context(), req); err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if _, err := os.Stat(stacksDir); !os.IsNotExist(err) {
				t.Fatalf("stacks dir was created for a request with nothing to write: stat err = %v", err)
			}
		})
	}
}

// The reserved .env.drydock name is only claimed when envVars will write it. A
// request that supplies that file itself, with no envVars, is an ordinary file
// and must pass validation, alone or as a directory prefix.
func TestValidateRequestEnvDrydockNameFreeWithoutEnvVars(t *testing.T) {
	t.Parallel()

	cm := &ComposeManager{stacksDir: t.TempDir()}

	for name, files := range map[string]map[string]string{
		"file named .env.drydock":      {".env.drydock": "A=1\n"},
		"directory named .env.drydock": {".env.drydock/x": "A=1\n"},
	} {
		if _, err := cm.validateRequest(ComposeRequest{StackName: "app", Files: files}); err != nil {
			t.Errorf("%s: validateRequest rejected a request with no envVars: %v", name, err)
		}
	}

	// With envVars the same names collide, which the existing conflict test
	// pins; assert it here too so this test reads as a pair.
	for name, files := range map[string]map[string]string{
		"file named .env.drydock":      {".env.drydock": "A=1\n"},
		"directory named .env.drydock": {".env.drydock/x": "A=1\n"},
	} {
		req := ComposeRequest{StackName: "app", Files: files, EnvVars: map[string]string{"A": "b"}}
		if _, err := cm.validateRequest(req); err == nil {
			t.Errorf("%s: validateRequest accepted a collision with the envVars file", name)
		}
	}
}

func TestHasLegacyDeployment(t *testing.T) {
	t.Parallel()

	label := func(project, dir string) ContainerJSON {
		labels := map[string]string{composeProjectLabel: project}
		if dir != "" {
			labels[composeWorkingDirLabel] = dir
		}
		return ContainerJSON{Labels: labels}
	}

	root := t.TempDir()
	real := filepath.Join(root, "real")
	if err := os.MkdirAll(real, 0o750); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	tests := []struct {
		name       string
		containers []ContainerJSON
		projectDir string
		want       bool
	}{
		{
			name:       "skips a non-matching project and an unlabeled dir to reach the match",
			containers: []ContainerJSON{label("other", real), label("v2", ""), label("v2", real)},
			projectDir: real,
			want:       true,
		},
		{
			name:       "working dir that is a symlink to the project dir matches",
			containers: []ContainerJSON{label("v2", link)},
			projectDir: real,
			want:       true,
		},
		{
			name:       "project dir that is a symlink to the working dir matches",
			containers: []ContainerJSON{label("v2", real)},
			projectDir: link,
			want:       true,
		},
		{
			name:       "two different directories that do not exist never match",
			containers: []ContainerJSON{label("v2", filepath.Join(root, "gone-a"))},
			projectDir: filepath.Join(root, "gone-b"),
			want:       false,
		},
		{
			name:       "the same missing directory still matches",
			containers: []ContainerJSON{label("v2", filepath.Join(root, "gone-a"))},
			projectDir: filepath.Join(root, "gone-a"),
			want:       true,
		},
		{
			name:       "an existing and a missing directory do not match",
			containers: []ContainerJSON{label("v2", filepath.Join(root, "gone-a"))},
			projectDir: real,
			want:       false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cm := &ComposeManager{lister: fakeLister{containers: tt.containers}}
			got, err := cm.hasLegacyDeployment(t.Context(), tt.projectDir, "v2")
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("hasLegacyDeployment = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestEvalSymlinksOrSelf(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	real := filepath.Join(root, "real")
	if err := os.MkdirAll(real, 0o750); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	wantReal, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}

	if got := evalSymlinksOrSelf(link); got != wantReal {
		t.Fatalf("evalSymlinksOrSelf(link) = %q, want %q", got, wantReal)
	}
	missing := filepath.Join(root, "missing")
	if got := evalSymlinksOrSelf(missing); got != missing {
		t.Fatalf("evalSymlinksOrSelf(missing) = %q, want the input back", got)
	}
}

// lateDeadlineContext reports an already-expired deadline on its first
// Deadline call, which is the one StartExec reads, and a distant one on every
// later call, which is what net.Dialer reads. The dial therefore succeeds and
// the write that follows runs against an expired connection deadline. Err
// reports a sentinel so the test can tell the context branch from the
// network-error branch.
type lateDeadlineContext struct {
	context.Context
	calls atomic.Int32
	err   error
}

func (c *lateDeadlineContext) Deadline() (time.Time, bool) {
	if c.calls.Add(1) == 1 {
		return time.Now().Add(-time.Second), true
	}
	return time.Now().Add(time.Hour), true
}
func (c *lateDeadlineContext) Err() error { return c.err }

// A write that fails because the caller's context is done reports the context
// error, not the raw network error, and does not go on to read a response.
func TestStartExec_WriteFailureReportsContextError(t *testing.T) {
	t.Parallel()

	dir := shortTempDir(t)
	sockPath := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		time.Sleep(200 * time.Millisecond)
	}()

	sentinel := errors.New("caller gave up")
	ctx := &lateDeadlineContext{Context: t.Context(), err: sentinel}
	c := &Client{socketPath: sockPath, apiVersion: "v1.44"}

	conn, err := c.StartExec(ctx, "exec-123", false)
	if conn != nil {
		_ = conn.Close()
		t.Fatal("StartExec returned a connection after a failed write")
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want it to wrap the context error", err)
	}
	if !strings.Contains(err.Error(), "writing exec start request") {
		t.Fatalf("error = %q, want the write step named", err)
	}
}
