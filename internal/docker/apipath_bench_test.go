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

// BenchmarkIsLibpodRoute measures the libpod gate on a miss, which is every
// request that isn't addressed to Podman's native API.
func BenchmarkIsLibpodRoute(b *testing.B) {
	for _, tc := range []struct {
		name, path string
		want       bool
	}{
		{"containers_json", "/v1.41/containers/json", false},
		{"unversioned", "/containers/json", false},
		{"libpod_hit", "/v5.0.0/libpod/containers/json", true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			if IsLibpodRoute(tc.path) != tc.want {
				b.Fatalf("IsLibpodRoute(%q) != %v", tc.path, tc.want)
			}
			b.ReportAllocs()
			for b.Loop() {
				_ = IsLibpodRoute(tc.path)
			}
		})
	}
}

// TestIsLibpodRouteMissDoesNotAllocate pins the fast path: a path that can't
// name libpod must not pay for path.Clean.
func TestIsLibpodRouteMissDoesNotAllocate(t *testing.T) {
	for _, p := range []string{"/v1.41/containers/json", "/containers/json", "/v5.0.0-dev/containers/json", "/_ping"} {
		if n := testing.AllocsPerRun(100, func() { _ = IsLibpodRoute(p) }); n != 0 {
			t.Errorf("IsLibpodRoute(%q) allocates %v times, want 0", p, n)
		}
	}
}
