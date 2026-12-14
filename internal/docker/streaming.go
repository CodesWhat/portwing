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
	if strings.Contains(r.Path, "/containers/") && strings.HasSuffix(r.Path, "/archive") {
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
func (r Route) streamsByPath() bool {
	path := r.Path
	if stats, push := r.streamingFamily(); stats || push {
		return true
	}

	streamSuffixes := []string{
		"/logs",
		"/attach",
		"/attach/ws", // GET /containers/{id}/attach/ws, a websocket stream
		"/events",
		"/build",
		"/images/create",
		"/export", // GET /containers/{id}/export — container filesystem tar, routinely large
	}
	for _, suffix := range streamSuffixes {
		if strings.HasSuffix(path, suffix) {
			return true
		}
	}
	if strings.Contains(path, "/exec/") && strings.HasSuffix(path, "/start") {
		return true
	}
	// GET /containers/{id}/archive streams a filesystem tar. Match it within
	// the container namespace so unrelated endpoints ending in /archive do not
	// inherit streaming behavior.
	if strings.Contains(path, "/containers/") && strings.HasSuffix(path, "/archive") {
		return true
	}
	// GET /images/get (docker save, multi-image) and GET /images/{name}/get
	// (docker save, single image) both stream a tar of image layers,
	// routinely >100MB. The image name segment is arbitrary — and may itself
	// contain slashes for a namespaced repo — so it can't be matched as a
	// literal suffix the way the endpoints above are. Anchor on "/images/"
	// so this doesn't overmatch unrelated paths that happen to end in "/get".
	if strings.Contains(path, "/images/") && strings.HasSuffix(path, "/get") {
		return true
	}
	return false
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
