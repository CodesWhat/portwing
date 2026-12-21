// SPDX-License-Identifier: MIT

package docker

import (
	"net/http"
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
		if method != http.MethodGet {
			return false
		}
		values := r.values()
		if _, present := values["stream"]; present {
			switch strings.ToLower(strings.TrimSpace(values.Get("stream"))) {
			case "", "0", "no", "false", "none":
				return false
			}
		}
		return true
	}
	if push {
		return method == http.MethodPost
	}
	if r.Is("containers", "archive") {
		return method == http.MethodGet
	}
	return r.streamsByPath()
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
