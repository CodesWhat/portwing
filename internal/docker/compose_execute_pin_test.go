// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExecuteRefusesMissingDockerAfterPin(t *testing.T) {
	f := newDockerTrustFixture(t)
	appStack(t, f)
	cm := f.manager(t)
	t.Setenv("PATH", t.TempDir())
	resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up"})
	if err != nil || resp.Success || !strings.Contains(resp.Error, "can't be found") {
		t.Fatalf("Execute = %+v, %v, want missing Docker refusal", resp, err)
	}
	if calls := f.calls(t); calls != "" {
		t.Fatalf("unexpected docker calls: %s", calls)
	}
}

func TestExecuteRechecksStackAliasAfterVersionProbe(t *testing.T) {
	f := newDockerTrustFixture(t)
	appStack(t, f)
	mkStack(t, filepath.Join(f.stacks, "other"))
	alias := filepath.Join(f.stacks, "alias")
	if err := os.Symlink("app", alias); err != nil {
		t.Fatal(err)
	}
	cm := f.manager(t)
	cm.composeBin = filepath.Join(f.bin, "docker")
	cm.versionIDSet = true
	orig := composeVersionProbe
	t.Cleanup(func() { composeVersionProbe = orig })
	composeVersionProbe = func(context.Context, string, []string, ...string) (string, error) {
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("other", alias); err != nil {
			t.Fatal(err)
		}
		return "Docker Compose version v5.8.1", nil
	}
	resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "alias", Operation: "up"})
	if err != nil || resp.Success || !strings.Contains(resp.Error, "stack directory changed") {
		t.Fatalf("Execute = %+v, %v, want changed directory refusal", resp, err)
	}
	if calls := f.calls(t); calls != "" {
		t.Fatalf("unexpected calls: %s", calls)
	}
}

func TestExecuteLosesRelativeStacksRootDuringVersionProbe(t *testing.T) {
	f := newDockerTrustFixture(t)
	appStack(t, f)
	t.Chdir(filepath.Dir(f.stacks))
	cm := f.manager(t)
	cm.stacksDir = filepath.Base(f.stacks)
	cm.composeBin = filepath.Join(f.bin, "docker")
	cm.versionIDSet = true
	orig := composeVersionProbe
	t.Cleanup(func() { composeVersionProbe = orig })
	composeVersionProbe = func(context.Context, string, []string, ...string) (string, error) {
		vanishedCwd(t)
		return "Docker Compose version v5.8.1", nil
	}
	resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up"})
	if err != nil || resp.Success || !strings.Contains(resp.Error, "stack directory is not valid") {
		t.Fatalf("Execute = %+v, %v, want invalid stack directory refusal", resp, err)
	}
}
