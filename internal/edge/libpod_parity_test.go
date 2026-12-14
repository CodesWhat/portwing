// SPDX-License-Identifier: MIT

package edge

import (
	"net/url"
	"testing"

	"github.com/codeswhat/portwing/internal/docker"
)

// The HTTP proxy gates r.URL.Path, which net/http fills from the request
// target: the query is split off and the path is percent-decoded. Edge gets the
// raw target (path and query) in the request frame and has to do both itself.
// A path the HTTP proxy refuses must be refused over Edge too, so the two
// agree on every target the HTTP server would accept.
func TestIsLibpodRequestPathMatchesHTTPProxy(t *testing.T) {
	t.Parallel()
	targets := []string{
		"/libpod/info",
		"/libpod",
		"/libpod/",
		"/LIBPOD",
		"/LiBpOd/info",
		"/libpod?x=1",
		"/libpod/info?all=1&filters=%7B%7D",
		"/libpod/containers/x/logs?follow=true",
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
		"/v1.41/containers/../libpod/info",
		"/%6Cibpod/info",
		"/v1.41/%6Cibpod/info",
		"/v1.41%2Flibpod/info",
		"/%2Flibpod/info",
		"/%3Flibpod/info",
		"/%2e/libpod/info",
		"/containers/%2e%2e/libpod/info",
		"/libpodx/info",
		"/xlibpod/info",
		"/containers/libpod/json",
		"/v1.41/v1.41/libpod/info",
		"/v1.41",
		"/v1.41/",
		"/v1.41/containers/json",
		"/containers/json?filters=libpod",
		"/containers/json?x=/libpod/info",
		"/",
	}
	for _, tc := range libpodPaths {
		targets = append(targets, tc.path)
	}

	for _, raw := range targets {
		u, err := url.ParseRequestURI(raw)
		if err != nil {
			// net/http answers 400 for a target it can't parse, so the proxy
			// handler never sees it.
			continue
		}
		httpWants := docker.IsLibpodRoute(u.Path)
		if got := isLibpodRequestPath(raw); got != httpWants {
			t.Errorf("isLibpodRequestPath(%q) = %v, HTTP proxy gates %q and says %v", raw, got, u.Path, httpWants)
		}
	}
}
