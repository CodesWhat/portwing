// SPDX-License-Identifier: MIT

package docker

import "testing"

// BenchmarkIsExecRoute measures the DISABLE_EXEC route classifier on a hit, on
// a versioned hit and on routes that fall through every pattern.
func BenchmarkIsExecRoute(b *testing.B) {
	for _, tc := range []struct {
		name, path string
		want       bool
	}{
		{"exec_create", "/containers/0123456789ab/exec", true},
		{"exec_start_versioned", "/v1.47/exec/0123456789ab/start", true},
		{"attach_ws", "/containers/0123456789ab/attach/ws", true},
		{"containers_json", "/containers/json", false},
		{"logs", "/v1.47/containers/0123456789ab/logs", false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			if IsExecRoute(tc.path) != tc.want {
				b.Fatalf("IsExecRoute(%q) != %v", tc.path, tc.want)
			}
			b.ReportAllocs()
			for b.Loop() {
				_ = IsExecRoute(tc.path)
			}
		})
	}
}
