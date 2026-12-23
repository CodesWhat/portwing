// SPDX-License-Identifier: MIT

package docker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSized(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Repeat(" ", size)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// config.json is read whole at exactly the cap and refused one byte over.
func TestReadDockerConfigFileAtTheExactCap(t *testing.T) {
	dir := t.TempDir()
	writeSized(t, filepath.Join(dir, "config.json"), maxDockerConfigBytes)
	raw, err := readDockerConfigFile(dir)
	if err != nil {
		t.Fatalf("a file of exactly the cap: %v", err)
	}
	if len(raw) != maxDockerConfigBytes {
		t.Fatalf("read %d bytes, want all %d", len(raw), maxDockerConfigBytes)
	}
	writeSized(t, filepath.Join(dir, "config.json"), maxDockerConfigBytes+1)
	if _, err := readDockerConfigFile(dir); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("a file one byte over the cap: %v", err)
	}
}

func TestOpenRegularFileAtTheExactSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	writeSized(t, path, 10)
	f, err := openRegularFile(path, 10)
	if err != nil {
		t.Fatalf("a file of exactly maxSize: %v", err)
	}
	_ = f.Close()
	if _, err := openRegularFile(path, 9); err == nil {
		t.Fatal("a file one byte over maxSize was opened")
	}
}

func TestReadCappedFileAtTheExactLimit(t *testing.T) {
	dir := t.TempDir()
	writeSized(t, filepath.Join(dir, "f"), 10)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	data, err := readCappedFile(root, "f", 10)
	if err != nil || len(data) != 10 {
		t.Fatalf("readCappedFile at the limit = %d bytes, %v", len(data), err)
	}
	if _, err := readCappedFile(root, "f", 9); err == nil || !strings.Contains(err.Error(), "exceeds 9 bytes") {
		t.Fatalf("one byte over: %v", err)
	}
}

func TestValidateLoadPlanFileCountBounds(t *testing.T) {
	stack, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	names := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = filepath.Join(stack, fmt.Sprintf("f%d.yaml", i))
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		files int
		envs  int
		ok    bool
	}{
		{"files at the bound", guardMaxBases, 0, true},
		{"files one over", guardMaxBases + 1, 0, false},
		{"env files at the bound", 1, guardMaxBases, true},
		{"env files one over", 1, guardMaxBases + 1, false},
		{"no files", 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &ComposeLoadPlan{ProjectDir: stack, Files: names(tc.files), EnvFiles: names(tc.envs)}
			_, err := validateLoadPlan(p, stack, stack, "app", false, nil)
			if tc.ok != (err == nil) {
				t.Fatalf("validateLoadPlan = %v, ok want %v", err, tc.ok)
			}
		})
	}
}

func TestReadComposeOwnerAtTheExactSize(t *testing.T) {
	base := t.TempDir()
	op := filepath.Join(base, "op")
	if err := os.Mkdir(op, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	body := `{"pgid":4242,"leaderStart":7}`
	write := func(size int) {
		t.Helper()
		data := body + strings.Repeat(" ", size-len(body))
		if err := os.WriteFile(filepath.Join(op, composeOwnerFile), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(maxComposeOwnerBytes)
	owner, ok := readComposeOwner(root, "op")
	if !ok || owner.PGID != 4242 || owner.LeaderStart != 7 {
		t.Fatalf("owner.json of exactly the cap = %+v, %v", owner, ok)
	}
	write(maxComposeOwnerBytes + 1)
	if _, ok := readComposeOwner(root, "op"); ok {
		t.Fatal("owner.json one byte over the cap was read")
	}
}

func TestRecordOwnerSkipsPidOne(t *testing.T) {
	dir := t.TempDir()
	op := &composeOp{dir: dir}
	op.recordOwner(1)
	if _, err := os.Stat(filepath.Join(dir, composeOwnerFile)); !os.IsNotExist(err) {
		t.Fatalf("pid 1 was recorded as an owner: %v", err)
	}
	op.recordOwner(2)
	if _, err := os.Stat(filepath.Join(dir, composeOwnerFile)); err != nil {
		t.Fatalf("pid 2 was not recorded: %v", err)
	}
}
