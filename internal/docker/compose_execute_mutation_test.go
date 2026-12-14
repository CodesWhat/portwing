// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A request with no files, no env vars and no env-file clear takes no part in
// the stack update: an env file that would stop an update is left to the guard,
// whose refusal is not reported as a failed write.
func TestExecuteWithNothingToWriteSkipsTheStackUpdate(t *testing.T) {
	f := newDockerTrustFixture(t)
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	mkStack(t, elsewhere)
	if err := os.Symlink(elsewhere, filepath.Join(f.stacks, "app")); err != nil {
		t.Fatal(err)
	}
	cm := f.manager(t)
	for name, req := range map[string]ComposeRequest{
		"no fields":   {StackName: "app", Operation: "up"},
		"empty files": {StackName: "app", Operation: "up", Files: map[string]string{}},
		"empty env":   {StackName: "app", Operation: "up", EnvVars: map[string]string{}},
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := cm.Execute(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%s: %+v", name, resp)
			if strings.Contains(resp.Error, "writing stack files") || strings.Contains(resp.Error, "clearing env file") {
				t.Fatalf("error = %q, want the stack update skipped", resp.Error)
			}
		})
	}
}

// A standalone docker-compose run re-resolves the docker CLI only when the
// request carries registry credentials, because only the login needs it.
func TestExecuteRefreshesDockerForRegistryAuthWithStandaloneCompose(t *testing.T) {
	f := newDockerTrustFixture(t)
	appStack(t, f)
	script := "#!/bin/sh\necho 'Docker Compose version v5.8.1'\n"
	mkfile(t, filepath.Join(f.bin, "docker-compose"), []byte(script), 0o755)
	cm := &ComposeManager{stacksDir: f.stacks, composeBin: "docker-compose"}
	cm.initTrust()
	cm.pinDocker()
	if err := os.Remove(filepath.Join(f.bin, "docker")); err != nil {
		t.Fatal(err)
	}
	withAuth, err := cm.Execute(t.Context(), ComposeRequest{
		StackName: "app", Operation: "up",
		RegistryAuth: &RegistryAuth{Server: "reg.example.com", Username: "alice", Password: "pw"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if withAuth.Success || !strings.Contains(withAuth.Error, "Compose is refused") {
		t.Fatalf("with registry auth: %+v, want the missing docker CLI refused", withAuth)
	}
	without, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(without.Error, "Compose is refused") {
		t.Fatalf("without registry auth: %+v, want docker left alone", without)
	}
}
