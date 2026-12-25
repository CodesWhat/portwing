// SPDX-License-Identifier: MIT

package edge

import "testing"

func BenchmarkIsLibpodRequestPath(b *testing.B) {
	for _, p := range []string{"/v1.41/containers/json", "/v1.41/containers/json?all=1&filters=%7B%7D", "/v1.41/containers/a%2Fb/logs", "/v5.0.0/libpod/containers/json"} {
		b.Run(p, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = isLibpodRequestPath(p)
			}
		})
	}
}
