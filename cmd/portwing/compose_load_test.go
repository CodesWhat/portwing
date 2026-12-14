// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/docker"
)

func loadStacks(t *testing.T) string {
	t.Helper()
	stacks := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stacks, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stacks, "app", "compose.yaml"), []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return stacks
}

func loadRequest(t *testing.T, req docker.ComposeLoadRequest) *bytes.Reader {
	t.Helper()
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(b)
}

func decodeLoadResponse(t *testing.T, out *bytes.Buffer) docker.ComposeLoadResponse {
	t.Helper()
	var resp docker.ComposeLoadResponse
	dec := json.NewDecoder(out)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&resp); err != nil {
		t.Fatalf("stdout %q is not one response object: %v", out.String(), err)
	}
	if dec.More() {
		t.Errorf("stdout has more than one JSON object: %q", out.String())
	}
	return resp
}

func TestComposeLoadWritesAPlan(t *testing.T) {
	stacks := loadStacks(t)
	var stdout, stderr bytes.Buffer
	req := docker.ComposeLoadRequest{StacksDir: stacks, StackDir: "app", ProjectName: "app-0123456789"}

	code := runComposeLoad(nil, loadRequest(t, req), &stdout, &stderr, []string{"PATH=/usr/bin"})

	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("code %d stderr %q", code, stderr.String())
	}
	resp := decodeLoadResponse(t, &stdout)
	if resp.Plan == nil || resp.Refusal != "" || resp.Plan.ProjectName != "app-0123456789" ||
		resp.Plan.ProjectDir != filepath.Join(stacks, "app") ||
		len(resp.Plan.Files) != 1 || resp.Plan.Files[0] != filepath.Join(stacks, "app", "compose.yaml") {
		t.Errorf("response = %+v", resp)
	}
}

func TestComposeLoadUsesItsOwnEnvironment(t *testing.T) {
	stacks := loadStacks(t)
	other := filepath.Join(stacks, "app", "other.yaml")
	if err := os.WriteFile(other, []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	req := docker.ComposeLoadRequest{StacksDir: stacks, StackDir: "app", ProjectName: "p"}

	code := runComposeLoad(nil, loadRequest(t, req), &stdout, &stderr, []string{"COMPOSE_FILE=other.yaml"})

	resp := decodeLoadResponse(t, &stdout)
	if code != 0 || resp.Plan == nil || len(resp.Plan.Files) != 1 || resp.Plan.Files[0] != other {
		t.Errorf("code %d response %+v: COMPOSE_FILE from the environment wasn't used", code, resp)
	}
}

func TestComposeLoadRefusalExitsZero(t *testing.T) {
	stacks := loadStacks(t)
	if err := os.WriteFile(filepath.Join(stacks, "outside.yaml"), []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stacks, "app", "compose.yaml"), []byte("include:\n  - ../outside.yaml\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	req := docker.ComposeLoadRequest{StacksDir: stacks, StackDir: "app", ProjectName: "p"}

	code := runComposeLoad(nil, loadRequest(t, req), &stdout, &stderr, nil)

	resp := decodeLoadResponse(t, &stdout)
	if code != 0 || resp.Plan != nil || !strings.HasPrefix(resp.Refusal, "refusing compose input: ") {
		t.Errorf("code %d response %+v, want exit 0 with a refusal", code, resp)
	}
}

func TestComposeLoadBadRequestExitsOne(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runComposeLoad(nil, strings.NewReader("not json"), &stdout, &stderr, nil)
	if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "compose-load") {
		t.Errorf("code %d stdout %q stderr %q", code, stdout.String(), stderr.String())
	}
}

func TestComposeLoadRejectsArguments(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runComposeLoad([]string{"--x"}, strings.NewReader("{}"), &stdout, &stderr, nil); code != 2 {
		t.Errorf("code %d, want 2", code)
	}
}

func TestComposeLoadDispatchedFromRunButHiddenFromUsage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"portwing", "compose-load"}, strings.NewReader("not json"), &stdout, &stderr); code != 1 {
		t.Fatalf("code %d, want 1 from the compose-load handler", code)
	}
	if !strings.Contains(stderr.String(), "compose-load") {
		t.Errorf("stderr %q, want the compose-load error", stderr.String())
	}
	var help bytes.Buffer
	printUsage(&help)
	if strings.Contains(help.String(), "compose-load") {
		t.Errorf("usage text mentions compose-load:\n%s", help.String())
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, os.ErrClosed }

// A response that can't be written is a failed load: exit 1, not a silent
// success the caller would read as an empty plan.
func TestComposeLoadUnwritableOutputExitsOne(t *testing.T) {
	stacks := loadStacks(t)
	var stderr bytes.Buffer
	req := docker.ComposeLoadRequest{StacksDir: stacks, StackDir: "app", ProjectName: "app-0123456789"}
	code := runComposeLoad(nil, loadRequest(t, req), failingWriter{}, &stderr, []string{"PATH=/usr/bin"})
	if code != 1 || !strings.Contains(stderr.String(), "compose-load") {
		t.Errorf("code %d stderr %q", code, stderr.String())
	}
}
