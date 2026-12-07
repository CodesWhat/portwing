// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/auth"
)

// signedFixture writes an authorized_keys file and a PEM private key, and
// returns a loaded registry, a nonce LRU, the signer and the key path.
func signedFixture(t *testing.T) (*auth.KeyRegistry, *auth.NonceLRU, *signedSigner, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keysPath := filepath.Join(dir, "authorized_keys")
	if err := os.WriteFile(keysPath, []byte(auth.AuthorizedKeyLine(pub, "loadgen")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pem, err := auth.MarshalPrivateKeyPEM(priv)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "signing.pem")
	if err := os.WriteFile(keyPath, pem, 0o600); err != nil {
		t.Fatal(err)
	}
	reg := auth.NewKeyRegistry(keysPath)
	if err := reg.Load(); err != nil {
		t.Fatal(err)
	}
	lru := auth.NewNonceLRU(1000, 60)
	t.Cleanup(lru.Close)
	signer, err := newSignedSigner(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	return reg, lru, signer, keyPath
}

func TestSignedRequestVerifies(t *testing.T) {
	t.Parallel()
	reg, lru, signer, _ := signedFixture(t)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/containers?all=1", nil)
	if err := signer.sign(req, false); err != nil {
		t.Fatal(err)
	}
	keyID, err := auth.VerifyRequest(req, nil, reg, lru, 30)
	if err != nil {
		t.Fatalf("VerifyRequest: %v", err)
	}
	if keyID != signer.keyID {
		t.Fatalf("keyID = %q, want %q", keyID, signer.keyID)
	}

	// The same signed request replayed is refused: the nonce was recorded.
	if _, err := auth.VerifyRequest(req, nil, reg, lru, 30); !errors.Is(err, auth.ErrNonceReplay) {
		t.Fatalf("replay err = %v, want ErrNonceReplay", err)
	}
}

func TestSignedRequestsUseUniqueNonces(t *testing.T) {
	t.Parallel()
	_, _, signer, _ := signedFixture(t)

	seen := map[string]bool{}
	for i := 0; i < 500; i++ {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		if err := signer.sign(req, false); err != nil {
			t.Fatal(err)
		}
		n := req.Header.Get(auth.HeaderNonce)
		if seen[n] {
			t.Fatalf("nonce %q reused", n)
		}
		seen[n] = true
	}
}

func TestCorruptedSignatureIsRefused(t *testing.T) {
	t.Parallel()
	reg, lru, signer, _ := signedFixture(t)

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	if err := signer.sign(req, true); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.VerifyRequest(req, nil, reg, lru, 30); !errors.Is(err, auth.ErrBadSignature) {
		t.Fatalf("err = %v, want ErrBadSignature", err)
	}
}

func TestClassifyShares(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		r    float64
		want string
	}{
		{0, classUnsigned}, {0.0999, classUnsigned},
		{0.10, classBadSig}, {0.1999, classBadSig},
		{0.20, classValid}, {0.99, classValid},
	} {
		if got := classify(tc.r, 0.10, 0.10); got != tc.want {
			t.Errorf("classify(%v) = %s, want %s", tc.r, got, tc.want)
		}
	}
}

func TestValidateShares(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		u, b float64
		ok   bool
	}{{0.1, 0.1, true}, {0, 0, true}, {-0.1, 0, false}, {0.6, 0.4, false}, {1.5, 0, false}} {
		if err := validateShares(tc.u, tc.b); (err == nil) != tc.ok {
			t.Errorf("validateShares(%v,%v) = %v, ok=%v", tc.u, tc.b, err, tc.ok)
		}
	}
}

func TestSignedFailure(t *testing.T) {
	t.Parallel()
	good := func() result {
		return result{TotalRequests: 100, Signed: map[string]classCounts{
			classValid:    {Total: 80, Ok2xx: 80},
			classUnsigned: {Total: 10, N401: 10},
			classBadSig:   {Total: 10, N401: 10},
		}}
	}
	tests := []struct {
		name   string
		mutate func(*result)
		want   string
	}{
		{"ok", func(*result) {}, ""},
		{"valid refused 401", func(r *result) { r.Signed[classValid] = classCounts{Total: 80, Ok2xx: 79, N401: 1} }, "refused"},
		{"valid 5xx", func(r *result) { r.Signed[classValid] = classCounts{Total: 80, Ok2xx: 79, Other: 1} }, "refused"},
		{"valid 429 within budget", func(r *result) { r.Signed[classValid] = classCounts{Total: 80, Ok2xx: 79, N429: 1} }, ""},
		{"valid 429 over budget", func(r *result) { r.Signed[classValid] = classCounts{Total: 80, Ok2xx: 40, N429: 40} }, "rate limited"},
		{"unsigned accepted", func(r *result) { r.Signed[classUnsigned] = classCounts{Total: 10, Ok2xx: 1, N401: 9} }, "not refused"},
		{"bad sig accepted", func(r *result) { r.Signed[classBadSig] = classCounts{Total: 10, Ok2xx: 1, N401: 9} }, "not refused"},
		{"unsigned locked out", func(r *result) { r.Signed[classUnsigned] = classCounts{Total: 10, N429: 10} }, ""},
		{"transport error", func(r *result) { r.ErrorRequests = 1 }, "transport"},
		{"no valid requests", func(r *result) { r.Signed[classValid] = classCounts{} }, "no validly signed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out := good()
			tc.mutate(&out)
			err := signedFailure(out, 0.10)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("unexpected failure: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

// TestExecuteSignedScenario runs the whole scenario against a server that
// verifies with internal/auth, the way the agent's middleware does.
func TestExecuteSignedScenario(t *testing.T) {
	t.Parallel()
	reg, lru, _, keyPath := signedFixture(t)

	var mu sync.Mutex
	nonces := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if !auth.HasSignature(r.Header) {
			http.Error(w, "unsigned", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		dup := nonces[r.Header.Get(auth.HeaderNonce)]
		nonces[r.Header.Get(auth.HeaderNonce)] = true
		mu.Unlock()
		if dup {
			t.Errorf("nonce reused on the wire")
		}
		if _, err := auth.VerifyRequest(r, nil, reg, lru, 30); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	code := execute([]string{
		"-base", srv.URL, "-scenario", "signed", "-signing-key", keyPath,
		"-concurrency", "4", "-duration", "500ms", "-rate", "200",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("execute() = %d\nstderr: %s", code, stderr.String())
	}
	var out result
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", stdout.String(), err)
	}
	v := out.Signed[classValid]
	if v.Total == 0 || v.Ok2xx != v.Total {
		t.Fatalf("valid counts = %+v, want all 2xx", v)
	}
	if out.Signed[classUnsigned].Total == 0 || out.Signed[classBadSig].Total == 0 {
		t.Fatalf("unsigned/bad-sig classes never ran: %+v", out.Signed)
	}
}

func TestPacerSpacesRequests(t *testing.T) {
	t.Parallel()
	p := newPacer(100) // one slot every 10ms
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				p.wait()
			}
		}()
	}
	wg.Wait()
	// 20 calls from 4 workers: the last slot is ~190ms out.
	if got := time.Since(start); got < 150*time.Millisecond {
		t.Fatalf("20 paced calls took %v, want >= 150ms", got)
	}
	if newPacer(0) != nil {
		t.Fatal("rate 0 should be unlimited")
	}
	newPacer(0).wait() // nil pacer never blocks or panics
}

func TestExecuteSignedRequiresKey(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	if got := execute([]string{"-scenario", "signed"}, &stdout, &stderr); got != 2 {
		t.Fatalf("execute() = %d, want 2", got)
	}
	if !strings.Contains(stderr.String(), "-signing-key") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestWriteKeypair(t *testing.T) {
	dir := t.TempDir()
	id, err := writeKeypair(dir)
	if err != nil {
		t.Fatal(err)
	}
	assertKeypairDir(t, dir, id)
}

func TestExecuteGenKeypair(t *testing.T) {
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"-gen-keypair", dir}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	out := stdout.String()
	if !strings.HasSuffix(out, "\n") || strings.Count(out, "\n") != 1 {
		t.Fatalf("stdout %q is not a single line", out)
	}
	assertKeypairDir(t, dir, strings.TrimSuffix(out, "\n"))
}

func TestExecuteGenKeypairMissingDir(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"-gen-keypair", missing}, &stdout, &stderr); code == 0 {
		t.Fatal("expected non-zero exit for a nonexistent directory")
	}
	if stderr.Len() == 0 {
		t.Fatal("expected an error on stderr")
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout should be empty, got %q", stdout.String())
	}
}

// assertKeypairDir checks that dir holds a loadable signing.pem and an
// authorized_keys file the agent's loader accepts with exactly the key id.
func assertKeypairDir(t *testing.T, dir, id string) {
	t.Helper()
	pemPath := filepath.Join(dir, "signing.pem")
	keysPath := filepath.Join(dir, "authorized_keys")
	priv, err := auth.LoadPrivateKey(pemPath)
	if err != nil {
		t.Fatalf("LoadPrivateKey: %v", err)
	}
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok {
		t.Fatalf("unexpected public key type %T", priv.Public())
	}
	want := auth.KeyIDForPublicKey(pub)
	if id != want {
		t.Fatalf("returned id %q, want %q", id, want)
	}
	reg := auth.NewKeyRegistry(keysPath)
	if err := reg.Load(); err != nil {
		t.Fatalf("load authorized_keys: %v", err)
	}
	if reg.Len() != 1 {
		t.Fatalf("authorized_keys holds %d keys, want 1", reg.Len())
	}
	key, ok := reg.LookupByID(id)
	if !ok {
		t.Fatalf("authorized_keys has no key with id %q", id)
	}
	if key.KeyID != id {
		t.Fatalf("key id %q, want %q", key.KeyID, id)
	}
	if runtime.GOOS == "windows" {
		return
	}
	for _, p := range []string{pemPath, keysPath} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("%s mode %o, want 600", filepath.Base(p), got)
		}
	}
}
