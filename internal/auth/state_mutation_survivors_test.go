// SPDX-License-Identifier: MIT

package auth

import (
	"crypto/ed25519"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A managed edge credential file of exactly 64 KiB loads and one byte more is
// refused. Leading padding keeps the JSON valid at the limit.
func TestEdgeRotation_StateFileSizeBoundary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		size    int
		wantErr bool
	}{
		{"one byte under", 65535, false},
		{"exactly 64 KiB", 65536, false},
		{"one byte over", 65537, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			file, dir, _ := edgeRotationFixture(t)
			r, err := NewEdgeKeyRotation(file, dir)
			if err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(r.state)
			if err != nil {
				t.Fatal(err)
			}
			if len(body) >= tc.size {
				t.Fatalf("state is %d bytes, too big to pad to %d", len(body), tc.size)
			}
			data := append([]byte(strings.Repeat(" ", tc.size-len(body))), body...)
			if err := os.WriteFile(r.path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err = NewEdgeKeyRotation(file, dir)
			if (err != nil) != tc.wantErr {
				t.Fatalf("NewEdgeKeyRotation with a %d byte state file: err = %v, wantErr %v", tc.size, err, tc.wantErr)
			}
			if tc.wantErr && !strings.Contains(err.Error(), "exceed") {
				t.Fatalf("err = %v, want the size refusal", err)
			}
		})
	}
}

// The malformed-line warning names the physical line, counting blanks and
// comments before it.
func TestParseAuthorizedKeys_WarningCarriesLineNumber(t *testing.T) {
	logs := captureSlog(t)
	pub := make(ed25519.PublicKey, 32)
	binary.LittleEndian.PutUint64(pub, 7)
	path := filepath.Join(t.TempDir(), "authorized_keys")
	content := "# header\n\n" + "ed25519 notbase64!!! first\n" + AuthorizedKeyLine(pub, "ok") + "\n" + "ed25519 short\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := parseAuthorizedKeys(path)
	if err != nil || len(keys) != 1 {
		t.Fatalf("parseAuthorizedKeys = %d keys, %v", len(keys), err)
	}
	out := logs()
	for _, want := range []string{"line=3", "line=5"} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q: %q", want, out)
		}
	}
}

// An authorized_keys comment is whatever follows the key, and a key without one
// has an empty comment.
func TestParseKeyLine_CommentBoundary(t *testing.T) {
	t.Parallel()
	pub := make(ed25519.PublicKey, 32)
	binary.LittleEndian.PutUint64(pub, 9)
	base := strings.Fields(AuthorizedKeyLine(pub, ""))
	for _, tc := range []struct {
		line string
		want string
	}{
		{strings.Join(base[:2], " "), ""},
		{strings.Join(base[:2], " ") + " one", "one"},
		{strings.Join(base[:2], " ") + " one two", "one two"},
	} {
		key, err := parseKeyLine(tc.line)
		if err != nil {
			t.Fatalf("parseKeyLine(%q): %v", tc.line, err)
		}
		if key.Comment != tc.want {
			t.Errorf("comment for %q = %q, want %q", tc.line, key.Comment, tc.want)
		}
	}
}

// With nothing changed on disk, a read of the lock list is one stat and no
// re-read. A change that alters the size is picked up even when the modtime
// and inode are the same; the same size with the same modtime and inode is the
// one thing the cheap check cannot see, and it does not re-read either.
// Not parallel: it swaps readRotationState.
func TestSignatureLocks_RefreshFastPathChecksSize(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, SignatureLocksFileName)
	locks, err := OpenSignatureLocks(dir)
	if err != nil {
		t.Fatal(err)
	}
	const keyA, keyB, keyC = "aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb", "cccccccccccccccc"
	if _, err := locks.Lock(keyA, lockTestTime); err != nil {
		t.Fatal(err)
	}

	reads := 0
	orig := readRotationState
	t.Cleanup(func() { readRotationState = orig })
	readRotationState = func(r io.Reader) ([]byte, error) {
		reads++
		return orig(r)
	}
	ids := func() string {
		var out []string
		for _, l := range locks.List() {
			out = append(out, l.KeyID)
		}
		return strings.Join(out, ",")
	}

	if got := ids(); got != keyA || reads != 0 {
		t.Fatalf("unchanged file: ids = %q, reads = %d; want %q, 0", got, reads, keyA)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	mtime := info.ModTime()
	rewrite := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	stamp := lockTestTime.UTC().Format(time.RFC3339)
	lockJSON := func(keys ...string) string {
		var parts []string
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%q:%q", k, stamp))
		}
		return `{"version":1,"locks":{` + strings.Join(parts, ",") + `}}`
	}

	// Same inode and modtime, different size.
	rewrite(lockJSON(keyA, keyB))
	if got := ids(); got != keyA+","+keyB || reads != 1 {
		t.Fatalf("size change: ids = %q, reads = %d; want %q, 1", got, reads, keyA+","+keyB)
	}
	// Same inode, modtime and size.
	rewrite(lockJSON(keyA, keyC))
	if got := ids(); got != keyA+","+keyB || reads != 1 {
		t.Fatalf("same size: ids = %q, reads = %d; want %q, 1", got, reads, keyA+","+keyB)
	}
}

// A rotation state of exactly the size cap is persisted, and one byte more is
// refused. The fixture pads the state with whole entries until the state after
// the rotation is the target size.
func TestRotation_StateSizeBoundary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		target  int
		wantErr bool
	}{
		{"exactly the cap", maxRotationStateBytes, false},
		{"just over the cap", maxRotationStateBytes + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRotationFixture(t)
			oldID := KeyIDForPublicKey(f.old)
			// After PrepareRotation the target root holds a current and a pending
			// key. Fillers are either plain (current only) or carry a pending key,
			// which gives two entry sizes and so every total that is reachable.
			filler := func(i int, pending bool) (string, rotationKeys) {
				cur := make(ed25519.PublicKey, 32)
				binary.LittleEndian.PutUint64(cur, uint64(i+1000))
				keys := rotationKeys{Current: cur}
				if pending {
					pend := make(ed25519.PublicKey, 32)
					binary.LittleEndian.PutUint64(pend, uint64(i+5_000_000))
					keys.Pending = pend
				}
				return KeyIDForPublicKey(cur), keys
			}
			sizeOf := func(plain, withPending int) int {
				state := rotationState{Version: 1, Keys: map[string]rotationKeys{
					oldID: {Current: f.old, Pending: f.next},
				}}
				for i := 0; i < plain+withPending; i++ {
					id, keys := filler(i, i < withPending)
					state.Keys[id] = keys
				}
				data, _ := json.Marshal(state)
				return len(data)
			}
			entry := sizeOf(1, 0)
			base := sizeOf(0, 0)
			plainSize := entry - base
			// The entry sizes are not coprime with one byte, so "just over" is the
			// smallest reachable size above the cap.
			withPending := -1
			plain := -1
			target := tc.target
			for ; withPending < 0 && target < tc.target+plainSize; target++ {
				for p := 0; p < plainSize && withPending < 0; p++ {
					size := sizeOf(0, p)
					if rest := target - size; rest >= 0 && rest%plainSize == 0 {
						withPending, plain = p, rest/plainSize
					}
				}
			}
			if withPending < 0 {
				t.Fatalf("no fixture reaches %d bytes or just above", tc.target)
			}
			// The persisted starting state has the target root with no pending key
			// and the fillers as they will be, so only the rotation's own pending
			// key is added by the call under test.
			start := rotationState{Version: 1, Keys: map[string]rotationKeys{oldID: {Current: f.old}}}
			var roots strings.Builder
			roots.WriteString(AuthorizedKeyLine(f.old, "target") + "\n")
			roots.WriteString(AuthorizedKeyLine(f.other, "independent") + "\n")
			for i := 0; i < plain+withPending; i++ {
				id, keys := filler(i, i < withPending)
				start.Keys[id] = keys
				roots.WriteString(AuthorizedKeyLine(keys.Current, "fleet") + "\n")
			}
			data, err := json.Marshal(start)
			if err != nil {
				t.Fatal(err)
			}
			if len(data) > maxRotationStateBytes {
				t.Fatalf("starting state is %d bytes, over the cap", len(data))
			}
			if err := os.WriteFile(f.path, []byte(roots.String()), 0o600); err != nil {
				t.Fatal(err)
			}
			statePath := filepath.Join(f.dir, "authorized-rotation.json")
			if err := os.WriteFile(statePath, data, 0o600); err != nil {
				t.Fatal(err)
			}
			r := NewKeyRegistry(f.path)
			if err := r.EnableRotation(f.dir); err != nil {
				t.Fatal(err)
			}
			if err := r.Load(); err != nil {
				t.Fatal(err)
			}
			_, err = r.PrepareRotation(oldID, f.next)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "exceeds") {
					t.Fatalf("PrepareRotation at %d bytes: %v, want the size refusal", tc.target, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("PrepareRotation at exactly the cap: %v", err)
			}
			after, err := os.ReadFile(statePath)
			if err != nil || len(after) != maxRotationStateBytes {
				t.Fatalf("persisted state = %d bytes, %v; want exactly %d", len(after), err, maxRotationStateBytes)
			}
		})
	}
}
