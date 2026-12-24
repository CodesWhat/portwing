// SPDX-License-Identifier: MIT

package docker

import (
	"fmt"
	"net/url"
	"strings"
)

// StripAPIVersion removes the API version prefix a backend's router accepts and
// returns the route path that follows it, still starting with "/". A path
// without a recognised prefix is returned unchanged.
//
// Two routers can sit behind the proxy, and the strip accepts what either one
// does, so every gate sees the same unversioned path the backend routes on:
//
//   - Docker registers every route twice, bare and under the gorilla/mux
//     matcher "/v{version:[0-9.]+}" (moby daemon/server/server.go,
//     versionMatcher): "v" followed by digits and dots, so "/v1.47.0/",
//     "/v01.47/", "/v1/" and "/v./" all route.
//   - Podman's router accepts "/v{version:[0-9][0-9A-Za-z.-]*}": a digit, then
//     letters, digits, dots and hyphens, so "/v5.0.0-dev/", "/v4.0.0-rc1/",
//     "/v1a/" and "/v5-x/" all route.
//
// Only one leading segment is a version, as both routers accept one. Whether
// the version is supported is decided after routing, so the backend may still
// answer 400 for some of them. The "v" is case-sensitive. "/v/" and "/vfoo/"
// are not versions.
//
// Paths are matched decoded and uncleaned, as the daemon sees them: mux routes
// on URL.Path and redirects an unclean path rather than serving it.
func StripAPIVersion(path string) string {
	rest, ok := strings.CutPrefix(path, "/v")
	if !ok {
		return path
	}
	n := 0
	for n < len(rest) && isVersionByte(rest[n]) {
		n++
	}
	if n > 0 && n < len(rest) && rest[n] == '/' {
		// Docker's shape, the common case.
		return rest[n:]
	}
	// Only Podman's shape is left, and it starts with a digit.
	if rest == "" || rest[0] < '0' || rest[0] > '9' {
		return path
	}
	n = strings.IndexByte(rest, '/')
	if n < 0 || !isVersionSegment(rest[:n]) {
		return path
	}
	return rest[n:]
}

// isVersionSegment reports whether seg, the text between "/v" and the next
// "/", matches Docker's [0-9.]+ or Podman's [0-9][0-9A-Za-z.-]*. One pass
// tracks both shapes: dockerShape stays true while every byte is a digit or
// dot, and any other byte is only valid in the Podman shape.
func isVersionSegment(seg string) bool {
	if seg == "" {
		return false
	}
	dockerShape := true
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		switch {
		case isVersionByte(c):
		case c == '-' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			dockerShape = false
		default:
			return false
		}
	}
	// Podman's shape must start with a digit; a leading dot only fits
	// Docker's.
	return dockerShape || (seg[0] >= '0' && seg[0] <= '9')
}

// IsResourceRoute reports whether path, after an optional API version prefix,
// has the shape of the daemon's route /{resource}/{name}/{action}; see
// Route.Is. The path must be decoded. It answers a single yes/no without
// building a Route: callers with several questions about one path should parse
// once with RouteFromDecoded and ask Route.Is instead.
func IsResourceRoute(path, resource, action string) bool {
	rest, ok := strings.CutPrefix(StripAPIVersion(path), "/")
	if !ok {
		return false
	}
	rest, ok = strings.CutPrefix(rest, resource)
	if !ok {
		return false
	}
	name, ok := strings.CutPrefix(rest, "/")
	if !ok {
		return false
	}
	i := len(name) - len(action) - 1
	return i >= 1 && name[i] == '/' && name[i+1:] == action
}

func isVersionByte(c byte) bool {
	return c == '.' || (c >= '0' && c <= '9')
}

// decodePath returns the percent-decoded form of a request path, which is what
// the daemon's router matches. A path that is not valid percent-encoding is
// returned as is; a real server never delivers one.
func decodePath(path string) string {
	decoded, err := url.PathUnescape(path)
	if err != nil {
		return path
	}
	return decoded
}

// ValidateAPIPath rejects a caller-supplied API path that does not begin with
// "/". The client joins the API version prefix and the path with no separator
// of its own, so ".0/exec/x/start" would reach the daemon as
// "/v1.44.0/exec/x/start", a route no classifier saw as an exec start.
func ValidateAPIPath(path string) error {
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("invalid Docker API path %q: must begin with \"/\"", path)
	}
	return nil
}

// IsExecRoute reports whether path, after an optional API version prefix, is a
// daemon route that creates, drives or attaches to an exec or container
// session; see Route.IsExec. The path must be decoded.
func IsExecRoute(path string) bool {
	resource, rest, ok := SplitResource(StripAPIVersion(path))
	if !ok {
		return false
	}
	switch resource {
	case "containers":
		return HasAction(rest, "exec") || HasAction(rest, "attach") || HasAction(rest, "attach/ws")
	case "exec":
		return HasAction(rest, "start") || HasAction(rest, "resize") || HasAction(rest, "json")
	}
	return false
}

// IsLibpodRoute reports whether the decoded request path addresses Podman's
// native libpod API: its first API segment, after an optional version prefix,
// is "libpod" in any letter case. Podman serves /libpod/... and
// /v{N}/libpod/... next to the Docker-compatible routes, and the version can
// be Podman's own (/v5.0.0/libpod/).
//
// A path with a ".", ".." or empty segment is one as soon as any segment is
// "libpod". Podman routes on the encoded path, where "..%2f" is part of a name,
// so cleaning the decoded path here can drop the very segment Podman routes on,
// while another backend may clean the path into a libpod route.
func IsLibpodRoute(p string) bool {
	if !containsFoldLibpod(p) {
		return false
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	unclean := UncleanPath(p)
	if !unclean {
		p = StripAPIVersion(p)
	}
	rest := strings.TrimPrefix(p, "/")
	for more := true; more; {
		var seg string
		seg, rest, more = strings.Cut(rest, "/")
		if strings.EqualFold(seg, "libpod") {
			return true
		}
		if !unclean {
			return false
		}
	}
	return false
}

// containsFoldLibpod reports whether p contains "libpod" in any letter case,
// so the usual path is settled without splitting it.
func containsFoldLibpod(p string) bool {
	const name = "libpod"
	for i := 0; i+len(name) <= len(p); i++ {
		if p[i]|0x20 != 'l' {
			continue
		}
		if strings.EqualFold(p[i:i+len(name)], name) {
			return true
		}
	}
	return false
}
