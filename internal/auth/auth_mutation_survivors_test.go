// SPDX-License-Identifier: MIT

package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A malformed option element, one with no "=" or an empty name, is refused as
// malformed. Falling through to the unknown-option refusal would still be an
// error, so the message is what tells the two apart.
func TestParseKeyOptionsMalformedElementIsReportedAsMalformed(t *testing.T) {
	t.Parallel()

	for _, field := range []string{"=full", "role=full,foo", "foo", "role=full,=readonly"} {
		_, err := parseKeyOptions(field)
		if err == nil {
			t.Fatalf("parseKeyOptions(%q) accepted", field)
		}
		if !strings.Contains(err.Error(), "malformed option") {
			t.Errorf("parseKeyOptions(%q) error = %q, want a malformed option refusal", field, err)
		}
	}
}

// A lock file replaced by another file of the same size and modification time
// is still a different file. The refresh keys on the file's identity as well as
// its size and mtime, so the replacement is read instead of skipped.
func TestSignatureLocks_RefreshReadsReplacementWithSameSizeAndMtime(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, SignatureLocksFileName)
	locks, err := OpenSignatureLocks(dir)
	if err != nil {
		t.Fatal(err)
	}
	const oldID, newID = "aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb"
	if _, err := locks.Lock(oldID, lockTestTime); err != nil {
		t.Fatal(err)
	}

	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	replacement := []byte(strings.ReplaceAll(string(data), oldID, newID))
	tmp := filepath.Join(dir, "replacement.tmp")
	if err := os.WriteFile(tmp, replacement, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Skip("filesystem did not give the replacement a new identity with the old size and mtime")
	}

	if _, locked := locks.LockedSince(newID); !locked {
		t.Fatal("the replacement file was not read: its lock is missing")
	}
	if _, locked := locks.LockedSince(oldID); locked {
		t.Fatal("the replaced file's lock is still held")
	}
}
