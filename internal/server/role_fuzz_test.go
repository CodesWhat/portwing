// SPDX-License-Identifier: MIT

package server

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/docker"
)

// readonlyDockerRef is an independent statement of the Docker half of the
// readonly allowlist documented above readonlyAllowed: an optional
// version prefix, then one of the listed routes. The prefix is one segment,
// either Docker's "/v{version:[0-9.]+}" or Podman's
// "/v{version:[0-9][0-9A-Za-z.-]*}", which is the set docker.StripAPIVersion
// accepts ("/v./" is a Docker version, "/v/" is not). Names may
// contain slashes and must be non-empty. (?s) lets a name span a newline, as
// the implementation does.
var readonlyDockerRef = regexp.MustCompile(`(?s)^(?:/v(?:[0-9.]+|[0-9][0-9A-Za-z.-]*))?(?:` +
	`/_ping|/version|/info|/events|/system/df` +
	`|/containers/json|/containers/.+/(?:json|logs|stats|top)` +
	`|/images/json|/images/.+/json` +
	`|/networks|/networks/.+|/volumes|/volumes/.+` +
	`)$`)

// readonlyUncleanRef is an independent statement of the segment rule: a "."
// or ".." segment, or an empty one, refuses the path. One trailing slash is not
// an empty segment.
var readonlyUncleanRef = regexp.MustCompile(`(?s)(?:^|/)\.\.?(?:/|$)|//`)

// readonlyTopRef matches the container top route, with or without a version
// prefix.
var readonlyTopRef = regexp.MustCompile(`(?s)^(?:/v(?:[0-9.]+|[0-9][0-9A-Za-z.-]*))?/containers/.+/top$`)

// readonlyVersionedRef matches a path that already carries a version prefix
// the daemon strips. The daemon strips one, so a second in front of it is a 404.
var readonlyVersionedRef = regexp.MustCompile(`(?s)^/v(?:[0-9.]+|[0-9][0-9A-Za-z.-]*)/`)

// readonlyPortwingRefs are the unversioned routes matched exactly.
var readonlyPortwingRefs = map[string]bool{
	"/_portwing/info":         true,
	"/_portwing/metrics":      true,
	"/_portwing/audit":        true,
	"/_portwing/audit/export": true,
	"/metrics":                true,
}

// queryNamesPsArgs reports whether the query has a ps_args key the way the
// daemon would read it: pairs split on "&", the key percent-decoded, a pair
// with a bad escape dropped as Go's query parser drops it. Case is folded, so
// a spelling the daemon would ignore still counts, which is the safe side.
func queryNamesPsArgs(rawQuery string) bool {
	for pair := range strings.SplitSeq(rawQuery, "&") {
		key, _, _ := strings.Cut(pair, "=")
		decoded, err := url.QueryUnescape(key)
		if err != nil {
			continue
		}
		if strings.EqualFold(decoded, "ps_args") {
			return true
		}
	}
	return false
}

// FuzzReadonlyAllowed drives the readonly role's allowlist, the boundary a
// stolen readonly key runs into. The properties: only GET and HEAD reach the
// listed routes and the one POST is /_portwing/mcp; the Docker routes are the
// documented list under at most one version prefix; no exec or attach route is
// ever allowed; and a ps_args query on a top route is refused however the key
// is spelled, because ps_args "eww" prints every process's environment.
func FuzzReadonlyAllowed(f *testing.F) {
	// role_test.go roleMatrix, bare and under version prefixes.
	for _, tc := range []struct{ method, target string }{
		{"GET", "/_ping"}, {"HEAD", "/_ping"}, {"GET", "/version"}, {"GET", "/info"},
		{"GET", "/containers/json?all=1"}, {"GET", "/containers/abc/json"},
		{"GET", "/containers/abc/logs?stdout=1"}, {"GET", "/containers/abc/stats?stream=false"},
		{"GET", "/containers/abc/top"}, {"GET", "/containers/web/db/json"},
		{"GET", "/images/json"}, {"GET", "/images/img/json"},
		{"GET", "/networks"}, {"GET", "/networks/n1"}, {"GET", "/volumes"}, {"GET", "/volumes/v1"},
		{"GET", "/events"}, {"GET", "/api/events"}, {"HEAD", "/api/events"}, {"GET", "/system/df"},
		{"POST", "/containers/create?name=x"}, {"POST", "/containers/abc/start"},
		{"POST", "/containers/abc/stop"}, {"DELETE", "/containers/abc"},
		{"POST", "/containers/abc/json"}, {"PUT", "/containers/json"},
		{"POST", "/containers/abc/exec"}, {"GET", "/exec/e1/json"}, {"POST", "/containers/abc/attach"},
		{"GET", "/containers/abc/attach/ws"}, {"POST", "/exec/e1/start"},
		{"GET", "/containers/abc/archive?path=/etc"}, {"HEAD", "/containers/abc/archive?path=/etc"},
		{"GET", "/containers/abc/export"}, {"GET", "/containers/abc/changes"},
		{"GET", "/images/img/get"}, {"GET", "/images/get"}, {"GET", "/images/img/history"},
		{"POST", "/build"}, {"POST", "/session"}, {"POST", "/images/create?fromImage=x"},
		{"POST", "/networks/create"}, {"POST", "/volumes/prune"},
		{"POST", "/_portwing/compose"}, {"GET", "/_portwing/auth/rotation"},
		{"GET", "/api/containers"}, {"GET", "/nope"}, {"GET", "/_portwing/unknown"},
		{"GET", "/_portwing/info"}, {"GET", "/_portwing/metrics"}, {"GET", "/_portwing/audit"},
		{"GET", "/_portwing/audit/export"}, {"POST", "/_portwing/audit"}, {"POST", "/_portwing/mcp"},
		{"GET", "/metrics"}, {"GET", "/v1.47/_portwing/info"}, {"GET", "/v1.47/metrics"},
		{"GET", "/networks/"}, {"GET", "/volumes/"}, {"GET", "/containers//json"},
		{"GET", "/v1.47"}, {"GET", "/v1.47/"}, {"GET", "/V1.47/containers/json"},
		{"GET", "/v1.47/v1.47/containers/json"}, {"GET", "/v1.47//containers/json"},
		{"GET", "/networks/../containers/abc/json"}, {"GET", "/volumes/../containers/abc/json"},
		{"GET", "/networks/../containers/abc/archive"}, {"GET", "/containers/x/../../exec/e1/json"},
		{"GET", "/images/x/../../containers/abc/json"}, {"GET", "/networks/./n1"}, {"GET", "/networks//n1"},
		{"GET", "/networks/n1/.."}, {"GET", "/networks/n1/"}, {"GET", "/volumes/v1/"},
		{"GET", "/networks/a.b"}, {"GET", "/networks/..name"}, {"HEAD", "/volumes/../containers/abc/json"},
		{"GET", "/containers/a\nb/json"}, {"", "/containers/json"}, {"get", "/containers/json"},
		// role_test.go ps_args cases.
		{"GET", "/containers/abc/top?ps_args=eww"},
		{"GET", "/containers/abc/top?ps_args=aux%20eww"},
		{"GET", "/containers/abc/top?ps_args="},
		{"GET", "/containers/abc/top?ps_args=-ef&ps_args=eww"},
		{"GET", "/containers/abc/top?ps_args"},
		{"GET", "/containers/abc/top?PS_ARGS=eww"},
		{"GET", "/containers/abc/top?ps%5Fargs=eww"},
		{"GET", "/containers/abc/top?ps%5fARGS=eww"},
		{"GET", "/containers/abc/top?x=1&ps_args=eww"},
		{"GET", "/containers/abc/top?x=1;ps_args=eww"},
		{"GET", "/v1.47/containers/abc/top?ps_args=eww"},
		{"GET", "/v1.47.0/containers/web/db/top?ps_args=eww"},
		{"HEAD", "/containers/abc/top?ps_args=eww"},
		{"GET", "/containers/abc/logs?ps_args=eww"},
		// Podman version prefixes, one strip only.
		{"GET", "/v5.0.0-dev/containers/x/top?ps_args=aux"},
		{"GET", "/v0A/_ping"}, {"GET", "/v./_ping"}, {"GET", "/v/_ping"},
		{"GET", "/v1.41/v1.41/_ping"}, {"GET", "/v5.0.0-dev/v1.41/containers/json"},
	} {
		path, query, _ := strings.Cut(tc.target, "?")
		f.Add(tc.method, path, query)
		f.Add(tc.method, "/v1.47"+path, query)
		f.Add(tc.method, "/v1"+path, query)
	}

	f.Fuzz(func(t *testing.T, method, path, rawQuery string) {
		u := &url.URL{Scheme: "http", Host: "localhost", Path: path, RawQuery: rawQuery}
		req, err := http.NewRequest(method, u.String(), nil)
		if err != nil {
			t.Skip()
		}
		// The request as the server sees it: its method, decoded URL.Path and
		// query. A "#" in the fuzzed query starts a fragment, which the request
		// never carries, so the parsed query is the one to judge.
		method, path, rawQuery = req.Method, req.URL.Path, req.URL.RawQuery

		allowed := readonlyAllowed(method, path)

		var want bool
		switch method {
		case http.MethodPost:
			want = path == "/_portwing/mcp"
		case http.MethodGet, http.MethodHead:
			want = readonlyPortwingRefs[path] ||
				(readonlyDockerRef.MatchString(path) && !readonlyUncleanRef.MatchString(path))
		}
		if allowed != want {
			t.Fatalf("readonlyAllowed(%q, %q) = %v, reference says %v", method, path, allowed, want)
		}
		if allowed && method != http.MethodGet && method != http.MethodHead &&
			(method != http.MethodPost || path != "/_portwing/mcp") {
			t.Fatalf("readonlyAllowed(%q, %q) allowed a method outside GET, HEAD and the mcp POST", method, path)
		}
		if allowed && docker.IsExecRoute(path) {
			t.Fatalf("readonlyAllowed(%q, %q) allowed an exec or attach route", method, path)
		}

		// Version-prefix invariance for the Docker routes. The Portwing routes
		// are never versioned, and a path with its own prefix gains a second
		// one the daemon does not strip.
		if (method == http.MethodGet || method == http.MethodHead) && strings.HasPrefix(path, "/") && !readonlyPortwingRefs[path] {
			prefixed := readonlyAllowed(method, "/v1.44"+path)
			if readonlyVersionedRef.MatchString(path) {
				if prefixed {
					t.Fatalf("readonlyAllowed(%q, %q) = true: a second version prefix must not be stripped", method, "/v1.44"+path)
				}
			} else if prefixed != allowed {
				t.Fatalf("version prefix changed the answer: readonlyAllowed(%q, %q) = %v, with /v1.44 in front = %v", method, path, allowed, prefixed)
			}
		}

		// ps_args on a top route is refused, whatever the key's spelling.
		if (method == http.MethodGet || method == http.MethodHead) &&
			readonlyTopRef.MatchString(path) && queryNamesPsArgs(rawQuery) &&
			readonlyRequestAllowed(req) {
			t.Fatalf("readonlyRequestAllowed(%q %q ?%q) allowed a ps_args query on a top route", method, path, rawQuery)
		}
		// With no ps_args key anywhere in the query the request verdict is the
		// route verdict, so the query check never closes an allowed route.
		if !strings.Contains(strings.ToLower(rawQuery), "ps_args") && !strings.ContainsRune(rawQuery, '%') {
			if got := readonlyRequestAllowed(req); got != allowed {
				t.Fatalf("readonlyRequestAllowed(%q %q ?%q) = %v, readonlyAllowed = %v", method, path, rawQuery, got, allowed)
			}
		}
	})
}
