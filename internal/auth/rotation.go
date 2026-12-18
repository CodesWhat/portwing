// SPDX-License-Identifier: MIT

package auth

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

var (
	ErrRotationDisabled  = errors.New("managed key rotation is disabled")
	ErrRotationForbidden = errors.New("key cannot perform this rotation operation")
	ErrRotationConflict  = errors.New("a different replacement key is already pending")
	ErrRotationInvalid   = errors.New("invalid replacement key")

	// ErrRotationStatePersist marks a reload that applied its key set but
	// couldn't write the pruned rotation state to disk.
	ErrRotationStatePersist = errors.New("persisting removed rotation roots")
)

type rotationStateFile interface {
	Write([]byte) (int, error)
	Sync() error
	Close() error
	Name() string
}

var createRotationStateFile = func(dir, pattern string) (rotationStateFile, error) {
	return os.CreateTemp(dir, pattern)
}

var syncRotationDirectory = (*os.File).Sync
var readRotationState = io.ReadAll

const maxRotationStateBytes = 1024 * 1024

type RotationStatus struct {
	RootKeyID    string `json:"root_key_id"`
	CurrentKeyID string `json:"current_key_id"`
	PendingKeyID string `json:"pending_key_id,omitempty"`
}

type rotationKeys struct {
	Current ed25519.PublicKey `json:"current"`
	Pending ed25519.PublicKey `json:"pending,omitempty"`
}

type rotationState struct {
	Version int                     `json:"version"`
	Keys    map[string]rotationKeys `json:"keys"`
}

type rotationStore struct {
	path string
	keys map[string]rotationKeys
	// unsaved is set when keys was pruned in memory but the write failed, so
	// the next Load retries even if nothing else differs.
	unsaved bool
}

func (r *KeyRegistry) EnableRotation(dir string) error {
	if r.filePath == "" {
		return fmt.Errorf("managed rotation requires an authorized_keys file")
	}
	if err := PrepareRotationDirectory(dir); err != nil {
		return err
	}
	store := &rotationStore{path: filepath.Join(dir, "authorized-rotation.json"), keys: make(map[string]rotationKeys)}
	f, err := openCredentialFile(store.path, "rotation state")
	if err == nil {
		defer f.Close()
		data, readErr := readRotationState(io.LimitReader(f, maxRotationStateBytes+1))
		if readErr != nil {
			return fmt.Errorf("reading rotation state: %w", readErr)
		}
		if len(data) > maxRotationStateBytes {
			return fmt.Errorf("rotation state exceeds %d bytes", maxRotationStateBytes)
		}
		var state rotationState
		if err := json.Unmarshal(data, &state); err != nil {
			return fmt.Errorf("decoding rotation state: %w", err)
		}
		if state.Version != 1 || state.Keys == nil {
			return fmt.Errorf("unsupported rotation state")
		}
		if err := syncRotationStateDirectory(dir); err != nil {
			return err
		}
		store.keys = state.Keys
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rotation != nil {
		return fmt.Errorf("managed rotation is already configured")
	}
	r.rotation = store
	return nil
}

func (r *KeyRegistry) pruneRotationRoots(roots map[string]*AuthorizedKey) error {
	retained := make(map[string]rotationKeys, len(r.rotation.keys))
	for root, keys := range r.rotation.keys {
		if roots[root] != nil {
			retained[root] = keys
		}
	}
	if len(retained) == len(r.rotation.keys) && !r.rotation.unsaved {
		return nil
	}
	// Prune in memory first so a removed root can't come back through a later
	// reload that re-adds it while the state file is still stale.
	r.rotation.keys = retained
	data, _ := json.Marshal(rotationState{Version: 1, Keys: retained})
	if err := WriteRotationState(r.rotation.path, data); err != nil {
		r.rotation.unsaved = true
		return fmt.Errorf("%w: %w", ErrRotationStatePersist, err)
	}
	r.rotation.unsaved = false
	return nil
}

func PrepareRotationDirectory(dir string) error {
	if dir == "" {
		return fmt.Errorf("rotation directory must not be empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating rotation directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("checking rotation directory: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return fmt.Errorf("rotation directory must be a directory with mode 0700")
	}
	return nil
}

func (r *KeyRegistry) RotationStatus(caller string) (RotationStatus, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	root, keys, err := r.rotationForCaller(caller)
	return rotationStatus(root, keys), err
}

func (r *KeyRegistry) rotationForCaller(caller string) (string, rotationKeys, error) {
	if r.rotation == nil {
		return "", rotationKeys{}, ErrRotationDisabled
	}
	for root, bootstrap := range r.roots {
		keys, ok := r.rotation.keys[root]
		if !ok {
			keys.Current = ed25519.PublicKey(bootstrap.PubKey)
		}
		if KeyIDForPublicKey(keys.Current) == caller || (len(keys.Pending) != 0 && KeyIDForPublicKey(keys.Pending) == caller) {
			return root, keys, nil
		}
	}
	return "", rotationKeys{}, ErrRotationForbidden
}

func rotationStatus(root string, keys rotationKeys) RotationStatus {
	status := RotationStatus{RootKeyID: root}
	if len(keys.Current) != 0 {
		status.CurrentKeyID = KeyIDForPublicKey(keys.Current)
	}
	if len(keys.Pending) != 0 {
		status.PendingKeyID = KeyIDForPublicKey(keys.Pending)
	}
	return status
}

func (r *KeyRegistry) PrepareRotation(caller string, replacement ed25519.PublicKey) (RotationStatus, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	root, keys, err := r.rotationForCaller(caller)
	if err != nil {
		return RotationStatus{}, err
	}
	if caller != KeyIDForPublicKey(keys.Current) {
		return RotationStatus{}, ErrRotationForbidden
	}
	if len(replacement) != ed25519.PublicKeySize {
		return RotationStatus{}, ErrRotationInvalid
	}
	nextID := KeyIDForPublicKey(replacement)
	if len(keys.Pending) != 0 {
		if KeyIDForPublicKey(keys.Pending) == nextID {
			return rotationStatus(root, keys), nil
		}
		return RotationStatus{}, ErrRotationConflict
	}
	if _, ok := r.keys[nextID]; ok {
		return RotationStatus{}, ErrRotationInvalid
	}
	if _, ok := r.roots[nextID]; ok {
		return RotationStatus{}, ErrRotationInvalid
	}
	keys.Pending = append(ed25519.PublicKey(nil), replacement...)
	return r.persistRotation(root, keys)
}

func (r *KeyRegistry) CommitRotation(caller string) (RotationStatus, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	root, keys, err := r.rotationForCaller(caller)
	if err != nil {
		return RotationStatus{}, err
	}
	if len(keys.Pending) == 0 {
		return rotationStatus(root, keys), nil
	}
	if caller != KeyIDForPublicKey(keys.Pending) {
		return RotationStatus{}, ErrRotationForbidden
	}
	keys.Current, keys.Pending = keys.Pending, nil
	return r.persistRotation(root, keys)
}

func (r *KeyRegistry) AbortRotation(caller string) (RotationStatus, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	root, keys, err := r.rotationForCaller(caller)
	if err != nil {
		return RotationStatus{}, err
	}
	if caller != KeyIDForPublicKey(keys.Current) {
		return RotationStatus{}, ErrRotationForbidden
	}
	if len(keys.Pending) == 0 {
		return rotationStatus(root, keys), nil
	}
	keys.Pending = nil
	return r.persistRotation(root, keys)
}

func (r *KeyRegistry) persistRotation(root string, keys rotationKeys) (RotationStatus, error) {
	updated := make(map[string]rotationKeys, len(r.rotation.keys)+1)
	for id, value := range r.rotation.keys {
		updated[id] = value
	}
	updated[root] = keys
	merged, err := overlayRotationKeys(r.roots, updated)
	if err != nil {
		return RotationStatus{}, err
	}
	data, _ := json.Marshal(rotationState{Version: 1, Keys: updated})
	if len(data) > maxRotationStateBytes {
		return RotationStatus{}, fmt.Errorf("rotation state exceeds %d bytes", maxRotationStateBytes)
	}
	if err := WriteRotationState(r.rotation.path, data); err != nil {
		return RotationStatus{}, err
	}
	r.rotation.keys = updated
	r.rotation.unsaved = false
	r.keys = merged
	return rotationStatus(root, keys), nil
}

func overlayRotationKeys(roots map[string]*AuthorizedKey, rotations map[string]rotationKeys) (map[string]*AuthorizedKey, error) {
	merged := make(map[string]*AuthorizedKey, len(roots)+len(rotations))
	for id, key := range roots {
		merged[id] = key
	}
	for root, keys := range rotations {
		id, err := hex.DecodeString(root)
		if err != nil || len(id) != 8 || len(keys.Current) != ed25519.PublicKeySize || (len(keys.Pending) != 0 && len(keys.Pending) != ed25519.PublicKeySize) {
			return nil, fmt.Errorf("invalid persisted rotation for root %q", root)
		}
		if roots[root] == nil {
			continue
		}
		delete(merged, root)
	}
	for root, keys := range rotations {
		if roots[root] == nil {
			continue
		}
		for _, pub := range []ed25519.PublicKey{keys.Current, keys.Pending} {
			if len(pub) == 0 {
				continue
			}
			id := KeyIDForPublicKey(pub)
			if (roots[id] != nil && id != root) || merged[id] != nil {
				return nil, fmt.Errorf("rotation key %s conflicts with another authorized key", id)
			}
			merged[id] = &AuthorizedKey{KeyID: id, PubKey: pub, Comment: "managed:" + root, Role: roots[root].Role}
		}
	}
	return merged, nil
}

func WriteRotationState(path string, data []byte) error {
	return writeFileVia(path, data, ".rotation-", func(tmp, dst string) error {
		if err := os.Rename(tmp, dst); err != nil {
			return fmt.Errorf("replacing rotation state: %w", err)
		}
		return nil
	})
}

func syncRotationStateDirectory(path string) error {
	// #nosec G304 -- the rotation directory is explicit operator configuration.
	dir, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("opening rotation directory for sync: %w", err)
	}
	defer dir.Close()
	if err := syncRotationDirectory(dir); err != nil {
		return fmt.Errorf("syncing rotation directory: %w", err)
	}
	return nil
}
