// SPDX-License-Identifier: MIT

package server

import (
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/docker"
)

// readonlyAllowedByRoute is the id-bearing part of readonlyAllowed as it asked
// a built Route.
func readonlyAllowedByRoute(path string) bool {
	route := docker.RouteFromDecoded(path)
	for _, rt := range [...]struct{ resource, action string }{
		{"containers", "json"}, {"containers", "logs"}, {"containers", "stats"}, {"containers", "top"},
		{"images", "json"},
	} {
		if route.Is(rt.resource, rt.action) {
			return true
		}
	}
	return false
}

func TestReadonlyAllowedRouteMatchesTheRouteForm(t *testing.T) {
	t.Parallel()
	parts := []string{"", "v1.44", "containers", "images", "exec", "abc", "a/b", "json", "logs", "stats", "top", "start", ".", "..", "%2F", "%3F", "networks", "volumes"}
	rng := rand.New(rand.NewPCG(5, 9))
	paths := []string{"/containers/x/json", "/v1.44/containers/x/logs", "/v1.44/v1.44/containers/x/json", "/containers//json", "/containers/x/json/", "/images/a/b/json", "/images/json"}
	for i := 0; i < 30000; i++ {
		var b strings.Builder
		for j := rng.IntN(7); j > 0; j-- {
			b.WriteByte('/')
			b.WriteString(parts[rng.IntN(len(parts))])
		}
		paths = append(paths, b.String())
	}
	for _, path := range paths {
		got := readonlyAllowed(http.MethodGet, path)
		if hasUncleanSegment(path) {
			if got {
				t.Fatalf("readonlyAllowed(%q) = true for an unclean path", path)
			}
			continue
		}
		p := docker.StripAPIVersion(path)
		want := readonlyAllowedByRoute(path)
		switch p {
		case "/_ping", "/version", "/info", "/containers/json", "/images/json", "/networks", "/volumes", "/events", "/system/df":
			want = true
		}
		if strings.HasPrefix(p, "/networks/") && len(p) > len("/networks/") || strings.HasPrefix(p, "/volumes/") && len(p) > len("/volumes/") {
			want = true
		}
		switch path {
		case "/_portwing/info", "/_portwing/metrics", "/_portwing/audit", "/_portwing/audit/export", "/metrics":
			want = true
		}
		if got != want {
			t.Fatalf("readonlyAllowed(GET, %q) = %v, route form says %v", path, got, want)
		}
	}
}
