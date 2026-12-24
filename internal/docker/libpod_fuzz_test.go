// SPDX-License-Identifier: MIT

package docker

import (
	"net/url"
	"path"
	"regexp"
	"strings"
	"testing"
)

// apiVersionRef is the version prefix either backend router accepts, as one
// regexp: Docker's "/v{version:[0-9.]+}" or Podman's
// "/v{version:[0-9][0-9A-Za-z.-]*}", followed by the slash that starts the
// route. A bare "/v1.44" with nothing after it is not a prefix, which is
// StripAPIVersion's documented behavior.
var apiVersionRef = regexp.MustCompile(`^/v(?:[0-9.]+|[0-9][0-9A-Za-z.-]*)/`)

// libpodCaseRef finds every spelling of the libpod segment name.
var libpodCaseRef = regexp.MustCompile(`(?i)libpod`)

// stripAPIVersionRef strips one leading version segment with the regexp above
// and keeps the slash that followed it.
func stripAPIVersionRef(p string) string {
	loc := apiVersionRef.FindStringIndex(p)
	if loc == nil {
		return p
	}
	return p[loc[1]-1:]
}

// The libpod gate as patterns: "libpod" first after one optional version, or
// anywhere in a path with an empty, "." or ".." segment.
var (
	libpodFirstRef   = regexp.MustCompile(`^(?:/v(?:[0-9.]+|[0-9][0-9A-Za-z.-]*))?/(?i:libpod)(?:/|$)`)
	libpodAnyRef     = regexp.MustCompile(`/(?i:libpod)(?:/|$)`)
	libpodUncleanRef = regexp.MustCompile(`//|/\.{1,2}(?:/|$)`)
)

// podmanLibpodRef is what Podman's router matches, on the path as it was sent:
// gorilla/mux with UseEncodedPath and the pattern in its VersionedPath.
var podmanLibpodRef = regexp.MustCompile(`^(?:/v[0-9][0-9A-Za-z.-]*)?/libpod(?:/|$)`)

func isLibpodRouteRef(p string) bool {
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return libpodFirstRef.MatchString(p) || libpodUncleanRef.MatchString(p) && libpodAnyRef.MatchString(p)
}

// libpodFuzzSeeds covers Docker and Podman version spellings, case, dot and
// slash tricks, encodings and query strings.
var libpodFuzzSeeds = []string{
	"/libpod/info",
	"/v1.41/libpod/containers/x/exec",
	"/v1.47.0/libpod/events",
	"/v01.47/libpod/info",
	"/v1/libpod/info",
	"/v./libpod/info",
	"/v5.0.0/libpod/events",
	"/v5.0.0-dev/libpod/containers/x/exec",
	"/v4.0.0-rc1/libpod/exec/e/start",
	"/v1a/libpod/events",
	"/v5-x/libpod/info",
	"/v/libpod/info",
	"/vfoo/libpod/info",
	"/V1.41/libpod/info",
	"//libpod/info",
	"/./libpod",
	"/v1.41/./libpod/info",
	"/v1.41//libpod/info",
	"/containers/../libpod/info",
	"/LIBPOD",
	"/LiBpOd/info",
	"/v5.0.0/LibPod/info",
	"/%6Cibpod/info",
	"/v1.41%2Flibpod/info",
	"/libpod/",
	"/libpod?x=1",
	"/libpod/info?all=1",
	"/libpodx/info",
	"/xlibpod/info",
	"/containers/libpod/json",
	"/v5.0.0/libpod/quadlets/..%2f..%2fcontainers%2fx/file",
	"/libpod/quadlets/%2e%2e%2f%2e%2e%2fx",
	"/v5.0.0/libpod/quadlets/../../containers/x/file",
	"/containers/libpod/../x/json",
	"/v1.41/v1.41/libpod/info",
	"/v1.41",
	"/v1.41/",
	"/v1.41/containers/json",
	"libpod/info",
	"",
	"/",
}

// FuzzIsLibpodRoute checks the libpod gate against the plain reference above.
// A reference "libpod" with a false answer is a bypass: the route would reach
// a Podman backend past the exec, stream and role gates. The answer must also
// not depend on the letter case of the segment, and a path that carries no
// version prefix of its own must classify the same behind a "/v1.44" prefix.
func FuzzIsLibpodRoute(f *testing.F) {
	for _, p := range libpodFuzzSeeds {
		f.Add(p)
	}

	f.Fuzz(func(t *testing.T, p string) {
		got := IsLibpodRoute(p)
		want := isLibpodRouteRef(p)
		if want && !got {
			t.Fatalf("IsLibpodRoute(%q) = false, reference says libpod: gate bypass", p)
		}
		if got != want {
			t.Fatalf("IsLibpodRoute(%q) = %v, reference says %v", p, got, want)
		}

		// Cleaning the path must not find a route the gate missed.
		if !got && isLibpodRouteRef(path.Clean("/"+p)) {
			t.Fatalf("IsLibpodRoute(%q) = false, but it cleans to %q: gate bypass", p, path.Clean("/"+p))
		}
		// Podman matches the path as it was sent and the gate sees it decoded.
		if decoded, err := url.PathUnescape(p); err == nil && podmanLibpodRef.MatchString(p) && !IsLibpodRoute(decoded) {
			t.Fatalf("Podman routes %q to libpod and IsLibpodRoute(%q) = false: gate bypass", p, decoded)
		}

		for _, fold := range []func(string) string{
			strings.ToUpper,
			strings.ToLower,
			func(s string) string { return strings.ToUpper(s[:1]) + strings.ToLower(s[1:]) },
		} {
			variant := libpodCaseRef.ReplaceAllStringFunc(p, fold)
			if v := IsLibpodRoute(variant); v != got {
				t.Fatalf("case variant changed the answer: IsLibpodRoute(%q) = %v, IsLibpodRoute(%q) = %v", p, got, variant, v)
			}
		}

		// Only a path that starts with "/" can sit behind a prefix. The daemon
		// strips one prefix, so a path whose cleaned form already carries one
		// is a double prefix there and is left out.
		if !strings.HasPrefix(p, "/") || apiVersionRef.MatchString(path.Clean(p)) {
			return
		}
		if prefixed := IsLibpodRoute("/v1.44" + p); prefixed != got {
			t.Fatalf("version prefix changed the answer: IsLibpodRoute(%q) = %v, IsLibpodRoute(%q) = %v", p, got, "/v1.44"+p, prefixed)
		}
	})
}

// FuzzStripAPIVersion checks StripAPIVersion against the regexp reference. It
// strips exactly one segment, so "/v1/v2/x" becomes "/v2/x" and the function is
// not idempotent; equality with the reference is the property, plus the output
// being a suffix of the input.
func FuzzStripAPIVersion(f *testing.F) {
	for _, p := range libpodFuzzSeeds {
		f.Add(p)
	}
	for _, p := range []string{
		"/v1/v2/x",
		"/v1.47.0/containers/json",
		"/v1.44.0-rc.1/info",
		"/v9a.b-c/x",
		"/v.1/x",
		"/v-1/x",
		"/v1 /x",
		"/v1.44\n/x",
		"/v\xff1/x",
	} {
		f.Add(p)
	}

	f.Fuzz(func(t *testing.T, p string) {
		got := StripAPIVersion(p)
		if want := stripAPIVersionRef(p); got != want {
			t.Fatalf("StripAPIVersion(%q) = %q, reference says %q", p, got, want)
		}
		if !strings.HasSuffix(p, got) {
			t.Fatalf("StripAPIVersion(%q) = %q, not a suffix of the input", p, got)
		}
		if got != p && !strings.HasPrefix(got, "/") {
			t.Fatalf("StripAPIVersion(%q) = %q, a stripped path must still start with /", p, got)
		}
	})
}
