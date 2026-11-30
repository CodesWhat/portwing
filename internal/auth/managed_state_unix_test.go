// SPDX-License-Identifier: MIT

//go:build !windows && !solaris && !aix

package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// pretendOwner makes every owner lookup report uid until the test ends.
// Callers are not parallel: it swaps a package-level seam.
func pretendOwner(t *testing.T, uid uint32) {
	t.Helper()
	prev := fileOwnerUID
	t.Cleanup(func() { fileOwnerUID = prev })
	fileOwnerUID = func(os.FileInfo) (uint32, bool) { return uid, true }
}

// foreignUID is a uid that is neither root nor the test process's.
func foreignUID() uint32 { return uint32(os.Geteuid()) + 1 }

func writeLockFile(t *testing.T, path string, ids ...string) {
	t.Helper()
	body := `{"version":1,"locks":{`
	for i, id := range ids {
		if i > 0 {
			body += ","
		}
		body += `"` + id + `":"2026-01-02T03:04:05Z"`
	}
	body += `}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadOrCreateAgentID_RefusesSymlinkedFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, []byte("planted-id\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, AgentIDFileName)); err != nil {
		t.Fatal(err)
	}
	id, err := LoadOrCreateAgentID(dir)
	if err == nil || id != "" {
		t.Fatalf("symlinked agent-id was accepted: id=%q err=%v", id, err)
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("error should name the symlink refusal: %v", err)
	}
}

func TestLoadOrCreateAgentID_RefusesForeignOwner(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, AgentIDFileName), []byte("planted-id\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pretendOwner(t, foreignUID())
	if id, err := LoadOrCreateAgentID(dir); err == nil {
		t.Fatalf("foreign-owned agent-id was accepted as %q", id)
	} else if !strings.Contains(err.Error(), "owned by uid") {
		t.Fatalf("error should name the owner: %v", err)
	}
}

func TestLoadOrCreateAgentID_AcceptsRootOwnedFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, AgentIDFileName), []byte("kept-id\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pretendOwner(t, 0)
	id, err := LoadOrCreateAgentID(dir)
	if err != nil || id != "kept-id" {
		t.Fatalf("root-owned agent-id: id=%q err=%v", id, err)
	}
}

func TestOpenSignatureLocks_RefusesSymlinkedFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "elsewhere.json")
	writeLockFile(t, target)
	if err := os.Symlink(target, filepath.Join(dir, SignatureLocksFileName)); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSignatureLocks(dir); err == nil {
		t.Fatal("symlinked signature-locks.json was accepted")
	}
}

func TestOpenSignatureLocks_RefusesForeignOwner(t *testing.T) {
	dir := t.TempDir()
	writeLockFile(t, filepath.Join(dir, SignatureLocksFileName))
	pretendOwner(t, foreignUID())
	if _, err := OpenSignatureLocks(dir); err == nil {
		t.Fatal("foreign-owned signature-locks.json was accepted")
	}
}

func TestSignatureLocks_LiveReloadKeepsLocksWhenReplacementIsForeignOwned(t *testing.T) {
	dir := t.TempDir()
	const id = "0123456789abcdef"
	locks, err := OpenSignatureLocks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := locks.Lock(id, time.Now()); err != nil {
		t.Fatal(err)
	}
	// A peer on the shared volume swaps in an empty map: a new inode, so the
	// agent's next stat sees a change and re-reads it.
	replacement := filepath.Join(dir, "replacement")
	writeLockFile(t, replacement)
	pretendOwner(t, foreignUID())
	if err := os.Rename(replacement, filepath.Join(dir, SignatureLocksFileName)); err != nil {
		t.Fatal(err)
	}
	if _, ok := locks.LockedSince(id); !ok {
		t.Fatal("a foreign-owned replacement unlocked a key")
	}
}

func TestSignatureLocks_LiveReloadKeepsLocksWhenReplacementIsSymlink(t *testing.T) {
	dir := t.TempDir()
	const id = "0123456789abcdef"
	locks, err := OpenSignatureLocks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := locks.Lock(id, time.Now()); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "empty.json")
	writeLockFile(t, target)
	path := filepath.Join(dir, SignatureLocksFileName)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, ok := locks.LockedSince(id); !ok {
		t.Fatal("a symlinked replacement unlocked a key")
	}
}

// A dedicated fsGroup volume: the directory is group-writable and the files the
// agent wrote are its own, group-readable. That provisioning keeps working.
func TestManagedState_DedicatedGroupWritableDirectoryStillLoads(t *testing.T) {
	dir := t.TempDir()
	// #nosec G302 -- group-writable on purpose: this is the fsGroup layout under test.
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	idPath := filepath.Join(dir, AgentIDFileName)
	if err := os.WriteFile(idPath, []byte("fsgroup-id\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, SignatureLocksFileName)
	writeLockFile(t, lockPath, "0123456789abcdef")
	// #nosec G302 -- group-readable on purpose: this is the fsGroup layout under test.
	if err := os.Chmod(lockPath, 0o640); err != nil {
		t.Fatal(err)
	}
	if id, err := LoadOrCreateAgentID(dir); err != nil || id != "fsgroup-id" {
		t.Fatalf("agent ID on fsGroup volume: id=%q err=%v", id, err)
	}
	locks, err := OpenSignatureLocks(dir)
	if err != nil {
		t.Fatalf("locks on fsGroup volume: %v", err)
	}
	if _, ok := locks.LockedSince("0123456789abcdef"); !ok {
		t.Fatal("lock on fsGroup volume not loaded")
	}
}
