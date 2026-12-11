// SPDX-License-Identifier: MIT

package auth

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fuzzRotationRoot is one authorized_keys root the rotation fuzz target loads.
type fuzzRotationRoot struct {
	pub  ed25519.PublicKey
	id   string
	role string
}

// fuzzRotationRoots returns the three roots every execution uses. Their keys
// come from fixed seeds, so a corpus entry that names a root ID means the same
// thing on every run.
func fuzzRotationRoots() []fuzzRotationRoot {
	var roots []fuzzRotationRoot
	for i, role := range []string{RoleFull, RoleReadonly, RoleFull} {
		seed := bytes.Repeat([]byte{byte('A' + i)}, ed25519.SeedSize)
		pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
		roots = append(roots, fuzzRotationRoot{pub: pub, id: KeyIDForPublicKey(pub), role: role})
	}
	return roots
}

// fuzzRotationKeysFile renders the roots as an authorized_keys file. Only the
// first two are present when withThird is false, so the third is a root the
// state file can name but the root set does not allow.
func fuzzRotationKeysFile(roots []fuzzRotationRoot, withThird bool) []byte {
	var b strings.Builder
	for i, r := range roots {
		if i == 2 && !withThird {
			break
		}
		b.WriteString("role=" + r.role + " ed25519 " + base64.StdEncoding.EncodeToString(r.pub) + " root" + string(rune('A'+i)) + "\n")
	}
	return []byte(b.String())
}

// fuzzRotationLoad builds a registry over the roots, enables managed rotation
// on a state directory holding state, and loads the keys. It reports whether
// each step failed.
func fuzzRotationLoad(t *testing.T, state []byte, withThird bool) (reg *KeyRegistry, enableErr, loadErr error) {
	t.Helper()
	tmp := t.TempDir()
	keysPath := filepath.Join(tmp, "authorized_keys")
	if err := os.WriteFile(keysPath, fuzzRotationKeysFile(fuzzRotationRoots(), withThird), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, "rotation")
	if err := PrepareRotationDirectory(dir); err != nil {
		t.Fatal(err)
	}
	if state != nil {
		if err := os.WriteFile(filepath.Join(dir, "authorized-rotation.json"), state, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reg = NewKeyRegistry(keysPath)
	enableErr = reg.EnableRotation(dir)
	if enableErr != nil {
		return reg, enableErr, nil
	}
	return reg, nil, reg.Load()
}

// FuzzLoadRotationState writes arbitrary bytes as the managed-rotation state
// file and loads them through EnableRotation and Load, the path the agent takes
// at startup and on SIGHUP. The file is untrusted input and the authorized_keys
// root set is the authority, so the target checks that:
//
//   - loading never panics;
//   - a failed EnableRotation leaves rotation off, and a failed Load leaves no
//     key registered;
//   - every registered key is either an authorized_keys root with no rotation
//     state, or a managed key whose comment names a root that is present, whose
//     role is that root's role, and whose public key is that root's current or
//     pending key in the file;
//   - a root with rotation state is never registered under its own bootstrap
//     key unless that key is the state's current or pending key, so a retired
//     root cannot authenticate;
//   - a root absent from the root set has no managed key and no state kept;
//   - loading the same bytes twice registers the same keys.
func FuzzLoadRotationState(f *testing.F) {
	roots := fuzzRotationRoots()
	rootA, rootB, rootC := roots[0].id, roots[1].id, roots[2].id
	newKey := func(n byte) string {
		seed := bytes.Repeat([]byte{n}, ed25519.SeedSize)
		return base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey))
	}
	b64 := func(pub ed25519.PublicKey) string { return base64.StdEncoding.EncodeToString(pub) }

	f.Add([]byte(nil))
	f.Add([]byte(""))
	f.Add([]byte("{"))
	f.Add([]byte("null"))
	f.Add([]byte("[]"))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"version":1}`))
	f.Add([]byte(`{"version":1,"keys":null}`))
	f.Add([]byte(`{"version":1,"keys":{}}`))
	f.Add([]byte(`{"version":2,"keys":{}}`))
	f.Add([]byte(`{"version":-1,"keys":{}}`))
	f.Add([]byte(`{"version":9223372036854775808,"keys":{}}`))
	f.Add([]byte(`{"version":"1","keys":[]}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootA + `":{"current":"` + newKey('Z') + `"`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootA + `":{"current":"` + newKey('Z') + `"}}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootA + `":{"current":"` + newKey('Z') + `","pending":"` + newKey('Y') + `"}}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootA + `":{"current":"` + b64(roots[0].pub) + `","pending":"` + newKey('Y') + `"}}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootA + `":{"current":"` + b64(roots[1].pub) + `"}}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootA + `":{"current":"` + newKey('Z') + `"},"` + rootB + `":{"current":"` + newKey('Y') + `"}}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootC + `":{"current":"` + newKey('Z') + `"}}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootC + `":{"current":"` + b64(roots[0].pub) + `"}}}`))
	f.Add([]byte(`{"version":1,"keys":{"0123456789abcdef":{"current":"` + newKey('Z') + `"}}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootA + `":{"current":""}}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootA + `":{"current":"AAAA"}}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootA + `":{"current":"not base64!"}}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootA + `":{"current":12345}}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootA + `":{"current":[1,2,3]}}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootA + `":null}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootA + `":{}}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootA + `":{"current":"` + newKey('Z') + `"},"` + rootA + `":{"current":"` + newKey('Y') + `"}}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootA + `":{"current":"` + newKey('Z') + `","current":"` + newKey('Y') + `"}}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + rootA + `":{"current":"` + newKey('Z') + `","extra":true}},"unknown":{"a":1}}`))
	f.Add([]byte(`{"version":1,"keys":{"` + strings.Repeat("a", 4096) + `":{"current":"` + newKey('Z') + `"}}}`))
	f.Add([]byte(`{"version":1,"keys":{"zzzzzzzzzzzzzzzz":{"current":"` + newKey('Z') + `"}}}`))
	for _, seed := range realRotationStateSeeds(f) {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		prevLog := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer slog.SetDefault(prevLog)

		for _, withThird := range []bool{false, true} {
			checkFuzzRotationLoad(t, data, withThird)
		}
	})
}

// fuzzKeySnapshot is the comparable form of a registered key.
type fuzzKeySnapshot struct {
	pub     string
	comment string
	role    string
}

func checkFuzzRotationLoad(t *testing.T, data []byte, withThird bool) {
	t.Helper()
	roots := fuzzRotationRoots()
	rootSet := make(map[string]fuzzRotationRoot)
	for i, r := range roots {
		if i == 2 && !withThird {
			break
		}
		rootSet[r.id] = r
	}

	// The oracle reads the file with the decoder the loader uses.
	var state rotationState
	stateOK := json.Unmarshal(data, &state) == nil && state.Version == 1 && state.Keys != nil

	reg, enableErr, loadErr := fuzzRotationLoad(t, data, withThird)
	if enableErr != nil {
		if reg.rotation != nil {
			t.Fatalf("EnableRotation failed (%v) but left rotation configured (file %q)", enableErr, data)
		}
		if reg.Len() != 0 {
			t.Fatalf("EnableRotation failed but keys are registered (file %q)", data)
		}
		return
	}
	if data != nil && !stateOK {
		t.Fatalf("EnableRotation accepted a file the format rejects (file %q)", data)
	}
	if loadErr != nil && !errors.Is(loadErr, ErrRotationStatePersist) && reg.Len() != 0 {
		t.Fatalf("Load failed (%v) but left keys registered (file %q)", loadErr, data)
	}

	snapshot := make(map[string]fuzzKeySnapshot)
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	for id, k := range reg.keys {
		if k == nil || k.KeyID != id || len(k.PubKey) != ed25519.PublicKeySize || KeyIDForPublicKey(ed25519.PublicKey(k.PubKey)) != id {
			t.Fatalf("registered key %q is malformed: %+v (file %q)", id, k, data)
		}
		if k.Role != RoleFull && k.Role != RoleReadonly {
			t.Fatalf("registered key %q has role %q (file %q)", id, k.Role, data)
		}
		snapshot[id] = fuzzKeySnapshot{pub: string(k.PubKey), comment: k.Comment, role: k.Role}

		if rootID, managed := strings.CutPrefix(k.Comment, "managed:"); managed {
			root, ok := rootSet[rootID]
			if !ok {
				t.Fatalf("managed key %q names root %q that is not in the root set (file %q)", id, rootID, data)
			}
			if k.Role != root.role {
				t.Fatalf("managed key %q has role %q, root %q has %q (file %q)", id, k.Role, rootID, root.role, data)
			}
			entry, has := state.Keys[rootID]
			if !has {
				t.Fatalf("managed key %q has no state for root %q (file %q)", id, rootID, data)
			}
			if !bytes.Equal(k.PubKey, entry.Current) && !bytes.Equal(k.PubKey, entry.Pending) {
				t.Fatalf("managed key %q is neither the current nor the pending key of root %q (file %q)", id, rootID, data)
			}
			continue
		}
		root, ok := rootSet[id]
		if !ok {
			t.Fatalf("key %q is neither a root nor a managed key (file %q)", id, data)
		}
		if !bytes.Equal(k.PubKey, root.pub) {
			t.Fatalf("root key %q has a different public key than authorized_keys (file %q)", id, data)
		}
		if _, rotated := state.Keys[id]; rotated && stateOK {
			t.Fatalf("root %q has rotation state but its bootstrap key is still registered unmanaged (file %q)", id, data)
		}
	}

	if loadErr == nil {
		// Every root still authenticates through exactly its bootstrap key or
		// its managed replacements, and nothing is registered for a root that
		// is absent.
		for id, root := range rootSet {
			if _, rotated := state.Keys[id]; !rotated {
				if k, ok := reg.keys[id]; !ok || !bytes.Equal(k.PubKey, root.pub) {
					t.Fatalf("root %q without rotation state is not registered intact (file %q)", id, data)
				}
			}
		}
		if reg.rotation != nil {
			for id := range reg.rotation.keys {
				if _, ok := rootSet[id]; !ok {
					t.Fatalf("rotation state kept for absent root %q (file %q)", id, data)
				}
			}
		}
	}

	// A second load of the same bytes must register the same keys.
	reg2, enableErr2, loadErr2 := fuzzRotationLoad(t, data, withThird)
	if (enableErr != nil) != (enableErr2 != nil) || (loadErr != nil) != (loadErr2 != nil) {
		t.Fatalf("loading is not deterministic: %v/%v then %v/%v (file %q)", enableErr, loadErr, enableErr2, loadErr2, data)
	}
	snapshot2 := make(map[string]fuzzKeySnapshot)
	reg2.mu.RLock()
	defer reg2.mu.RUnlock()
	for id, k := range reg2.keys {
		snapshot2[id] = fuzzKeySnapshot{pub: string(k.PubKey), comment: k.Comment, role: k.Role}
	}
	if !reflect.DeepEqual(snapshot, snapshot2) {
		t.Fatalf("loading is not deterministic: %d keys then %d (file %q)", len(snapshot), len(snapshot2), data)
	}
}

// realRotationStateSeeds returns state files written by the real save paths: a
// prepared replacement, a committed one, an aborted one, and a second root.
func realRotationStateSeeds(f *testing.F) [][]byte {
	var seeds [][]byte
	roots := fuzzRotationRoots()
	tmp := f.TempDir()
	keysPath := filepath.Join(tmp, "authorized_keys")
	if err := os.WriteFile(keysPath, fuzzRotationKeysFile(roots, true), 0o600); err != nil {
		f.Fatal(err)
	}
	dir := filepath.Join(tmp, "rotation")
	if err := PrepareRotationDirectory(dir); err != nil {
		f.Fatal(err)
	}
	reg := NewKeyRegistry(keysPath)
	if err := reg.EnableRotation(dir); err != nil {
		f.Fatal(err)
	}
	if err := reg.Load(); err != nil {
		f.Fatal(err)
	}
	read := func() {
		if data, err := os.ReadFile(filepath.Join(dir, "authorized-rotation.json")); err == nil {
			seeds = append(seeds, data)
		}
	}
	next := func(n byte) ed25519.PublicKey {
		seed := bytes.Repeat([]byte{n}, ed25519.SeedSize)
		return ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	}
	step := func(_ RotationStatus, err error) {
		if err != nil {
			f.Fatal(err)
		}
		read()
	}
	replacement := next('R')
	step(reg.PrepareRotation(roots[0].id, replacement))
	step(reg.CommitRotation(KeyIDForPublicKey(replacement)))
	second := next('S')
	step(reg.PrepareRotation(KeyIDForPublicKey(replacement), second))
	step(reg.AbortRotation(KeyIDForPublicKey(replacement)))
	step(reg.PrepareRotation(roots[1].id, next('T')))
	step(reg.PrepareRotation(roots[2].id, next('U')))
	return seeds
}
