// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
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
