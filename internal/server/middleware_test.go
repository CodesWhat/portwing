// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/auth"
	"github.com/codeswhat/portwing/internal/metrics"
)

// noAudit returns a disabled audit.Logger for tests that only care about HTTP
// status codes and don't need to verify audit output.
func noAudit(t *testing.T) *audit.Logger {
	t.Helper()
	l, _, err := audit.New("", 0)
	if err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	return l
}

func okHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

type saturatedTokenVerifier struct{}

func (saturatedTokenVerifier) Verify(string) bool {
	panic("Verify must not run when VerifyWithCapacity is available")
}

func (saturatedTokenVerifier) VerifyWithCapacity(string) (bool, bool) {
	return false, false
}

func TestAuthMiddlewareReturns429WhenVerifierCapacityIsExhausted(t *testing.T) {
	rl := NewRateLimiter()
	defer rl.Stop()

	h := rl.AuthMiddlewareWithEd25519(saturatedTokenVerifier{}, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "192.0.2.12:12345"
	req.Header.Set(headerPortwingToken, "presented")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when verifier capacity is exhausted, got %d", rec.Code)
	}
	if _, ok := rl.attempts["192.0.2.12"]; ok {
		t.Fatal("capacity rejection must release the per-IP verification reservation")
	}
}

func TestAuthMiddlewareVerifierCapacityRejectsUnreadBodies(t *testing.T) {
	rl := NewRateLimiter()
	defer rl.Stop()

	h := rl.AuthMiddlewareWithEd25519(saturatedTokenVerifier{}, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
	ts := httptest.NewServer(h)
	defer ts.Close()

	for _, framing := range []string{"Content-Length: 1\r\n", "Transfer-Encoding: chunked\r\n"} {
		t.Run(strings.TrimSpace(framing), func(t *testing.T) {
			headers := framing + headerPortwingToken + ": presented\r\n"
			assertUnreadBodyRejected(t, ts.URL, http.MethodPost, "/", headers, "", http.StatusTooManyRequests)
		})
	}
}

func TestRateLimiterAbuseWindowStateTransitions(t *testing.T) {
	rl := &RateLimiter{
		attempts: make(map[string]*ipAttempts),
		maxFails: 2,
		window:   time.Minute,
		maxIPs:   1,
	}

	if rl.isAbuseRateLimited("missing") {
		t.Fatal("missing abuse record must not be rate limited")
	}

	rl.recordAbuse("client")
	if rl.isAbuseRateLimited("client") {
		t.Fatal("one malformed request must remain below the abuse limit")
	}
	rl.recordAbuse("client")
	if !rl.isAbuseRateLimited("client") {
		t.Fatal("client must be rate limited at the abuse threshold")
	}

	rl.abuse["client"].firstFail = time.Now().Add(-2 * rl.window)
	if rl.isAbuseRateLimited("client") {
		t.Fatal("expired abuse window must not remain rate limited")
	}
	if _, ok := rl.abuse["client"]; ok {
		t.Fatal("expired abuse record must be removed during lookup")
	}

	rl.recordAbuse("existing")
	rl.recordAbuse("overflow")
	if _, ok := rl.abuse["overflow"]; ok {
		t.Fatal("abuse table must not grow beyond maxIPs")
	}
	rl.abuse["existing"].count = rl.maxFails
	rl.abuse["existing"].firstFail = time.Now().Add(-2 * rl.window)
	rl.recordAbuse("existing")
	if got := rl.abuse["existing"].count; got != 1 {
		t.Fatalf("expired abuse record count = %d, want 1", got)
	}
}

func TestRateLimiterAuthReservationStateTransitions(t *testing.T) {
	rl := &RateLimiter{
		attempts: make(map[string]*ipAttempts),
		maxFails: 2,
		window:   time.Minute,
		maxIPs:   10,
	}

	if !rl.tryBeginAuth("client") {
		t.Fatal("default per-IP capacity must allow the first in-flight verification")
	}
	if !rl.tryBeginAuth("client") {
		t.Fatal("default per-IP capacity must allow the second in-flight verification")
	}
	if rl.tryBeginAuth("client") {
		t.Fatal("third in-flight verification must be rejected")
	}
	rl.finishAuth("client", true)
	if got := rl.attempts["client"].inFlight; got != 1 {
		t.Fatalf("in-flight reservations after first success = %d, want 1", got)
	}
	rl.finishAuth("client", true)
	if _, ok := rl.attempts["client"]; ok {
		t.Fatal("successful final reservation must remove an empty tracking record")
	}
	rl.finishAuth("missing", false)

	for i := 0; i < rl.maxFails; i++ {
		if !rl.tryBeginAuth("failing") {
			t.Fatalf("failure reservation %d was unexpectedly rejected", i+1)
		}
		rl.finishAuth("failing", false)
	}
	if !rl.lockedOut("failing") {
		t.Fatal("completed failures at the threshold must rate limit the client")
	}
	if rl.tryBeginAuth("failing") {
		t.Fatal("rate-limited client must not reserve another verification")
	}

	rl.attempts["failing"].firstFail = time.Now().Add(-2 * rl.window)
	if rl.lockedOut("failing") {
		t.Fatal("expired failure window must not remain rate limited")
	}
	rl.sweepExpired(time.Now())
	if _, ok := rl.attempts["failing"]; ok {
		t.Fatal("expired idle failure record must be removed")
	}

	rl.attempts["busy"] = &ipAttempts{
		count:     rl.maxFails,
		firstFail: time.Now().Add(-2 * rl.window),
		inFlight:  1,
	}
	if rl.lockedOut("busy") {
		t.Fatal("expired busy record must reset instead of remaining rate limited")
	}
	rl.sweepExpired(time.Now())
	if got, ok := rl.attempts["busy"]; !ok || got.inFlight != 1 {
		t.Fatalf("expired busy record must survive the sweep with its reservation: %+v", got)
	}
	if !rl.tryBeginAuth("busy") {
		t.Fatal("expired busy record must admit a second reservation")
	}
	if got := rl.attempts["busy"]; got.count != 0 || !got.firstFail.IsZero() || got.inFlight != 2 {
		t.Fatalf("expired busy record was not reset safely: %+v", got)
	}

	rl.attempts["expired"] = &ipAttempts{
		count:     rl.maxFails,
		firstFail: time.Now().Add(-2 * rl.window),
	}
	if !rl.tryBeginAuth("expired") {
		t.Fatal("expired failure record must allow a fresh reservation")
	}
	if got := rl.attempts["expired"]; got.count != 0 || !got.firstFail.IsZero() || got.inFlight != 1 {
		t.Fatalf("fresh reservation did not reset expired state: %+v", got)
	}
}

// TestAuthMiddlewareRawTokenAccept verifies the raw-token path accepts a correct token.
func TestAuthMiddlewareRawTokenAccept(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter()
	verifier := newRawTokenVerifier("correct")
	h := rl.AuthMiddlewareWithEd25519(verifier, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(headerPortwingToken, "correct")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
}

func TestRawTokenVerifierUsesFixedLengthDigest(t *testing.T) {
	t.Parallel()
	verifier := newRawTokenVerifier("correct horse battery staple")
	if !verifier.Verify("correct horse battery staple") {
		t.Fatal("correct token did not verify")
	}
	for _, token := range []string{"", "x", strings.Repeat("x", 4096)} {
		if verifier.Verify(token) {
			t.Fatalf("incorrect token of length %d verified", len(token))
		}
	}
}

// TestAuthMiddlewareRawTokenReject verifies the raw-token path rejects a wrong token.
func TestAuthMiddlewareRawTokenReject(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter()
	verifier := newRawTokenVerifier("correct")
	h := rl.AuthMiddlewareWithEd25519(verifier, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(headerPortwingToken, "wrong")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
}

// TestAuthMiddlewareArgon2idAccept verifies that a correct token is accepted
// when the verifier uses Argon2id.
func TestAuthMiddlewareArgon2idAccept(t *testing.T) {
	t.Parallel()

	const token = "argon2correct"
	phc, err := HashToken(token)
	if err != nil {
		t.Fatalf("HashToken: %v", err)
	}

	params, err := ParsePHC(phc)
	if err != nil {
		t.Fatalf("ParsePHC: %v", err)
	}

	rl := NewRateLimiter()
	verifier := newArgon2Verifier(params)
	h := rl.AuthMiddlewareWithEd25519(verifier, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(headerPortwingToken, token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
}

// TestAuthMiddlewareArgon2idReject verifies that a wrong token is rejected
// when the verifier uses Argon2id.
func TestAuthMiddlewareArgon2idReject(t *testing.T) {
	t.Parallel()

	const token = "argon2secret"
	phc, err := HashToken(token)
	if err != nil {
		t.Fatalf("HashToken: %v", err)
	}

	params, err := ParsePHC(phc)
	if err != nil {
		t.Fatalf("ParsePHC: %v", err)
	}

	rl := NewRateLimiter()
	verifier := newArgon2Verifier(params)
	h := rl.AuthMiddlewareWithEd25519(verifier, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(headerPortwingToken, "wrongtoken")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
}

// TestAuthMiddlewareNilVerifier verifies that no-auth mode passes all requests.
func TestAuthMiddlewareNilVerifier(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter()
	h := rl.AuthMiddlewareWithEd25519(nil, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for no-auth mode, got %d", rec.Code)
	}
}

// TestAuthMiddlewareBearerHeader verifies that Authorization: Bearer is
// accepted as the primary token header.
func TestAuthMiddlewareBearerHeader(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter()
	verifier := newRawTokenVerifier("bearer-secret")
	h := rl.AuthMiddlewareWithEd25519(verifier, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer bearer-secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for Authorization: Bearer, got %d", rec.Code)
	}
}

// TestClientIPIgnoresForwardedForByDefault verifies that with no trusted
// proxies configured, spoofed forwarding headers do not change the
// rate-limiting identity.
func TestClientIPIgnoresForwardedForByDefault(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "192.0.2.1:50000"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	req.Header.Set("X-Real-IP", "203.0.113.8")

	if got := rl.clientIP(req); got != "192.0.2.1" {
		t.Fatalf("expected remote addr 192.0.2.1, got %q", got)
	}
}

// TestClientIPTrustedProxy verifies that forwarding headers are honored when
// the direct peer is a trusted proxy, walking the chain right to left past
// other trusted hops.
func TestClientIPTrustedProxy(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter()
	nets, err := ParseTrustedProxies([]string{"192.0.2.0/24"})
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}
	rl.SetTrustedProxies(nets)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "192.0.2.1:50000"
	req.Header.Set("X-Forwarded-For", "203.0.113.7, 192.0.2.5")

	if got := rl.clientIP(req); got != "203.0.113.7" {
		t.Fatalf("expected forwarded client 203.0.113.7, got %q", got)
	}
}

func TestClientIPMappedIPv4TrustedProxy(t *testing.T) {
	t.Parallel()
	nets, err := ParseTrustedProxies([]string{"::ffff:192.0.2.1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, peer, want string
	}{
		{"IPv4 peer", "192.0.2.1:50000", "203.0.113.7"},
		{"mapped peer", "[::ffff:192.0.2.1]:50000", "203.0.113.7"},
		{"other IPv4 peer", "192.0.2.2:50000", "192.0.2.2"},
		{"IPv6 loopback", "[::1]:50000", "::1"},
		{"other IPv6 peer", "[::abcd]:50000", "::abcd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rl := NewRateLimiter()
			rl.SetTrustedProxies(nets)
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tc.peer
			req.Header.Set("X-Forwarded-For", "203.0.113.7")
			if got := rl.clientIP(req); got != tc.want {
				t.Fatalf("clientIP = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRateLimiterNotBypassedBySpoofedXFF verifies that rotating
// X-Forwarded-For values cannot reset the failure counter for the real peer.
func TestRateLimiterNotBypassedBySpoofedXFF(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter()
	verifier := newRawTokenVerifier("correct")
	h := rl.AuthMiddlewareWithEd25519(verifier, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))

	for i := 0; i < 10; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "192.0.2.1:50000"
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i))
		req.Header.Set(headerPortwingToken, "wrong")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "192.0.2.1:50000"
	req.Header.Set("X-Forwarded-For", "203.0.113.250")
	req.Header.Set(headerPortwingToken, "wrong")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after 10 failures from same peer, got %d", rec.Code)
	}
}

// TestAuthMiddlewareFallbackHeader verifies that X-Dd-Agent-Secret is accepted
// when Portwing token headers are absent.
func TestAuthMiddlewareFallbackHeader(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter()
	verifier := newRawTokenVerifier("legacytoken")
	h := rl.AuthMiddlewareWithEd25519(verifier, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Dd-Agent-Secret", "legacytoken")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for X-Dd-Agent-Secret header, got %d", rec.Code)
	}
}

// TestAuditMiddlewareEmitsAuthFailure verifies that the middleware emits an
// auth_failure audit event when a wrong token is presented.
func TestAuditMiddlewareEmitsAuthFailure(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir() + "/audit.log"
	l, close, err := audit.New(tmp, 0)
	if err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	t.Cleanup(close)

	rl := NewRateLimiter()
	verifier := newRawTokenVerifier("correct")
	h := rl.AuthMiddlewareWithEd25519(verifier, Ed25519Config{}, l, nil, http.HandlerFunc(okHandler))

	req := httptest.NewRequest(http.MethodGet, "/_portwing/info", nil)
	req.Header.Set(headerPortwingToken, "wrong")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	data, _ := readFile(tmp)
	if !contains(data, audit.EventAuthFailure) {
		t.Errorf("expected %q in audit log, got: %s", audit.EventAuthFailure, data)
	}
}

// TestAuditMiddlewareEmitsRateLimited verifies that a rate-limited request
// produces a rate_limited audit event.
func TestAuditMiddlewareEmitsRateLimited(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir() + "/audit.log"
	l, close, err := audit.New(tmp, 0)
	if err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	t.Cleanup(close)

	rl := NewRateLimiter()
	verifier := newRawTokenVerifier("correct")
	h := rl.AuthMiddlewareWithEd25519(verifier, Ed25519Config{}, l, nil, http.HandlerFunc(okHandler))

	// Exhaust the 10-failure limit.
	for i := 0; i < 10; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "10.0.0.1:1234"
		req.Header.Set(headerPortwingToken, "bad")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
	}

	// This request should now be rate-limited.
	req := httptest.NewRequest(http.MethodGet, "/_portwing/compose", nil)
	req.RemoteAddr = "10.0.0.1:1234"
	req.Header.Set(headerPortwingToken, "bad")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", rec.Code)
	}

	data, _ := readFile(tmp)
	if !contains(data, audit.EventRateLimited) {
		t.Errorf("expected %q in audit log, got: %s", audit.EventRateLimited, data)
	}
}

// TestAuditMiddlewareEmitsAPIRequest verifies that an allowed request emits
// an api_request event.
func TestAuditMiddlewareEmitsAPIRequest(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir() + "/audit.log"
	l, close, err := audit.New(tmp, 0)
	if err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	t.Cleanup(close)

	rl := NewRateLimiter()
	verifier := newRawTokenVerifier("correct")
	h := rl.AuthMiddlewareWithEd25519(verifier, Ed25519Config{}, l, nil, http.HandlerFunc(okHandler))

	req := httptest.NewRequest(http.MethodGet, "/_portwing/info", nil)
	req.Header.Set(headerPortwingToken, "correct")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	data, _ := readFile(tmp)
	if !contains(data, audit.EventAPIRequest) {
		t.Errorf("expected %q in audit log, got: %s", audit.EventAPIRequest, data)
	}
}

// TestAuthMiddlewarePreservesStreamingInterfaces verifies that the
// statusRecorder wrapper still exposes http.Flusher and http.Hijacker to
// downstream handlers — SSE streaming and Docker exec/attach hijacking
// depend on them.
func TestAuthMiddlewarePreservesStreamingInterfaces(t *testing.T) {
	t.Parallel()

	var sawFlusher, sawHijacker bool
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, sawFlusher = w.(http.Flusher)
		_, sawHijacker = w.(http.Hijacker)
		w.WriteHeader(http.StatusOK)
	})

	rl := NewRateLimiter()
	verifier := newRawTokenVerifier("correct")
	h := rl.AuthMiddlewareWithEd25519(verifier, Ed25519Config{}, noAudit(t), nil, inner)

	req := httptest.NewRequest(http.MethodGet, "/api/events", nil)
	req.Header.Set(headerPortwingToken, "correct")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if !sawFlusher {
		t.Error("http.Flusher lost through authentication middleware")
	}
	if !sawHijacker {
		t.Error("http.Hijacker lost through authentication middleware")
	}

	// No-auth mode wraps with the same recorder; verify that path too.
	sawFlusher, sawHijacker = false, false
	h = rl.AuthMiddlewareWithEd25519(nil, Ed25519Config{}, noAudit(t), nil, inner)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/events", nil))

	if !sawFlusher {
		t.Error("http.Flusher lost through authentication middleware (no-auth mode)")
	}
	if !sawHijacker {
		t.Error("http.Hijacker lost through authentication middleware (no-auth mode)")
	}
}

// ---- Ed25519 middleware integration tests ---------------------------------

// setupEd25519 creates an Ed25519 keypair, writes the authorized_keys file,
// returns a loaded Ed25519Config plus the private key.
func setupEd25519(t *testing.T) (Ed25519Config, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	b64 := base64.StdEncoding.EncodeToString(pub)
	dir := t.TempDir()
	path := filepath.Join(dir, "authorized_keys")
	if err := os.WriteFile(path, []byte("ed25519 "+b64+" testkey\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	reg := auth.NewKeyRegistry(path)
	if err := reg.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg := Ed25519Config{
		Registry:       reg,
		Nonces:         auth.NewNonceLRUStartedAt(1000, 60, time.Time{}),
		MaxSkewSeconds: 60,
	}
	return cfg, priv
}

// signEd25519Request attaches Ed25519 headers to req.
func signEd25519Request(t *testing.T, req *http.Request, body []byte, priv ed25519.PrivateKey, tsUnix int64, nonce string) {
	t.Helper()
	pub := priv.Public().(ed25519.PublicKey)
	bodyHash := auth.BodyHashHex(body)
	msg := auth.CanonicalMessage(req.Method, auth.CanonicalRequestTarget(req.URL), bodyHash, tsUnix, nonce)
	sig := ed25519.Sign(priv, msg)

	h := sha256.Sum256(pub)
	keyID := hex.EncodeToString(h[:8])

	req.Header.Set(auth.HeaderKeyID, keyID)
	req.Header.Set(auth.HeaderTimestamp, strconv.FormatInt(tsUnix, 10))
	req.Header.Set(auth.HeaderNonce, nonce)
	req.Header.Set(auth.HeaderSignature, base64.RawURLEncoding.EncodeToString(sig))
	req.Header.Set(auth.HeaderSignatureVersion, auth.SignatureVersion2)
}

func freshNonce(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return hex.EncodeToString(b)
}

// TestEd25519MiddlewareAccept verifies a correctly signed request is accepted.
func TestEd25519MiddlewareAccept(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, http.HandlerFunc(okHandler))

	req := httptest.NewRequest(http.MethodGet, "/_portwing/info", nil)
	signEd25519Request(t, req, nil, priv, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
}

func TestEd25519NonceCapacityHeaderAndMetric(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	ed.Nonces.Close()
	ed.Nonces = auth.NewNonceLRUStartedAt(1, 60, time.Time{})
	t.Cleanup(ed.Nonces.Close)
	_ = ed.Nonces.Add(auth.KeyIDForPublicKey(priv.Public().(ed25519.PublicKey)), "filler")
	rl := NewRateLimiter()
	t.Cleanup(rl.Stop)
	reg := metrics.NewRegistry()
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), reg, http.HandlerFunc(okHandler))
	req := httptest.NewRequest(http.MethodGet, "/_portwing/info", nil)
	signEd25519Request(t, req, nil, priv, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || rec.Header().Get(auth.HeaderReason) != "nonce-capacity" {
		t.Fatalf("capacity rejection = %d %q", rec.Code, rec.Header().Get(auth.HeaderReason))
	}
	var output strings.Builder
	reg.WritePrometheus(&output, metrics.EscapeLabelValue)
	if !strings.Contains(output.String(), `portwing_auth_failures_total{reason="nonce-capacity"} 1`) {
		t.Fatalf("capacity metric missing: %s", output.String())
	}
}

// TestEd25519NonceCapacityDoesNotSpendFailureBudget verifies that repeated
// nonce-capacity rejections from one IP stay 401 (never 429) and leave the
// failure count untouched, while a genuine bad signature still counts.
func TestEd25519NonceCapacityDoesNotSpendFailureBudget(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	ed.Nonces.Close()
	ed.Nonces = auth.NewNonceLRUStartedAt(1, 60, time.Time{})
	t.Cleanup(ed.Nonces.Close)
	_ = ed.Nonces.Add(auth.KeyIDForPublicKey(priv.Public().(ed25519.PublicKey)), "filler")
	rl := NewRateLimiter()
	t.Cleanup(rl.Stop)
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, http.HandlerFunc(okHandler))

	const clientIP = "198.51.100.77"
	failures := func() int {
		rl.mu.Lock()
		defer rl.mu.Unlock()
		if a, ok := rl.attempts[clientIP]; ok {
			return a.count
		}
		return 0
	}

	for i := 0; i < 10; i++ {
		req := httptest.NewRequest(http.MethodGet, "/_portwing/info", nil)
		req.RemoteAddr = clientIP + ":1234"
		signEd25519Request(t, req, nil, priv, time.Now().Unix(), freshNonce(t))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get(auth.HeaderReason) != "nonce-capacity" {
			t.Fatalf("capacity rejection %d = %d %q", i, rec.Code, rec.Header().Get(auth.HeaderReason))
		}
	}
	if got := failures(); got != 0 {
		t.Fatalf("capacity rejections recorded %d failures, want 0", got)
	}

	// A genuine bad signature (nonce cache has room again) still counts.
	ed.Nonces.Close()
	ed.Nonces = auth.NewNonceLRUStartedAt(100, 60, time.Time{})
	t.Cleanup(ed.Nonces.Close)
	req := httptest.NewRequest(http.MethodGet, "/_portwing/info", nil)
	req.RemoteAddr = clientIP + ":1234"
	signEd25519Request(t, req, nil, priv, time.Now().Unix(), freshNonce(t))
	req.Header.Set(auth.HeaderSignature, "AAAA")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature = %d, want 401", rec.Code)
	}
	if got := failures(); got != 1 {
		t.Fatalf("bad signature recorded %d failures, want 1", got)
	}
}

// TestEd25519MiddlewareAuthBodyReadDeadline is a regression test for the
// pre-auth slowloris finding: a client that sends signature headers plus a
// Content-Length body but never actually sends the body bytes must not pin
// the handler goroutine in io.ReadAll forever. It must instead get a 408
// once authBodyReadDeadline elapses.
//
// Not t.Parallel(): it mutates the package-level authBodyReadDeadline var,
// which every request through this middleware reads.
func TestEd25519MiddlewareAuthBodyReadDeadline(t *testing.T) {
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, http.HandlerFunc(okHandler))

	ts := httptest.NewServer(h)
	defer ts.Close()

	orig := authBodyReadDeadline
	authBodyReadDeadline = 200 * time.Millisecond
	t.Cleanup(func() { authBodyReadDeadline = orig })

	// Sign a request for a body we will declare (via Content-Length) but
	// never send, simulating a slow drip that never completes.
	body := []byte("hello")
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	signEd25519Request(t, req, body, priv, time.Now().Unix(), freshNonce(t))

	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	conn, err := net.DialTimeout("tcp", u.Host, 5*time.Second)
	if err != nil {
		t.Fatalf("dial test server: %v", err)
	}
	defer conn.Close()

	var raw strings.Builder
	raw.WriteString("POST / HTTP/1.1\r\n")
	raw.WriteString("Host: " + u.Host + "\r\n")
	fmt.Fprintf(&raw, "Content-Length: %d\r\n", len(body))
	for name, values := range req.Header {
		for _, v := range values {
			raw.WriteString(name + ": " + v + "\r\n")
		}
	}
	raw.WriteString("\r\n")
	// Deliberately do not write the body.

	if _, err := conn.Write([]byte(raw.String())); err != nil {
		t.Fatalf("write request: %v", err)
	}

	// Safety net: if the deadline logic regresses to blocking forever, fail
	// with a clear timeout instead of hanging the test suite.
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("expected 408 once the auth body read deadline fires, got %d", resp.StatusCode)
	}
}

// TestEd25519MiddlewareTokenFallback verifies that if no Ed25519 config is set,
// the token verifier is still used.
func TestEd25519MiddlewareTokenFallback(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	verifier := newRawTokenVerifier("mysecret")
	h := rl.AuthMiddlewareWithEd25519(verifier, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))

	req := httptest.NewRequest(http.MethodGet, "/path", nil)
	req.Header.Set(headerPortwingToken, "mysecret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for token fallback, got %d", rec.Code)
	}
}

// TestEd25519MiddlewareBothConfigured verifies that when both Ed25519 and token
// are configured, a signed request uses the Ed25519 path (not the token path).
func TestEd25519MiddlewareBothConfigured(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	verifier := newRawTokenVerifier("mysecret")
	h := rl.AuthMiddlewareWithEd25519(verifier, ed, noAudit(t), nil, http.HandlerFunc(okHandler))

	req := httptest.NewRequest(http.MethodGet, "/path", nil)
	signEd25519Request(t, req, nil, priv, time.Now().Unix(), freshNonce(t))
	// Do not set the token — should succeed via Ed25519 alone.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 via Ed25519 when both configured, got %d", rec.Code)
	}
}

// TestEd25519MiddlewareBadTimestamp verifies that a skewed timestamp returns
// 401 with X-Portwing-Reason: timestamp-skew.
func TestEd25519MiddlewareBadTimestamp(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, http.HandlerFunc(okHandler))

	req := httptest.NewRequest(http.MethodGet, "/path", nil)
	signEd25519Request(t, req, nil, priv, time.Now().Unix()-200, freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	if got := rec.Header().Get(auth.HeaderReason); got != "timestamp-skew" {
		t.Errorf("X-Portwing-Reason: got %q want %q", got, "timestamp-skew")
	}
}

// TestEd25519LegacyEncodedTargetNotDispatched checks that a legacy (no version
// header) signature made over "/containers/abc/stop" is not accepted for the
// raw target "/containers/abc%2Fstop", and that nothing reaches the handler.
func TestEd25519LegacyEncodedTargetNotDispatched(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	t.Cleanup(rl.Stop)
	var calls atomic.Int32
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/containers/abc%2Fstop", nil)
	// Sign the decoded path, the way a legacy signer would.
	tsUnix := time.Now().Unix()
	nonce := freshNonce(t)
	msg := auth.CanonicalMessage(http.MethodPost, "/containers/abc/stop", auth.BodyHashHex(nil), tsUnix, nonce)
	pub := priv.Public().(ed25519.PublicKey)
	keyID := sha256.Sum256(pub)
	req.Header.Set(auth.HeaderKeyID, hex.EncodeToString(keyID[:8]))
	req.Header.Set(auth.HeaderTimestamp, strconv.FormatInt(tsUnix, 10))
	req.Header.Set(auth.HeaderNonce, nonce)
	req.Header.Set(auth.HeaderSignature, base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, msg)))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	if got := rec.Header().Get("X-Portwing-Reason"); got != "invalid-signature" {
		t.Errorf("X-Portwing-Reason: got %q want invalid-signature", got)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("handler ran %d times for an encoded legacy target, want 0", n)
	}
}

// TestAuthMiddlewareEmptyCredentialNeverMatchesEmptyStringHash checks that a
// TOKEN_HASH made from the empty string can't authenticate a request that
// presents no credential, and that the request still counts as a failure.
func TestAuthMiddlewareEmptyCredentialNeverMatchesEmptyStringHash(t *testing.T) {
	t.Parallel()
	phc, err := HashToken("")
	if err != nil {
		t.Fatalf("HashToken: %v", err)
	}
	params, err := ParsePHC(phc)
	if err != nil {
		t.Fatalf("ParsePHC: %v", err)
	}
	verifier := newArgon2Verifier(params)

	rl := NewRateLimiter()
	t.Cleanup(rl.Stop)
	var calls atomic.Int32
	h := rl.AuthMiddlewareWithEd25519(verifier, Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "192.0.2.40:12345"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for a credential-less request, got %d", rec.Code)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("next handler ran %d times, want 0", n)
	}
	rl.mu.Lock()
	failures := 0
	if a := rl.attempts["192.0.2.40"]; a != nil {
		failures = a.count
	}
	rl.mu.Unlock()
	if failures != 1 {
		t.Fatalf("recorded failures = %d, want 1", failures)
	}
	if !verifier.wouldDerive() {
		t.Fatal("verifier cache must stay cold after a credential-less request")
	}
}

// TestEd25519MiddlewareReplayedNonce verifies replay protection.
func TestEd25519MiddlewareReplayedNonce(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, http.HandlerFunc(okHandler))

	nonce := freshNonce(t)
	tsUnix := time.Now().Unix()

	req1 := httptest.NewRequest(http.MethodGet, "/path", nil)
	signEd25519Request(t, req1, nil, priv, tsUnix, nonce)
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("first request: expected 200, got %d", rec1.Code)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/path", nil)
	signEd25519Request(t, req2, nil, priv, tsUnix, nonce)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("replayed request: expected 401, got %d", rec2.Code)
	}
	if got := rec2.Header().Get(auth.HeaderReason); got != "replay" {
		t.Errorf("X-Portwing-Reason: got %q want %q", got, "replay")
	}
}

// TestEd25519MiddlewareConcurrentReplayReachesHandlerOnce sends two copies of
// the same signed request at once and expects exactly one to reach the handler.
func TestEd25519MiddlewareConcurrentReplayReachesHandlerOnce(t *testing.T) {
	t.Parallel()
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	t.Cleanup(rl.Stop)
	var calls atomic.Int32
	counting := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, counting)

	nonce := freshNonce(t)
	tsUnix := time.Now().Unix()
	recs := [2]*httptest.ResponseRecorder{httptest.NewRecorder(), httptest.NewRecorder()}
	reqs := [2]*http.Request{}
	for i := range reqs {
		reqs[i] = httptest.NewRequest(http.MethodGet, "/path", nil)
		signEd25519Request(t, reqs[i], nil, priv, tsUnix, nonce)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range reqs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			h.ServeHTTP(recs[i], reqs[i])
		}()
	}
	close(start)
	wg.Wait()

	var ok, replay int
	for _, rec := range recs {
		switch {
		case rec.Code == http.StatusOK:
			ok++
		case rec.Code == http.StatusUnauthorized && rec.Header().Get("X-Portwing-Reason") == "replay":
			replay++
		default:
			t.Fatalf("unexpected response: %d reason %q", rec.Code, rec.Header().Get("X-Portwing-Reason"))
		}
	}
	if ok != 1 || replay != 1 {
		t.Fatalf("got %d accepted and %d replay rejections, want 1 and 1", ok, replay)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("handler ran %d times, want 1", n)
	}
}

// TestEd25519RejectionReasonWireLiterals pins the X-Portwing-Reason header name
// and its values as the literal strings Drydock keys off, so renaming the
// constants in the auth package can't pass unnoticed.
func TestEd25519RejectionReasonWireLiterals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		want string
		do   func(t *testing.T, h http.Handler, ed Ed25519Config, priv ed25519.PrivateKey) *httptest.ResponseRecorder
	}{
		{"skewed timestamp", "timestamp-skew", func(t *testing.T, h http.Handler, ed Ed25519Config, priv ed25519.PrivateKey) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, "/path", nil)
			signEd25519Request(t, req, nil, priv, time.Now().Unix()-200, freshNonce(t))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec
		}},
		{"replayed nonce", "replay", func(t *testing.T, h http.Handler, ed Ed25519Config, priv ed25519.PrivateKey) *httptest.ResponseRecorder {
			nonce, ts := freshNonce(t), time.Now().Unix()
			first := httptest.NewRequest(http.MethodGet, "/path", nil)
			signEd25519Request(t, first, nil, priv, ts, nonce)
			firstRec := httptest.NewRecorder()
			h.ServeHTTP(firstRec, first)
			if firstRec.Code != http.StatusOK {
				t.Fatalf("first send of the nonce: expected 200, got %d", firstRec.Code)
			}
			second := httptest.NewRequest(http.MethodGet, "/path", nil)
			signEd25519Request(t, second, nil, priv, ts, nonce)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, second)
			return rec
		}},
		{"unregistered key", "unknown-key", func(t *testing.T, h http.Handler, ed Ed25519Config, priv ed25519.PrivateKey) *httptest.ResponseRecorder {
			_, other, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatalf("GenerateKey: %v", err)
			}
			req := httptest.NewRequest(http.MethodGet, "/path", nil)
			signEd25519Request(t, req, nil, other, time.Now().Unix(), freshNonce(t))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec
		}},
		{"corrupted signature", "invalid-signature", func(t *testing.T, h http.Handler, ed Ed25519Config, priv ed25519.PrivateKey) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, "/path", nil)
			signEd25519Request(t, req, nil, priv, time.Now().Unix(), freshNonce(t))
			sig, err := base64.RawURLEncoding.DecodeString(req.Header.Get("X-Portwing-Signature"))
			if err != nil {
				t.Fatalf("decoding signature: %v", err)
			}
			sig[0] ^= 0xff
			req.Header.Set("X-Portwing-Signature", base64.RawURLEncoding.EncodeToString(sig))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ed, priv := setupEd25519(t)
			rl := NewRateLimiter()
			t.Cleanup(rl.Stop)
			h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, http.HandlerFunc(okHandler))
			rec := tc.do(t, h, ed, priv)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401, got %d", rec.Code)
			}
			if got := rec.Header().Get("X-Portwing-Reason"); got != tc.want {
				t.Errorf("X-Portwing-Reason: got %q want %q", got, tc.want)
			}
		})
	}
}

// TestEd25519MiddlewareUnknownKey verifies that an unknown key returns 401.
func TestEd25519MiddlewareUnknownKey(t *testing.T) {
	t.Parallel()
	ed, _ := setupEd25519(t)
	rl := NewRateLimiter()
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, http.HandlerFunc(okHandler))

	// Generate a key that is NOT in the registry.
	_, priv2, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/path", nil)
	signEd25519Request(t, req, nil, priv2, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unknown key, got %d", rec.Code)
	}
	if got := rec.Header().Get(auth.HeaderReason); got != "unknown-key" {
		t.Errorf("X-Portwing-Reason: got %q want %q", got, "unknown-key")
	}
}

// TestRateLimitOnlyRecordsFailures verifies that the enrollment guard counts
// downstream 401s toward the rate limit, so the enrollment token cannot be
// brute-forced past the limiter.
func TestRateLimitOnlyRecordsFailures(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter()
	deny := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
	h := rl.rateLimitOnly(deny, nil)

	for i := 0; i < 10; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/portwing/enroll", nil)
		req.RemoteAddr = "192.0.2.9:40000"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/api/portwing/enroll", nil)
	req.RemoteAddr = "192.0.2.9:40000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after 10 enrollment failures, got %d", rec.Code)
	}
}

func TestRateLimitOnlyRecordsMalformedEnrollmentAbuse(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter()
	defer rl.Stop()
	malformed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
	})
	h := rl.rateLimitOnly(malformed, nil)

	for i := 0; i < 10; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/portwing/enroll", nil)
		req.RemoteAddr = "192.0.2.11:40000"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("attempt %d: expected 400, got %d", i, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/api/portwing/enroll", nil)
	req.RemoteAddr = "192.0.2.11:40000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after malformed enrollment abuse, got %d", rec.Code)
	}
}

// helpers

func readFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	return string(b), err
}

func contains(s, sub string) bool {
	return strings.Contains(s, sub)
}

// TestEd25519LockoutRejectionRecordsMetrics covers the metrics branch of the
// Ed25519 lockout rejection. Every other test of that 429 passes a nil
// registry, so the two counter calls never ran, yet production always has a
// registry: NewServer sets one unconditionally.
func TestEd25519LockoutRejectionRecordsMetrics(t *testing.T) {
	t.Parallel()
	ed, _ := setupEd25519(t)
	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	rl := NewRateLimiter()
	defer rl.Stop()

	const clientIP = "198.51.100.20"
	for i := 0; i < rl.maxFails; i++ {
		rl.recordAuthFailure(clientIP)
	}

	reg := newMetricsRegistry()
	h := rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), reg, http.HandlerFunc(okHandler))

	req := httptest.NewRequest(http.MethodGet, "/_portwing/info", nil)
	req.RemoteAddr = clientIP + ":1234"
	signEd25519Request(t, req, nil, otherPriv, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for a bad signature from a locked-out source, got %d", rec.Code)
	}

	var b strings.Builder
	reg.WritePrometheus(&b, func(value string) string { return value })
	body := b.String()
	for _, want := range []string{
		`portwing_http_requests_total{method="GET",code="429"} 1`,
		"portwing_rate_limited_total 1",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q\n%s", want, body)
		}
	}
}
