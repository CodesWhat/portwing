// SPDX-License-Identifier: MIT

package docker

import (
	"net/http"
	"testing"
	"time"
)

func TestParseRoute(t *testing.T) {
	tests := []struct {
		name                                 string
		target                               string
		escaped, path, query, stripped, res  string
		isExecRoute, isStatsRoute, isUnclean bool
	}{
		{name: "empty", target: ""},
		{name: "root", target: "/", escaped: "/", path: "/", stripped: "/"},
		{name: "bare route", target: "/containers/web/stats", escaped: "/containers/web/stats", path: "/containers/web/stats", stripped: "/containers/web/stats", res: "containers", isStatsRoute: true},
		{name: "version and query", target: "/v1.47/containers/web/stop?t=5", escaped: "/v1.47/containers/web/stop", path: "/v1.47/containers/web/stop", query: "t=5", stripped: "/containers/web/stop", res: "containers"},
		{name: "percent-encoded action", target: "/containers/web/%65xec", escaped: "/containers/web/%65xec", path: "/containers/web/exec", stripped: "/containers/web/exec", res: "containers", isExecRoute: true},
		{name: "encoded slash joins the name", target: "/containers/web%2Fdb/stats", escaped: "/containers/web%2Fdb/stats", path: "/containers/web/db/stats", stripped: "/containers/web/db/stats", res: "containers", isStatsRoute: true},
		{name: "slash name", target: "/v1/containers/webapp/db/exec", escaped: "/v1/containers/webapp/db/exec", path: "/v1/containers/webapp/db/exec", stripped: "/containers/webapp/db/exec", res: "containers", isExecRoute: true},
		{name: "invalid escape kept as is", target: "/containers/%zz/stats", escaped: "/containers/%zz/stats", path: "/containers/%zz/stats", stripped: "/containers/%zz/stats", res: "containers", isStatsRoute: true},
		{name: "query only cut at first question mark", target: "/info?a=b?c", escaped: "/info", path: "/info", query: "a=b?c", stripped: "/info", res: "info"},
		{name: "double prefix strips one", target: "/v1.47/v1.47/containers/a/exec", escaped: "/v1.47/v1.47/containers/a/exec", path: "/v1.47/v1.47/containers/a/exec", stripped: "/v1.47/containers/a/exec", res: "v1.47"},
		{name: "bare version is no prefix", target: "/v1.47", escaped: "/v1.47", path: "/v1.47", stripped: "/v1.47", res: "v1.47"},
		{name: "no leading slash", target: "containers/a/exec", escaped: "containers/a/exec", path: "containers/a/exec", stripped: "containers/a/exec"},
		{name: "double slash is unclean", target: "//", escaped: "//", path: "//", stripped: "//", isUnclean: true},
		{name: "dot segment is unclean", target: "/containers/./json", escaped: "/containers/./json", path: "/containers/./json", stripped: "/containers/./json", res: "containers", isUnclean: true},
		{name: "encoded dot dot is unclean", target: "/containers/%2e%2e/json", escaped: "/containers/%2e%2e/json", path: "/containers/../json", stripped: "/containers/../json", res: "containers", isUnclean: true},
		{name: "one trailing slash is clean", target: "/containers/json/", escaped: "/containers/json/", path: "/containers/json/", stripped: "/containers/json/", res: "containers"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := ParseRoute(tc.target)
			if r.Escaped != tc.escaped || r.Path != tc.path || r.Query != tc.query || r.Stripped != tc.stripped || r.Resource != tc.res {
				t.Fatalf("ParseRoute(%q) = {Escaped:%q Path:%q Query:%q Stripped:%q Resource:%q}, want {%q %q %q %q %q}",
					tc.target, r.Escaped, r.Path, r.Query, r.Stripped, r.Resource,
					tc.escaped, tc.path, tc.query, tc.stripped, tc.res)
			}
			if got := r.IsExec(); got != tc.isExecRoute {
				t.Errorf("IsExec = %v, want %v", got, tc.isExecRoute)
			}
			if got := r.Is("containers", "stats"); got != tc.isStatsRoute {
				t.Errorf("Is(containers, stats) = %v, want %v", got, tc.isStatsRoute)
			}
			if got := r.Unclean(); got != tc.isUnclean {
				t.Errorf("Unclean = %v, want %v", got, tc.isUnclean)
			}
		})
	}
}

func TestRouteFromDecodedDoesNotDecodeAgain(t *testing.T) {
	r := RouteFromDecoded("/containers/a%2541/b?x/stats")
	if r.Path != "/containers/a%2541/b?x/stats" || r.Escaped != r.Path || r.Query != "" {
		t.Fatalf("RouteFromDecoded changed the path: %+v", r)
	}
	if name, ok := r.Name("containers", "stats"); !ok || name != "a%2541/b?x" {
		t.Fatalf("Name = %q, %v", name, ok)
	}
}

func TestRouteName(t *testing.T) {
	tests := []struct {
		path, resource, action string
		name                   string
		ok                     bool
	}{
		{"/containers/web/stats", "containers", "stats", "web", true},
		{"/v1.47/containers/web/stats", "containers", "stats", "web", true},
		{"/containers/webapp/db/stats", "containers", "stats", "webapp/db", true},
		{"/containers/web/attach/ws", "containers", "attach/ws", "web", true},
		{"/containers/web/attach/ws", "containers", "attach", "", false},
		{"/containers/a/exec/exec", "containers", "exec", "a/exec", true},
		{"/exec/abc/start", "exec", "start", "abc", true},
		{"/v1.47/exec/abc/start", "exec", "start", "abc", true},
		{"/exec//start", "exec", "start", "", false},
		{"/exec/start", "exec", "start", "", false},
		{"/containers/stats", "containers", "stats", "", false},
		{"/containers", "containers", "stats", "", false},
		{"/containersX/a/stats", "containers", "stats", "", false},
		{"/images/a/stats", "containers", "stats", "", false},
		{"/containers/a/stats/", "containers", "stats", "", false},
		{"/containers/a/xstats", "containers", "stats", "", false},
		{"/v1.47/v1.47/exec/abc/start", "exec", "start", "", false},
		{"", "containers", "stats", "", false},
	}
	for _, tc := range tests {
		name, ok := RouteFromDecoded(tc.path).Name(tc.resource, tc.action)
		if name != tc.name || ok != tc.ok {
			t.Errorf("Name(%q, %q, %q) = %q, %v; want %q, %v", tc.path, tc.resource, tc.action, name, ok, tc.name, tc.ok)
		}
		if got := RouteFromDecoded(tc.path).Is(tc.resource, tc.action); got != tc.ok {
			t.Errorf("Is(%q, %q, %q) = %v, want %v", tc.path, tc.resource, tc.action, got, tc.ok)
		}
	}
}

// TestRouteMethodsMatchPathHelpers pins the string helpers to the parsed value.
func TestRouteMethodsMatchPathHelpers(t *testing.T) {
	for _, p := range []string{"/containers/a/exec", "/v1.47/exec/a/start", "/containers/a/json", "/containers/a/attach/ws", ""} {
		if IsExecRoute(p) != ParseRoute(p).IsExec() {
			t.Errorf("IsExecRoute(%q) disagrees with Route.IsExec", p)
		}
	}
}

func TestRouteDeadlineAndStreamingShareOneParse(t *testing.T) {
	// A slash name, a version prefix, an encoded action and a query all go
	// through the one parse, for the deadline and the stream classifier alike.
	const target = "/v1.47/containers/webapp/db/%73top?t=120"
	if d, ok := RequestDeadline(http.MethodPost, target, 0, false, 30*time.Second); !ok || d != 135*time.Second {
		t.Fatalf("RequestDeadline = %v, %v; want 2m15s, true", d, ok)
	}
	if IsStreamingRequest(http.MethodPost, target) {
		t.Fatal("a stop is not a stream")
	}
	const logs = "/v1.47/containers/webapp/db/%6cogs?follow=1"
	if !IsStreamingRequest(http.MethodGet, logs) || !IsStreamingPath(logs) {
		t.Fatal("encoded slash-name logs must classify as streaming")
	}
	if !ParseRoute("/containers/a/stats?stream=1").IsStreaming(http.MethodGet) {
		t.Fatal("stats with stream=1 streams")
	}
	if ParseRoute("/containers/a/stats?stream=0").IsStreaming(http.MethodGet) {
		t.Fatal("stats with stream=0 does not stream")
	}
	if ParseRoute("/containers/a/archive").IsStreaming(http.MethodPut) {
		t.Fatal("PUT archive does not stream")
	}
}

// TestRouteQuerylessClassifiersDoNotAllocate pins the hot proxy path: a request
// with no query must not build a url.Values map to be classified.
func TestRouteQuerylessClassifiersDoNotAllocate(t *testing.T) {
	const stats = "/v1.41/containers/abc/stats"
	if n := testing.AllocsPerRun(100, func() { _ = IsStreamingRequest("GET", stats) }); n != 0 {
		t.Errorf("IsStreamingRequest(stats) allocates %v times, want 0", n)
	}
	if n := testing.AllocsPerRun(100, func() { _ = IsResourceRoute(stats, "containers", "stats") }); n != 0 {
		t.Errorf("IsResourceRoute allocates %v times, want 0", n)
	}
	if got := (Route{}).values(); got != nil {
		t.Errorf("values() on an empty query = %v, want nil", got)
	}
}
