// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGuardOpenedFilesGrowTheBaseSet pins the two arms of the switch in
// checkOpenedFiles that add a directory to the bases a later reference is tried
// against. Each case hides its out-of-stack reference one hop down, where only
// that arm's directory resolves it to a file that exists.
func TestGuardOpenedFilesGrowTheBaseSet(t *testing.T) {
	runGuardCases(t, []guardCase{
		{
			// ../../../outside/x.yaml exists only from sub/, the extended file's directory.
			name:    "extended file directory resolves the extends one hop down",
			compose: "services:\n  web:\n    extends:\n      file: sub/base.yaml\n      service: base\n",
			files:   map[string]string{"sub/base.yaml": "services:\n  base:\n    extends:\n      file: ../../../outside/x.yaml\n      service: a\n"},
			want:    `extends.file`,
		},
		{
			// The include's project_directory is a directory, so it joins the bases and
			// the nested ../../../outside/x.yaml resolves to the real file from it.
			name:    "include project directory resolves the extends one hop down",
			compose: "include:\n  - path: inc.yaml\n    project_directory: sub\n",
			files: map[string]string{
				"inc.yaml":  "services:\n  web:\n    extends:\n      file: ../../../outside/x.yaml\n      service: a\n",
				"sub/.keep": "",
			},
			want: `extends.file`,
		},
	})
}

// A directory holding kept copies is not retained into a retained directory
// that overlaps the journal's stacks directory: the retention is refused and
// the directory stays where it was, with its journal and kept copy.
func TestRetireOpDirRefusesToRetainIntoAnOverlappingStacksDir(t *testing.T) {
	_, state := journalFixture(t)
	// The state directory holds the retained directory, so naming it as the
	// journal's stacks directory makes the two overlap.
	opDir := keptOpDir(t, state, state, txnJournal{Own: "app", State: txnRollingBack}, "a save\n")

	retained, err := retireOpDir(opDir)
	if err == nil {
		t.Fatalf("retireOpDir = %v, nil; want the overlap refused", retained)
	}
	if !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("err = %v, want the overlap named", err)
	}
	if got, readErr := os.ReadFile(filepath.Join(opDir, txnDisplacedKeepDir, "0")); readErr != nil || string(got) != "a save\n" {
		t.Fatalf("the kept copy = %q, %v; want it left in place", got, readErr)
	}
	if _, statErr := os.Lstat(filepath.Join(opDir, txnJournalName)); statErr != nil {
		t.Fatalf("the journal was removed: %v", statErr)
	}
	if ops := retainedOps(t, state); len(ops) != 0 {
		t.Fatalf("retained = %v, want nothing moved", ops)
	}
}

// A loader refusal of exactly composeLoadMaxRefusal bytes is repeated, one byte
// more is not.
func TestLoadRefusalKeepsAMessageAtTheSizeLimit(t *testing.T) {
	atLimit := refusalPrefix + strings.Repeat("x", composeLoadMaxRefusal-len(refusalPrefix))
	var input *composeInputError
	if err := loadRefusal(atLimit, nil); !errors.As(err, &input) || input.msg != atLimit {
		t.Fatalf("loadRefusal(%d bytes) = %v, want the message repeated", len(atLimit), err)
	}
	if err := loadRefusal(atLimit+"x", nil); errors.As(err, &input) && input.msg == atLimit+"x" {
		t.Fatalf("loadRefusal(%d bytes) repeated an oversized message", len(atLimit)+1)
	}
}

// A Compose binary of exactly maxComposeBinaryBytes opens, one byte more does not.
func TestOpenComposeBinaryAcceptsAFileAtTheSizeLimit(t *testing.T) {
	p := filepath.Join(t.TempDir(), "docker-compose")
	if err := os.WriteFile(p, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(p, maxComposeBinaryBytes); err != nil {
		t.Skipf("can't make a sparse file here: %v", err)
	}
	cb, err := openComposeBinary(p)
	if err != nil {
		t.Fatalf("openComposeBinary at the limit = %v, want it opened", err)
	}
	_ = cb.file.Close()
	if err := os.Truncate(p, maxComposeBinaryBytes+1); err != nil {
		t.Fatal(err)
	}
	if cb, err := openComposeBinary(p); err == nil {
		_ = cb.file.Close()
		t.Fatal("openComposeBinary one byte over the limit opened")
	}
}

// The lookup that catches a bind mount of the stacks directory compares file
// identity, so it holds for any path that reaches the directory. The bind mount
// test needs mount rights; this one runs anywhere.
func TestSameDirectoryAsRootComparesIdentity(t *testing.T) {
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for _, tc := range []struct {
		name, relative, base string
		want                 bool
	}{
		{"the root itself", ".", base, true},
		{"a stack inside it", "app", base, false},
		{"a path that is not there", "missing", base, false},
		{"the root against another base", ".", filepath.Join(base, "app"), false},
		{"the root against a base that is not there", ".", filepath.Join(base, "missing"), false},
	} {
		if got := sameDirectoryAsRoot(root, tc.base, tc.relative); got != tc.want {
			t.Errorf("%s: sameDirectoryAsRoot(%q, %q) = %v, want %v", tc.name, tc.base, tc.relative, got, tc.want)
		}
	}
}
