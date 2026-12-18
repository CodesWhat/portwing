// SPDX-License-Identifier: MIT

package docker

import "testing"

func TestIsExecRoute(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/containers/abc/exec", true},
		{"/v1.47/containers/abc/exec", true},
		{"/v1/containers/web/db/exec", true},
		{"/exec/e1/start", true},
		{"/v1.47/exec/e1/start", true},
		{"/exec/e1/resize", true},
		{"/v1.47/exec/e1/resize", true},
		{"/exec/e1/json", true},
		{"/v1.47/exec/e1/json", true},
		{"/containers/abc/attach", true},
		{"/v1.47/containers/abc/attach/ws", true},
		{"/containers/json", false},
		{"/containers/abc/json", false},
		{"/containers/exec/json", false},
		{"/containers/abc/logs", false},
		{"/images/exec/json", false},
		{"/exec/start", false},
		{"/_portwing/compose", false},
		{"/v2.47/exec/e1/start/x", false},
		{"", false},
	} {
		if got := IsExecRoute(tc.path); got != tc.want {
			t.Errorf("IsExecRoute(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}
