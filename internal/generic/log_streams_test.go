// SPDX-License-Identifier: MIT

package generic

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestContainerLogsRouteSelectsStreams(t *testing.T) {
	t.Parallel()

	client, calls, shutdown := newTestDockerClient(t)
	defer shutdown()

	mux := http.NewServeMux()
	noAuth := func(h http.HandlerFunc) http.Handler { return h }
	New(client, "test-agent").RegisterRoutes(mux, noAuth, nil)

	get := func(query string) int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/containers/container-1/logs?"+query, nil))
		return rec.Code
	}

	if code := get("stdout=false&stderr=false"); code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", code, http.StatusBadRequest)
	}
	if got := calls.logsCalls.Load(); got != 0 {
		t.Fatalf("daemon calls = %d, want 0 for a request with no streams", got)
	}
	if code := get("stderr=false"); code != http.StatusOK {
		t.Fatalf("status = %d, want %d", code, http.StatusOK)
	}
	queries := calls.logsQueryClones()
	if len(queries) != 1 || queries[0].Get("stdout") != "1" || queries[0].Has("stderr") {
		t.Fatalf("daemon queries = %v, want one with stdout only", queries)
	}
}
