// SPDX-License-Identifier: MIT

package docker

import "testing"

func TestStripAPIVersionShapes(t *testing.T) {
	for path, want := range map[string]string{
		"/v1.44/info":        "/info",
		"/v./info":           "/info",
		"/v5.0.0-rc1/info":   "/info",
		"/v5aZ-x/info":       "/info",
		"/v5.0.0-dev":        "/v5.0.0-dev",
		"/v5_0/info":         "/v5_0/info",
		"/v.a/info":          "/v.a/info",
		"/v/info":            "/v/info",
		"/v":                 "/v",
		"/volumes/a":         "/volumes/a",
		"/v5.0-dev/v1.44/up": "/v1.44/up",
	} {
		if got := StripAPIVersion(path); got != want {
			t.Errorf("StripAPIVersion(%q) = %q, want %q", path, got, want)
		}
	}
}
