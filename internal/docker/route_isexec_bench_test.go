// SPDX-License-Identifier: MIT

package docker

import "testing"

// BenchmarkRouteIsExec guards the cost of the exec gate on a parsed route: a
// route outside the two resources that have exec or attach routes is refused
// on one compare, and a hit pays only its own resource's checks.
func BenchmarkRouteIsExec(b *testing.B) {
	for _, tc := range []struct{ name, target string }{
		{"exec_create", "/v1.44/containers/abc123/exec"},
		{"exec_start", "/exec/abc123/start"},
		{"attach_ws", "/containers/abc123/attach/ws?stream=1"},
		{"containers_json", "/v1.44/containers/json"},
		{"images_json", "/images/json"},
		{"logs", "/v1.44/containers/abc123/logs?follow=1"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ParseRoute(tc.target).IsExec()
			}
		})
	}
}
