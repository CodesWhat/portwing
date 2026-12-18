// SPDX-License-Identifier: MIT

package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	mrand "math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/codeswhat/portwing/internal/auth"
)

// scenarioSigned switches loadgen from bearer traffic to Ed25519-signed
// requests. It exists so the soak exercises signed-request verification, the
// nonce LRU, replay marks and the pre-auth audit/rate tables under sustained
// load, which bearer-only traffic never reaches.
const scenarioSigned = "signed"

// Request classes. Every request the signed scenario sends belongs to one.
const (
	classValid    = "valid"
	classUnsigned = "unsigned"
	classBadSig   = "bad_signature"
)

// signedSigner signs requests the way the controller does, through
// internal/auth's canonical message and header constants (signature version 2).
type signedSigner struct {
	priv  ed25519.PrivateKey
	keyID string
}

func newSignedSigner(priv ed25519.PrivateKey, keyID string) (*signedSigner, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, errors.New("signing key is not an Ed25519 private key")
	}
	if keyID == "" {
		pub, ok := priv.Public().(ed25519.PublicKey)
		if !ok {
			return nil, errors.New("signing key has no Ed25519 public half")
		}
		keyID = auth.KeyIDForPublicKey(pub)
	}
	return &signedSigner{priv: priv, keyID: keyID}, nil
}

// sign sets the signature headers on req (which has no body) using a fresh
// nonce and the current time. When corrupt is set, the signature is flipped in
// one byte so it is well formed but cannot verify.
func (s *signedSigner) sign(req *http.Request, corrupt bool) error {
	nonce, err := auth.NewNonce()
	if err != nil {
		return err
	}
	ts := time.Now().Unix()
	msg := auth.CanonicalMessage(req.Method, auth.CanonicalRequestTarget(req.URL), auth.BodyHashHex(nil), ts, nonce)
	sig := ed25519.Sign(s.priv, msg)
	if corrupt {
		sig[0] ^= 0xff
	}
	req.Header.Set(auth.HeaderKeyID, s.keyID)
	req.Header.Set(auth.HeaderTimestamp, strconv.FormatInt(ts, 10))
	req.Header.Set(auth.HeaderNonce, nonce)
	req.Header.Set(auth.HeaderSignature, base64.RawURLEncoding.EncodeToString(sig))
	req.Header.Set(auth.HeaderSignatureVersion, auth.SignatureVersion2)
	return nil
}

// classify picks the class of the next request. r is uniform in [0,1).
func classify(r, unsignedShare, badSigShare float64) string {
	switch {
	case r < unsignedShare:
		return classUnsigned
	case r < unsignedShare+badSigShare:
		return classBadSig
	default:
		return classValid
	}
}

func randClass(unsignedShare, badSigShare float64) string {
	// #nosec G404 -- picks the benchmark request class; not security-relevant, signing nonces use crypto/rand.
	return classify(mrand.Float64(), unsignedShare, badSigShare)
}

// classCounts is one request class's response tally.
type classCounts struct {
	Total int64 `json:"total"`
	Ok2xx int64 `json:"2xx"`
	N401  int64 `json:"401"`
	N429  int64 `json:"429"`
	Other int64 `json:"other"`
}

// signedStats counts responses per request class.
type signedStats struct {
	mu      sync.Mutex
	classes map[string]*classCounts
}

func newSignedStats() *signedStats {
	return &signedStats{classes: map[string]*classCounts{
		classValid: {}, classUnsigned: {}, classBadSig: {},
	}}
}

func (s *signedStats) record(class string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.classes[class]
	c.Total++
	switch {
	case status >= 200 && status < 300:
		c.Ok2xx++
	case status == http.StatusUnauthorized:
		c.N401++
	case status == http.StatusTooManyRequests:
		c.N429++
	default:
		c.Other++
	}
}

func (s *signedStats) snapshot() map[string]classCounts {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]classCounts, len(s.classes))
	for k, v := range s.classes {
		out[k] = *v
	}
	return out
}

func validateShares(unsignedShare, badSigShare float64) error {
	for _, v := range []float64{unsignedShare, badSigShare} {
		if math.IsNaN(v) || v < 0 || v > 1 {
			return fmt.Errorf("shares must be between 0 and 1, got %v", v)
		}
	}
	if unsignedShare+badSigShare >= 1 {
		return fmt.Errorf("unsigned and bad-signature shares must leave room for valid requests, got %v + %v", unsignedShare, badSigShare)
	}
	return nil
}

// signedFailure decides whether a signed run fails. A validly signed request
// that is refused fails the run, except for 429 within max429Ratio of the
// valid requests. Unsigned and badly signed requests must be refused with 401
// (or 429 once the source is locked out); a 2xx for either is a hole.
func signedFailure(out result, max429Ratio float64) error {
	if out.TotalRequests == 0 {
		return errors.New("zero requests completed")
	}
	if out.ErrorRequests > 0 {
		return fmt.Errorf("%d transport errors", out.ErrorRequests)
	}
	valid := out.Signed[classValid]
	if valid.Total == 0 {
		return errors.New("no validly signed request completed")
	}
	if bad := valid.N401 + valid.Other; bad > 0 {
		return fmt.Errorf("%d validly signed requests were refused (%d 401, %d other)", bad, valid.N401, valid.Other)
	}
	if valid.N429 > 0 {
		ratio := float64(valid.N429) / float64(valid.Total)
		if ratio > max429Ratio {
			return fmt.Errorf("%d of %d validly signed requests rate limited (%.1f%%), over the %.1f%% budget",
				valid.N429, valid.Total, ratio*100, max429Ratio*100)
		}
	}
	if valid.Ok2xx == 0 {
		return errors.New("no validly signed request was accepted")
	}
	for _, class := range []string{classUnsigned, classBadSig} {
		c := out.Signed[class]
		if c.Ok2xx > 0 || c.Other > 0 {
			return fmt.Errorf("%s requests were not refused (%d 2xx, %d other)", class, c.Ok2xx, c.Other)
		}
	}
	return nil
}

// writeKeypair generates a throwaway Ed25519 keypair into dir: signing.pem is
// the private key the signed scenario reads, authorized_keys is the fixture
// the agent loads. It returns the key id the agent resolves the key to.
func writeKeypair(dir string) (string, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	pem, err := auth.MarshalPrivateKeyPEM(priv)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "signing.pem"), pem, 0o600); err != nil {
		return "", err
	}
	line := auth.AuthorizedKeyLine(pub, "soak-loadgen") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "authorized_keys"), []byte(line), 0o600); err != nil {
		return "", err
	}
	return auth.KeyIDForPublicKey(pub), nil
}

// defaultSignedRate is the signed scenario's default total request rate. The
// agent keeps every accepted nonce for twice the clock-skew window (120s at the
// default 60) and holds 10000 of them by default, so a source that stays above
// roughly 80 accepted requests a second fills the cache and is answered 401
// nonce-capacity, which is the agent's own limit and not a signing fault. 50 a
// second with 80% valid traffic keeps the cache about half full for the whole
// run, which is the steady state a controller would produce.
const defaultSignedRate = 50

// pacer spaces requests so that, across all workers, no more than rate start
// per second. A nil pacer, or one with rate 0, never waits.
type pacer struct {
	interval time.Duration
	next     atomic.Int64 // unix nanos of the next free slot
}

func newPacer(rate float64) *pacer {
	if rate <= 0 {
		return nil
	}
	return &pacer{interval: time.Duration(float64(time.Second) / rate)}
}

func (p *pacer) wait() {
	if p == nil {
		return
	}
	now := time.Now().UnixNano()
	slot := p.next.Add(int64(p.interval)) - int64(p.interval)
	if slot < now {
		// Idle for a while: restart from now instead of bursting to catch up.
		// A lost race here only shifts one slot by a few nanoseconds.
		p.next.Store(now + int64(p.interval))
		return
	}
	time.Sleep(time.Duration(slot - now))
}
