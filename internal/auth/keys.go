// SPDX-License-Identifier: MIT

// Package auth implements Ed25519 per-client key authentication for Portwing.
// It provides a key registry loaded from an authorized_keys file (Model B),
// a nonce LRU for replay protection, and request verification helpers.
package auth

import (
	"bufio"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"
)

// AuthorizedKey represents a single entry in the authorized_keys file.
type AuthorizedKey struct {
	// KeyID is hex(SHA-256(raw 32-byte pubkey)[:8]).
	KeyID string
	// PubKey is the raw 32-byte Ed25519 public key.
	PubKey []byte
	// Comment is the optional comment text from the authorized_keys line.
	Comment string
	// Role is RoleFull or RoleReadonly. A line with no role option is full.
	Role string
}

// Key roles. RoleFull is the whole Standard-mode API and is what a line with
// no role option gets. RoleReadonly is the default-deny read-only allowlist
// the server enforces for MCP clients, scripts and monitors.
const (
	RoleFull     = "full"
	RoleReadonly = "readonly"
)

// EffectiveRole returns the key's role, treating an unset one as RoleFull.
func (k *AuthorizedKey) EffectiveRole() string {
	if k == nil || k.Role == "" {
		return RoleFull
	}
	return k.Role
}

// KeyRegistry holds the in-memory map of authorized Ed25519 public keys,
// loaded from an authorized_keys file. It is safe for concurrent use.
type KeyRegistry struct {
	mu       sync.RWMutex
	keys     map[string]*AuthorizedKey // keyed by KeyID
	filePath string
	roots    map[string]*AuthorizedKey
	rotation *rotationStore
	policy   SignaturePolicy
}

// NewKeyRegistry creates a KeyRegistry that will load keys from filePath.
// Call Load to populate it. filePath may be empty, in which case the registry
// is permanently empty (no ed25519 auth configured).
func NewKeyRegistry(filePath string) *KeyRegistry {
	return &KeyRegistry{
		keys:     make(map[string]*AuthorizedKey),
		filePath: filePath,
	}
}

// Load reads the authorized_keys file and replaces the in-memory key map.
// It logs keys that were added or removed relative to the previous load.
// If filePath is empty, Load is a no-op (returns nil).
//
// With managed rotation enabled, a failure to persist the pruned rotation
// state is returned (wrapping ErrRotationStatePersist) after the new key set
// has been applied. Revocation never waits on the disk: a removed root and its
// managed keys stop authenticating even when the state file can't be written.
// The write is retried on the next Load.
func (r *KeyRegistry) Load() error {
	if r.filePath == "" {
		return nil
	}

	r.mu.Lock()
	newKeys, err := parseAuthorizedKeys(r.filePath)
	if err != nil {
		r.mu.Unlock()
		return err
	}
	roots := newKeys
	var pruneErr error
	if r.rotation != nil {
		newKeys, err = overlayRotationKeys(roots, r.rotation.keys)
		if err != nil {
			r.mu.Unlock()
			return err
		}
		pruneErr = r.pruneRotationRoots(roots)
	}
	old := r.keys
	r.roots = roots
	r.keys = newKeys
	r.mu.Unlock()

	// Log additions/removals.
	for id, k := range newKeys {
		if _, existed := old[id]; !existed {
			slog.Info("ed25519 key added", "key_id", id, "comment", k.Comment)
		}
	}
	for id, k := range old {
		if _, exists := newKeys[id]; !exists {
			slog.Info("ed25519 key removed", "key_id", id, "comment", k.Comment)
		}
	}

	if pruneErr != nil {
		slog.Error("rotation state could not be saved after removing roots; removed keys are revoked in memory and the write will be retried on the next reload",
			"error", pruneErr)
	}
	return pruneErr
}

// LookupByID returns the AuthorizedKey for the given key ID, or (nil, false)
// if no such key is registered.
func (r *KeyRegistry) LookupByID(keyID string) (*AuthorizedKey, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	k, ok := r.keys[keyID]
	return k, ok
}

// Len returns the number of registered keys.
func (r *KeyRegistry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.keys)
}

// parseAuthorizedKeys reads an authorized_keys file and returns the parsed
// key map. It requires a regular file and rejects unsafe Unix permissions.
func parseAuthorizedKeys(path string) (map[string]*AuthorizedKey, error) {
	f, err := openCredentialFile(path, "authorized_keys")
	if err != nil {
		return nil, err
	}
	defer f.Close()

	keys := make(map[string]*AuthorizedKey)
	scanner := bufio.NewScanner(f)
	lineNum := 0

	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())

		// Skip blank lines and comments.
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		key, err := parseKeyLine(line)
		if err != nil {
			slog.Warn("authorized_keys: skipping malformed line",
				"file", path, "line", lineNum, "error", err)
			continue
		}

		if _, dup := keys[key.KeyID]; dup {
			slog.Warn("authorized_keys: duplicate key ID, keeping first occurrence",
				"file", path, "line", lineNum, "key_id", key.KeyID)
			continue
		}

		keys[key.KeyID] = key
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("reading authorized_keys %q: %w", path, err)
	}

	return keys, nil
}

// parseKeyOptions parses the optional leading options field of an
// authorized_keys line: comma-separated name=value pairs, like OpenSSH's
// options prefix. The only option is role=full|readonly. An unknown option, an
// unknown role, a repeated option or an empty element is an error.
func parseKeyOptions(field string) (string, error) {
	role := ""
	for _, opt := range strings.Split(field, ",") {
		name, value, ok := strings.Cut(opt, "=")
		if !ok || name == "" {
			return "", fmt.Errorf("malformed option %q (want name=value)", opt)
		}
		if name != "role" {
			return "", fmt.Errorf("unknown option %q", name)
		}
		if role != "" {
			return "", fmt.Errorf("duplicate option %q", name)
		}
		switch value {
		case RoleFull, RoleReadonly:
			role = value
		default:
			return "", fmt.Errorf("unknown role %q (want %q or %q)", value, RoleFull, RoleReadonly)
		}
	}
	return role, nil
}

// parseKeyLine parses a single non-blank, non-comment line from an
// authorized_keys file. Format:
// "[role=full|readonly] ed25519 <base64-pubkey> [comment]"
func parseKeyLine(line string) (*AuthorizedKey, error) {
	parts := strings.Fields(line)
	role := RoleFull
	// The algorithm is never spelled with "=", so a first field that has one is
	// the options prefix.
	if len(parts) > 0 && strings.Contains(parts[0], "=") {
		var err error
		if role, err = parseKeyOptions(parts[0]); err != nil {
			return nil, err
		}
		parts = parts[1:]
	}
	if len(parts) < 2 {
		return nil, fmt.Errorf("too few fields")
	}

	algo := parts[0]
	if algo != "ed25519" {
		return nil, fmt.Errorf("unsupported algorithm %q (only ed25519 is accepted)", algo)
	}

	raw, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("base64 decode failed: %w", err)
	}

	if len(raw) != 32 {
		return nil, fmt.Errorf("invalid key length: got %d bytes, want 32", len(raw))
	}

	// Options go in front of the algorithm. A "role=" written after the key
	// would otherwise be read as comment text and the key would load as full,
	// so refuse the line.
	for _, f := range parts[2:] {
		if strings.HasPrefix(f, "role=") {
			return nil, fmt.Errorf("option %q must come before the algorithm, not in the comment", f)
		}
	}

	comment := ""
	if len(parts) > 2 {
		comment = strings.Join(parts[2:], " ")
	}

	keyID := KeyIDForPublicKey(ed25519.PublicKey(raw))

	return &AuthorizedKey{
		KeyID:   keyID,
		PubKey:  raw,
		Comment: comment,
		Role:    role,
	}, nil
}

func openCredentialFile(path, kind string) (*os.File, error) {
	// #nosec G304 -- credential paths are explicit operator configuration.
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening %s %q: %w", kind, path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat opened %s %q: %w", kind, path, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%s %q is not a regular file (mode %s)", kind, path, info.Mode())
	}
	if err := validateCredentialPermissions(path, kind, info.Mode(), true); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func validateCredentialPermissions(path, kind string, mode os.FileMode, allowGroupRead bool) error {
	if runtime.GOOS == "windows" {
		return nil
	}

	mode = mode.Perm()
	safeModes := "0600"
	if allowGroupRead {
		safeModes = "0600 or 0640"
	}
	switch {
	case mode&0o004 != 0:
		return fmt.Errorf("%s %q is world-readable (mode %04o): restrict permissions to %s before loading", kind, path, mode, safeModes)
	case mode&0o022 != 0:
		return fmt.Errorf("%s %q is group/world-writable (mode %04o): restrict permissions to %s before loading", kind, path, mode, safeModes)
	case !allowGroupRead && mode&0o040 != 0:
		return fmt.Errorf("%s %q is group-readable (mode %04o): restrict permissions to 0600, or set ALLOW_GROUP_READABLE_SECRETS=true for a group-readable mount", kind, path, mode)
	default:
		return nil
	}
}
