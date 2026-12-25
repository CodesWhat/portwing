// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/sandbox"
)

// A compose file the loader can't parse for the project name is a refusal the
// loader reports, not a crash.
func TestRunComposeLoadRefusesAnUnparseableComposeFile(t *testing.T) {
	stacks := t.TempDir()
	mkfile(t, filepath.Join(stacks, "app", "compose.yaml"), []byte("services: [unclosed\n"), 0o600)
	resp, err := RunComposeLoad(t.Context(), loadRequestJSON(t, ComposeLoadRequest{StacksDir: stacks, StackDir: "app", ProjectName: "app-0123456789"}), []string{"PATH=/usr/bin"})
	if err != nil || resp.Plan != nil || resp.Refusal == "" {
		t.Fatalf("resp = %+v, %v, want a refusal", resp, err)
	}
}

// A stack deployed by an earlier Portwing version keeps its project name, and
// the adoption is logged once.
func TestGuardConfinedAdoptsALegacyDeployment(t *testing.T) {
	r := newLoadRig(t)
	abs, err := filepath.Abs(r.stack)
	if err != nil {
		t.Fatal(err)
	}
	r.cm.lister = fakeLister{containers: []ContainerJSON{{Labels: map[string]string{
		composeProjectLabel:    "app",
		composeWorkingDirLabel: abs,
	}}}}
	r.loader(t, r.planJSON("app", []string{r.composeFile()}, nil))
	for range 2 {
		plan, err := r.guard(t, t.Context())
		if err != nil || plan == nil || plan.projectName != "app" {
			t.Fatalf("plan = %+v, err = %v, want the legacy name", plan, err)
		}
	}
	if _, ok := r.cm.adoptionLogged.Load(abs); !ok {
		t.Error("the adoption wasn't recorded")
	}
}

// The loader is granted the descriptor the operation pinned, so a descriptor
// for another directory than the request names is refused before it starts.
func TestGuardConfinedRefusesAPinForAnotherDirectory(t *testing.T) {
	r := newLoadRig(t)
	mkStack(t, filepath.Join(r.stacks, "other"))
	r.loader(t, r.planJSON("", []string{r.composeFile()}, nil))
	pinned := r.pin(t, "other")
	_, err := r.cm.guardPlan(t.Context(), ComposeRequest{StackName: "app", Operation: "up"}, r.cm.buildEnv(), pinned, nil)
	if err == nil || !strings.Contains(err.Error(), "changed while the operation was waiting") {
		t.Fatalf("err = %v, want the changed-directory refusal", err)
	}
}

// A loader policy that can't be built (an executable whose loader files can't
// be worked out) fails the load closed.
func TestGuardConfinedRefusesWhenTheLoaderPolicyCannotBeBuilt(t *testing.T) {
	r := newLoadRig(t)
	r.loader(t, r.planJSON("", []string{r.composeFile()}, nil))
	old := elfInspect
	elfInspect = func(string) (elfLoaderInfo, error) { return elfLoaderInfo{}, errors.New("unreadable executable") }
	t.Cleanup(func() { elfInspect = old })
	plan, err := r.guard(t, t.Context())
	if plan != nil {
		t.Fatalf("plan = %+v, want none", plan)
	}
	wantInputRefusal(t, err, refusalPrefix+composeLoadFailed)
}

func TestGuardConfinedRefusesAnUnresolvableStacksDir(t *testing.T) {
	r := newLoadRig(t)
	pin := r.pin(t, "app")
	gone := t.TempDir()
	t.Chdir(gone)
	if err := os.Remove(gone); err != nil {
		t.Skipf("cannot remove current directory: %v", err)
	}
	if _, err := os.Getwd(); err == nil {
		t.Skip("removed working directory still resolves")
	}
	r.cm.stacksDir = "relative-stacks"
	plan, err := r.cm.guardConfined(t.Context(), ComposeRequest{StackName: "app", Operation: "up"}, nil, pin, nil)
	if plan != nil {
		t.Fatalf("plan = %+v, want none", plan)
	}
	wantInputRefusal(t, err, refusalPrefix+"the stack directory is not valid")
}

func TestValidateLoadPlanRefusesAnUnavailableRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	p := &ComposeLoadPlan{ProjectDir: root, Files: []string{filepath.Join(root, "compose.yaml")}}
	plan, err := validateLoadPlan(p, root, root, "", false, nil)
	if plan != nil {
		t.Fatalf("plan = %+v, want none", plan)
	}
	wantInputRefusal(t, err, refusalPrefix+composeLoadFailed)
}

func TestLoadSandboxPolicyIncludesTheResolvedExecutable(t *testing.T) {
	r := newLoadRig(t)
	resolved, err := filepath.EvalSymlinks(r.self)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), filepath.Base(r.self))
	if err := os.Symlink(resolved, link); err != nil {
		t.Fatal(err)
	}
	r.cm.sandbox.self = link
	pol, err := r.cm.loadSandboxPolicy(composeSandboxStackFD)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, resolved} {
		if !slices.Contains(pol.ReadExec, path) {
			t.Errorf("read and execute grants %v lack %q", pol.ReadExec, path)
		}
	}
}

func TestRunComposeLoadSetupFailures(t *testing.T) {
	fault := errors.New("test loader setup failure")
	for _, tc := range []struct {
		name string
		fail func(t *testing.T)
		want string
	}{
		{"policy encoding", func(t *testing.T) {
			old := marshalSandboxPolicy
			marshalSandboxPolicy = func(sandbox.Policy) ([]byte, error) { return nil, fault }
			t.Cleanup(func() { marshalSandboxPolicy = old })
		}, "encoding the compose loader policy"},
		{"request encoding", func(t *testing.T) {
			old := marshalComposeLoadRequest
			marshalComposeLoadRequest = func(ComposeLoadRequest) ([]byte, error) { return nil, fault }
			t.Cleanup(func() { marshalComposeLoadRequest = old })
		}, "encoding the compose loader request"},
		{"pipe creation", func(t *testing.T) {
			old := openComposeSandboxPipe
			openComposeSandboxPipe = func() (*os.File, *os.File, error) { return nil, nil, fault }
			t.Cleanup(func() { openComposeSandboxPipe = old })
		}, "opening the compose loader policy pipe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLoadRig(t)
			r.loader(t, "true")
			pin := r.pin(t, "app")
			req := ComposeLoadRequest{StacksDir: r.stacks, StackDir: "app"}
			tc.fail(t)
			out, err := r.cm.runComposeLoad(t.Context(), req, pin, r.cm.buildEnv())
			if out != nil || !errors.Is(err, fault) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("output = %q, err = %v, want wrapped %s error", out, err, tc.want)
			}
			if _, ok := r.read(t, "load-args"); ok {
				t.Error("the loader started after setup failed")
			}
		})
	}
}
