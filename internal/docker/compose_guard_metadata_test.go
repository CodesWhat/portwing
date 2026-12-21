// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
)

func TestGuardRootMetadata(t *testing.T) {
	cm, stack, _ := guardFixture(t, "services: {}\n", map[string]string{"sub/entry": "inside"})
	base := cm.stacksDir
	stacks, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stacks.Close() })
	root, err := stacks.OpenRoot("app")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	g := composeGuard{projectDir: stack, root: stack, stack: root, stacksDir: base, physicalStacks: base, stacks: stacks}
	t.Run("metadata is confined to the opened stack", func(t *testing.T) {
		if info, err := g.lstat(stack); err != nil || !info.IsDir() {
			t.Fatalf("stack metadata = %v, %v", info, err)
		}
		outside := filepath.Join(base, "missing")
		if _, err := g.stat(outside); !errors.Is(err, errOutsideComposeStack) {
			t.Fatalf("stat outside stack = %v", err)
		}
		if _, err := g.lstat(outside); !errors.Is(err, errOutsideComposeStack) {
			t.Fatalf("lstat outside stack = %v", err)
		}
		if _, err := g.lstat(filepath.Join(stack, "missing", "child")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("lstat through a missing directory = %v", err)
		}
	})
	t.Run("oversized and escaping paths are refused", func(t *testing.T) {
		sep := string(filepath.Separator)
		for _, path := range []string{
			strings.Repeat("x", guardMaxLstatPath),
			".." + sep + "other",
			"missing" + sep + ".." + sep + ".." + sep + "other",
		} {
			links := 0
			if resolved, err := g.resolve(".", path, true, &links); !errors.Is(err, errOutsideComposeStack) {
				t.Fatalf("resolved %d-byte path as %q, %v", len(path), resolved, err)
			}
		}
	})
	t.Run("symlinks resolve relative to their directory or to the stack", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks")
		}
		alias := filepath.Join(base, "alias")
		sep := string(filepath.Separator)
		for path, target := range map[string]string{
			alias:                         stack,
			filepath.Join(stack, "root"):  stack,
			filepath.Join(stack, "entry"): "sub" + sep + ".." + sep + "sub" + sep + "entry",
		} {
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		}
		for _, file := range []string{filepath.Join(stack, "root", "sub", "entry"), filepath.Join(stack, "entry")} {
			if info, err := g.stat(file); err != nil || !info.Mode().IsRegular() {
				t.Fatalf("stat %s = %v, %v", file, info, err)
			}
		}
		other := g
		other.projectDir = alias
		if info, err := other.lstat(alias); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("alias metadata = %v, %v", info, err)
		}
	})
	t.Run("oversized include is refused", func(t *testing.T) {
		const file = "large.yaml"
		path := filepath.Join(stack, file)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, guardMaxFileBytes+1); err != nil {
			t.Fatal(err)
		}
		other := g
		other.refs = []guardRef{{kind: refIncludePath, value: file}}
		if err := other.checkOpenedFiles(); err == nil || !strings.Contains(err.Error(), "larger than the size limit") {
			t.Fatalf("oversized include = %v", err)
		}
	})
	t.Run("absolute include inputs are checked immediately", func(t *testing.T) {
		other := g
		for _, ref := range []guardRef{{refIncludeEnv, ""}, {refIncludeEnv, "/dev/null"}, {refIncludePath, filepath.Join(stack, "compose.yaml")}} {
			if err := other.observe(ref.kind, ref.value); err != nil {
				t.Fatalf("observe %q = %v", ref.value, err)
			}
		}
		if len(other.refs) != 0 {
			t.Fatalf("immediately checked refs were recorded: %v", other.refs)
		}
	})
}

func TestGuardHandlesLoadPreparationFailures(t *testing.T) {
	t.Run("a regular file cannot be used for a stack directory", func(t *testing.T) {
		cm, stack, _ := guardFixture(t, "services: {}\n", nil)
		if err := os.WriteFile(filepath.Join(filepath.Dir(stack), "single-file"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		req := guardReq()
		req.StackDir = "single-file"
		if plan, err := runGuard(t, cm, req, ""); plan != nil || err == nil || !strings.Contains(err.Error(), "stack directory does not exist") {
			t.Fatalf("regular-file stack = %v, %v", plan, err)
		}
	})
	t.Run("malformed environment prevents loading", func(t *testing.T) {
		cm, _, _ := guardFixture(t, "services: {}\n", map[string]string{".env": "VALUE=\"unfinished\n"})
		if plan, err := runGuard(t, cm, guardReq(), ""); plan != nil || err == nil || !strings.Contains(err.Error(), "env file could not be read") {
			t.Fatalf("malformed dotenv = %v, %v", plan, err)
		}
	})
	t.Run("invalid resolved project name prevents loading", func(t *testing.T) {
		cm, _, _ := guardFixture(t, "services: {}\n", nil)
		if plan, err := runGuard(t, cm, guardReq(), "INVALID name"); plan != nil || err == nil || !strings.Contains(err.Error(), "could not be loaded") {
			t.Fatalf("invalid name = %v, %v", plan, err)
		}
	})
	t.Run("load preparation panic returns a generic refusal", func(t *testing.T) {
		cm, _, _ := guardFixture(t, "services: {}\n", nil)
		plan, err := cm.guardComposeInputs(t.Context(), guardReq(), cm.buildEnv(), func([]string) (string, error) {
			panic("private parser state")
		})
		if plan != nil || err == nil || err.Error() != "refusing compose input: the compose project could not be loaded" {
			t.Fatalf("panic = %v, %v", plan, err)
		}
	})
	t.Run("empty entries in a configured file list are ignored", func(t *testing.T) {
		cm, _, _ := guardFixture(t, "services: {}\n", nil)
		t.Setenv("COMPOSE_FILE", ";compose.yaml;;")
		t.Setenv("COMPOSE_PATH_SEPARATOR", ";")
		if plan, err := runGuard(t, cm, guardReq(), ""); err != nil || len(plan.files) != 1 || filepath.Base(plan.files[0]) != "compose.yaml" {
			t.Fatalf("empty file list entries = %v, %v", plan, err)
		}
	})
}

func TestGuardIncompleteBuildModelFailsClosed(t *testing.T) {
	cases := []struct {
		name   string
		config types.BuildConfig
		want   string
	}{
		{name: "empty context defaults to project root", config: types.BuildConfig{Dockerfile: "Dockerfile", AdditionalContexts: types.Mapping{"optional": ""}}},
		{name: "unresolved context", config: types.BuildConfig{Context: "relative"}, want: "build.context"},
		{name: "unresolved additional context", config: types.BuildConfig{AdditionalContexts: types.Mapping{"other": "relative"}}, want: "build.additional_contexts"},
		{name: "remote context with local Dockerfile", config: types.BuildConfig{Context: "https://example.test/repo.git", Dockerfile: "cwd://../Dockerfile"}, want: "build.dockerfile"},
	}
	_, stack, _ := guardFixture(t, "services: {}\n", nil)
	root, err := os.OpenRoot(stack)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	g := composeGuard{projectDir: stack, root: stack, stack: root}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := g.checkBuild("service", "app", &tc.config)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("build validation = %v, want %s", err, tc.want)
			}
		})
	}
	if !classicBuilder([]string{"DOCKER_BUILDKIT=0"}) || classicBuilder([]string{"DOCKER_BUILDKIT=invalid"}) {
		t.Fatal("classic builder requires a recognized false value")
	}
	for _, path := range []string{"C:/oci", "z:\\oci"} {
		if got := ociLayoutPath(path); got != path {
			t.Fatalf("OCI layout drive path = %q, want %q", got, path)
		}
	}
	if localCacheEntry("", "src") {
		t.Fatal("empty cache entry is not a local cache")
	}
}

func TestGuardDotDotAtVolumeBoundary(t *testing.T) {
	if dotDotAfterSymlink("relative/../entry", os.Lstat) {
		t.Fatal("relative path is not an absolute input")
	}
	volume := filepath.VolumeName(t.TempDir())
	sep := string(filepath.Separator)
	calls := 0
	lstat := func(string) (os.FileInfo, error) {
		calls++
		return nil, os.ErrNotExist
	}
	if dotDotAfterSymlink(volume+sep+".."+sep+"missing"+sep+".."+sep+"entry", lstat) || calls != 1 {
		t.Fatalf("volume-boundary cancellation used %d metadata lookups, want 1", calls)
	}
}

func TestConfinedGuardResolvesNestedIncludeEnvFromDeclaringDirectory(t *testing.T) {
	const entry = "include:\n  - sub/entry.yaml\n"
	const nested = "include:\n  - path: service.yaml\n    env_file: "
	const service = "services:\n  app:\n    image: x\n"
	for _, tc := range []struct {
		name, envFile string
		wantRefusal   bool
	}{
		{name: "stack root", envFile: "../vars.env"},
		{name: "outside stack", envFile: "../../vars.env", wantRefusal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cm, stack, _ := guardFixture(t, entry, map[string]string{
				"sub/entry.yaml":   nested + tc.envFile + "\n",
				"sub/service.yaml": service,
				"vars.env":         "A=1\n",
			})
			// Exercise the guard's own checks even when the fixture runs without
			// Landlock and the loader can read the file next to the stack.
			mkfile(t, filepath.Join(filepath.Dir(stack), "vars.env"), []byte("A=2\n"), 0o600)
			plan, err := cm.guardLoad(t.Context(), "app", "", cm.buildEnv(), nil, true, func(*composeGuard, []string) (string, error) {
				return "app", nil
			})
			if tc.wantRefusal {
				if plan != nil || err == nil || !strings.Contains(err.Error(), "include.env_file") {
					t.Fatalf("outside env_file got plan %v, error %v", plan, err)
				}
			} else if err != nil || plan == nil {
				t.Fatalf("in-stack env_file got plan %v, error %v", plan, err)
			}
		})
	}
}
