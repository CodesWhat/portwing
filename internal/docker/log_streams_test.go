// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestGetContainerLogsSendsOnlyTheWantedStreams(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name       string
		opts       LogOptions
		wantStdout string
		wantStderr string
	}{
		{name: "zero value reads both", wantStdout: "1", wantStderr: "1"},
		{name: "stdout left out", opts: LogOptions{OmitStdout: true}, wantStderr: "1"},
		{name: "stderr left out", opts: LogOptions{OmitStderr: true}, wantStdout: "1"},
		// Callers refuse this before asking; the daemon rejects it too.
		{name: "both left out", opts: LogOptions{OmitStdout: true, OmitStderr: true}},
		{name: "follow keeps the selection", opts: LogOptions{Follow: true, OmitStderr: true}, wantStdout: "1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var query url.Values
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query = r.URL.Query()
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			body, err := newTestClient(srv).GetContainerLogs(context.Background(), "abc123", tt.opts)
			if err != nil {
				t.Fatalf("GetContainerLogs: %v", err)
			}
			body.Close()

			if got := query.Get("stdout"); got != tt.wantStdout {
				t.Errorf("query %q: stdout = %q, want %q", query.Encode(), got, tt.wantStdout)
			}
			if got := query.Get("stderr"); got != tt.wantStderr {
				t.Errorf("query %q: stderr = %q, want %q", query.Encode(), got, tt.wantStderr)
			}
		})
	}
}
