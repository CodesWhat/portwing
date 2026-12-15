// SPDX-License-Identifier: MIT

package docker

import (
	"math/rand/v2"
	"strings"
	"testing"
)

// directPaths yields edge-case and random decoded paths for comparing the
// Route-free classifiers with the full parse.
func directPaths() []string {
	paths := []string{
		"", "/", "//", "/containers", "/containers/", "/containers//exec", "/containers/x/exec/",
		"/containers/x/exec", "/v1.44/containers/x/exec", "/v1.44/v1.44/containers/x/exec",
		"/v/containers/x/exec", "/v1.44", "/v1.44/", "/v1.44//exec/x/start",
		"/exec/x/start", "/exec//start", "/exec/start", "/exec/x/start/", "/exec/x/resize", "/exec/x/json",
		"/containers/a/b/attach/ws", "/containers/attach/ws", "/containers/x/attach/ws/",
		"/containers/x%2Fexec", "/containers/x/exec?a=b", "/containers/x?/exec", "/containers/./x/exec",
		"/containers/../exec/x/start", "/containers/x/../exec", "/containers/x/logs", "/images/x/json",
		"/containers/x/json", "/containers/x/top", "/containers/x/stats", "containers/x/exec",
	}
	parts := []string{"", "v1.44", "v5.0.0-dev", "containers", "exec", "images", "abc", "a/b", "start", "resize", "json", "attach", "ws", "logs", "stats", "top", ".", "..", "%2F", "%3F", "libpod"}
	rng := rand.New(rand.NewPCG(13, 17))
	for i := 0; i < 30000; i++ {
		var b strings.Builder
		for j := rng.IntN(7); j > 0; j-- {
			b.WriteByte('/')
			b.WriteString(parts[rng.IntN(len(parts))])
		}
		paths = append(paths, b.String())
	}
	return paths
}

func TestDirectClassifiersMatchTheRoute(t *testing.T) {
	t.Parallel()
	for _, path := range directPaths() {
		r := RouteFromDecoded(path)
		if got, want := IsExecRoute(path), r.IsExec(); got != want {
			t.Fatalf("IsExecRoute(%q) = %v, Route.IsExec says %v", path, got, want)
		}
		hijack := r.Is("exec", "start") || r.Is("containers", "attach") || r.Is("containers", "attach/ws")
		if got := IsHijackRoute(path); got != hijack {
			t.Fatalf("IsHijackRoute(%q) = %v, Route.Is says %v", path, got, hijack)
		}
		resource, rest, ok := SplitResource(StripAPIVersion(path))
		if ok != r.hasRest || (ok && (resource != r.Resource || rest != r.rest)) {
			t.Fatalf("SplitResource(%q) = %q, %q, %v; route has %q, %q, %v", path, resource, rest, ok, r.Resource, r.rest, r.hasRest)
		}
		if ok {
			for _, action := range []string{"exec", "start", "json", "attach", "attach/ws", "logs"} {
				if got, want := HasAction(rest, action), r.Is(resource, action); got != want {
					t.Fatalf("HasAction(%q, %q) = %v, Route.Is says %v (path %q)", rest, action, got, want, path)
				}
			}
		}
	}
}
