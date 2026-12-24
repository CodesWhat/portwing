// SPDX-License-Identifier: MIT

package docker

import (
	"net/http"
	"net/url"
	"strings"
)

// IsStreamingRequest returns true when the Docker request method and path
// produce a streaming response. Container archive paths are method-sensitive:
// GET downloads a tar stream, while PUT uploads one and returns no tar body.
//
// The path is classified percent-decoded, as the daemon routes it, so an
// encoded spelling of a streaming route cannot dodge streaming treatment.
func IsStreamingRequest(method, path string) bool {
	return ParseRoute(path).IsStreaming(method)
}

// IsStreaming reports whether a request with this method and route produces a
// streaming response; see IsStreamingRequest.
func (r Route) IsStreaming(method string) bool {
	stats, push := r.streamingFamily()
	if stats {
		return method == http.MethodGet && r.statsStreamRequested()
	}
	if push {
		return method == http.MethodPost
	}
	if r.Is("containers", "archive") {
		return method == http.MethodGet
	}
	// Podman's Docker-compatible top streams when asked to; Docker's has no
	// stream parameter. It is GET only, and not a stream by its path alone.
	if r.Is("containers", "top") {
		return method == http.MethodGet && topStreamRequested(r.Query)
	}
	return r.streamsByPath()
}

// maxQueryPairs is the most pairs url.ParseQuery accepts by default. Past it a
// daemon reads no parameters at all.
const maxQueryPairs = 10000

// statsStreamRequested reports whether a container stats query could ask the
// daemon to stream, which both engines do by default. It is a single read only
// when an exact "stream" key is present, because Docker ignores "Stream", and
// every value under a key that Podman reads as stream is false.
//
// Podman picks its query decoder by the second path segment, so a container
// named "libpod" gets the libpod one. That ignores an empty value and keeps the
// default of true.
func (r Route) statsStreamRequested() bool {
	exact, truthy, empty := streamParams(r.Query)
	if !exact || truthy || strings.Count(r.Query, "&") >= maxQueryPairs {
		return true
	}
	if !empty {
		return false
	}
	name, _ := r.Name("containers", "stats")
	return strings.EqualFold(name, "libpod")
}

// topStreamRequested reports whether a container top query could ask Podman to
// stream. The default is false.
func topStreamRequested(query string) bool {
	_, truthy, _ := streamParams(query)
	return truthy
}

// streamParams walks a raw query the way url.ParseQuery splits it, dropping the
// pairs it drops, without building a url.Values. exact is whether a "stream" key
// is present. truthy is whether any key that equals "stream" without regard to
// case, as Podman matches it, has a value that reads as true. Any such pair
// counts, since which of several differently cased keys wins is not fixed. empty
// is whether any of those keys has an empty value.
func streamParams(query string) (exact, truthy, empty bool) {
	for query != "" {
		var pair string
		pair, query, _ = strings.Cut(query, "&")
		if strings.Contains(pair, ";") {
			continue
		}
		key, value, _ := strings.Cut(pair, "=")
		key, err := url.QueryUnescape(key)
		if err != nil || !strings.EqualFold(key, "stream") {
			continue
		}
		value, err = url.QueryUnescape(value)
		if err != nil {
			continue
		}
		exact = exact || key == "stream"
		truthy = truthy || !falseValue(value)
		empty = empty || value == ""
	}
	return exact, truthy, empty
}

// falseValue reports whether a boolean query value reads as false, to Docker's
// BoolValue and to the converter Podman's compatible API uses for it: empty, 0,
// no, false or none, in any case and with surrounding space. Podman's libpod
// decoder differs: it ignores an empty value, and answers 400 to "no", "none" or
// surrounding space. The length check keeps a non-ASCII rune that only folds to
// one of these letters from matching.
func falseValue(v string) bool {
	switch v = strings.TrimSpace(v); len(v) {
	case 0:
		return true
	case 1:
		return v == "0"
	case 2:
		return strings.EqualFold(v, "no")
	case 4:
		return strings.EqualFold(v, "none")
	case 5:
		return strings.EqualFold(v, "false")
	}
	return false
}

// IsStreamingPath returns true if the path corresponds to a Docker API
// endpoint that produces a streaming response. The path is classified
// percent-decoded, as the daemon routes it.
func IsStreamingPath(path string) bool {
	return ParseRoute(path).streamsByPath()
}

// streamsByPath classifies the route by its path alone, whatever the method.
// It matches the daemon's real streaming routes by resource and action, so a
// volume or network that happens to be named "logs" or "events" is not taken
// for a stream.
func (r Route) streamsByPath() bool {
	if stats, push := r.streamingFamily(); stats || push {
		return true
	}
	switch {
	case r.isBare("events"), r.isBare("build"):
		// GET /events, POST /build.
		return true
	case r.isUnder("images", "create"), r.isUnder("images", "get"):
		// POST /images/create, and GET /images/get (docker save, multi-image).
		return true
	}
	return r.Is("containers", "logs") ||
		r.Is("services", "logs") || // swarm service logs, follow-capable like the container route
		r.Is("tasks", "logs") || // swarm task logs, likewise
		r.Is("containers", "attach") ||
		r.Is("containers", "attach/ws") || // a websocket stream
		r.Is("containers", "export") || // container filesystem tar, routinely large
		r.Is("containers", "archive") || // filesystem tar; IsStreaming narrows it to GET
		r.Is("images", "get") || // docker save of one image, a tar of layers
		r.Is("exec", "start")
}

// isBare reports whether the route is exactly /{resource} with nothing after it.
func (r Route) isBare(resource string) bool {
	return r.Resource == resource && !r.hasRest
}

// isUnder reports whether the route is exactly /{resource}/{action}, a route
// with no name segment such as /images/create.
func (r Route) isUnder(resource, action string) bool {
	return r.Resource == resource && r.hasRest && r.rest == action
}

// streamingFamily matches the stats and named-image push routes. Container and
// image names may contain slashes, so the name is matched the way the daemon's
// router does (see Route.Is).
func (r Route) streamingFamily() (stats, push bool) {
	return r.Is("containers", "stats"), r.Is("images", "push")
}

// streamingRouteFamily is streamingFamily for a decoded path.
func streamingRouteFamily(path string) (stats, push bool) {
	return RouteFromDecoded(path).streamingFamily()
}
