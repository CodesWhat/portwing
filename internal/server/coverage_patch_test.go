// SPDX-License-Identifier: MIT

package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/metrics"
)

func TestSweepExpiredDropsClosedStallWindows(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter()
	defer rl.Stop()

	now := time.Now()
	rl.mu.Lock()
	rl.stalls["expired"] = &ipAttempts{count: 3, firstFail: now.Add(-2 * rl.window)}
	rl.stalls["recent"] = &ipAttempts{count: 3, firstFail: now}
	rl.mu.Unlock()

	rl.sweepExpired(now)

	rl.mu.Lock()
	defer rl.mu.Unlock()
	if _, ok := rl.stalls["expired"]; ok {
		t.Error("kept a stall entry whose window had closed")
	}
	if _, ok := rl.stalls["recent"]; !ok {
		t.Error("dropped a stall entry still inside its window")
	}
}

func TestRecordStallBudget(t *testing.T) {
	t.Parallel()

	t.Run("lazily creates the table", func(t *testing.T) {
		t.Parallel()
		rl := NewRateLimiter()
		defer rl.Stop()
		rl.mu.Lock()
		rl.stalls = nil
		rl.mu.Unlock()
		if rl.recordStall("203.0.113.1") {
			t.Fatal("the first stall from a source is within budget")
		}
		rl.mu.Lock()
		defer rl.mu.Unlock()
		if rl.stalls["203.0.113.1"] == nil {
			t.Fatal("the stall was not recorded")
		}
	})

	t.Run("full table refuses new sources only", func(t *testing.T) {
		t.Parallel()
		rl := NewRateLimiter()
		defer rl.Stop()
		rl.maxIPs = 1
		if rl.recordStall("203.0.113.2") {
			t.Fatal("the first source fits the table")
		}
		if !rl.recordStall("203.0.113.3") {
			t.Fatal("a source that cannot be tracked must count as over budget")
		}
		if rl.recordStall("203.0.113.2") {
			t.Fatal("a tracked source under its limit stays within budget")
		}
	})

	t.Run("window reset restarts the count", func(t *testing.T) {
		t.Parallel()
		rl := NewRateLimiter()
		defer rl.Stop()
		for i := 0; i < rl.maxFails; i++ {
			rl.recordStall("203.0.113.4")
		}
		if !rl.recordStall("203.0.113.4") {
			t.Fatal("the source should be at its stall limit")
		}
		rl.mu.Lock()
		rl.stalls["203.0.113.4"].firstFail = time.Now().Add(-2 * rl.window)
		rl.mu.Unlock()
		if rl.recordStall("203.0.113.4") {
			t.Fatal("a stall after the window closed starts a fresh count")
		}
		rl.mu.Lock()
		defer rl.mu.Unlock()
		if got := rl.stalls["203.0.113.4"].count; got != 1 {
			t.Fatalf("count after reset = %d, want 1", got)
		}
	})
}

func TestAuthMiddlewareCapacityRejectionIsMetered(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter()
	defer rl.Stop()
	reg := metrics.NewRegistry()

	h := rl.AuthMiddlewareWithEd25519(saturatedTokenVerifier{}, Ed25519Config{}, noAudit(t), reg, http.HandlerFunc(okHandler))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "192.0.2.40:12345"
	req.Header.Set(headerPortwingToken, "presented")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	var out strings.Builder
	reg.WritePrometheus(&out, metrics.EscapeLabelValue)
	if !strings.Contains(out.String(), "portwing_rate_limited_total 1") {
		t.Fatalf("rate-limited counter missing: %s", out.String())
	}
}
