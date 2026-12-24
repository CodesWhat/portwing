// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A request with no files, no env vars and no env-file clear takes no part in
// the stack update. The version probe runs after the stack is locked and before
// that decision, so it swaps the stack for a link out of the stacks directory.
// An update would fail on the link and report a failed env file clear.
func TestExecuteWithNothingToWriteSkipsTheStackUpdate(t *testing.T) {
	for name, req := range map[string]ComposeRequest{
		"no fields":   {StackName: "app", Operation: "up"},
		"empty files": {StackName: "app", Operation: "up", Files: map[string]string{}},
		"empty env":   {StackName: "app", Operation: "up", EnvVars: map[string]string{}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDockerTrustFixture(t)
			appStack(t, f)
			app := filepath.Join(f.stacks, "app")
			elsewhere := filepath.Join(t.TempDir(), "elsewhere")
			mkStack(t, elsewhere)
			// A standalone docker-compose whose version hasn't been read yet, so
			// the operation probes it.
			mkfile(t, filepath.Join(f.bin, "docker-compose"), []byte("#!/bin/sh\n"+
				"if [ \"$1\" = version ]; then\n"+
				"  [ -L '"+app+"' ] || { /bin/mv '"+app+"' '"+app+".parked' && /bin/ln -s '"+elsewhere+"' '"+app+"'; }\n"+
				"  echo 'Docker Compose version v5.8.1'\n"+
				"fi\n"), 0o755)
			cm := &ComposeManager{stacksDir: f.stacks, composeBin: "docker-compose", versionIDSet: true}
			cm.initTrust()
			cm.pinDocker()

			resp, err := cm.Execute(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if info, err := os.Lstat(app); err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("the stack wasn't swapped during the operation: %v, %v", info, err)
			}
			t.Logf("%+v", resp)
			if resp.Success || strings.Contains(resp.Error, "writing stack files") || strings.Contains(resp.Error, "clearing env file") {
				t.Fatalf("response = %+v, want a refusal that isn't from the stack update", resp)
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
