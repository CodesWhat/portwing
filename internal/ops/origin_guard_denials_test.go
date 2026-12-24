// SPDX-License-Identifier: MIT

package ops

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/metrics"
)

// Every guard refusal is counted under a fixed reason before the audit ring is
// asked to keep the record, so the total stays exact after the ring has folded
// or dropped the records, and when there is no sink. A request the guard lets
// through is not counted.
func TestOriginGuardCountsRefusalsUnderFixedReasons(t *testing.T) {
	t.Parallel()

	// A four-slot ring budgets one pre-auth record, so almost every refusal's
	// record is dropped and only the counter can hold the total.
	auditor, _, err := audit.New("", 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(auditor.Close)
	reg := metrics.NewRegistry()
	allow, _ := config.ParseOriginAllowlist([]string{"https://good.example"})
	hosts, err := config.ParseHostAllowlist([]string{"ops.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	h := OriginGuard{Allow: allow, CheckHost: true, Hosts: hosts, Auditor: auditor, Requests: reg, Denials: reg}.Wrap(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))

	const origins, badHosts = 37, 11
	for i := 0; i < origins; i++ {
		req := hostReq("ops.example.com", "https://evil.test")
		req.URL.Path = fmt.Sprintf("/o/%d", i)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("origin refusal %d: status %d, want 403", i, rec.Code)
		}
	}
	for i := 0; i < badHosts; i++ {
		req := hostReq("rebind.attacker.example")
		req.URL.Path = fmt.Sprintf("/h/%d", i)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("host refusal %d: status %d, want 403", i, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, hostReq("ops.example.com", "https://good.example"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("admitted request: status %d, want 204", rec.Code)
	}

	if got := len(auditor.Records(0)); got > 1 {
		t.Fatalf("ring holds %d guard records, want at most the one-slot budget", got)
	}
	var out strings.Builder
	reg.WritePrometheus(&out, metrics.EscapeLabelValue)
	for _, want := range []string{
		fmt.Sprintf(`portwing_auth_failures_total{reason=%q} %d`, DenialReasonOrigin, origins),
		fmt.Sprintf(`portwing_auth_failures_total{reason=%q} %d`, DenialReasonHost, badHosts),
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
}
