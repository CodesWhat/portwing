// SPDX-License-Identifier: MIT

package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// startupFloorStart is the instant the tests treat as process start. It is a
// whole second so the floor (start less the 1s grace) lands on a whole-second
// timestamp.
var startupFloorStart = time.Unix(1800000000, 0)

// TestVerifyRequest_StartupFloor pins the S2 contract: a signed request whose
// timestamp is older than the process start less a 1s grace is refused with
// ErrTimestampSkew even though the skew window would accept it, because the
// previous process could have accepted it and this one has no memory of its
// nonce. A request signed at or after the start verifies at once. Every
// signature version is covered.
func TestVerifyRequest_StartupFloor(t *testing.T) {
	// Not parallel: pinVerifyClock swaps the package-global clock.
	const window = 60
	now := startupFloorStart.Add(10 * time.Second)

	start := startupFloorStart.Unix()
	tests := []struct {
		name    string
		ts      int64
		wantErr error
	}{
		{name: "signed well before start", ts: start - 30, wantErr: ErrTimestampSkew},
		{name: "controller clock 40s behind, signed after start", ts: now.Unix() - 40, wantErr: ErrTimestampSkew},
		{name: "two seconds before start", ts: start - 2, wantErr: ErrTimestampSkew},
		{name: "one second before start, inside the grace", ts: start - 1, wantErr: nil},
		{name: "signed at the start second", ts: start, wantErr: nil},
		{name: "fresh request", ts: now.Unix(), wantErr: nil},
		{name: "future-dated", ts: now.Unix() + window, wantErr: nil},
	}
	for _, version := range []string{"legacy", "v2", "v3"} {
		for _, tt := range tests {
			t.Run(version+"/"+tt.name, func(t *testing.T) {
				pinVerifyClock(t, now)
				reg, lru, pub, priv := v3Setup(t, SignaturePolicy{})
				lru.started = startupFloorStart

				req := httptest.NewRequest(http.MethodGet, "/api/portwing/health", nil)
				nonce := randomNonce(t)
				switch version {
				case "legacy":
					// For a query-free path the legacy and v2 messages are the same bytes.
					signRequest(t, req, nil, priv, pub, tt.ts, nonce)
					req.Header.Del(HeaderSignatureVersion)
				case "v2":
					signRequest(t, req, nil, priv, pub, tt.ts, nonce)
				case "v3":
					signRequestV3(t, req, nil, priv, pub, testAgentID, tt.ts, nonce)
				}

				_, err := VerifyRequestDetailed(req, nil, reg, lru, window)
				if tt.wantErr == nil {
					if err != nil {
						t.Fatalf("err = %v, want accepted", err)
					}
					return
				}
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				if got := ReasonFor(err); got != "timestamp-skew" {
					t.Fatalf("reason = %q, want timestamp-skew", got)
				}

				// The same timestamp is inside the skew window: with no floor the
				// request verifies, so the refusal above is the floor and nothing else.
				lru.started = time.Time{}
				if _, err := VerifyRequestDetailed(req, nil, reg, lru, window); err != nil {
					t.Fatalf("control without a startup floor: %v", err)
				}
			})
		}
	}
}

// TestVerifyRequest_StartupFloorRefusesCrossRestartReplay is the S2 replay
// itself: a normally dated request cache A accepted is refused by a cache B
// created after it, even though its timestamp is still inside the skew window.
// Start times are simulated with the cache's own field, including a start that
// is not on a whole second. A request signed right after B started is accepted.
func TestVerifyRequest_StartupFloorRefusesCrossRestartReplay(t *testing.T) {
	// Not parallel: pinVerifyClock swaps the package-global clock.
	const window = 60
	base := time.Unix(1800000000, 0)
	cases := []struct {
		name string
		aGap time.Duration // when A accepted the request, past base
		bGap time.Duration // B's start, past A's accept
		bUse time.Duration // clock when the replay arrives, past B's start
	}{
		{name: "quick restart", aGap: 30 * time.Second, bGap: 3 * time.Second, bUse: 5 * time.Second},
		{name: "replay late in the window", aGap: 30 * time.Second, bGap: 4 * time.Second, bUse: 50 * time.Second},
		{name: "fractional second start", aGap: 30*time.Second + 400*time.Millisecond, bGap: 2900 * time.Millisecond, bUse: 3 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg, cacheA, pub, priv := testSetup(t)
			cacheB := NewNonceLRU(100, window)
			t.Cleanup(cacheB.Close)

			// A has been up long enough that its own floor is behind it.
			acceptedAt := base.Add(tc.aGap)
			cacheA.started = acceptedAt.Add(-2 * window * time.Second)
			cacheB.started = acceptedAt.Add(tc.bGap)

			req := httptest.NewRequest(http.MethodGet, "/api/portwing/health", nil)
			signRequest(t, req, nil, priv, pub, acceptedAt.Unix(), randomNonce(t))

			pinVerifyClock(t, acceptedAt)
			if _, err := VerifyRequestDetailed(req, nil, reg, cacheA, window); err != nil {
				t.Fatalf("cache A refused the original request: %v", err)
			}

			replayAt := cacheB.started.Add(tc.bUse)
			pinVerifyClock(t, replayAt)
			skew := replayAt.Sub(time.Unix(acceptedAt.Unix(), 0))
			if skew > window*time.Second || skew < -window*time.Second {
				t.Fatalf("test setup: replay skew %v is outside the window, so the floor is not what refuses it", skew)
			}
			_, err := VerifyRequestDetailed(req, nil, reg, cacheB, window)
			if !errors.Is(err, ErrTimestampSkew) {
				t.Fatalf("cache B err = %v, want ErrTimestampSkew", err)
			}
			if got := ReasonFor(err); got != "timestamp-skew" {
				t.Fatalf("reason = %q, want timestamp-skew", got)
			}

			// A fresh request signed after B started verifies at once.
			fresh := httptest.NewRequest(http.MethodGet, "/api/portwing/health", nil)
			signRequest(t, fresh, nil, priv, pub, replayAt.Unix(), randomNonce(t))
			if _, err := VerifyRequestDetailed(fresh, nil, reg, cacheB, window); err != nil {
				t.Fatalf("fresh request after restart: %v", err)
			}
		})
	}
}

// TestVerifyRequest_StartupFloorAcceptsRequestSignedAtStart mirrors the tagged
// integration tests: they sign with the current time right after the agent
// starts. A cache built at start must accept a request signed in that same
// second, with the clock anywhere inside it.
func TestVerifyRequest_StartupFloorAcceptsRequestSignedAtStart(t *testing.T) {
	// Not parallel: pinVerifyClock swaps the package-global clock.
	const window = 60
	for _, frac := range []time.Duration{0, 400 * time.Millisecond, 999 * time.Millisecond} {
		start := startupFloorStart.Add(frac)
		pinVerifyClock(t, start)
		reg, lru, pub, priv := testSetup(t)
		lru.started = start

		req := httptest.NewRequest(http.MethodGet, "/api/portwing/health", nil)
		signRequest(t, req, nil, priv, pub, start.Unix(), randomNonce(t))
		if _, err := VerifyRequestDetailed(req, nil, reg, lru, window); err != nil {
			t.Fatalf("request signed at start (+%v): %v", frac, err)
		}
	}
}

// TestVerifyRequest_StartupFloorKeepsReplayCheck proves the floor does not
// replace the nonce cache: inside one process a replay of an accepted request
// is still caught as a replay.
func TestVerifyRequest_StartupFloorKeepsReplayCheck(t *testing.T) {
	reg, lru, pub, priv := testSetup(t)
	req := httptest.NewRequest(http.MethodGet, "/api/portwing/health", nil)
	signRequest(t, req, nil, priv, pub, time.Now().Unix(), randomNonce(t))

	if _, err := VerifyRequestDetailed(req, nil, reg, lru, 60); err != nil {
		t.Fatalf("first request: %v", err)
	}
	if _, err := VerifyRequestDetailed(req, nil, reg, lru, 60); !errors.Is(err, ErrNonceReplay) {
		t.Fatalf("replay err = %v, want ErrNonceReplay", err)
	}
}

// TestNewNonceLRU_RecordsStart checks the verifier's start time is taken when
// the cache is built, which is what the floor measures from.
func TestNewNonceLRU_RecordsStart(t *testing.T) {
	before := time.Now()
	lru := NewNonceLRU(10, 60)
	t.Cleanup(lru.Close)
	after := time.Now()
	if lru.started.Before(before) || lru.started.After(after) {
		t.Fatalf("started = %v, want within [%v, %v]", lru.started, before, after)
	}
}
