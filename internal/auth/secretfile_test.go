// SPDX-License-Identifier: MIT

package auth

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSecretFilePermissionProblem(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	dir := t.TempDir()
	write := func(name string, mode os.FileMode) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}

	for _, tc := range []struct {
		name       string
		mode       os.FileMode
		allowGroup bool
		want       string // substring of the problem; empty means none
	}{
		{"owner only", 0o600, false, ""},
		{"owner read only", 0o400, false, ""},
		{"group readable", 0o640, false, "group-readable"},
		{"group readable allowed", 0o640, true, ""},
		{"world readable", 0o644, false, "world-readable"},
		{"world readable not excused by the override", 0o644, true, "world-readable"},
		{"group writable", 0o620, true, "group/world-writable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := SecretFilePermissionProblem(write(strings.ReplaceAll(tc.name, " ", "_"), tc.mode), "TOKEN_FILE", tc.allowGroup)
			if tc.want == "" {
				if got != "" {
					t.Fatalf("problem = %q, want none", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) || !strings.Contains(got, "TOKEN_FILE") {
				t.Fatalf("problem = %q, want it to name TOKEN_FILE and %q", got, tc.want)
			}
		})
	}

	t.Run("directory is not a regular file", func(t *testing.T) {
		got := SecretFilePermissionProblem(dir, "TOKEN_FILE", true)
		if !strings.Contains(got, "not a regular file") {
			t.Fatalf("problem = %q, want a not-a-regular-file report", got)
		}
	})

	t.Run("missing path is left to the reader", func(t *testing.T) {
		if got := SecretFilePermissionProblem(filepath.Join(dir, "absent"), "TOKEN_FILE", false); got != "" {
			t.Fatalf("problem = %q, want none for a missing file", got)
		}
	})

	t.Run("symlink is judged by its target", func(t *testing.T) {
		target := write("link-target", 0o644)
		link := filepath.Join(dir, "link")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if got := SecretFilePermissionProblem(link, "TOKEN_FILE", false); !strings.Contains(got, "world-readable") {
			t.Fatalf("problem = %q, want the target's world-readable mode reported", got)
		}
	})
}
