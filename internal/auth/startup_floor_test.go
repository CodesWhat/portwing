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
// whole second so the floor (start minus one second) lands on a whole-second
// timestamp.
var startupFloorStart = time.Unix(1800000000, 0)

// TestVerifyRequest_StartupFloor pins the S2 contract: once the nonce cache has
// started, a signed request whose timestamp is older than start minus the grace
// is refused with ErrTimestampSkew even though the skew window would accept it,
// because the previous process could have accepted it and this one has no
// memory of its nonce. Every signature version is covered.
func TestVerifyRequest_StartupFloor(t *testing.T) {
	// Not parallel: pinVerifyClock swaps the package-global clock.
	const window = 60
	now := startupFloorStart.Add(10 * time.Second)

	floor := startupFloorStart.Unix() - int64(startupFloorGrace/time.Second)
	tests := []struct {
		name    string
		ts      int64
		wantErr error
	}{
		{name: "well before start but inside the skew window", ts: startupFloorStart.Unix() - 8, wantErr: ErrTimestampSkew},
		{name: "one second past the floor", ts: floor - 1, wantErr: ErrTimestampSkew},
		{name: "exactly on the floor (clock-jitter grace)", ts: floor, wantErr: nil},
		{name: "at start", ts: startupFloorStart.Unix(), wantErr: nil},
		{name: "fresh request", ts: now.Unix(), wantErr: nil},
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
