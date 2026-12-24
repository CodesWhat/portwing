// SPDX-License-Identifier: MIT

//go:build unix

package config

import (
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"testing"
)

// noSysInfo is a FileInfo with no underlying stat data.
type noSysInfo struct{ fs.FileInfo }

func (noSysInfo) Sys() any { return nil }

func TestOwnershipFromInfoWithoutStatData(t *testing.T) {
	if got, ok := ownershipFromInfo(noSysInfo{}); ok || got != (fileOwnership{}) {
		t.Fatalf("ownershipFromInfo = %+v, %v, want nothing", got, ok)
	}
}

func TestLstatOwnership(t *testing.T) {
	dir := shortTempDir(t)
	uid := uint32(os.Getuid())

	if _, ok := lstatOwnership(filepath.Join(dir, "missing")); ok {
		t.Fatal("missing path should report ok=false")
	}

	got, ok := lstatOwnership(dir)
	if !ok {
		t.Fatal("dir lstat failed")
	}
	if !got.IsDir || got.IsSocket || got.IsSymlink || got.Sticky || got.UID != uid {
		t.Errorf("dir = %+v", got)
	}

	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, _ = lstatOwnership(file)
	if got.IsDir || got.IsSocket || got.IsSymlink || got.Sticky || got.WritableByOthers || got.UID != uid {
		t.Errorf("file = %+v", got)
	}

	sock := filepath.Join(dir, "s.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	got, _ = lstatOwnership(sock)
	if got.IsDir || !got.IsSocket || got.IsSymlink || got.UID != uid {
		t.Errorf("socket = %+v", got)
	}

	link := filepath.Join(dir, "l")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	got, _ = lstatOwnership(link)
	if got.IsDir || got.IsSocket || !got.IsSymlink {
		t.Errorf("symlink = %+v", got)
	}

	sticky := filepath.Join(dir, "sticky")
	if err := os.Mkdir(sticky, 0o700); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- a directory needs its owner search bit; this is a test fixture.
	if err := os.Chmod(sticky, 0o700|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	got, _ = lstatOwnership(sticky)
	if !got.Sticky || got.WritableByOthers || !got.IsDir {
		t.Errorf("sticky = %+v", got)
	}

	for _, perm := range []os.FileMode{0o720, 0o702} {
		w := filepath.Join(dir, "w"+perm.String())
		if err := os.Mkdir(w, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(w, perm); err != nil {
			t.Fatal(err)
		}
		got, _ = lstatOwnership(w)
		if !got.WritableByOthers || got.Sticky {
			t.Errorf("perm %v = %+v", perm, got)
		}
	}
}
