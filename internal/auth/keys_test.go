// SPDX-License-Identifier: MIT

package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// writeKeyFile writes content to a temp file with the given permission bits
// and returns the path.
func writeKeyFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "authorized_keys")
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("writeKeyFile: %v", err)
	}
	return path
}

// genPubKeyB64 generates a random Ed25519 public key and returns its
// standard base64 encoding (the format used in authorized_keys).
func genPubKeyB64(t *testing.T) (ed25519.PublicKey, string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	return pub, base64.StdEncoding.EncodeToString(pub)
}

// ---- parseKeyLine tests ---------------------------------------------------

func TestParseKeyLine_Valid(t *testing.T) {
	t.Parallel()
	pub, b64 := genPubKeyB64(t)

	line := "ed25519 " + b64 + " mycomment"
	k, err := parseKeyLine(line)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if k.Comment != "mycomment" {
		t.Errorf("comment: got %q want %q", k.Comment, "mycomment")
	}
	if len(k.PubKey) != 32 {
		t.Errorf("pubkey length: got %d want 32", len(k.PubKey))
	}
	// Key ID must match our derivation.
	want := KeyIDForPublicKey(pub)
	if k.KeyID != want {
		t.Errorf("key_id: got %q want %q", k.KeyID, want)
	}
}

func TestParseKeyLine_NoComment(t *testing.T) {
	t.Parallel()
	_, b64 := genPubKeyB64(t)
	k, err := parseKeyLine("ed25519 " + b64)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if k.Comment != "" {
		t.Errorf("expected empty comment, got %q", k.Comment)
	}
}

func TestParseKeyLine_MultiWordComment(t *testing.T) {
	t.Parallel()
	_, b64 := genPubKeyB64(t)
	k, err := parseKeyLine("ed25519 " + b64 + " platform:drydock:prod:2026-06-11")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if k.Comment != "platform:drydock:prod:2026-06-11" {
		t.Errorf("comment: got %q", k.Comment)
	}
}

func TestParseKeyLine_WrongAlgorithm(t *testing.T) {
	t.Parallel()
	_, b64 := genPubKeyB64(t)
	_, err := parseKeyLine("rsa " + b64)
	if err == nil {
		t.Fatal("expected error for wrong algorithm")
	}
}

func TestParseKeyLine_BadBase64(t *testing.T) {
	t.Parallel()
	_, err := parseKeyLine("ed25519 not-valid-base64!!!")
	if err == nil {
		t.Fatal("expected error for bad base64")
	}
}

func TestParseKeyLine_WrongKeyLength(t *testing.T) {
	t.Parallel()
	// 10 bytes is wrong for Ed25519 (needs 32).
	short := base64.StdEncoding.EncodeToString(make([]byte, 10))
	_, err := parseKeyLine("ed25519 " + short)
	if err == nil {
		t.Fatal("expected error for wrong key length")
	}
	if !strings.Contains(err.Error(), "invalid key length") {
		t.Errorf("unexpected error text: %v", err)
	}
}

func TestParseKeyLine_TooFewFields(t *testing.T) {
	t.Parallel()
	_, err := parseKeyLine("ed25519")
	if err == nil {
		t.Fatal("expected error for too few fields")
	}
}

// ---- parseAuthorizedKeys / KeyRegistry tests -----------------------------

func TestParseAuthorizedKeys_CommentsAndBlanks(t *testing.T) {
	t.Parallel()
	_, b64 := genPubKeyB64(t)
	content := "# This is a comment\n\ned25519 " + b64 + " mykey\n# another comment\n"
	path := writeKeyFile(t, content, 0o600)
	keys, err := parseAuthorizedKeys(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(keys) != 1 {
		t.Errorf("expected 1 key, got %d", len(keys))
	}
}

func TestParseAuthorizedKeys_MalformedLineSkipped(t *testing.T) {
	t.Parallel()
	_, b64 := genPubKeyB64(t)
	content := "notvalidatall\ned25519 " + b64 + " goodkey\n"
	path := writeKeyFile(t, content, 0o600)
	keys, err := parseAuthorizedKeys(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(keys) != 1 {
		t.Errorf("expected 1 key after skipping malformed line, got %d", len(keys))
	}
}

func TestParseAuthorizedKeys_DuplicateKeyID(t *testing.T) {
	t.Parallel()
	_, b64 := genPubKeyB64(t)
	// Same key twice; second line should be silently ignored.
	content := "ed25519 " + b64 + " first\ned25519 " + b64 + " second\n"
	path := writeKeyFile(t, content, 0o600)
	keys, err := parseAuthorizedKeys(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(keys) != 1 {
		t.Errorf("expected 1 key (duplicate dropped), got %d", len(keys))
	}
	// First occurrence wins.
	for _, k := range keys {
		if k.Comment != "first" {
			t.Errorf("expected first comment to win, got %q", k.Comment)
		}
	}
}

func TestParseAuthorizedKeys_MultipleKeys(t *testing.T) {
	t.Parallel()
	_, b64a := genPubKeyB64(t)
	_, b64b := genPubKeyB64(t)
	content := "ed25519 " + b64a + " keya\ned25519 " + b64b + " keyb\n"
	path := writeKeyFile(t, content, 0o600)
	keys, err := parseAuthorizedKeys(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(keys) != 2 {
		t.Errorf("expected 2 keys, got %d", len(keys))
	}
}

func TestParseAuthorizedKeys_WorldReadableRefused(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("permission check not applicable on Windows")
	}
	_, b64 := genPubKeyB64(t)
	path := writeKeyFile(t, "ed25519 "+b64+" k\n", 0o644) // world-readable
	_, err := parseAuthorizedKeys(path)
	if err == nil {
		t.Fatal("expected error for world-readable file")
	}
	if !strings.Contains(err.Error(), "world-readable") {
		t.Errorf("unexpected error text: %v", err)
	}
}

func TestParseAuthorizedKeys_GroupOrWorldWritableRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission check not applicable on Windows")
	}
	_, b64 := genPubKeyB64(t)
	for _, mode := range []os.FileMode{0o620, 0o602} {
		path := writeKeyFile(t, "ed25519 "+b64+" k\n", mode)
		if err := os.Chmod(path, mode); err != nil {
			t.Fatalf("chmod %04o: %v", mode, err)
		}
		_, err := parseAuthorizedKeys(path)
		if err == nil {
			t.Fatalf("mode %04o: expected writable credential file rejection", mode)
		}
		if !strings.Contains(err.Error(), "writable") {
			t.Fatalf("mode %04o: expected writable-permission error, got %v", mode, err)
		}
	}
}

func TestParseAuthorizedKeys_GroupReadableAccepted(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("permission check not applicable on Windows")
	}
	_, b64 := genPubKeyB64(t)
	// 0640 = owner rw, group r, world none — should be accepted.
	path := writeKeyFile(t, "ed25519 "+b64+" k\n", 0o640)
	_, err := parseAuthorizedKeys(path)
	if err != nil {
		t.Fatalf("unexpected error for 0640 file: %v", err)
	}
}

func TestParseAuthorizedKeys_NonRegularFileRefused(t *testing.T) {
	_, err := parseAuthorizedKeys(t.TempDir())
	if err == nil {
		t.Fatal("expected directory credential path to be rejected")
	}
	if !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("expected regular-file error, got %v", err)
	}
}

// TestKeyRegistry_SIGHUPReload verifies that Load() adds/removes keys
// correctly on a second call (simulating SIGHUP).
func TestKeyRegistry_SIGHUPReload(t *testing.T) {
	t.Parallel()
	pub1, b64a := genPubKeyB64(t)
	_, b64b := genPubKeyB64(t)

	// Initial file: one key.
	dir := t.TempDir()
	path := filepath.Join(dir, "authorized_keys")
	write := func(content string) {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	write("ed25519 " + b64a + " keya\n")
	r := NewKeyRegistry(path)
	if err := r.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if r.Len() != 1 {
		t.Fatalf("expected 1 key after first load, got %d", r.Len())
	}

	// Reload with a different key.
	write("ed25519 " + b64b + " keyb\n")
	if err := r.Load(); err != nil {
		t.Fatalf("Load (reload): %v", err)
	}
	if r.Len() != 1 {
		t.Fatalf("expected 1 key after reload, got %d", r.Len())
	}
	keyID1 := KeyIDForPublicKey(pub1)
	if _, ok := r.LookupByID(keyID1); ok {
		t.Error("old key should be gone after reload")
	}
}

func TestKeyRegistry_EmptyPath(t *testing.T) {
	t.Parallel()
	r := NewKeyRegistry("")
	if err := r.Load(); err != nil {
		t.Fatalf("Load with empty path should be no-op, got: %v", err)
	}
	if r.Len() != 0 {
		t.Errorf("expected 0 keys for empty path")
	}
}

// Blank lines and comments are skipped silently. Only a line that fails to
// parse earns the malformed-line warning.
func TestParseAuthorizedKeys_SkippedLinesAreNotMalformed(t *testing.T) {
	logs := captureSlog(t)
	_, b64 := genPubKeyB64(t)
	path := writeKeyFile(t, "\n# a comment\ned25519 "+b64+" good\n", 0o600)
	keys, err := parseAuthorizedKeys(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 {
		t.Fatalf("keys = %d, want 1", len(keys))
	}
	if out := logs(); strings.Contains(out, "malformed") {
		t.Fatalf("blank and comment lines must not warn: %q", out)
	}
}

// A duplicate key ID is skipped, and the lines after it still load.
func TestParseAuthorizedKeys_DuplicateDoesNotStopLoading(t *testing.T) {
	t.Parallel()
	_, first := genPubKeyB64(t)
	_, second := genPubKeyB64(t)
	content := "ed25519 " + first + " one\ned25519 " + first + " dup\ned25519 " + second + " two\n"
	keys, err := parseAuthorizedKeys(writeKeyFile(t, content, 0o600))
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 {
		t.Fatalf("keys = %d, want 2: a duplicate must not end the load", len(keys))
	}
}

// ---- role option ----------------------------------------------------------

func TestParseKeyLine_RoleOption(t *testing.T) {
	t.Parallel()
	_, b64 := genPubKeyB64(t)

	valid := []struct{ name, line, wantRole, wantComment string }{
		{"no option is full", "ed25519 " + b64 + " c", RoleFull, "c"},
		{"readonly", "role=readonly ed25519 " + b64 + " monitor box", RoleReadonly, "monitor box"},
		{"readonly no comment", "role=readonly ed25519 " + b64, RoleReadonly, ""},
		{"explicit full", "role=full ed25519 " + b64 + " c", RoleFull, "c"},
		{"tab separated", "role=readonly\ted25519\t" + b64 + "\tc", RoleReadonly, "c"},
	}
	for _, tc := range valid {
		k, err := parseKeyLine(tc.line)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if k.Role != tc.wantRole || k.Comment != tc.wantComment || k.EffectiveRole() != tc.wantRole {
			t.Errorf("%s: role=%q comment=%q", tc.name, k.Role, k.Comment)
		}
	}

	bad := map[string]string{
		"unknown role":                 "role=admin ed25519 " + b64,
		"empty role":                   "role= ed25519 " + b64,
		"unknown option":               "command=ls ed25519 " + b64,
		"no value":                     "role ed25519 " + b64 + " =x",
		"duplicate":                    "role=readonly,role=full ed25519 " + b64,
		"empty element":                "role=readonly, ed25519 " + b64,
		"option only":                  "role=readonly",
		"option, no key":               "role=readonly ed25519",
		"case sensitive":               "role=Readonly ed25519 " + b64,
		"option after algo":            "ed25519 role=readonly " + b64,
		"option in comment":            "ed25519 " + b64 + " role=readonly",
		"option after text":            "ed25519 " + b64 + " monitor role=readonly",
		"full prefix, role in comment": "role=full ed25519 " + b64 + " role=readonly",
	}
	for name, line := range bad {
		if k, err := parseKeyLine(line); err == nil {
			t.Errorf("%s: parsed %+v, want an error", name, k)
		}
	}
	if (*AuthorizedKey)(nil).EffectiveRole() != RoleFull {
		t.Error("a nil key must read as full")
	}
}

func TestParseAuthorizedKeys_BadRoleLineSkipped(t *testing.T) {
	t.Parallel()
	pub1, b1 := genPubKeyB64(t)
	pub2, b2 := genPubKeyB64(t)
	path := writeKeyFile(t, "role=admin ed25519 "+b1+"\nrole=readonly ed25519 "+b2+"\n", 0o600)
	keys, err := parseAuthorizedKeys(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := keys[KeyIDForPublicKey(pub1)]; ok {
		t.Error("a line with an unknown role must be skipped, not loaded as full")
	}
	if k := keys[KeyIDForPublicKey(pub2)]; k == nil || k.Role != RoleReadonly {
		t.Errorf("readonly line not loaded: %+v", k)
	}
}

func TestKeyRegistry_ReloadCarriesRoles(t *testing.T) {
	t.Parallel()
	pub, b64 := genPubKeyB64(t)
	id := KeyIDForPublicKey(pub)
	path := writeKeyFile(t, "role=readonly ed25519 "+b64+" a\n", 0o600)
	r := NewKeyRegistry(path)
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	role := func() string {
		k, ok := r.LookupByID(id)
		if !ok {
			t.Fatal("key missing")
		}
		return k.EffectiveRole()
	}
	if role() != RoleReadonly {
		t.Fatalf("role = %q after load", role())
	}
	if err := os.WriteFile(path, []byte("ed25519 "+b64+" a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Load(); err != nil || role() != RoleFull {
		t.Fatalf("role after reload dropping the option = %q, %v", role(), err)
	}
	if err := os.WriteFile(path, []byte("role=readonly ed25519 "+b64+" a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Load(); err != nil || role() != RoleReadonly {
		t.Fatalf("role after reload adding the option = %q, %v", role(), err)
	}
}

func TestOverlayRotationKeys_InheritsRole(t *testing.T) {
	t.Parallel()
	rootPub, _ := genPubKeyB64(t)
	nextPub, _ := genPubKeyB64(t)
	rootID := KeyIDForPublicKey(rootPub)
	roots := map[string]*AuthorizedKey{rootID: {KeyID: rootID, PubKey: rootPub, Role: RoleReadonly}}
	merged, err := overlayRotationKeys(roots, map[string]rotationKeys{rootID: {Current: nextPub}})
	if err != nil {
		t.Fatal(err)
	}
	k := merged[KeyIDForPublicKey(nextPub)]
	if k == nil || k.Role != RoleReadonly {
		t.Fatalf("rotated key = %+v, want the root's readonly role", k)
	}
}
