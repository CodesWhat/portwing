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
// against. The only file over the size limit is sub/big.yaml, so the refusal
// happens only when the first reference added sub to the bases.
func TestGuardOpenedFilesGrowTheBaseSet(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first guardRef
	}{
		{"an extended file adds its directory", guardRef{kind: refExtendsFile, value: "sub/base.yaml"}},
		{"an include project directory adds itself", guardRef{kind: refIncludeDir, value: "sub"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			mkfile(t, filepath.Join(dir, "sub", "base.yaml"), []byte("services: {}\n"), 0o600)
			sparseFile(t, filepath.Join(dir, "sub", "big.yaml"), guardMaxFileBytes+1)
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = root.Close() })
			g := &composeGuard{projectDir: dir, root: dir, stack: root}
			g.refs = []guardRef{tc.first, {kind: refExtendsFile, value: "big.yaml"}}
			if err := g.checkOpenedFiles(); err == nil || !strings.Contains(err.Error(), "larger than the size limit") {
				t.Fatalf("checkOpenedFiles = %v, want the file under sub refused for its size", err)
			}
		})
	}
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
