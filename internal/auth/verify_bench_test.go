// SPDX-License-Identifier: MIT

package auth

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
)

// BenchmarkCanonicalMessage measures building the signed message, which runs
// once per signed request.
func BenchmarkCanonicalMessage(b *testing.B) {
	nonce := "0123456789abcdef0123456789abcdef"
	hash := BodyHashHex([]byte("body"))
	b.Run("v2", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = CanonicalMessage("GET", "/containers/json?all=1", hash, 1765320000, nonce)
		}
	})
	b.Run("v3", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = CanonicalMessageV3("bench-agent", "GET", "/containers/json?all=1", hash, 1765320000, nonce)
		}
	})
}

// BenchmarkVerifyRequest measures VerifyRequestDetailed for a valid v2 and v3
// signature, with the Ed25519 check itself reported alongside so the overhead
// around it is visible.
func BenchmarkVerifyRequest(b *testing.B) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		b.Fatal(err)
	}
	path := filepath.Join(b.TempDir(), "authorized_keys")
	if err := os.WriteFile(path, []byte("ed25519 "+base64.StdEncoding.EncodeToString(pub)+" bench\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	reg := NewKeyRegistry(path)
	if err := reg.Load(); err != nil {
		b.Fatal(err)
	}
	reg.SetSignaturePolicy(SignaturePolicy{AgentID: "bench-agent"})
	sum := sha256.Sum256(pub)
	keyID := hex.EncodeToString(sum[:8])

	b.Run("ed25519_verify_only", func(b *testing.B) {
		msg := CanonicalMessage("GET", "/x", emptyBodyHash, 1, "n")
		sig := ed25519.Sign(priv, msg)
		b.ReportAllocs()
		for b.Loop() {
			_ = ed25519.Verify(pub, msg, sig)
		}
	})

	for _, version := range []string{SignatureVersion2, SignatureVersion3} {
		b.Run("v"+version, func(b *testing.B) {
			n := b.N
			lru := NewNonceLRUStartedAt(n+16, 60, time.Time{})
			b.Cleanup(lru.Close)
			ts := time.Now().Unix()
			reqs := make([]*http.Request, n)
			for i := range reqs {
				nb := make([]byte, 16)
				_, _ = rand.Read(nb)
				nonce := hex.EncodeToString(nb)
				r := httptest.NewRequest(http.MethodGet, "/containers/json?all=1", nil)
				var msg []byte
				if version == SignatureVersion3 {
					msg = CanonicalMessageV3("bench-agent", r.Method, CanonicalRequestTarget(r.URL), emptyBodyHash, ts, nonce)
				} else {
					msg = CanonicalMessage(r.Method, CanonicalRequestTarget(r.URL), emptyBodyHash, ts, nonce)
				}
				r.Header.Set(HeaderKeyID, keyID)
				r.Header.Set(HeaderTimestamp, strconv.FormatInt(ts, 10))
				r.Header.Set(HeaderNonce, nonce)
				r.Header.Set(HeaderSignature, base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, msg)))
				r.Header.Set(HeaderSignatureVersion, version)
				reqs[i] = r
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < n; i++ {
				if _, err := VerifyRequestDetailed(reqs[i], nil, reg, lru, 60); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
