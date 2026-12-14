// SPDX-License-Identifier: MIT

package docker

import (
	"net/http"
	"testing"
	"time"
)

// BenchmarkRequestDeadline measures the per-request deadline classification the
// proxy runs for every bounded Docker call.
func BenchmarkRequestDeadline(b *testing.B) {
	cases := []struct{ name, method, path string }{
		{"get_skip", http.MethodGet, "/containers/json"},
		{"post_other", http.MethodPost, "/containers/abc123/start"},
		{"post_wait", http.MethodPost, "/v1.47/containers/abc123/wait"},
		{"post_stop_t", http.MethodPost, "/containers/abc123/stop?t=30"},
		{"post_restart", http.MethodPost, "/v1.47/containers/abc123/restart"},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				RequestDeadline(c.method, c.path, 0, false, 30*time.Second)
			}
		})
	}
}
