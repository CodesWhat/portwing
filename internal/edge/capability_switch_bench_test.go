// SPDX-License-Identifier: MIT

package edge

import "testing"

// BenchmarkIsExecRequestPath measures the DISABLE_EXEC check readPump runs on
// every relayed request: query dropped, percent-decoded, then classified.
func BenchmarkIsExecRequestPath(b *testing.B) {
	for _, tc := range []struct {
		name, path string
		want       bool
	}{
		{"plain_exec", "/containers/0123456789ab/exec", true},
		{"encoded_exec", "/containers/0123456789ab/%65xec?x=1", true},
		{"encoded_versioned_start", "/v1.47/%65xec/0123456789ab/st%61rt", true},
		{"encoded_miss", "/containers/0123456789ab/l%6fgs?stdout=1&follow=1", false},
		{"plain_miss", "/containers/json?all=1", false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			if isExecRequestPath(tc.path) != tc.want {
				b.Fatalf("isExecRequestPath(%q) != %v", tc.path, tc.want)
			}
			b.ReportAllocs()
			for b.Loop() {
				_ = isExecRequestPath(tc.path)
			}
		})
	}
}
