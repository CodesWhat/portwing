// SPDX-License-Identifier: MIT

package server

import (
	"net/http"
	"testing"

	"github.com/codeswhat/portwing/internal/docker"
)

// BenchmarkReadonlyRoleDecision measures what a readonly-signed request pays at
// the proxy: the allowlist verdict and, for an allowed GET, the env-redaction
// routing the handler runs next. The refused path stops at the verdict.
func BenchmarkReadonlyRoleDecision(b *testing.B) {
	for _, tc := range []struct {
		name, method, path string
		allowed            bool
		redacts            bool
	}{
		{"allowed_inspect", http.MethodGet, "/v1.47/containers/0123456789ab/json", true, true},
		{"allowed_list", http.MethodGet, "/containers/json", true, false},
		{"refused_start", http.MethodPost, "/containers/0123456789ab/start", false, false},
		{"refused_exec", http.MethodPost, "/containers/0123456789ab/exec", false, false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			if readonlyAllowed(tc.method, tc.path) != tc.allowed {
				b.Fatalf("readonlyAllowed(%s %s) != %v", tc.method, tc.path, tc.allowed)
			}
			b.ReportAllocs()
			for b.Loop() {
				if readonlyAllowed(tc.method, tc.path) {
					_ = bearsEnv(tc.method, docker.StripAPIVersion(tc.path))
				}
			}
		})
	}
}
