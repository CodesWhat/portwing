// SPDX-License-Identifier: MIT

package audit

import (
	"net/http"
	"net/http/httptest"
	"testing"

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
		{"unparseable resolver result fails closed", "10.1.1.1:5000", func(*http.Request) string { return "garbage" }, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			auditor, _, err := New("", 16)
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
