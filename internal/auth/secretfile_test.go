// SPDX-License-Identifier: MIT

package auth

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestReadSecretFile(t *testing.T) {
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
		{"world readable", 0o644, false, "restrict permissions to 0600 before loading"},
		{"world readable not excused by the override", 0o644, true, "restrict permissions to 0600 or 0640 before loading"},
		{"group readable and writable", 0o660, false, "restrict permissions to 0600 before loading"},
		{"group writable", 0o620, true, "group/world-writable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadSecretFile(write(strings.ReplaceAll(tc.name, " ", "_"), tc.mode), "TOKEN_FILE", tc.allowGroup)
			if tc.want == "" {
				if err != nil || string(got) != "secret\n" {
					t.Fatalf("ReadSecretFile failed to load valid input: %v", err)
				}
				return
			}
			if len(got) != 0 || err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "TOKEN_FILE") {
				t.Fatalf("ReadSecretFile error = %v, want TOKEN_FILE and %q", err, tc.want)
			}
		})
	}

	t.Run("directory is not a regular file", func(t *testing.T) {
		_, err := ReadSecretFile(dir, "TOKEN_FILE", true)
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("ReadSecretFile error = %v, want not a regular file", err)
		}
	})

	t.Run("missing path", func(t *testing.T) {
		if _, err := ReadSecretFile(filepath.Join(dir, "absent"), "TOKEN_FILE", false); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ReadSecretFile error = %v, want missing file", err)
		}
	})

	t.Run("permission denied opening a regular file", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can open files without read permission")
		}
		name := write("unreadable", 0)
		if data, err := ReadSecretFile(name, "TOKEN_FILE", false); data != nil || !errors.Is(err, os.ErrPermission) {
			t.Fatalf("ReadSecretFile error = %v, want permission denied", err)
		}
	})

	t.Run("symlink is judged by its target", func(t *testing.T) {
		target := write("link-target", 0o644)
		link := filepath.Join(dir, "link")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if _, err := ReadSecretFile(link, "TOKEN_FILE", false); err == nil || !strings.Contains(err.Error(), "world-readable") {
			t.Fatalf("ReadSecretFile error = %v, want the target's world-readable mode reported", err)
		}
		// #nosec G302 -- the fixture represents a group-readable secret mount.
		if err := os.Chmod(target, 0o440); err != nil {
			t.Fatal(err)
		}
		if data, err := ReadSecretFile(link, "TOKEN_FILE", true); err != nil || string(data) != "secret\n" {
			t.Fatalf("ReadSecretFile failed to load a group-readable mount: %v", err)
		}
	})
}

func TestReadOpenedSecretFile(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	if data, err := readOpenedSecretFile(dir, "TOKEN_FILE", false); data != nil || err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("reading an open directory: error = %v, want not a regular file", err)
	}

	file, err := os.CreateTemp(t.TempDir(), "secret-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if data, err := readOpenedSecretFile(file, "TOKEN_FILE", false); data != nil || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("checking a closed descriptor: error = %v, want closed file", err)
	}
}
