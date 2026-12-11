// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/auth"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

// verifiedRoleContextKey carries the role of the Ed25519 key that signed a
// request. It is unset for token-authenticated requests, which have no roles.
type verifiedRoleContextKey struct{}

// callerRole returns the role of the key that signed r, or "".
func callerRole(r *http.Request) string {
	role, _ := r.Context().Value(verifiedRoleContextKey{}).(string)
	return role
}

// isReadonly reports whether r was signed by a key with the readonly role.
func isReadonly(r *http.Request) bool { return callerRole(r) == auth.RoleReadonly }

// readonlyAllowed is the readonly role's allowlist. Anything not listed is
// refused, so a new route is closed to the role until someone adds it here.
//
// path is the decoded URL.Path. The Portwing routes match it exactly. The
// Docker routes match after StripAPIVersion, the same normalisation the daemon's
// router applies, so "/v1.47/containers/json" and "/containers/json" classify
// alike. A path with a "." or ".." segment or an empty segment is refused
// whole, however the name is spelled, because the name slots take any
// non-empty string and the daemon, or a proxy in front of it, may clean the path
// into a route outside this list. A single trailing slash is not an empty
// segment.
//
// Allowed, GET and HEAD only:
//
//	/_ping, /version, /info
//	/containers/json and /containers/{id}/{json,logs,stats,top}
//	/images/json and /images/{name}/json
//	/networks, /networks/{id}, /volumes, /volumes/{name}
//	/events, /system/df
//	/_portwing/info, /_portwing/metrics, /_portwing/audit, /_portwing/audit/export, /metrics
//
// The one POST is /_portwing/mcp, which serves read-only tools (list, inspect
// without env, logs, host metrics, stats) and has no write tool.
func readonlyAllowed(method, path string) bool {
	if method == http.MethodPost {
		return path == "/_portwing/mcp"
	}
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	if hasUncleanSegment(path) {
		return false
	}
	switch path {
	case "/_portwing/info", "/_portwing/metrics", "/_portwing/audit", "/_portwing/audit/export", "/metrics":
		return true
	}
	p := docker.StripAPIVersion(path)
	switch p {
	case "/_ping", "/version", "/info", "/containers/json", "/images/json",
		"/networks", "/volumes", "/events", "/system/df":
		return true
	}
	// IsResourceRoute strips the version prefix itself, so it takes the
	// unstripped path. Handing it p would strip a second prefix, and
	// "/v1.47/v1.47/containers/abc/json" would pass here though the daemon,
	// which strips one, answers 404.
	for _, rt := range [...]struct{ resource, action string }{
		{"containers", "json"}, {"containers", "logs"}, {"containers", "stats"}, {"containers", "top"},
		{"images", "json"},
	} {
		if docker.IsResourceRoute(path, rt.resource, rt.action) {
			return true
		}
	}
	// /networks/{id} and /volumes/{name}: the daemon takes any non-empty name.
	// The prune routes are POST and never reach here.
	for _, prefix := range [...]string{"/networks/", "/volumes/"} {
		if len(p) > len(prefix) && p[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}

// hasUncleanSegment reports whether path has a "." or ".." segment or an empty
// segment. path is the decoded URL.Path, so an escaped slash or dot has already
// been turned into the byte it names. One trailing slash is allowed.
func hasUncleanSegment(path string) bool {
	if path == "" || path == "/" {
		return false
	}
	rest := strings.TrimPrefix(path, "/")
	rest = strings.TrimSuffix(rest, "/")
	if rest == "" {
		return true
	}
	for seg := range strings.SplitSeq(rest, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// readonlyRequestAllowed is readonlyAllowed plus the request's query. A /top
// request that names ps_args is refused: the daemon hands it to ps, so
// "eww" prints every process's environment and walks around the Config.Env
// redaction. Any ps_args key counts, whatever its value or case of repetition.
func readonlyRequestAllowed(r *http.Request) bool {
	if !readonlyAllowed(r.Method, r.URL.Path) {
		return false
	}
	// The decoded keys are only needed when percent-encoding could spell the
	// key without the literal substring.
	q := r.URL.RawQuery
	if strings.Contains(strings.ToLower(q), "ps_args") || (strings.IndexByte(q, '%') >= 0 && queryHasPsArgs(q)) {
		return !docker.IsResourceRoute(r.URL.Path, "containers", "top")
	}
	return true
}

// queryHasPsArgs reports whether any key of the raw query decodes to ps_args
// in any case, so "ps%5fARGS" is refused the same way the literal "PS_ARGS" is.
// It reads the keys straight from the raw pairs rather than from
// url.Values, which drops a whole pair whose value has a bad escape: a key the
// daemon would ignore still counts here, the safe side.
func queryHasPsArgs(rawQuery string) bool {
	for pair := range strings.SplitSeq(rawQuery, "&") {
		key, _, _ := strings.Cut(pair, "=")
		if decoded, err := url.QueryUnescape(key); err == nil && strings.EqualFold(decoded, "ps_args") {
			return true
		}
	}
	return false
}

// writeRoleForbidden writes the 403 JSON body for a route the caller's role
// doesn't allow.
func writeRoleForbidden(w http.ResponseWriter, role string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"message": "this key's role (" + role + ") does not allow this request",
		"code":    protocol.ErrorCodeRoleForbidden,
		"role":    role,
	})
}

// auditRoleForbidden records a refusal of a signed request by role, with the
// role_forbidden reason.
func auditRoleForbidden(a *audit.Logger, actor string, r *http.Request, keyID, role string) {
	a.APIRequest(actor, r.Method, r.URL.Path, audit.OutcomeDenied, http.StatusForbidden, 0,
		audit.WithCaller(keyID, role), audit.WithReason(audit.ReasonRoleForbidden))
}

// maxRedactedBody bounds a response held in memory to strip its env. A
// container inspect is a few KiB; this is far past any real one.
const maxRedactedBody = 32 << 20

// bearsEnv reports whether a GET on path returns a document with a
// Config.Env: a container inspect or an image inspect.
func bearsEnv(method, path string) bool {
	if method != http.MethodGet {
		return false
	}
	return docker.IsResourceRoute(path, "containers", "json") || docker.IsResourceRoute(path, "images", "json")
}

var errRedactBody = errors.New("response body can't be redacted")

// redactEnv reads a daemon response body and returns it with Config.Env and
// ContainerConfig.Env replaced by an empty array. Every other byte is passed
// through untouched. A body that isn't a JSON object, or that is too large, is
// an error, so the caller fails closed rather than forwarding an unredacted
// document. A body that reports its length (a *strings.Reader, say) sizes the
// read buffer from it.
func redactEnv(body io.Reader) ([]byte, error) {
	hint := int64(-1)
	if l, ok := body.(interface{ Len() int }); ok {
		hint = int64(l.Len())
	}
	return redactEnvSized(body, hint)
}

// redactEnvSized is redactEnv with a size hint, normally the response's
// Content-Length, that sizes the read buffer. A hint of zero or less, or one
// that turns out wrong, only costs a regrow.
//
// The document is validated once, then walked in place: only the top-level
// members and the members of Config and ContainerConfig are visited, and
// everything else is copied across as raw bytes. Every Config, ContainerConfig
// and Env member is rewritten, so a duplicated key can't carry env past the
// redaction.
func redactEnvSized(body io.Reader, hint int64) ([]byte, error) {
	raw, err := readRedactBody(body, hint)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxRedactedBody {
		return nil, fmt.Errorf("%w: over %d bytes", errRedactBody, maxRedactedBody)
	}
	if !json.Valid(raw) {
		return nil, fmt.Errorf("%w: not a JSON object", errRedactBody)
	}
	start := skipJSONSpace(raw, 0)
	if raw[start] != '{' {
		return nil, fmt.Errorf("%w: not a JSON object", errRedactBody)
	}
	// Redaction never grows the document: "[]" replaces a value of at least
	// that size except for a one-byte scalar Env, which the append covers.
	out, end, err := rewriteEnvObject(make([]byte, 0, len(raw)+16), raw, start, 0)
	if err != nil {
		return nil, err
	}
	return append(out, raw[end:]...), nil
}

// readRedactBody reads body up to maxRedactedBody+1 bytes into a buffer sized
// from hint when there is one.
func readRedactBody(body io.Reader, hint int64) ([]byte, error) {
	const limit = maxRedactedBody + 1
	size := int64(512)
	if hint > 0 {
		// One spare byte lets the read see EOF without a regrow.
		// Clamp before adding it so a MaxInt64 Content-Length can't wrap.
		size = min(hint, limit-1) + 1
	}
	buf := make([]byte, 0, size)
	lr := &io.LimitedReader{R: body, N: limit}
	for {
		if len(buf) == cap(buf) {
			buf = append(buf, 0)[:len(buf)]
		}
		n, err := lr.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err == io.EOF {
			return buf, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// rewriteEnvObject appends the object at b[start] to out with its env members
// replaced, and returns the offset just past it. At level 0 the targets are the
// Config and ContainerConfig members, whose object values are rewritten at
// level 1; at level 1 the target is Env, replaced by an empty array. b must be
// valid JSON. The bytes between members are copied as they are.
func rewriteEnvObject(out, b []byte, start, level int) ([]byte, int, error) {
	last := start
	i := start + 1
	for {
		i = skipJSONSpace(b, i)
		switch b[i] {
		case '}':
			return append(out, b[last:i+1]...), i + 1, nil
		case ',':
			i++
			continue
		}
		keyStart := i
		i = skipJSONString(b, i)
		key := b[keyStart:i]
		i = skipJSONSpace(b, i) + 1 // the colon
		valStart := skipJSONSpace(b, i)
		valEnd := skipJSONValue(b, valStart)
		i = valEnd

		if level == 0 {
			for _, name := range [...]string{"Config", "ContainerConfig"} {
				if !jsonKeyIs(key, name) || string(b[valStart:valEnd]) == "null" {
					continue
				}
				if b[valStart] != '{' {
					return nil, 0, fmt.Errorf("%w: %s is not an object", errRedactBody, name)
				}
				out = append(out, b[last:valStart]...)
				out, _, _ = rewriteEnvObject(out, b, valStart, 1) // level 1 never fails
				last = valEnd
				break
			}
		} else if jsonKeyIs(key, "Env") {
			out = append(out, b[last:valStart]...)
			out = append(out, '[', ']')
			last = valEnd
		}
	}
}

// jsonKeyIs reports whether the raw JSON string key, quotes included, decodes
// to name. Keys with escapes are decoded so "Conf\u0069g" can't hide a target.
func jsonKeyIs(key []byte, name string) bool {
	inner := key[1 : len(key)-1]
	if bytes.IndexByte(inner, '\\') < 0 {
		return string(inner) == name
	}
	var decoded string
	return json.Unmarshal(key, &decoded) == nil && decoded == name
}

func skipJSONSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

// skipJSONString returns the offset just past the string starting at b[i].
func skipJSONString(b []byte, i int) int {
	for i++; ; i++ {
		switch b[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
}

// skipJSONValue returns the offset just past the value starting at b[i].
func skipJSONValue(b []byte, i int) int {
	switch b[i] {
	case '"':
		return skipJSONString(b, i)
	case '{', '[':
		depth := 0
		for ; ; i++ {
			switch b[i] {
			case '"':
				i = skipJSONString(b, i) - 1
			case '{', '[':
				depth++
			case '}', ']':
				if depth--; depth == 0 {
					return i + 1
				}
			}
		}
	}
	for i < len(b) && b[i] != ',' && b[i] != '}' && b[i] != ']' && b[i] != ' ' && b[i] != '\t' && b[i] != '\n' && b[i] != '\r' {
		i++
	}
	return i
}
