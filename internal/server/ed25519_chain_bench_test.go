// SPDX-License-Identifier: MIT

package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/auth"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/ops"
)

// benchEd25519 builds a registry holding one key with the given authorized_keys
// role option ("" for a full key) and a nonce cache sized for n requests.
func benchEd25519(b *testing.B, role string, n int) (Ed25519Config, ed25519.PrivateKey, string) {
	b.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		b.Fatal(err)
	}
	line := "ed25519 " + base64.StdEncoding.EncodeToString(pub) + " bench\n"
	if role != "" {
		line = "role=" + role + " " + line
	}
	path := filepath.Join(b.TempDir(), "authorized_keys")
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		b.Fatal(err)
	}
	reg := auth.NewKeyRegistry(path)
	if err := reg.Load(); err != nil {
		b.Fatal(err)
	}
	reg.SetSignaturePolicy(auth.SignaturePolicy{AgentID: "bench-agent"})
	nonces := auth.NewNonceLRUStartedAt(n+16, 60, time.Time{})
	b.Cleanup(nonces.Close)
	sum := sha256.Sum256(pub)
	return Ed25519Config{Registry: reg, Nonces: nonces, MaxSkewSeconds: 60}, priv, hex.EncodeToString(sum[:8])
}

// signedRequests pre-signs n requests so the timed loop pays only for the
// server side. Each carries a distinct nonce because the cache refuses replays.
func signedRequests(b *testing.B, n int, method, target, version string, priv ed25519.PrivateKey, keyID string) []*http.Request {
	b.Helper()
	reqs := make([]*http.Request, n)
	ts := time.Now().Unix()
	for i := range reqs {
		nb := make([]byte, 16)
		_, _ = rand.Read(nb)
		nonce := hex.EncodeToString(nb)
		r := httptest.NewRequest(method, target, nil)
		r.RemoteAddr = "192.0.2.10:40000"
		var msg []byte
		if version == auth.SignatureVersion3 {
			msg = auth.CanonicalMessageV3("bench-agent", method, auth.CanonicalRequestTarget(r.URL), auth.BodyHashHex(nil), ts, nonce)
		} else {
			msg = auth.CanonicalMessage(method, auth.CanonicalRequestTarget(r.URL), auth.BodyHashHex(nil), ts, nonce)
		}
		r.Header.Set(auth.HeaderKeyID, keyID)
		r.Header.Set(auth.HeaderTimestamp, strconv.FormatInt(ts, 10))
		r.Header.Set(auth.HeaderNonce, nonce)
		r.Header.Set(auth.HeaderSignature, base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, msg)))
		r.Header.Set(auth.HeaderSignatureVersion, version)
		reqs[i] = r
	}
	return reqs
}

type benchDiscardWriter struct{ h http.Header }

func (w *benchDiscardWriter) Header() http.Header         { return w.h }
func (w *benchDiscardWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *benchDiscardWriter) WriteHeader(int)             {}
func (w *benchDiscardWriter) Flush()                      {}

// BenchmarkEd25519Middleware measures the full signed-request path: key lookup,
// canonical message, signature check, nonce and replay marks, role gate, the
// context wrap and the audit write (ring only).
func BenchmarkEd25519Middleware(b *testing.B) {
	silenceSlog(b)
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	cases := []struct {
		name, role, version, target string
		audit                       bool
	}{
		{"v2_full_noaudit", "", auth.SignatureVersion2, "/_portwing/info", false},
		{"v3_full_noaudit", "", auth.SignatureVersion3, "/_portwing/info", false},
		{"v2_full_ring_audit", "", auth.SignatureVersion2, "/containers/json?all=1", true},
		{"v2_readonly_allowed", "readonly", auth.SignatureVersion2, "/containers/json?all=1", false},
		{"v2_readonly_forbidden", "readonly", auth.SignatureVersion2, "/containers/abc/start", false},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			method := http.MethodGet
			if c.name == "v2_readonly_forbidden" {
				method = http.MethodPost
			}
			// Requests are pre-signed per b.N, since each nonce is single use.
			n := b.N
			ed, priv, keyID := benchEd25519(b, c.role, n)
			var auditor *audit.Logger
			if c.audit {
				l, cleanup, err := audit.New("", 1000)
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(cleanup)
				auditor = l
			} else {
				auditor = noopAuditor(b)
			}
			rl := NewRateLimiter()
			b.Cleanup(rl.Stop)
			h := rl.AuthMiddlewareWithEd25519(nil, ed, auditor, nil, next)
			reqs := signedRequests(b, n, method, c.target, c.version, priv, keyID)
			w := &benchDiscardWriter{h: http.Header{}}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < n; i++ {
				h.ServeHTTP(w, reqs[i])
			}
		})
	}
}

// BenchmarkOriginGuardSources measures the ALLOWED_CIDRS gate wired the way the
// server wires it: Actor is the rate limiter's clientIP, whose string result
// the guard parses again.
func BenchmarkOriginGuardSources(b *testing.B) {
	sources, err := config.ParseSourceAllowlist([]string{"192.0.2.0/24", "10.0.0.0/8", "2001:db8::/32"})
	if err != nil {
		b.Fatal(err)
	}
	proxies, _ := ParseTrustedProxies([]string{"10.0.0.0/8"})
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	for _, tc := range []struct {
		name, remote, xff string
	}{
		{"direct", "192.0.2.10:40000", ""},
		{"via_trusted_proxy", "10.0.0.5:40000", "192.0.2.77"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			rl := NewRateLimiter()
			b.Cleanup(rl.Stop)
			rl.SetTrustedProxies(proxies)
			h := ops.OriginGuard{Sources: sources, Actor: rl.clientIP}.Wrap(next)
			req := httptest.NewRequest(http.MethodGet, "/containers/json", nil)
			req.RemoteAddr = tc.remote
			if tc.xff != "" {
				req.Header.Set("X-Forwarded-For", tc.xff)
			}
			w := &benchDiscardWriter{h: http.Header{}}
			b.ReportAllocs()
			for b.Loop() {
				h.ServeHTTP(w, req)
			}
		})
	}
}

// BenchmarkReadonlyRequestAllowed measures the readonly role gate on routes
// that match early, late and never.
func BenchmarkReadonlyRequestAllowed(b *testing.B) {
	for _, tc := range []struct{ name, method, target string }{
		{"info", http.MethodGet, "/_portwing/info"},
		{"containers_json_query", http.MethodGet, "/v1.47/containers/json?all=1&filters=%7B%7D"},
		{"container_logs", http.MethodGet, "/containers/0123456789ab/logs?stdout=1&follow=1"},
		{"network_prefix", http.MethodGet, "/networks/abc"},
		{"denied_start", http.MethodPost, "/containers/0123456789ab/start"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			req := httptest.NewRequest(tc.method, tc.target, nil)
			b.ReportAllocs()
			for b.Loop() {
				_ = readonlyRequestAllowed(req)
			}
		})
	}
}

// BenchmarkStatusRecorderFlush measures a flush through the recorder, which
// FlushError now routes via http.NewResponseController.
func BenchmarkStatusRecorderFlush(b *testing.B) {
	rec := httptest.NewRecorder()
	sr := &statusRecorder{ResponseWriter: rec, code: http.StatusOK}
	b.Run("FlushError", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = sr.FlushError()
		}
	})
	b.Run("ResponseController", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = http.NewResponseController(sr).Flush()
		}
	})
}
