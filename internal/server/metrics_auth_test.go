// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/metrics"
)

const (
	testStandardBearer = "control-plane-value"
	testMetricsBearer  = "scrape-only-value"
)

// metricsAuthRoutes covers every route group the standard credential reaches
// besides /metrics: the Docker proxy catch-all, agent info, the audit routes,
// the alias metrics path, MCP, Compose and key rotation.
var metricsAuthRoutes = []struct{ method, path string }{
	{http.MethodGet, "/containers/json"},
	{http.MethodPost, "/containers/abc/stop"},
	{http.MethodGet, "/_portwing/info"},
	{http.MethodGet, "/_portwing/audit"},
	{http.MethodGet, "/_portwing/audit/export"},
	{http.MethodGet, "/_portwing/metrics"},
	{http.MethodPost, "/_portwing/mcp"},
	{http.MethodPost, "/_portwing/compose"},
	{http.MethodGet, "/_portwing/auth/rotation"},
}

// serveWith sends one request with the credential in the given header from a
// distinct client address so one test's 401s never feed another's lockout.
func serveWith(handler http.Handler, n int, method, path, header, credential string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
	req.RemoteAddr = fmt.Sprintf("192.0.2.%d:4000", n%250+1)
	switch header {
	case "bearer":
		req.Header.Set("Authorization", "Bearer "+credential)
	case "portwing":
		req.Header.Set(headerPortwingToken, credential)
	case "dd":
		req.Header.Set(headerDrydockAgentSecret, credential)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestMetricsCredentialWorksOnMetricsOnly(t *testing.T) {
	t.Parallel()
	_, handler := newRouteTestServer(t, routeTestServerOpts{token: testStandardBearer, metricsAuth: testMetricsBearer})

	for i, header := range []string{"bearer", "portwing", "dd"} {
		t.Run("accepted on GET /metrics via "+header, func(t *testing.T) {
			rec := serveWith(handler, i, http.MethodGet, "/metrics", header, testMetricsBearer)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /metrics with the metrics credential = %d, want 200: %s", rec.Code, rec.Body.String())
			}
		})
	}

	for i, route := range metricsAuthRoutes {
		t.Run("refused on "+route.method+" "+route.path, func(t *testing.T) {
			rec := serveWith(handler, i+10, route.method, route.path, "bearer", testMetricsBearer)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s with the metrics credential = %d, want 401", route.method, route.path, rec.Code)
			}
		})
	}
}

// The route pattern serves HEAD as well as GET, so the metrics credential works
// for both and the docs say so. Other methods on /metrics are not accepted.
func TestMetricsCredentialWorksOnGetAndHeadOnly(t *testing.T) {
	t.Parallel()
	_, handler := newRouteTestServer(t, routeTestServerOpts{token: testStandardBearer, metricsAuth: testMetricsBearer})

	if rec := serveWith(handler, 1, http.MethodHead, "/metrics", "bearer", testMetricsBearer); rec.Code != http.StatusOK {
		t.Fatalf("HEAD /metrics with the metrics credential = %d, want 200", rec.Code)
	}
	if rec := serveWith(handler, 2, http.MethodPost, "/metrics", "bearer", testMetricsBearer); rec.Code == http.StatusOK {
		t.Fatalf("POST /metrics with the metrics credential = %d, want it refused", rec.Code)
	}
}

func TestMetricsCredentialStandardCredentialStillWorks(t *testing.T) {
	t.Parallel()
	_, handler := newRouteTestServer(t, routeTestServerOpts{token: testStandardBearer, metricsAuth: testMetricsBearer})

	if rec := serveWith(handler, 1, http.MethodGet, "/metrics", "bearer", testStandardBearer); rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics with the standard credential = %d, want 200", rec.Code)
	}
	if rec := serveWith(handler, 2, http.MethodGet, "/containers/json", "bearer", testStandardBearer); rec.Code == http.StatusUnauthorized {
		t.Fatalf("standard credential refused on /containers/json")
	}
}

func TestMetricsCredentialWrongOrMissingIsRefusedOnMetrics(t *testing.T) {
	t.Parallel()
	_, handler := newRouteTestServer(t, routeTestServerOpts{token: testStandardBearer, metricsAuth: testMetricsBearer})

	if rec := serveWith(handler, 1, http.MethodGet, "/metrics", "bearer", "something-else"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong credential on /metrics = %d, want 401", rec.Code)
	}
	if rec := serveWith(handler, 2, http.MethodGet, "/metrics", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no credential on /metrics = %d, want 401", rec.Code)
	}
}

func TestMetricsCredentialUnsetLeavesBehaviorUnchanged(t *testing.T) {
	t.Parallel()
	s, handler := newRouteTestServer(t, routeTestServerOpts{token: testStandardBearer})

	if s.metricsVerifier != nil {
		t.Fatal("metricsVerifier must stay nil when no metrics credential is configured")
	}
	if rec := serveWith(handler, 1, http.MethodGet, "/metrics", "bearer", testMetricsBearer); rec.Code != http.StatusUnauthorized {
		t.Fatalf("an unconfigured metrics credential must not authenticate: got %d", rec.Code)
	}
	if rec := serveWith(handler, 2, http.MethodGet, "/metrics", "bearer", testStandardBearer); rec.Code != http.StatusOK {
		t.Fatalf("standard credential on /metrics = %d, want 200", rec.Code)
	}
}

// With only Ed25519 keys configured there is no standard bearer; the metrics
// credential is then the one bearer the agent accepts, on /metrics alone.
func TestMetricsCredentialWithEd25519Only(t *testing.T) {
	t.Parallel()
	_, handler := newRouteTestServer(t, routeTestServerOpts{enroll: true, metricsAuth: testMetricsBearer})

	if rec := serveWith(handler, 1, http.MethodGet, "/metrics", "bearer", testMetricsBearer); rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200", rec.Code)
	}
	if rec := serveWith(handler, 2, http.MethodGet, "/containers/json", "bearer", testMetricsBearer); rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /containers/json = %d, want 401", rec.Code)
	}
}

func TestMetricsCredentialIgnoredWhenAuthIsOff(t *testing.T) {
	t.Parallel()
	s, _ := newRouteTestServer(t, routeTestServerOpts{metricsAuth: testMetricsBearer})
	if s.metricsVerifier != nil {
		t.Fatal("metrics credential must be ignored while authentication is off")
	}
}

func TestMetricsCredentialVerifierWithTokenHash(t *testing.T) {
	t.Parallel()
	phc, err := HashToken(testStandardBearer)
	if err != nil {
		t.Fatalf("HashToken: %v", err)
	}
	params, err := ParsePHC(phc)
	if err != nil {
		t.Fatal(err)
	}
	standard := newArgon2Verifier(params)
	v := newMetricsCredentialVerifier(testMetricsBearer, standard)

	// Checked first: verifying the standard credential warms the derivation cache.
	if !v.wouldDerive() {
		t.Fatal("wouldDerive must report the standard verifier's cold state")
	}

	if !v.Verify(testMetricsBearer) || !v.Verify(testStandardBearer) {
		t.Fatal("both the metrics and the standard credential must verify")
	}
	if v.Verify("nope") {
		t.Fatal("an unknown credential must not verify")
	}
	if ok, attempted := v.VerifyWithCapacity(testMetricsBearer); !ok || !attempted {
		t.Fatalf("VerifyWithCapacity(metrics) = %v, %v", ok, attempted)
	}
	if !v.verifyCheap(testMetricsBearer) || v.verifyCheap(testStandardBearer) {
		t.Fatal("verifyCheap must compare the metrics credential alone")
	}
	if ok, ran := v.verifyRecovery(testMetricsBearer); ok || !ran {
		t.Fatalf("verifyRecovery must not accept the metrics credential: got %v, %v", ok, ran)
	}
	if ok, _ := v.verifyRecovery(testStandardBearer); !ok {
		t.Fatal("verifyRecovery must fall through to the standard verifier")
	}

	bare := newMetricsCredentialVerifier(testMetricsBearer, nil)
	if bare.wouldDerive() || bare.Verify(testStandardBearer) {
		t.Fatal("a verifier with no standard side must accept the metrics credential only")
	}
	if ok, attempted := bare.VerifyWithCapacity("nope"); ok || !attempted {
		t.Fatalf("bare VerifyWithCapacity(nope) = %v, %v", ok, attempted)
	}
	if ok, ran := bare.verifyRecovery("nope"); ok || !ran {
		t.Fatalf("bare verifyRecovery(nope) = %v, %v", ok, ran)
	}
}

// A valid metrics scrape from a locked-out shared address succeeds under the
// source's cheap comparison allowance and leaves the one cold TOKEN_HASH
// recovery for the control credential, which then still recovers.
func TestMetricsScrapeDoesNotSpendColdRecovery(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	standard, derivations := countingArgon2Verifier(testStandardBearer)
	h := rl.AuthMiddlewareWithEd25519(newMetricsCredentialVerifier(testMetricsBearer, standard), Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
	const ip = "203.0.113.90"
	lockOut(rl, ip)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(ip, testMetricsBearer))
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics scrape from a locked-out source, cold hash: status %d, want 200", rec.Code)
	}
	if got := derivations.Load(); got != 0 {
		t.Fatalf("a metrics scrape ran %d cold derivations, want 0", got)
	}
	if !rl.recoveryAvailable(ip) {
		t.Fatal("a metrics scrape spent the cold recovery")
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(ip, testStandardBearer))
	if rec.Code != http.StatusOK {
		t.Fatalf("control bearer after a scrape: status %d, want 200", rec.Code)
	}
	if got := derivations.Load(); got != 1 {
		t.Fatalf("recovery ran %d derivations, want 1", got)
	}
}

// With the recovery already spent a valid scrape still gets through, and a
// wrong guess is charged to the comparison allowance, not the recovery.
func TestMetricsScrapeSucceedsAfterRecoverySpent(t *testing.T) {
	t.Parallel()
	rl := NewRateLimiter()
	defer rl.Stop()
	standard, derivations := countingArgon2Verifier(testStandardBearer)
	h := rl.AuthMiddlewareWithEd25519(newMetricsCredentialVerifier(testMetricsBearer, standard), Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
	const ip = "203.0.113.91"
	lockOut(rl, ip)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(ip, "wrong"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("wrong guess spending the recovery: status %d, want 429", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(ip, testMetricsBearer))
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics scrape after the recovery was spent: status %d, want 200", rec.Code)
	}
	if got := derivations.Load(); got != 1 {
		t.Fatalf("derivations = %d, want 1 (the wrong guess)", got)
	}
}

// A metrics credential that verifies against TOKEN_HASH would hand the scraper
// the control bearer, so startup refuses it; a distinct one starts.
func TestNewServerRefusesMetricsCredentialMatchingTokenHash(t *testing.T) {
	t.Parallel()
	phc, err := HashToken(testStandardBearer)
	if err != nil {
		t.Fatalf("HashToken: %v", err)
	}
	client, stop := newStubDockerClient(t)
	defer stop()

	cfg := minimalConfig()
	cfg.TokenHash = phc
	cfg.MetricsAuth = testStandardBearer
	_, err = NewServer(cfg, client, &stubServerAdapter{})
	if err == nil || !strings.Contains(err.Error(), "different credential than TOKEN_HASH") {
		t.Fatalf("NewServer error = %v, want it to refuse a metrics credential matching TOKEN_HASH", err)
	}

	cfg = minimalConfig()
	cfg.TokenHash = phc
	cfg.MetricsAuth = testMetricsBearer
	s, err := NewServer(cfg, client, &stubServerAdapter{})
	if err != nil {
		t.Fatalf("a distinct metrics credential must start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.Shutdown(ctx)
}

// A scrape that authenticated only with the metrics credential is budgeted in
// the audit ring, so a flood of scrapes can't push control records out. The
// standard credential on /metrics is a control caller and keeps its record, and
// the sink and counters still see every scrape.
func TestMetricsOnlyScrapeFloodCannotEvictControlRecords(t *testing.T) {
	t.Parallel()
	const capacity = 256
	auditor, cleanup, err := audit.New("", capacity)
	if err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	defer cleanup()
	rl := NewRateLimiter()
	defer rl.Stop()
	reg := metrics.NewRegistry()
	h := rl.AuthMiddlewareWithEd25519(newMetricsCredentialVerifier(testMetricsBearer, newRawTokenVerifier(testStandardBearer)), Ed25519Config{}, auditor, reg, http.HandlerFunc(okHandler))

	const control = 150
	for i := 0; i < control; i++ {
		auditor.APIRequest("10.0.0.1", http.MethodPost, fmt.Sprintf("/containers/%d/restart", i), audit.OutcomeAllowed, http.StatusNoContent, 1, audit.WithKeyID("key-1"))
	}
	const scrapes = 5000
	for i := 0; i < scrapes; i++ {
		// Distinct paths, so none of them coalesce into one another.
		req := tokenRequest(fmt.Sprintf("192.0.2.%d", i%250+1), testMetricsBearer)
		req.URL.Path = fmt.Sprintf("/metrics/%d", i)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("scrape %d: status %d, want 200", i, rec.Code)
		}
	}
	// The standard credential is a control caller: its record is not budgeted.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest("192.0.2.9", testStandardBearer))
	if rec.Code != http.StatusOK {
		t.Fatalf("standard credential: status %d, want 200", rec.Code)
	}

	records := auditor.Records(0)
	scrape, controlKept := 0, 0
	for _, r := range records {
		if strings.HasPrefix(r.Path, "/metrics/") {
			scrape++
		} else {
			controlKept++
		}
	}
	if controlKept != control+1 {
		t.Fatalf("control records kept = %d, want all %d plus the standard-credential request", controlKept, control+1)
	}
	if want := capacity / 4; scrape != want {
		t.Fatalf("scrape records = %d, want exactly the pre-auth budget %d", scrape, want)
	}
	var out strings.Builder
	reg.WritePrometheus(&out, metrics.EscapeLabelValue)
	want := fmt.Sprintf(`portwing_http_requests_total{method="GET",code="200"} %d`, scrapes+1)
	if !strings.Contains(out.String(), want) {
		t.Fatalf("request counter missing %q, so scrapes were not all counted:\n%s", want, out.String())
	}
}

// The metrics comparison is a digest compare of a high-entropy secret, so it
// needs no comparison allowance. With every cheap slot held by concurrent
// requests, a valid scrape from a locked-out source still succeeds without
// spending the cold recovery, and a valid control bearer still gets that
// recovery, exactly as without a metrics credential.
func TestMetricsScrapeWithHeldComparisonSlots(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		credential     string
		wantStatus     int
		wantDerive     int64
		wantRecoveryOK bool
	}{
		{name: "valid scrape", credential: testMetricsBearer, wantStatus: http.StatusOK, wantDerive: 0, wantRecoveryOK: true},
		{name: "valid control bearer recovers", credential: testStandardBearer, wantStatus: http.StatusOK, wantDerive: 1, wantRecoveryOK: false},
		{name: "wrong guess spends the recovery", credential: "wrong-guess", wantStatus: http.StatusTooManyRequests, wantDerive: 1, wantRecoveryOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rl := NewRateLimiter()
			defer rl.Stop()
			standard, derivations := countingArgon2Verifier(testStandardBearer)
			h := rl.AuthMiddlewareWithEd25519(newMetricsCredentialVerifier(testMetricsBearer, standard), Ed25519Config{}, noAudit(t), nil, http.HandlerFunc(okHandler))
			const ip = "203.0.113.92"
			lockOut(rl, ip)
			// Concurrent requests holding every comparison reservation.
			for i := 0; i < rl.maxFails; i++ {
				if _, ok := rl.reserveLockedComparison(ip); !ok {
					t.Fatalf("reservation %d refused before the allowance was spent", i)
				}
			}

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, tokenRequest(ip, tt.credential))
			if rec.Code != tt.wantStatus {
				t.Fatalf("status %d, want %d", rec.Code, tt.wantStatus)
			}
			if got := derivations.Load(); got != tt.wantDerive {
				t.Fatalf("%d cold derivations ran, want %d", got, tt.wantDerive)
			}
			if got := rl.recoveryAvailable(ip); got != tt.wantRecoveryOK {
				t.Fatalf("recoveryAvailable = %v, want %v", got, tt.wantRecoveryOK)
			}
		})
	}
}
