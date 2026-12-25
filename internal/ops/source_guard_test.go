// SPDX-License-Identifier: MIT

package ops

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/metrics"
)

func TestOriginGuardSourceAllowlist(t *testing.T) {
	t.Parallel()

	list, err := config.ParseSourceAllowlist([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		remote string
		actor  func(*http.Request) string
		want   int
	}{
		{"inside", "10.1.1.1:5000", nil, http.StatusNoContent},
		{"outside", "192.0.2.1:5000", nil, http.StatusForbidden},
		{"loopback", "127.0.0.1:5000", nil, http.StatusNoContent},
		{"resolver result wins", "192.0.2.1:5000", func(*http.Request) string { return "10.2.2.2" }, http.StatusNoContent},
		{"forwarded loopback from a proxy is not exempt", "10.1.1.1:5000", func(*http.Request) string { return "127.0.0.1" }, http.StatusForbidden},
		{"forwarded mapped loopback from a proxy is not exempt", "10.1.1.1:5000", func(*http.Request) string { return "::ffff:127.0.0.1" }, http.StatusForbidden},
		{"loopback peer forwarding an outside client", "127.0.0.1:5000", func(*http.Request) string { return "203.0.113.9" }, http.StatusForbidden},
		{"zone-scoped loopback peer", "[::1%lo]:5000", func(*http.Request) string { return "::1" }, http.StatusNoContent},
		{"unparseable remote address fails closed", "garbage", nil, http.StatusForbidden},
		{"unparseable resolver result fails closed", "10.1.1.1:5000", func(*http.Request) string { return "garbage" }, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			auditor, _, err := audit.New("", 16)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(auditor.Close)
			reg := metrics.NewRegistry()
			h := OriginGuard{Sources: list, Auditor: auditor, Requests: reg, Denials: reg, Actor: tc.actor}.Wrap(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
			req := httptest.NewRequest(http.MethodGet, "/health", nil)
			req.RemoteAddr = tc.remote
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status %d, want %d", rec.Code, tc.want)
			}
			if got := len(auditor.Records(0)); (tc.want == http.StatusForbidden) != (got > 0) {
				t.Errorf("audit records = %d for status %d", got, rec.Code)
			}
		})
	}
}

func TestOriginGuardSourceRejectionBoundsThePath(t *testing.T) {
	t.Parallel()

	list, err := config.ParseSourceAllowlist([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	auditor, _, err := audit.New("", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(auditor.Close)
	h := OriginGuard{Sources: list, Auditor: auditor}.Wrap(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))

	req := httptest.NewRequest(http.MethodGet, "/"+strings.Repeat("a", 100*1024), nil)
	req.RemoteAddr = "192.0.2.1:5000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403", rec.Code)
	}
	records := auditor.Records(0)
	if len(records) != 1 {
		t.Fatalf("audit records = %d, want 1", len(records))
	}
	if got := len(records[0].Path); got == 0 || got > maxLoggedOrigin+len("...") {
		t.Errorf("logged path length = %d, want 1..%d", got, maxLoggedOrigin+len("..."))
	}
	if records[0].Reason != DenialReasonSource {
		t.Errorf("reason = %q, want %q", records[0].Reason, DenialReasonSource)
	}
}
