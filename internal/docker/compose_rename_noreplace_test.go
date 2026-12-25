// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// The check-then-rename fallback is what runs where the kernel or filesystem
// has no no-replace rename, and everywhere that isn't Linux or darwin.
func TestRenameCheckedFree(t *testing.T) {
	dir := t.TempDir()
	fd := int(gapsPinned(t, dir).Fd())
	covWrite(t, filepath.Join(dir, "src"), "source")
	covWrite(t, filepath.Join(dir, "taken"), "existing")

	if err := renameCheckedFree(fd, "src", fd, "taken"); !errors.Is(err, unix.EEXIST) {
		t.Fatalf("err = %v, want EEXIST", err)
	}
	if v111Read(t, filepath.Join(dir, "taken")) != "existing" || v111Read(t, filepath.Join(dir, "src")) != "source" {
		t.Fatal("a refused rename changed an entry")
	}
	if err := renameCheckedFree(fd, "src", fd, "free"); err != nil {
		t.Fatal(err)
	}
	if v111Read(t, filepath.Join(dir, "free")) != "source" || v111Exists(t, filepath.Join(dir, "src")) {
		t.Fatal("the entry was not moved")
	}
	if err := renameCheckedFree(fd, "gone", fd, "free2"); !errors.Is(err, unix.ENOENT) {
		t.Fatalf("err = %v, want ENOENT", err)
	}
	if err := renameCheckedFree(fd, "free", -1, "x"); err == nil {
		t.Fatal("stat through a bad descriptor succeeded")
	}
}

func TestRenameNoReplaceKeepsAnExistingTarget(t *testing.T) {
	dir := t.TempDir()
	fd := int(gapsPinned(t, dir).Fd())
	covWrite(t, filepath.Join(dir, "src"), "source")
	covWrite(t, filepath.Join(dir, "taken"), "existing")
	if err := renameNoReplace(fd, "src", fd, "taken"); !errors.Is(err, unix.EEXIST) {
		t.Fatalf("err = %v, want EEXIST", err)
	}
	if v111Read(t, filepath.Join(dir, "taken")) != "existing" {
		t.Fatal("the target was replaced")
	}
}
