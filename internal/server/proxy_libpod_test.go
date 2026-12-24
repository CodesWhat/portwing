// SPDX-License-Identifier: MIT

package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

func TestIsLibpodRoute(t *testing.T) {
	t.Parallel()
	tests := []struct {
		path string
		want bool
	}{
		{"/libpod/info", true},
		{"/v1.41/libpod/containers/x/exec", true},
		{"/v5.0.0/libpod/events", true},
		{"/v5.0.0-dev/libpod/containers/x/exec", true},
		{"/v4.0.0-rc1/libpod/exec/e/start", true},
		{"/v1a/libpod/events", true},
		{"/v5-x/libpod/info", true},
		{"/LIBPOD/info", true},
		{"/v4.0.0/LibPod/info", true},
		{"/v1.41/./libpod/info", true},
		{"//libpod/info", true},
		{"/v1.41//libpod/info", true},
		{"/containers/../libpod/info", true},
		{"/libpod", true},
		{"/v5.0.0/libpod/quadlets/../../containers/x/file", true},
		{"/libpod/..", true},
		{"/containers/libpod/../x/json", true},
		{"/images/libpod/x/json", false},
		{"/images/../xlibpod", false},
		{"/images/localhost:5000/libpod/x/json", false},
		{"/v1.41/volumes/libpod", false},
		{"/networks/libpod/", false},
		{"/v1.41/containers/json", false},
		{"/containers/libpod/json", false},
		{"/libpodx/info", false},
		{"/", false},
		{"", false},
	}
	for _, tc := range tests {
		if got := docker.IsLibpodRoute(tc.path); got != tc.want {
			t.Errorf("IsLibpodRoute(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

// Every libpod spelling is refused with 403 unsupported_api and never reaches
// the backend, whether DISABLE_EXEC is set or not. Paths Go's mux cleans are
// answered with a redirect instead, which also never reaches the backend.
func TestProxyRefusesLibpod(t *testing.T) {
	t.Parallel()
	direct := []struct {
		name, method, path string
	}{
		{"info", http.MethodGet, "/libpod/info"},
		{"versioned exec create", http.MethodPost, "/v1.41/libpod/containers/x/exec"},
		{"exec start", http.MethodPost, "/libpod/exec/e1/start"},
		{"podman version events", http.MethodGet, "/v4.0.0/libpod/events"},
		{"podman 5 version", http.MethodGet, "/v5.0.0/libpod/info"},
		{"podman dev version exec create", http.MethodPost, "/v5.0.0-dev/libpod/containers/x/exec"},
		{"podman rc version exec start", http.MethodPost, "/v4.0.0-rc1/libpod/exec/e/start"},
		{"letter suffix version", http.MethodGet, "/v1a/libpod/events"},
		{"hyphen version", http.MethodGet, "/v5-x/libpod/info"},
		{"logs", http.MethodGet, "/libpod/containers/x/logs"},
		{"attach", http.MethodPost, "/libpod/containers/x/attach"},
		{"uppercase", http.MethodGet, "/LIBPOD/info"},
		{"mixed case versioned", http.MethodGet, "/v1.41/LibPod/info"},
		{"encoded letter", http.MethodGet, "/v1.41/%6Cibpod/info"},
		{"encoded slash after version", http.MethodGet, "/v1.41%2Flibpod/info"},
		{"encoded slash before name", http.MethodGet, "/v1.41/libpod%2Finfo"},
		{"encoded slashes climb out", http.MethodGet, "/v5.0.0/libpod/quadlets/..%2f..%2fcontainers%2fx/file"},
		{"encoded dots climb out", http.MethodDelete, "/libpod/quadlets/%2e%2e%2f%2e%2e%2fx"},
	}
	mustNotReach := []struct {
		name, path string
	}{
		{"dot segment", "/v1.41/./libpod/info"},
		{"dot-dot segment", "/v1.41/containers/../libpod/info"},
		{"doubled slash", "//libpod/info"},
		{"doubled slash after version", "/v1.41//libpod/info"},
		{"encoded leading slash", "/%2Flibpod/info"},
	}
	for _, disableExec := range []bool{false, true} {
		for _, tc := range direct {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				rec := &proxyRecorder{}
				s, ts := newStreamRouteServer(t, rec.handler, 5, 4)
				s.cfg.DisableExec = disableExec

				req, err := http.NewRequest(tc.method, ts.URL+tc.path, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set(headerPortwingToken, "proxy-secret")
				client := newTestHTTPClient(t)
				client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				var body struct {
					Code string `json:"code"`
				}
				_ = json.NewDecoder(resp.Body).Decode(&body)
				if resp.StatusCode != http.StatusForbidden || body.Code != protocol.ErrorCodeUnsupportedAPI {
					t.Fatalf("%s %s = %d code %q, want 403 %s", tc.method, tc.path, resp.StatusCode, body.Code, protocol.ErrorCodeUnsupportedAPI)
				}
				if got := rec.snapshot(); len(got) != 0 {
					t.Fatalf("backend saw %+v, want nothing", got)
				}
				var denied bool
				for _, r := range s.auditor.Records(0) {
					if r.Reason == audit.ReasonUnsupportedAPI && r.Outcome == audit.OutcomeDenied {
						denied = true
					}
				}
				if !denied {
					t.Fatalf("no denied %q audit record: %+v", audit.ReasonUnsupportedAPI, s.auditor.Records(0))
				}
			})
		}
		for _, tc := range mustNotReach {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				rec := &proxyRecorder{}
				s, ts := newStreamRouteServer(t, rec.handler, 5, 4)
				s.cfg.DisableExec = disableExec
				status := rawProxyRequest(t, ts, http.MethodGet, tc.path, nil)
				if status != http.StatusForbidden && (status < 300 || status > 399) {
					t.Fatalf("status = %d, want 403 or a redirect", status)
				}
				if got := rec.snapshot(); len(got) != 0 {
					t.Fatalf("backend saw %+v, want nothing", got)
				}
			})
		}
	}
}

func TestProxyStillServesDockerAPIWithLibpodGuard(t *testing.T) {
	t.Parallel()
	rec := &proxyRecorder{}
	_, ts := newStreamRouteServer(t, rec.handler, 5, 4)
	if status := rawProxyRequest(t, ts, http.MethodGet, "/v1.41/containers/json", nil); status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if got := rec.snapshot(); len(got) != 1 || got[0].requestURI != "/v1.41/containers/json" {
		t.Fatalf("backend saw %+v", got)
	}
}
