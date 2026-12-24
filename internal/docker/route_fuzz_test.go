// SPDX-License-Identifier: MIT

package docker

import (
	"regexp"
	"strings"
	"testing"
)

// resourceRouteRef states /{resource}/{name:.*}/{action} the way moby registers
// it with gorilla/mux: an optional version prefix, either Docker's
// "/v{version:[0-9.]+}" or Podman's "/v{version:[0-9][0-9A-Za-z.-]*}", a non-empty
// name, and (?s) so the name may span a newline, which IsResourceRoute
// over-matches in the safe direction.
func resourceRouteRef(resource, action string) *regexp.Regexp {
	return regexp.MustCompile(`(?s)^(?:/v[0-9.]+|/v[0-9][0-9A-Za-z.-]*)?/` + regexp.QuoteMeta(resource) + `/.+/` + regexp.QuoteMeta(action) + `$`)
}

// FuzzIsResourceRoute checks IsResourceRoute and Route.Name against the
// reference above for every resource and action pair the classifiers use, and
// that a parsed Route and the decoded-path helper agree.
func FuzzIsResourceRoute(f *testing.F) {
	for _, p := range []string{
		"/containers/abc/stats", "/v1.47/containers/abc/stats", "/containers/webapp/db/stats",
		"/containers/abc/attach/ws", "/containers/abc/attach", "/exec/e1/start",
		"/v1.47/v1.47/exec/e1/start", "/containers//stats", "/containers/stats", "/containers/a/stats/",
		"/v1.47/", "/v1.47", "/v./images/library/nginx/push", "/images/a/push", "/containers/a\nb/exec",
		"/containers/a/exec/exec", "//", "", "/", "containers/a/stats",
	} {
		f.Add(p)
	}
	routes := [...]struct{ resource, action string }{
		{"containers", "stats"}, {"containers", "logs"}, {"containers", "exec"}, {"containers", "attach"},
		{"containers", "attach/ws"}, {"containers", "stop"}, {"containers", "restart"}, {"containers", "wait"},
		{"containers", "json"}, {"containers", "top"}, {"containers", "archive"}, {"images", "push"},
		{"images", "json"}, {"exec", "start"}, {"exec", "resize"}, {"exec", "json"},
	}
	refs := make([]*regexp.Regexp, len(routes))
	for i, rt := range routes {
		refs[i] = resourceRouteRef(rt.resource, rt.action)
	}
	f.Fuzz(func(t *testing.T, path string) {
		route := RouteFromDecoded(path)
		for i, rt := range routes {
			want := refs[i].MatchString(path)
			if got := IsResourceRoute(path, rt.resource, rt.action); got != want {
				t.Fatalf("IsResourceRoute(%q, %q, %q) = %v, reference says %v", path, rt.resource, rt.action, got, want)
			}
			name, ok := route.Name(rt.resource, rt.action)
			if ok != want {
				t.Fatalf("Route.Name(%q, %q) on %q ok = %v, reference says %v", rt.resource, rt.action, path, ok, want)
			}
			if ok && (name == "" || !strings.HasSuffix(route.Stripped, "/"+name+"/"+rt.action)) {
				t.Fatalf("Route.Name(%q, %q) on %q = %q, not the name between resource and action", rt.resource, rt.action, path, name)
			}
		}
	})
}

// FuzzParseRoute checks the parse invariants for any request target.
func FuzzParseRoute(f *testing.F) {
	for _, p := range []string{
		"", "/", "/containers/a/stop?t=5", "/v1.47/containers/a%2Fb/stats?stream=0", "/%zz?x", "/a?b?c", "//?", "/%2541",
	} {
		f.Add(p)
	}
	f.Fuzz(func(t *testing.T, target string) {
		r := ParseRoute(target)
		if strings.Contains(r.Escaped, "?") {
			t.Fatalf("ParseRoute(%q).Escaped %q still carries a query", target, r.Escaped)
		}
		if !strings.HasPrefix(target, r.Escaped) {
			t.Fatalf("ParseRoute(%q).Escaped %q is not a prefix of the target", target, r.Escaped)
		}
		if r.Path != decodePath(r.Escaped) {
			t.Fatalf("ParseRoute(%q).Path = %q, want decodePath(%q)", target, r.Path, r.Escaped)
		}
		if r.Stripped != StripAPIVersion(r.Path) || !strings.HasSuffix(r.Path, r.Stripped) {
			t.Fatalf("ParseRoute(%q).Stripped = %q for path %q", target, r.Stripped, r.Path)
		}
		if again := RouteFromDecoded(r.Path); again.Stripped != r.Stripped || again.Resource != r.Resource {
			t.Fatalf("RouteFromDecoded(%q) disagrees with ParseRoute(%q)", r.Path, target)
		}
		if r.IsExec() != IsExecRoute(r.Path) {
			t.Fatalf("IsExec disagrees with IsExecRoute for %q", r.Path)
		}
	})
}
