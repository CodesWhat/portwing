// SPDX-License-Identifier: MIT

package auth

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// FuzzPrecheckSignatureHeaders feeds arbitrary signature header values to the
// header-only half of verification, which runs before the body is read and
// before any signature is checked. It may reject only with the errors a caller
// without the key can reach, it must not depend on anything but the headers
// and the registry, and VerifyRequestDetailed must agree with it on every
// header it rejects.
func FuzzPrecheckSignatureHeaders(f *testing.F) {
	privateKey := ed25519.NewKeyFromSeed([]byte("portwing-auth-prechk-seed-000001"))
	publicKey := privateKey.Public().(ed25519.PublicKey)
	keyHash := sha256.Sum256(publicKey)
	keyID := hex.EncodeToString(keyHash[:8])
	registry := NewKeyRegistry("")
	registry.keys[keyID] = &AuthorizedKey{KeyID: keyID, PubKey: publicKey}

	validNonce := "00112233445566778899aabbccddeeff"
	validSig := base64.RawURLEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))
	f.Add(keyID, "1700000000", validNonce, validSig, SignatureVersion2)
	f.Add(keyID, "1700000000", validNonce, validSig, SignatureVersion3)
	f.Add(keyID, "1700000000", validNonce, validSig, "")
	f.Add("", "", "", "", "")
	f.Add(keyID, "", validNonce, validSig, "")
	f.Add("unknown-key", "1700000000", validNonce, validSig, SignatureVersion2)
	f.Add(keyID, "not-a-time", validNonce, validSig, SignatureVersion2)
	f.Add(keyID, "9223372036854775808", validNonce, validSig, SignatureVersion2)
	f.Add(keyID, "-1", strings.Repeat("G", 32), validSig, SignatureVersion2)
	f.Add(keyID, "1700000000", strings.Repeat("a", 31), validSig, SignatureVersion2)
	f.Add(keyID, "1700000000", strings.ToUpper(validNonce), "%%%", SignatureVersion2)
	f.Add(keyID, "1700000000", validNonce, validSig+"=", "99")
	f.Add(" "+keyID+" ", "+17", validNonce, strings.Repeat("A", 4096), SignatureVersion3)

	headerErrors := []error{ErrMissingHeaders, ErrInvalidNonce, ErrUnknownKey, ErrBadSignature, ErrInvalidSig}
	isHeaderError := func(err error) bool {
		for _, want := range headerErrors {
			if errors.Is(err, want) {
				return true
			}
		}
		return false
	}

	f.Fuzz(func(t *testing.T, fuzzKeyID, fuzzTimestamp, fuzzNonce, fuzzSignature, fuzzVersion string) {
		// One nonce cache per callback, closed on every path: each cache starts
		// a cleanup goroutine and ticker that would otherwise outlive the
		// iteration.
		lru := NewNonceLRU(1, 60)
		lru.started = time.Time{} // these tests sign near now; the startup floor has its own tests
		defer lru.Close()
		newRequest := func(method, target, version string) *http.Request {
			parsed, err := url.ParseRequestURI(target)
			if err != nil {
				t.Fatalf("seed target %q: %v", target, err)
			}
			req := &http.Request{Method: method, URL: parsed, Header: make(http.Header)}
			req.Header.Set(HeaderKeyID, fuzzKeyID)
			req.Header.Set(HeaderTimestamp, fuzzTimestamp)
			req.Header.Set(HeaderNonce, fuzzNonce)
			req.Header.Set(HeaderSignature, fuzzSignature)
			req.Header.Set(HeaderSignatureVersion, version)
			return req
		}

		req := newRequest(http.MethodGet, "/containers/json", fuzzVersion)
		err := PrecheckSignatureHeaders(req, registry)

		// Nothing but the headers and the registry may decide the result: not
		// the method, the target or the signature version.
		other := newRequest(http.MethodPost, "/v1.44/images/create?fromImage=a", SignatureVersion3)
		if otherErr := PrecheckSignatureHeaders(other, registry); !errors.Is(otherErr, err) && !errors.Is(err, otherErr) {
			t.Fatalf("precheck result depends on more than the headers: %v vs %v", err, otherErr)
		}

		if err != nil {
			if !isHeaderError(err) {
				t.Fatalf("precheck returned %v, which a caller without the key must not be able to reach", err)
			}
			if got := ReasonFor(err); got == "" {
				t.Fatalf("ReasonFor(%v) is empty", err)
			}
			if got := RejectionDetail(err); got != "unauthorized" {
				t.Fatalf("RejectionDetail(%v) = %q, want the generic body for a pre-signature rejection", err, got)
			}
			if _, verifyErr := VerifyRequestDetailed(req, nil, registry, lru, 60); !errors.Is(verifyErr, err) {
				t.Fatalf("VerifyRequestDetailed returned %v where precheck returned %v", verifyErr, err)
			}
			return
		}

		// Accepted: every header-level rule has to hold.
		if fuzzKeyID != keyID {
			t.Fatalf("precheck accepted unknown key ID %q", fuzzKeyID)
		}
		if len(fuzzNonce) != 32 {
			t.Fatalf("precheck accepted nonce %q of length %d", fuzzNonce, len(fuzzNonce))
		}
		if _, decodeErr := hex.DecodeString(fuzzNonce); decodeErr != nil {
			t.Fatalf("precheck accepted non-hex nonce %q", fuzzNonce)
		}
		if _, parseErr := strconv.ParseInt(fuzzTimestamp, 10, 64); parseErr != nil {
			t.Fatalf("precheck accepted timestamp %q", fuzzTimestamp)
		}
		if decoded, decodeErr := base64.RawURLEncoding.DecodeString(fuzzSignature); decodeErr != nil || len(decoded) != ed25519.SignatureSize {
			t.Fatalf("precheck accepted signature %q", fuzzSignature)
		}
		if _, verifyErr := VerifyRequestDetailed(req, nil, registry, lru, 60); isHeaderError(verifyErr) && !errors.Is(verifyErr, ErrBadSignature) {
			t.Fatalf("VerifyRequestDetailed returned header error %v for headers precheck accepted", verifyErr)
		}
	})
}
