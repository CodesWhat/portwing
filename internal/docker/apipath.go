// SPDX-License-Identifier: MIT

package docker

import (
	"fmt"
	"net/url"
	"path"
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
	n := strings.IndexByte(rest, '/')
	if n <= 0 || !isVersionSegment(rest[:n]) {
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
// has the shape of the daemon's route /{resource}/{name}/{action}. The daemon
// registers these as "/{resource}/{name:.*}/{action}", so the name is any
// non-empty string and may itself contain slashes: a container linked as
// "webapp/db" is addressed as /containers/webapp/db/stats. The action may span
// segments ("attach/ws"). Over-matching an unclean name is harmless because the
// daemon redirects unclean paths and the proxy returns that redirect rather
// than following it. The path must be decoded.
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
// session: /containers/{id}/exec, /exec/{id}/start, /exec/{id}/resize,
// /exec/{id}/json, /containers/{id}/attach and /containers/{id}/attach/ws. It
// is what DISABLE_EXEC refuses, whatever the method. The path must be decoded.
func IsExecRoute(path string) bool {
	return IsResourceRoute(path, "containers", "exec") ||
		IsResourceRoute(path, "exec", "start") ||
		IsResourceRoute(path, "exec", "resize") ||
		IsResourceRoute(path, "exec", "json") ||
		IsResourceRoute(path, "containers", "attach") ||
		IsResourceRoute(path, "containers", "attach/ws")
}

// IsLibpodRoute reports whether the decoded request path addresses Podman's
// native libpod API: its first API segment, after an optional version prefix,
// is "libpod" in any letter case. Podman serves /libpod/... and
// /v{N}/libpod/... next to the Docker-compatible routes, and the version can
// be Podman's own (/v5.0.0/libpod/). The path is cleaned first, so dot
// segments and doubled slashes can't hide the segment from a backend that
// normalises them.
func IsLibpodRoute(p string) bool {
	if !containsFoldLibpod(p) {
		// Clean only drops or collapses segments and never builds text,
		// so a path without the letters can't yield a libpod segment.
		return false
	}
	rest := strings.TrimPrefix(StripAPIVersion(path.Clean("/"+p)), "/")
	first, _, _ := strings.Cut(rest, "/")
	return strings.EqualFold(first, "libpod")
}

// containsFoldLibpod reports whether p contains "libpod" in any letter case,
// without allocating. p is the same decoded string the cleaning path sees, and
// IsLibpodRoute never decodes it, so a percent-encoded name isn't a match
// either way.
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
