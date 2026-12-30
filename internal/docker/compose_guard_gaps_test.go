// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
)

// A panic while the project name is worked out is a refusal, not a crashed
// agent.
func TestGuardRefusesWhenTheLoaderPanics(t *testing.T) {
	cm, _, _ := guardFixture(t, "services: {}\n", nil)
	plan, err := cm.guardComposeInputs(t.Context(), guardReq(), cm.buildEnv(), func([]string) (string, error) {
		panic("compose-go blew up")
	})
	if plan != nil || err == nil || !strings.Contains(err.Error(), "could not be loaded") {
		t.Fatalf("plan = %v, err = %v, want a load refusal", plan, err)
	}
}

func TestGuardRefusesAnUnparseableEnvFile(t *testing.T) {
	cm, _, _ := guardFixture(t, "services: {}\n", map[string]string{".env": "A=\"never closed\n"})
	if _, err := runGuard(t, cm, guardReq(), ""); err == nil || !strings.Contains(err.Error(), "env file could not be read") {
		t.Fatalf("err = %v, want the env file refusal", err)
	}
}

func TestGuardInputEdges(t *testing.T) {
	runGuardCases(t, []guardCase{
		{
			name:    "COMPOSE_FILE skips empty entries",
			compose: "services:\n  a:\n    image: x\n",
			env:     map[string]string{"COMPOSE_FILE": ":compose.yaml::"},
		},
		{
			name:    "an include env_file of /dev/null reads nothing",
			compose: "include:\n  - path: inc.yaml\n    env_file: /dev/null\n",
			files:   map[string]string{"inc.yaml": "services: {}\n"},
		},
		{
			name:    "an include named by an absolute path inside the stack",
			compose: "include:\n  - %STACK%/inc.yaml\n",
			files:   map[string]string{"inc.yaml": "services: {}\n"},
		},
	})
}

func TestGuardRefusesAnOversizedIncludedFile(t *testing.T) {
	cm, stack, _ := guardFixture(t, "include:\n  - big.yaml\n", nil)
	f, err := os.Create(filepath.Join(stack, "big.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(guardMaxFileBytes + 1); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := runGuard(t, cm, guardReq(), ""); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("err = %v, want the size refusal", err)
	}
}

func TestDotDotAfterSymlinkEdges(t *testing.T) {
	if dotDotAfterSymlink("relative/../path", os.Lstat) {
		t.Error("a relative path was reported ambiguous")
	}
	// A ".." with nothing above it stays at the root, and a path that climbs
	// back to the root and descends again is followed from there.
	for _, p := range []string{"/../a", "/a/../b", "/a/b/../../c/../d"} {
		if dotDotAfterSymlink(p, os.Lstat) {
			t.Errorf("dotDotAfterSymlink(%q) = true for paths with no symlink", p)
		}
	}
}

// The kernel can't open anything through a prefix of guardMaxLstatPath bytes, so
// such a prefix isn't looked up before a "..". One byte shorter still is.
func TestDotDotAfterSymlinkStopsLookingAtThePathLimit(t *testing.T) {
	// Every lookup that happens makes the path ambiguous.
	lstat := func(string) (os.FileInfo, error) { return nil, errOutsideComposeStack }
	sep := string(filepath.Separator)
	for length, want := range map[int]bool{guardMaxLstatPath - 1: true, guardMaxLstatPath: false} {
		prefix := sep + strings.Repeat("x", length-len(sep))
		if got := dotDotAfterSymlink(prefix+sep+".."+sep+"f", lstat); got != want {
			t.Errorf("a %d-byte prefix before \"..\": ambiguous = %v, want %v", length, got, want)
		}
	}
}

func TestCheckBuildDirectEdges(t *testing.T) {
	_, stack, _ := guardFixture(t, "services: {}\n", nil)
	root, err := os.OpenRoot(stack)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	g := &composeGuard{projectDir: stack, root: evalSymlinksOrSelf(stack), real: stack, stack: root}

	// No context means the project directory, which is inside.
	if err := g.checkBuild("service", "web", &types.BuildConfig{}); err != nil {
		t.Errorf("an empty context: %v", err)
	}
	// A plain relative context the loader should have made absolute has no
	// known meaning.
	if err := g.checkBuild("service", "web", &types.BuildConfig{Context: "relative"}); err == nil || !strings.Contains(err.Error(), "build.context") {
		t.Errorf("an unresolved context: err = %v", err)
	}
	if err := g.checkBuild("service", "web", &types.BuildConfig{Context: stack, AdditionalContexts: types.Mapping{"empty": "", "rel": "relative"}}); err == nil || !strings.Contains(err.Error(), "build.additional_contexts") {
		t.Errorf("an unresolved additional context: err = %v", err)
	}
	if err := g.checkBuild("service", "web", &types.BuildConfig{Context: stack, AdditionalContexts: types.Mapping{"empty": ""}}); err != nil {
		t.Errorf("an empty additional context: %v", err)
	}
}

func TestIsWindowsDrivePath(t *testing.T) {
	for p, want := range map[string]bool{
		"C:/dir":  true,
		`d:\dir`:  true,
		"1:/dir":  false,
		"C:dir":   false,
		"C:":      false,
		"cc:/dir": false,
	} {
		colon := strings.Index(p, ":")
		if got := isWindowsDrivePath(p, colon); got != want {
			t.Errorf("isWindowsDrivePath(%q, %d) = %v, want %v", p, colon, got, want)
		}
	}
}

func TestLocalCacheEntryOfNothing(t *testing.T) {
	if localCacheEntry("", "src") {
		t.Error("an empty cache entry is local")
	}
	if !localCacheEntry("type=local,src=/x", "src") {
		t.Error("a local cache import wasn't recognised")
	}
}

func TestRootedGuardRejectsDanglingLink(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "absent"), link); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	g := &composeGuard{projectDir: dir, root: dir, stack: root}
	if g.within(link) {
		t.Fatal("dangling link was accepted")
	}
}
