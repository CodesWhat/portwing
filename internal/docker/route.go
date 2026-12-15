// SPDX-License-Identifier: MIT

package docker

import (
	"net/url"
	"strings"
)

// Route is a Docker request path parsed once, the way the daemon's router sees
// it: query cut, percent-decoded, API version prefix stripped, then split into
// resource, name and action. Every classifier (exec gate, readonly allowlist,
// env redaction, deadlines, streaming) asks the same value, so no consumer has
// to normalise the raw path itself and two of them cannot disagree about it.
//
// The name and action are not split at fixed positions. The daemon registers
// "/{resource}/{name:.*}/{action}", so a name may contain slashes and an action
// may span segments ("attach/ws"), which makes the split depend on the action
// being asked for. Is and Name take it as an argument.
type Route struct {
	// Escaped is the path with the query cut, not yet percent-decoded.
	Escaped string
	// Path is the decoded path with the version prefix still on it. It is what
	// the exact Portwing routes and the unclean-segment check are matched on.
	Path string
	// Query is the raw query, without the "?".
	Query string
	// Stripped is Path after the version prefix, still starting with "/".
	Stripped string
	// Resource is the first segment of Stripped, "" when there is none.
	Resource string

	// rest is everything after "{Resource}/"; hasRest is false when Stripped has
	// no segment after the resource.
	rest    string
	hasRest bool
}

// ParseRoute parses a request target as the wire carries it: a path that may
// be percent-encoded, optionally followed by "?query". A path that is not valid
// percent-encoding is kept as is; a real server never delivers one.
func ParseRoute(target string) Route {
	escaped, query, _ := strings.Cut(target, "?")
	r := RouteFromDecoded(decodePath(escaped))
	r.Escaped = escaped
	r.Query = query
	return r
}

// RouteFromDecoded parses a path that is already percent-decoded, such as a
// server's URL.Path. It does not cut at "?" or decode again: a decoded "%3F" is
// part of a name, and a second decode would turn "%2541" into "A".
func RouteFromDecoded(path string) Route {
	r := Route{Escaped: path, Path: path, Stripped: StripAPIVersion(path)}
	if rest, ok := strings.CutPrefix(r.Stripped, "/"); ok {
		r.Resource, r.rest, r.hasRest = strings.Cut(rest, "/")
	}
	return r
}

// Is reports whether the route has the shape /{resource}/{name}/{action}. The
// name is any non-empty string and may contain slashes: a container linked as
// "webapp/db" is addressed as /containers/webapp/db/stats. Over-matching an
// unclean name is harmless because the daemon redirects unclean paths and the
// proxy returns that redirect rather than following it.
func (r Route) Is(resource, action string) bool {
	_, ok := r.Name(resource, action)
	return ok
}

// Name returns the name of a /{resource}/{name}/{action} route, and false when
// the route is not one.
func (r Route) Name(resource, action string) (string, bool) {
	if !r.hasRest || r.Resource != resource {
		return "", false
	}
	i := len(r.rest) - len(action) - 1
	if i < 1 || r.rest[i] != '/' || r.rest[i+1:] != action {
		return "", false
	}
	return r.rest[:i], true
}

// SplitResource cuts a version-stripped path into its first segment and what
// follows "{resource}/". ok is false when the path has no segment after the
// resource. It is RouteFromDecoded's split without the Route value, for the
// callers that only ask yes/no questions of one path.
func SplitResource(stripped string) (resource, rest string, ok bool) {
	p, found := strings.CutPrefix(stripped, "/")
	if !found {
		return "", "", false
	}
	return strings.Cut(p, "/")
}

// HasAction reports whether rest, the part of a route after "{resource}/", is
// "{name}/{action}" with a non-empty name; it is Route.Is for a split path.
func HasAction(rest, action string) bool {
	i := len(rest) - len(action) - 1
	return i >= 1 && rest[i] == '/' && rest[i+1:] == action
}

// IsHijackRoute reports whether path, after an optional API version prefix, is
// a route the daemon answers by hijacking the connection: /exec/{id}/start,
// /containers/{id}/attach and /containers/{id}/attach/ws. The path must be
// decoded.
func IsHijackRoute(path string) bool {
	resource, rest, ok := SplitResource(StripAPIVersion(path))
	if !ok {
		return false
	}
	switch resource {
	case "containers":
		return HasAction(rest, "attach") || HasAction(rest, "attach/ws")
	case "exec":
		return HasAction(rest, "start")
	}
	return false
}

// IsExec reports whether the route creates, drives or attaches to an exec or
// container session: /containers/{id}/exec, /exec/{id}/start,
// /exec/{id}/resize, /exec/{id}/json, /containers/{id}/attach and
// /containers/{id}/attach/ws. It is what DISABLE_EXEC refuses, whatever the
// method.
func (r Route) IsExec() bool {
	// Only two resources have an exec or attach route, so every other path
	// (nearly all of them) is out after one compare instead of six.
	if !r.hasRest {
		return false
	}
	switch r.Resource {
	case "containers":
		return r.Is("containers", "exec") ||
			r.Is("containers", "attach") ||
			r.Is("containers", "attach/ws")
	case "exec":
		return r.Is("exec", "start") ||
			r.Is("exec", "resize") ||
			r.Is("exec", "json")
	}
	return false
}

// Unclean reports whether Path has a "." or ".." segment or an empty segment;
// see UncleanPath.
func (r Route) Unclean() bool { return UncleanPath(r.Path) }

// UncleanPath reports whether the decoded path has a "." or ".." segment or an
// empty segment. The path is decoded, so an escaped slash or dot has already
// been turned into the byte it names. Only "" and "/" are root exceptions, so
// "//" is unclean, and one trailing slash is allowed. It is the check a caller
// that has no other use for a Route makes without building one.
func UncleanPath(path string) bool {
	if path == "" || path == "/" {
		return false
	}
	rest := strings.TrimPrefix(path, "/")
	rest = strings.TrimSuffix(rest, "/")
	if rest == "" {
		return true
	}
	// One pass over the bytes: a segment is empty, ".", or ".." only when it is
	// zero, one or two bytes long, so nothing else needs a look.
	start := 0
	for i := 0; i <= len(rest); i++ {
		if i < len(rest) && rest[i] != '/' {
			continue
		}
		switch i - start {
		case 0:
			return true
		case 1:
			if rest[start] == '.' {
				return true
			}
		case 2:
			if rest[start] == '.' && rest[start+1] == '.' {
				return true
			}
		}
		start = i + 1
	}
	return false
}

// values parses the route's query, ignoring malformed pairs as url.ParseQuery
// does. An empty query returns nil rather than an empty map: lookups and
// presence checks on a nil url.Values behave the same, and the request path
// pays no allocation for the common query-less case.
func (r Route) values() url.Values {
	if r.Query == "" {
		return nil
	}
	values, _ := url.ParseQuery(r.Query)
	return values
}
