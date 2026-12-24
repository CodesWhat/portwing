// SPDX-License-Identifier: MIT

package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// BenchmarkProxyNonStream drives the standard-mode proxy handler for a
// non-stream Docker GET whose body is a few KB, the path that read the first
// chunk and copied the rest through per-request buffers.
func BenchmarkProxyNonStream(b *testing.B) {
	silenceSlog(b)
	body := strings.Repeat(`{"Id":"0123456789ab","Names":["/web"],"State":"running"},`, 80)
	s, _ := newStreamRouteServer(b, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}, 5, 4)

	b.ReportAllocs()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/containers/json", nil)
		rec := httptest.NewRecorder()
		s.handleDockerProxy(rec, req)
		if rec.Code != http.StatusOK || rec.Body.Len() != len(body) {
			b.Fatalf("code=%d len=%d, want 200/%d", rec.Code, rec.Body.Len(), len(body))
		}
	}
}
