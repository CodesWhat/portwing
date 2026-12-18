// SPDX-License-Identifier: MIT

//go:build !windows

package auth

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type failingRandReader struct{ err error }

func (f failingRandReader) Read([]byte) (int, error) { return 0, f.err }

func TestMarshalPrivateKeyPEMRejectsWrongSizedKey(t *testing.T) {
	t.Parallel()
	pem, err := MarshalPrivateKeyPEM(ed25519.PrivateKey(make([]byte, 10)))
	if err == nil {
		t.Fatal("a 10-byte key must not marshal")
	}
	if pem != nil {
		t.Fatalf("got PEM %q alongside an error", pem)
	}
	if !strings.Contains(err.Error(), "marshaling PKCS#8 key") {
		t.Fatalf("error %q does not name the marshal step", err)
	}
}

// Not parallel: it swaps the package-global crypto/rand reader.
func TestGenerateKeyPairReportsEntropyFailure(t *testing.T) {
	orig := rand.Reader
	t.Cleanup(func() { rand.Reader = orig })
	boom := errors.New("entropy exhausted")
	rand.Reader = failingRandReader{err: boom}

	priv, line, err := GenerateKeyPair("host")
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want it to wrap %v", err, boom)
	}
	if priv != nil || line != "" {
		t.Fatalf("got key material (%d bytes, %q) alongside an error", len(priv), line)
	}
}

func TestParseAuthorizedKeysReportsOverlongLine(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "authorized_keys")
	// bufio.Scanner refuses a line past its 64 KiB default token limit.
	if err := os.WriteFile(path, bytes.Repeat([]byte("a"), 70<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := parseAuthorizedKeys(path)
	if err == nil {
		t.Fatal("an overlong line must fail the whole file")
	}
	if keys != nil {
		t.Fatalf("got %d keys alongside an error", len(keys))
	}
	if !strings.Contains(err.Error(), "reading authorized_keys") {
		t.Fatalf("error %q does not name the read step", err)
	}
}

func TestSignatureLocksLockSurfacesPersistFailure(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("directory permissions do not bind root")
	}
	dir := t.TempDir()
	locks, err := OpenSignatureLocks(dir)
	if err != nil {
		t.Fatal(err)
	}
	// The first lock creates the .lock sidecar, so the next one can take it
	// without needing to create anything in dir.
	if _, err := locks.Lock("aaaaaaaaaaaaaaaa", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // test-owned dir
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // test-owned dir

	_, err = locks.Lock("bbbbbbbbbbbbbbbb", time.Now())
	if err == nil {
		t.Fatal("a lock that cannot be written must report the failure")
	}
	if !strings.Contains(err.Error(), "persisting signature locks") {
		t.Fatalf("error %q does not name the persist step", err)
	}

	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // test-owned dir
		t.Fatal(err)
	}
	if _, ok := locks.LockedSince("bbbbbbbbbbbbbbbb"); !ok {
		t.Fatal("the in-memory lock must survive a failed write")
	}
}
