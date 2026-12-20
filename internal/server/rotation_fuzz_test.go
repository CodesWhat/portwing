// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/auth"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/protocol"
)

// rotFuzzKey is a key with a fixed seed, so every run of the fuzz body (and
// every replay of a saved input) starts from the same identities.
type rotFuzzKey struct {
	pub ed25519.PublicKey
	id  string
	b64 string
}

func newRotFuzzKey(seed byte) rotFuzzKey {
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize))
	pub := priv.Public().(ed25519.PublicKey)
	return rotFuzzKey{pub: pub, id: auth.KeyIDForPublicKey(pub), b64: base64.StdEncoding.EncodeToString(pub)}
}

// The two authorized_keys roots and the replacement keys a request can name.
var (
	rotFuzzRootA = newRotFuzzKey(1)
	rotFuzzRootB = newRotFuzzKey(2)
	rotFuzzNext1 = newRotFuzzKey(3)
	rotFuzzNext2 = newRotFuzzKey(4)
)

// rotFuzzHarness is one Server over a fresh authorized_keys file and rotation
// directory, built the way NewServer wires them, minus the Docker client the
// rotation handler never touches.
type rotFuzzHarness struct {
	s        *Server
	registry *auth.KeyRegistry
	stateDir string
}

func newRotFuzzHarness(t *testing.T, stage uint8) *rotFuzzHarness {
	t.Helper()
	dir := t.TempDir()
	keysFile := filepath.Join(dir, "authorized_keys")
	lines := "ed25519 " + rotFuzzRootA.b64 + " a\ned25519 " + rotFuzzRootB.b64 + " b\n"
	if err := os.WriteFile(keysFile, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(dir, "rotation")
	reg := auth.NewKeyRegistry(keysFile)
	if err := reg.EnableRotation(stateDir); err != nil {
		t.Fatal(err)
	}
	if err := reg.Load(); err != nil {
		t.Fatal(err)
	}
	// Starting states: nothing rotated, a prepared replacement, a committed
	// replacement, a committed replacement with a further one pending, and a
	// prepared replacement that was aborted.
	step := func(_ auth.RotationStatus, err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	switch stage % 5 {
	case 1:
		step(reg.PrepareRotation(rotFuzzRootA.id, rotFuzzNext1.pub))
	case 2:
		step(reg.PrepareRotation(rotFuzzRootA.id, rotFuzzNext1.pub))
		step(reg.CommitRotation(rotFuzzNext1.id))
	case 3:
		step(reg.PrepareRotation(rotFuzzRootA.id, rotFuzzNext1.pub))
		step(reg.CommitRotation(rotFuzzNext1.id))
		step(reg.PrepareRotation(rotFuzzNext1.id, rotFuzzNext2.pub))
	case 4:
		step(reg.PrepareRotation(rotFuzzRootA.id, rotFuzzNext1.pub))
		step(reg.AbortRotation(rotFuzzRootA.id))
	}
	logger, closeAudit, err := audit.New("", 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeAudit)
	limiter := NewRateLimiter()
	t.Cleanup(limiter.Stop)
	return &rotFuzzHarness{
		s: &Server{
			cfg:         &config.Config{KeyRotationDir: stateDir, AuthorizedKeysFile: keysFile},
			ed25519:     Ed25519Config{Registry: reg},
			auditor:     logger,
			rateLimiter: limiter,
		},
		registry: reg,
		stateDir: stateDir,
	}
}

// rotFuzzSnapshot is everything a rejected request must leave alone: which of
// the known keys authenticate, each root's rotation status as seen by every
// known signer, and the persisted state bytes.
type rotFuzzSnapshot struct {
	registered []string
	statuses   []string
	state      string
	hasState   bool
}

func (h *rotFuzzHarness) snapshot(t *testing.T) rotFuzzSnapshot {
	t.Helper()
	var snap rotFuzzSnapshot
	for _, k := range []rotFuzzKey{rotFuzzRootA, rotFuzzRootB, rotFuzzNext1, rotFuzzNext2} {
		if _, ok := h.registry.LookupByID(k.id); ok {
			snap.registered = append(snap.registered, k.id)
		}
		status, err := h.registry.RotationStatus(k.id)
		raw, _ := json.Marshal(status)
		snap.statuses = append(snap.statuses, k.id+" "+string(raw)+" "+errString(err))
	}
	data, err := os.ReadFile(filepath.Join(h.stateDir, "authorized-rotation.json"))
	if err == nil {
		snap.hasState, snap.state = true, string(data)
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return snap
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (a rotFuzzSnapshot) equal(b rotFuzzSnapshot) bool {
	return slices.Equal(a.registered, b.registered) && slices.Equal(a.statuses, b.statuses) &&
		a.state == b.state && a.hasState == b.hasState
}

type rotFuzzResult struct {
	code   int
	allow  string
	body   string
	before rotFuzzSnapshot
	after  rotFuzzSnapshot
}

var rotFuzzCallers = []string{"", rotFuzzRootA.id, rotFuzzNext1.id, rotFuzzNext2.id, rotFuzzRootB.id, "not-a-key-id"}

var rotFuzzVersions = []string{"", auth.SignatureVersion2, auth.SignatureVersion3, "1"}

func (h *rotFuzzHarness) call(t *testing.T, caller, version, method, action, rawQuery string, body []byte) rotFuzzResult {
	t.Helper()
	result := rotFuzzResult{before: h.snapshot(t)}
	req := &http.Request{
		Method:     method,
		URL:        &url.URL{Path: protocol.KeyRotationPath + action, RawQuery: rawQuery},
		Header:     http.Header{},
		Body:       io.NopCloser(bytes.NewReader(body)),
		RemoteAddr: "192.0.2.1:1234",
	}
	if version != "" {
		req.Header.Set(auth.HeaderSignatureVersion, version)
	}
	req = req.WithContext(context.WithValue(context.Background(), verifiedKeyIDContextKey{}, caller))
	rec := httptest.NewRecorder()
	h.s.handleKeyRotation(rec, req)
	result.code, result.allow, result.body = rec.Code, rec.Header().Get("Allow"), rec.Body.String()
	result.after = h.snapshot(t)
	return result
}

// rotFuzzRootStatus returns the status of one root's chain through whichever
// of the known keys currently resolves to it. A root's current key is always
// one of them: a replacement only becomes current by committing, and only the
// known keys can sign a commit.
func rotFuzzRootStatus(t *testing.T, h *rotFuzzHarness, root rotFuzzKey) auth.RotationStatus {
	t.Helper()
	for _, k := range []rotFuzzKey{rotFuzzRootA, rotFuzzRootB, rotFuzzNext1, rotFuzzNext2} {
		if status, err := h.registry.RotationStatus(k.id); err == nil && status.RootKeyID == root.id {
			return status
		}
	}
	t.Fatalf("no known key resolves to the rotation chain of root %s", root.id)
	return auth.RotationStatus{}
}

// FuzzServerKeyRotation drives handleKeyRotation, the Standard-mode
// /_portwing/auth/rotation endpoint, with an authenticated caller context so
// the method, path action, query and body are what the fuzzer varies rather
// than signature verification. The starting rotation state and the caller are
// inputs too, so prepare, commit and abort are reachable from every state.
//
// A rejected request (any 4xx or 5xx) must leave the registry, every root's
// rotation status and the persisted state file byte-for-byte as they were. An
// accepted request must be a valid transition: GET changes nothing, prepare
// only adds a pending key, commit promotes the pending key and only the key
// that is pending may commit, abort drops the pending key and only the current
// key may abort. After any request a key authenticates only when it is a
// root's current or pending key (or a root that was never rotated), and the
// same input from the same starting state gives the same answer.
func FuzzServerKeyRotation(f *testing.F) {
	prepare := func(k rotFuzzKey) []byte { return []byte(`{"public_key":"` + k.b64 + `"}`) }
	type seed struct {
		stage, caller, version uint8
		method, action, query  string
		body                   []byte
	}
	for _, s := range []seed{
		{0, 1, 1, "POST", "/prepare", "", prepare(rotFuzzNext1)},
		{1, 1, 1, "POST", "/prepare", "", prepare(rotFuzzNext1)},
		{1, 1, 2, "POST", "/prepare", "", prepare(rotFuzzNext2)},
		{1, 2, 1, "POST", "/commit", "", []byte(`{}`)},
		{1, 2, 2, "POST", "/commit", "", nil},
		{1, 1, 1, "POST", "/abort", "", []byte(`{}`)},
		{3, 2, 1, "POST", "/abort", "", nil},
		{2, 2, 1, "POST", "/prepare", "", prepare(rotFuzzNext2)},
		{0, 1, 1, "GET", "", "", nil},
		{0, 1, 1, "POST", "", "", nil},
		{0, 1, 1, "GET", "/prepare", "", nil},
		{0, 1, 1, "DELETE", "/commit", "", nil},
		{0, 1, 1, "", "/commit", "", nil},
		{0, 1, 0, "GET", "", "", nil},
		{0, 1, 3, "GET", "", "", nil},
		{0, 0, 1, "GET", "", "", nil},
		{0, 3, 1, "GET", "", "", nil},
		{0, 4, 1, "POST", "/prepare", "", prepare(rotFuzzRootA)},
		{0, 1, 1, "POST", "/prepare", "", prepare(rotFuzzRootB)},
		{0, 1, 1, "POST", "/prepare", "", prepare(rotFuzzRootA)},
		{0, 1, 1, "GET", "", "x=1", nil},
		{0, 1, 1, "POST", "/prepare", "?", prepare(rotFuzzNext1)},
		{0, 1, 1, "POST", "/commit", "", prepare(rotFuzzNext1)},
		{0, 1, 1, "POST", "/prepare", "", nil},
		{0, 1, 1, "POST", "/prepare", "", []byte(`{"public_key":""}`)},
		{0, 1, 1, "POST", "/prepare", "", []byte(`{"public_key":"AAAA"}`)},
		{0, 1, 1, "POST", "/prepare", "", []byte(`{"public_key":"` + strings.TrimRight(rotFuzzNext1.b64, "=") + `"}`)},
		{0, 1, 1, "POST", "/prepare", "", []byte(`{"public_key":"` + rotFuzzNext1.b64 + `","extra":1}`)},
		{0, 1, 1, "POST", "/prepare", "", append(prepare(rotFuzzNext1), prepare(rotFuzzNext1)...)},
		{0, 1, 1, "POST", "/prepare", "", prepare(rotFuzzNext1)[:20]},
		{0, 1, 1, "POST", "/prepare", "", []byte(`{"public_key":"` + strings.Repeat("A", 8000) + `"}`)},
		{0, 1, 1, "POST", "/prepare", "", []byte(`null`)},
		{0, 1, 1, "POST", "/prepare", "", []byte(`[]`)},
		{0, 1, 1, "POST", "/prepare/", "", prepare(rotFuzzNext1)},
		{0, 1, 1, "POST", "/unknown", "", []byte(`{}`)},
	} {
		f.Add(s.stage, s.caller, s.version, s.method, s.action, s.query, s.body)
	}

	f.Fuzz(func(t *testing.T, stage, callerSel, versionSel uint8, method, action, rawQuery string, body []byte) {
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer slog.SetDefault(prev)

		caller := rotFuzzCallers[int(callerSel)%len(rotFuzzCallers)]
		version := rotFuzzVersions[int(versionSel)%len(rotFuzzVersions)]

		h := newRotFuzzHarness(t, stage)
		got := h.call(t, caller, version, method, action, rawQuery, body)

		// Same input from the same starting state, same answer.
		again := newRotFuzzHarness(t, stage).call(t, caller, version, method, action, rawQuery, body)
		if got.code != again.code || got.allow != again.allow || got.body != again.body || !got.after.equal(again.after) {
			t.Fatalf("not deterministic: first %d %q %q, second %d %q %q", got.code, got.allow, got.body, again.code, again.allow, again.body)
		}

		if got.code >= 400 {
			if !got.before.equal(got.after) {
				t.Fatalf("rejected request (%d) changed rotation state:\nbefore %+v\nafter  %+v", got.code, got.before, got.after)
			}
		} else {
			h.checkAccepted(t, got, caller, action, body)
		}

		// A key authenticates only as a root's current or pending key.
		var want []string
		for _, root := range []rotFuzzKey{rotFuzzRootA, rotFuzzRootB} {
			status := rotFuzzRootStatus(t, h, root)
			want = append(want, status.CurrentKeyID)
			if status.PendingKeyID != "" {
				want = append(want, status.PendingKeyID)
			}
		}
		for _, id := range want {
			if _, ok := h.registry.LookupByID(id); !ok {
				t.Fatalf("key %s should authenticate but is not registered", id)
			}
		}
		// The pending key may be one the fuzzer made up, so the registry size
		// is what rules out a stray registration, and the known keys rule out
		// a retired or never-registered one.
		if h.registry.Len() != len(want) {
			t.Fatalf("registry holds %d keys, want each root's current and pending key %v", h.registry.Len(), want)
		}
		for _, k := range []rotFuzzKey{rotFuzzRootA, rotFuzzNext1, rotFuzzNext2} {
			if _, ok := h.registry.LookupByID(k.id); ok != slices.Contains(want, k.id) {
				t.Fatalf("key %s authenticates = %v, want %v", k.id, ok, slices.Contains(want, k.id))
			}
		}
	})
}

// checkAccepted checks one accepted request against the state it started from.
func (h *rotFuzzHarness) checkAccepted(t *testing.T, got rotFuzzResult, caller, action string, body []byte) {
	t.Helper()
	if got.code != http.StatusOK {
		t.Fatalf("accepted request answered %d", got.code)
	}
	if action == "" {
		if !got.before.equal(got.after) {
			t.Fatalf("GET changed rotation state:\nbefore %+v\nafter  %+v", got.before, got.after)
		}
		return
	}
	var reply auth.RotationStatus
	if err := json.Unmarshal([]byte(got.body), &reply); err != nil {
		t.Fatalf("accepted reply is not a status: %v: %q", err, got.body)
	}
	// Every signer's pre-request status is in before.statuses; find this
	// caller's, which is what the registry decided from.
	var prior auth.RotationStatus
	found := false
	for _, line := range got.before.statuses {
		id, rest, _ := strings.Cut(line, " ")
		if id != caller {
			continue
		}
		raw, errText, _ := strings.Cut(rest, "} ")
		if errText != "" {
			break
		}
		if err := json.Unmarshal([]byte(raw+"}"), &prior); err != nil {
			t.Fatal(err)
		}
		found = true
	}
	if !found {
		t.Fatalf("accepted %s for caller %q, which was not an authorised signer", action, caller)
	}
	switch action {
	case "/prepare":
		if caller != prior.CurrentKeyID {
			t.Fatalf("prepare accepted from %q, current key is %q", caller, prior.CurrentKeyID)
		}
		var req struct {
			PublicKey string `json:"public_key"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatalf("prepare accepted an undecodable body: %v", err)
		}
		pub, err := base64.StdEncoding.Strict().DecodeString(req.PublicKey)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			t.Fatalf("prepare accepted public_key %q", req.PublicKey)
		}
		if reply.CurrentKeyID != prior.CurrentKeyID || reply.PendingKeyID != auth.KeyIDForPublicKey(pub) {
			t.Fatalf("prepare reply %+v, prior %+v, key %s", reply, prior, auth.KeyIDForPublicKey(pub))
		}
	case "/commit":
		if prior.PendingKeyID == "" {
			if reply != prior {
				t.Fatalf("commit without a pending key changed status: %+v -> %+v", prior, reply)
			}
		} else if caller != prior.PendingKeyID || reply.CurrentKeyID != prior.PendingKeyID || reply.PendingKeyID != "" {
			t.Fatalf("commit by %q, prior %+v, reply %+v", caller, prior, reply)
		}
	case "/abort":
		if caller != prior.CurrentKeyID {
			t.Fatalf("abort accepted from %q, current key is %q", caller, prior.CurrentKeyID)
		}
		if reply.CurrentKeyID != prior.CurrentKeyID || reply.PendingKeyID != "" {
			t.Fatalf("abort prior %+v, reply %+v", prior, reply)
		}
	default:
		t.Fatalf("accepted unknown action %q", action)
	}
}
