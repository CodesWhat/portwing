// SPDX-License-Identifier: MIT

package docker

import "testing"

// A bare /{resource} route streams only for the resources that do: /events and
// /build. Any other bare collection route is an ordinary request.
func TestIsStreamingPathBareRoutes(t *testing.T) {
	for path, want := range map[string]bool{
		"/events":          true,
		"/v1.43/events":    true,
		"/build":           true,
		"/networks":        false,
		"/volumes":         false,
		"/containers/json": false,
		"/images/json":     false,
		"/v1.43/networks":  false,
	} {
		if got := IsStreamingPath(path); got != want {
			t.Errorf("IsStreamingPath(%q) = %v, want %v", path, got, want)
		}
	}
}
