// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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
// alike.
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
	for _, rt := range [...]struct{ resource, action string }{
		{"containers", "json"}, {"containers", "logs"}, {"containers", "stats"}, {"containers", "top"},
		{"images", "json"},
	} {
		if docker.IsResourceRoute(p, rt.resource, rt.action) {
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

// readonlyRequestAllowed is readonlyAllowed plus the request's query. A /top
// request that names ps_args is refused: the daemon hands it to ps, so
// "eww" prints every process's environment and walks around the Config.Env
// redaction. Any ps_args key counts, whatever its value or case of repetition.
func readonlyRequestAllowed(r *http.Request) bool {
	if !readonlyAllowed(r.Method, r.URL.Path) {
		return false
	}
	// The parsed query is only needed when percent-encoding could spell the
	// key without the literal substring.
	q := r.URL.RawQuery
	if strings.Contains(strings.ToLower(q), "ps_args") || (strings.IndexByte(q, '%') >= 0 && r.URL.Query().Has("ps_args")) {
		return !docker.IsResourceRoute(docker.StripAPIVersion(r.URL.Path), "containers", "top")
	}
	return true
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
// ContainerConfig.Env replaced by an empty array. Every other field is passed
// through untouched. A body that isn't a JSON object, or that is too large, is
// an error, so the caller fails closed rather than forwarding an unredacted
// document.
func redactEnv(body io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxRedactedBody+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxRedactedBody {
		return nil, fmt.Errorf("%w: over %d bytes", errRedactBody, maxRedactedBody)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return nil, fmt.Errorf("%w: not a JSON object", errRedactBody)
	}
	for _, key := range [...]string{"Config", "ContainerConfig"} {
		cfg, ok := doc[key]
		if !ok || bytes.Equal(bytes.TrimSpace(cfg), []byte("null")) {
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(cfg, &fields); err != nil {
			return nil, fmt.Errorf("%w: %s is not an object", errRedactBody, key)
		}
		if _, has := fields["Env"]; !has {
			continue
		}
		fields["Env"] = json.RawMessage("[]")
		// fields holds only values json.Unmarshal just accepted plus "[]", so
		// Marshal can't fail.
		doc[key], _ = json.Marshal(fields)
	}
	return json.Marshal(doc)
}
