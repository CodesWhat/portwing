// SPDX-License-Identifier: MIT

//go:build integration

package integration

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
)

// TestComposeRefusedStackRunsByLabel: a stack whose env_file points outside the
// stack directory is refused by the input guard, yet ps, logs, stop, start,
// restart and down still work on it by project label, while up stays refused
// and a sibling stack is untouched. The stack's compose file is replaced by one
// that doesn't parse partway through, which proves label mode never opens it.
func TestComposeRefusedStackRunsByLabel(t *testing.T) {
	h := newComposeHarness(t)
	stacks, _ := h.stacksDir(false)
	if err := os.WriteFile(filepath.Join(stacks, "shared.env"), []byte("SHARED=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	yaml := strings.ReplaceAll(composeStackYAML, "    command:", "    env_file: ../../shared.env\n    command:")
	relA, relB := "customer-a/"+h.prefix+"a", "customer-b/"+h.prefix+"b"
	dirA := h.writeStack(stacks, relA, yaml)
	dirB := h.writeStack(stacks, relB, yaml)

	// Deployed the way an earlier Portwing did, by plain Compose, which has no
	// objection to a shared env file.
	h.docker(dirA, "compose", "--project-directory", dirA, "up", "-d")
	h.docker(dirB, "compose", "--project-directory", dirB, "up", "-d")
	if got := h.containersFor(dirA); len(got) != 2 {
		t.Fatalf("stack a: want 2 containers, got %+v", got)
	}
	projectA := h.projectsIn(h.containersFor(dirA))

	cm := h.manager(stacks)
	refused := func(op string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		resp, err := cm.Execute(ctx, docker.ComposeRequest{Operation: op, StackName: relA, StackDir: relA})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Success || !strings.Contains(resp.Error, "refusing compose input") {
			t.Fatalf("%s should be refused, got %+v", op, resp)
		}
	}
	refused("up")
	refused("pull")

	if ps := h.run(cm, "ps", relA); !strings.Contains(ps, "web") || !strings.Contains(ps, "db") {
		t.Fatalf("ps by label did not show both services:\n%s", ps)
	}
	h.run(cm, "logs", relA)
	h.run(cm, "restart", relA)

	// From here the compose file doesn't parse at all.
	if err := os.WriteFile(filepath.Join(dirA, "compose.yaml"), []byte("{{{ not yaml: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.run(cm, "stop", relA)
	for _, c := range h.containersFor(dirA) {
		if c.State == "running" {
			t.Fatalf("stop left %s running", c.ID)
		}
	}
	h.run(cm, "start", relA)
	for _, c := range h.containersFor(dirA) {
		if c.State != "running" {
			t.Fatalf("start left %s %s", c.ID, c.State)
		}
	}
	refused("up")

	h.run(cm, "down", relA)
	if left := h.containersFor(dirA); len(left) != 0 {
		t.Fatalf("down left stack a containers: %+v", left)
	}
	for p := range projectA {
		if out := h.dockerQuiet("network", "ls", "--filter", "name="+p, "-q"); strings.TrimSpace(out) != "" {
			t.Fatalf("down left a network of project %q: %s", p, out)
		}
	}

	after := h.containersFor(dirB)
	if len(after) != 2 {
		t.Fatalf("the sibling stack lost containers: %+v", after)
	}
	for _, c := range after {
		if c.State != "running" {
			t.Fatalf("sibling container %s is %s, want running", c.ID, c.State)
		}
	}
}
