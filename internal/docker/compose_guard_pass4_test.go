// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// The guard and the child must interpolate from the same environment. With no
// env file the child is told COMPOSE_DISABLE_ENV_FILE=true, so the guard sees
// it too: here true.env is a link out of the stack and default.env is not.
func TestGuardZeroEnvFilesInterpolatesLikeTheChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	const compose = "services:\n  web:\n    image: x\n    env_file: ${COMPOSE_DISABLE_ENV_FILE:-default}.env\n"
	links := map[string]string{"true.env": "%OUT%/secret.env"}
	files := map[string]string{"default.env": "A=1\n"}
	runGuardCases(t, []guardCase{
		{name: "no env file: resolves as true.env, which leaves the stack", compose: compose, files: files, links: links, want: `env_file of service "web"`},
		{name: "explicit disable resolves the same", compose: compose, files: files, links: links, env: map[string]string{"COMPOSE_DISABLE_ENV_FILE": "true"}, want: `env_file of service "web"`},
		{name: "an env file in play leaves the variable alone", compose: compose, files: map[string]string{"default.env": "A=1\n", ".env": "B=1\n"}, links: links},
	})

	t.Run("the child gets the value the guard used", func(t *testing.T) {
		cm, _, _ := guardFixture(t, "services:\n  web:\n    image: x\n", nil)
		plan, err := runGuard(t, cm, guardReq(), "app-1")
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.envFiles) != 0 {
			t.Fatalf("envFiles = %v", plan.envFiles)
		}
		if got := strings.Join(plan.childEnv(nil), " "); got != "COMPOSE_DISABLE_ENV_FILE=true" {
			t.Fatalf("child env = %q", got)
		}
	})
}

func TestDotDotAfterSymlinkMemoryIsLinear(t *testing.T) {
	long := string(filepath.Separator) + strings.Repeat("a"+string(filepath.Separator), 100_000)

	t.Run("no dotdot returns without allocating", func(t *testing.T) {
		plain := long + "file"
		if allocs := testing.AllocsPerRun(5, func() {
			if dotDotAfterSymlink(plain, os.Lstat) {
				t.Fatal("reported a symlink")
			}
		}); allocs != 0 {
			t.Fatalf("allocs = %v, want 0", allocs)
		}
	})

	t.Run("a dotdot at the end stays within a small allocation bound", func(t *testing.T) {
		var before, after runtime.MemStats
		dotted := long + ".."
		runtime.ReadMemStats(&before)
		if dotDotAfterSymlink(dotted, os.Lstat) {
			t.Fatal("reported a symlink")
		}
		runtime.ReadMemStats(&after)
		// The path is about 200 KB, and keeping a copy of every prefix would
		// take about 10 GB. Linear is a few MB at most.
		if grown := after.TotalAlloc - before.TotalAlloc; grown > 8<<20 {
			t.Fatalf("allocated %d bytes for a %d byte path", grown, len(long))
		}
	})

	t.Run("pairs of dotdot still unwind", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "real", "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if dotDotAfterSymlink(filepath.Join(dir, "real", "sub")+"/../../real/sub/../x", os.Lstat) {
			t.Fatal("plain directories are not ambiguous")
		}
		if runtime.GOOS == "windows" {
			return
		}
		if err := os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
		if !dotDotAfterSymlink(dir+"/real/../link/../x", os.Lstat) {
			t.Fatal("a symlink followed by .. went unnoticed")
		}
		if !dotDotAfterSymlink(dir+"/link/sub/../../x", os.Lstat) {
			t.Fatal("a symlink two levels up went unnoticed")
		}
	})
}

func TestComposeFileNameReadsEveryDocument(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
		wantErr        bool
	}{
		{"single", "name: a\nservices: {}\n", "a", false},
		{"none", "services: {}\n", "", false},
		{"empty", "", "", false},
		{"second document", "services: {}\n---\nname: second\nservices: {}\n", "second", false},
		{"last wins", "name: first\n---\nname: second\n---\nservices: {}\n", "second", false},
		{"empty later document keeps the earlier name", "name: first\n---\n", "first", false},
		{"blank name is not a name", "name: first\n---\nname: \"  \"\n", "first", false},
		{"malformed later document", "name: first\n---\nservices: [unterminated\n", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := composeFileName([]byte(tc.in))
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("got %q, %v; want %q, err=%v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestProjectNameInALaterDocumentIsUsed(t *testing.T) {
	cm, _, _ := guardFixture(t, "services:\n  web:\n    image: x\n---\nname: second\nservices:\n  web:\n    image: x\n", nil)
	recordingCompose(t, cm)
	resp, err := cm.Execute(t.Context(), guardReq())
	if err != nil || !resp.Success {
		t.Fatalf("Execute: %+v %v", resp, err)
	}
	// The second document names the project, so Portwing passes no derived -p
	// over it.
	if hasLine(resp.Output, "ARG -p") {
		t.Fatalf("passed -p although a later document names the project: %q", resp.Output)
	}

	t.Run("a malformed later document is a generic refusal", func(t *testing.T) {
		cm, stack, outside := guardFixture(t, "services: {}\n---\nservices:\n  web: [unterminated\nSECRETVALUE: 1\n", nil)
		recordingCompose(t, cm)
		resp, err := cm.Execute(t.Context(), guardReq())
		if err != nil {
			t.Fatal(err)
		}
		if resp.Success || !strings.HasPrefix(resp.Error, "refusing compose input: ") {
			t.Fatalf("resp = %+v", resp)
		}
		for _, leak := range []string{"SECRETVALUE", "unterminated", "line ", "yaml:", stack, outside} {
			if strings.Contains(resp.Error, leak) {
				t.Fatalf("error leaks %q: %q", leak, resp.Error)
			}
		}
	})
}

func siblingRequest(dir string) ComposeRequest {
	return ComposeRequest{
		Operation: "up",
		StackName: filepath.Base(dir),
		StackDir:  dir,
		Files:     map[string]string{"compose.yaml": "services:\n  web:\n    image: x\n"},
	}
}

// Sibling stacks under a parent that doesn't exist yet deploy together. Both
// create the parent, and the one that loses the race to make it carries on.
func TestConcurrentFirstDeploysOfSiblingsSucceed(t *testing.T) {
	for round := range 20 {
		cm, _, _ := guardFixture(t, "services: {}\n", nil)
		recordingCompose(t, cm)
		start := make(chan struct{})
		var wg sync.WaitGroup
		resps := make([]*ComposeResponse, 2)
		for i, dir := range []string{"team/eu", "team/us"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				resp, err := cm.Execute(t.Context(), siblingRequest(dir))
				if err != nil {
					t.Error(err)
				}
				resps[i] = resp
			}()
		}
		close(start)
		wg.Wait()
		for i, resp := range resps {
			if resp == nil || !resp.Success {
				t.Fatalf("round %d: deploy %d = %+v", round, i, resp)
			}
		}
		for _, dir := range []string{"team/eu", "team/us"} {
			if _, err := os.Stat(filepath.Join(cm.stacksDir, dir, "compose.yaml")); err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
		}
	}
}

// Many writers racing to create one directory all see it exist afterwards.
func TestMkdirRootedNoSymlinksToleratesAConcurrentCreate(t *testing.T) {
	for round := range 50 {
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := mkdirRootedNoSymlinks(root, "team/eu"); err != nil {
					t.Errorf("round %d: %v", round, err)
				}
			}()
		}
		close(start)
		wg.Wait()
		_ = root.Close()
	}
}

func TestMkdirRootedNoSymlinksStillRefusesAWinningSymlinkOrFile(t *testing.T) {
	// Not a directory the caller can use: the EEXIST path must not accept it.
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if err := os.WriteFile(filepath.Join(dir, "team"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mkdirRootedNoSymlinks(root, "team/eu"); err == nil {
		t.Fatal("a file in place of the parent was accepted")
	}
}

// A refused deploy takes back only what is the stack's own. The parent a
// sibling may be using stays, and so do the sibling's files.
func TestRefusedDeployDoesNotRemoveAParentDirectory(t *testing.T) {
	t.Run("rolling back the files leaves the stack directory and its parent", func(t *testing.T) {
		cm := &ComposeManager{stacksDir: t.TempDir()}
		var txn stackTxn
		if err := cm.writeStackFilesTxn(siblingRequest("team/zz"), &txn); err != nil {
			t.Fatal(err)
		}
		txn.rollback()
		entries, err := os.ReadDir(filepath.Join(cm.stacksDir, "team", "zz"))
		if err != nil || len(entries) != 0 {
			t.Fatalf("the refused stack directory must be empty, got %v, %v", entries, err)
		}
		if info, err := os.Stat(filepath.Join(cm.stacksDir, "team")); err != nil || !info.IsDir() {
			t.Fatalf("the parent was removed: %v", err)
		}
	})

	t.Run("a refused third deploy beside a sibling", func(t *testing.T) {
		cm, _, outside := guardFixture(t, "services: {}\n", nil)
		recordingCompose(t, cm)
		if resp, err := cm.Execute(t.Context(), siblingRequest("team/eu")); err != nil || !resp.Success {
			t.Fatalf("sibling: %+v %v", resp, err)
		}
		bad := siblingRequest("team/zz")
		bad.Files = map[string]string{
			"compose.yaml": "services:\n  web:\n    image: x\n    env_file: " + filepath.Join(outside, "secret.env") + "\n",
			"conf/a.txt":   "x\n",
		}
		resp, err := cm.Execute(t.Context(), bad)
		if err != nil {
			t.Fatal(err)
		}
		if resp.Success || !strings.HasPrefix(resp.Error, "refusing compose input: ") {
			t.Fatalf("resp = %+v", resp)
		}
		entries, err := os.ReadDir(filepath.Join(cm.stacksDir, "team", "zz"))
		if err != nil || len(entries) != 0 {
			t.Fatalf("the refused stack directory must be empty, got %v, %v", entries, err)
		}
		if _, err := os.Stat(filepath.Join(cm.stacksDir, "team", "eu", "compose.yaml")); err != nil {
			t.Fatalf("the sibling was disturbed: %v", err)
		}
	})
}
