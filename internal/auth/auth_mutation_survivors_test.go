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

// The canonical message builders size their buffer from the field lengths. A
// wrong sign in that sum makes the capacity negative for inputs where one
// field dwarfs the rest, and make panics. Each case puts nearly all the bytes
// in one field, or none in any, and checks the exact message.
func TestCanonicalMessageSizingHandlesLopsidedFields(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("x", 300)
	const ts = int64(1700000000)
	for _, tc := range []struct {
		name                                   string
		agent, method, target, bodyHash, nonce string
	}{
		{name: "all empty"},
		{name: "long agent", agent: big},
		{name: "long method", method: big},
		{name: "long target", target: big},
		{name: "long body hash", bodyHash: big},
		{name: "long nonce", nonce: big},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wantV2 := tc.method + "\n" + tc.target + "\n" + tc.bodyHash + "\n1700000000\n" + tc.nonce
			if got := string(CanonicalMessage(tc.method, tc.target, tc.bodyHash, ts, tc.nonce)); got != wantV2 {
				t.Errorf("CanonicalMessage = %q, want %q", got, wantV2)
			}
			wantV3 := signatureV3Domain + "\n" + tc.agent + "\n" + wantV2
			if got := string(CanonicalMessageV3(tc.agent, tc.method, tc.target, tc.bodyHash, ts, tc.nonce)); got != wantV3 {
				t.Errorf("CanonicalMessageV3 = %q, want %q", got, wantV3)
			}
		})
	}
}
