// SPDX-License-Identifier: MIT

package docker

import (
	"regexp"
	"testing"
)

// execRouteRef is an independent statement of the daemon routes DISABLE_EXEC
// refuses, written the way moby registers them with gorilla/mux rather than
// the way IsExecRoute walks a string: an optional "/v{version:[0-9.]+}" prefix,
// then "/containers/{name:.*}/{exec,attach,attach/ws}" or
// "/exec/{id:.*}/{start,resize,json}". The name is required to be non-empty
// because the daemon redirects an unclean "//" path instead of serving it.
//
// (?s) lets the name span a newline. The daemon's own ".*" does not, so a
// decoded path with a newline in the name is a 404 there; IsExecRoute refusing
// it anyway is the safe direction, and the reference follows it.
var execRouteRef = regexp.MustCompile(`(?s)^(?:/v(?:[0-9.]+|[0-9][0-9A-Za-z.-]*))?(?:/containers/.+/(?:exec|attach|attach/ws)|/exec/.+/(?:start|resize|json))$`)

// versionedRef matches a path that starts with a version prefix the daemon
// would strip: "/v", Docker's digits and dots or Podman's digit then letters,
// digits, dots and hyphens, then a slash. A bare "/v1.44"
// with nothing after it is not a prefix, which is StripAPIVersion's documented
// behavior and moby's, since the versioned route needs the route path after it.
var versionedRef = regexp.MustCompile(`(?s)^/v(?:[0-9.]+|[0-9][0-9A-Za-z.-]*)/`)

// FuzzIsExecRoute checks the DISABLE_EXEC classifier against the reference
// above and against version-prefix invariance. The daemon strips one version
// prefix, so "/v1.44" in front of a path that already carries its own prefix
// is a double prefix the router 404s. Invariance is therefore asserted only for
// paths without a prefix, and a prefixed path must classify as not an exec
// route once a second prefix goes in front of it.
func FuzzIsExecRoute(f *testing.F) {
	// exec_route_test.go
	for _, p := range []string{
		"/containers/abc/exec",
		"/v1.47/containers/abc/exec",
		"/v1/containers/web/db/exec",
		"/exec/e1/start",
		"/v1.47/exec/e1/start",
		"/exec/e1/resize",
		"/v1.47/exec/e1/resize",
		"/exec/e1/json",
		"/v1.47/exec/e1/json",
		"/containers/abc/attach",
		"/v1.47/containers/abc/attach/ws",
		"/containers/json",
		"/containers/abc/json",
		"/containers/exec/json",
		"/containers/abc/logs",
		"/images/exec/json",
		"/exec/start",
		"/_portwing/compose",
		"/v2.47/exec/e1/start/x",
		"",
		// streaming_version_prefix_test.go
		"/v01.47/containers/abc/exec",
		"/v1.47.0/exec/abc/start",
		"/v./containers/abc/attach",
		"/v1../containers/abc/attach/ws",
		"/V1.47/containers/abc/exec",
		"/v/containers/abc/exec",
		"/v1.x/containers/abc/exec",
		"/v1.47",
		"/v1.47/",
		"/v1.47//containers/abc/exec",
		"/v1.47/v1.47/containers/abc/exec",
		"/v1.47x/containers/abc/exec",
		"/containers//exec",
		"/containers/exec",
		"/containers/abc/exec/",
		"/containers/abc/exec/extra",
		"/containers/a/exec/exec",
		"/exec//start",
		"/exec/start/start",
		"/containers/abc/attach/ws/",
		"/containers/abc/attach/wsx",
		"/containers/abc/%65xec",
		"/containers/a\nb/exec",
		"containers/abc/exec",
		"/",
	} {
		f.Add(p)
	}

	f.Fuzz(func(t *testing.T, path string) {
		got := IsExecRoute(path)
		if want := execRouteRef.MatchString(path); got != want {
			t.Fatalf("IsExecRoute(%q) = %v, reference says %v", path, got, want)
		}

		// Only a path that starts with "/" can sit behind a prefix: the client
		// joins the two with no separator and ValidateAPIPath refuses the rest.
		if len(path) == 0 || path[0] != '/' {
			return
		}
		prefixed := IsExecRoute("/v1.44" + path)
		if versionedRef.MatchString(path) {
			if prefixed {
				t.Fatalf("IsExecRoute(%q) = true: a second version prefix must not be stripped", "/v1.44"+path)
			}
			return
		}
		if prefixed != got {
			t.Fatalf("version prefix changed the answer: IsExecRoute(%q) = %v, IsExecRoute(%q) = %v", path, got, "/v1.44"+path, prefixed)
		}
	})
}
