// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/adapter/drydock"
	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/auth"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

const roleInspectBody = `{"Id":"abc","Name":"/web","Config":{"Image":"nginx","Env":["DB_PASSWORD=hunter2","PATH=/bin"],"Labels":{"a":"b"}},"HostConfig":{"NetworkMode":"bridge"}}`

const roleImageBody = `{"Id":"sha256:1","Config":{"Env":["API_KEY=s3cret"],"Cmd":["nginx"]},"ContainerConfig":{"Env":["API_KEY=s3cret"]}}`

type roleRig struct {
	s        *Server
	full     ed25519.PrivateKey
	readonly ed25519.PrivateKey
	roID     string
	fullID   string
}

func newRoleRig(t *testing.T) *roleRig {
	t.Helper()
	return newRoleRigWith(t, nil)
}

// newRoleRigWith is newRoleRig with a hook to adjust the config first.
func newRoleRigWith(t *testing.T, mutate func(*config.Config)) *roleRig {
	t.Helper()
	rig := &roleRig{}
	var lines strings.Builder
	gen := func(prefix string) ed25519.PrivateKey {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		lines.WriteString(prefix + "ed25519 " + base64.StdEncoding.EncodeToString(pub) + " k\n")
		if prefix != "" {
			rig.roID = auth.KeyIDForPublicKey(pub)
		} else {
			rig.fullID = auth.KeyIDForPublicKey(pub)
		}
		return priv
	}
	rig.full = gen("")
	rig.readonly = gen("role=readonly ")
	keys := filepath.Join(t.TempDir(), "authorized_keys")
	if err := os.WriteFile(keys, []byte(lines.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	sockPath, cleanup := shortSocketPath(t)
	listener := newUnixListener(t, sockPath)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && isInspectPath(r.URL.Path, "/containers/"):
			_, _ = io.WriteString(w, roleInspectBody)
		case r.Method == http.MethodGet && isInspectPath(r.URL.Path, "/images/"):
			_, _ = io.WriteString(w, roleImageBody)
		default:
			_, _ = io.WriteString(w, `{"ok":true}`)
		}
	})
	client, stop := newDockerClientOnListener(t, mux, sockPath, listener, cleanup)
	t.Cleanup(stop)

	cfg := minimalConfig()
	cfg.AllowUnauthenticated = false
	cfg.NonceLRUSize = 10000
	cfg.AuthorizedKeysFile = keys
	if mutate != nil {
		mutate(cfg)
	}
	s, err := NewServer(cfg, client, drydock.NewAdapter(client, "test-agent", drydock.AgentInfo{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	rig.s = s
	return rig
}

// isInspectPath reports whether path is an inspect route under kind
// ("/containers/" or "/images/"), including linked container names and
// multi-segment image names, but not the list route.
func isInspectPath(path, kind string) bool {
	i := strings.Index(path, kind)
	if i < 0 || !strings.HasSuffix(path, "/json") {
		return false
	}
	return strings.TrimSuffix(path[i+len(kind):], "/json") != ""
}

func (g *roleRig) do(t *testing.T, priv ed25519.PrivateKey, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://localhost"+target, strings.NewReader(body))
	req.RemoteAddr = "192.0.2.7:4000"
	signEd25519Request(t, req, []byte(body), priv, time.Now().Unix(), freshNonce(t))
	rec := httptest.NewRecorder()
	g.s.httpServer.Handler.ServeHTTP(rec, req)
	return rec
}

func isRoleRefusal(rec *httptest.ResponseRecorder) bool {
	var body struct {
		Code string `json:"code"`
	}
	return rec.Code == http.StatusForbidden &&
		json.Unmarshal(rec.Body.Bytes(), &body) == nil && body.Code == protocol.ErrorCodeRoleForbidden
}

var roleMatrix = []struct {
	name, method, path string
	readonlyAllowed    bool
}{
	{"ping", "GET", "/_ping", true},
	{"ping head", "HEAD", "/_ping", true},
	{"version", "GET", "/version", true},
	{"info", "GET", "/info", true},
	{"list containers", "GET", "/containers/json?all=1", true},
	{"inspect", "GET", "/containers/abc/json", true},
	{"logs", "GET", "/containers/abc/logs?stdout=1", true},
	{"stats", "GET", "/containers/abc/stats?stream=false", true},
	{"top", "GET", "/containers/abc/top", true},
	{"linked name inspect", "GET", "/containers/web/db/json", true},
	{"list images", "GET", "/images/json", true},
	{"inspect image", "GET", "/images/img/json", true},
	{"networks", "GET", "/networks", true},
	{"network", "GET", "/networks/n1", true},
	{"volumes", "GET", "/volumes", true},
	{"volume", "GET", "/volumes/v1", true},
	{"events", "GET", "/events", true},
	{"adapter events", "GET", "/api/events", false},
	{"adapter events head", "HEAD", "/api/events", false},
	{"df", "GET", "/system/df", true},
	{"create", "POST", "/containers/create?name=x", false},
	{"start", "POST", "/containers/abc/start", false},
	{"stop", "POST", "/containers/abc/stop", false},
	{"delete", "DELETE", "/containers/abc", false},
	{"inspect POST", "POST", "/containers/abc/json", false},
	{"list PUT", "PUT", "/containers/json", false},
	{"exec create", "POST", "/containers/abc/exec", false},
	{"exec inspect", "GET", "/exec/e1/json", false},
	{"attach", "POST", "/containers/abc/attach", false},
	{"archive GET", "GET", "/containers/abc/archive?path=/etc", false},
	{"archive HEAD", "HEAD", "/containers/abc/archive?path=/etc", false},
	{"export", "GET", "/containers/abc/export", false},
	{"service logs", "GET", "/services/web/logs", false},
	{"task logs", "GET", "/tasks/abc/logs", false},
	{"changes", "GET", "/containers/abc/changes", false},
	{"image get", "GET", "/images/img/get", false},
	{"images get all", "GET", "/images/get", false},
	{"image history", "GET", "/images/img/history", false},
	{"build", "POST", "/build", false},
	{"session", "POST", "/session", false},
	{"image pull", "POST", "/images/create?fromImage=x", false},
	{"network create", "POST", "/networks/create", false},
	{"volume prune", "POST", "/volumes/prune", false},
	{"compose", "POST", "/_portwing/compose", false},
	{"rotation", "GET", "/_portwing/auth/rotation", false},
	{"adapter route", "GET", "/api/containers", false},
	{"unknown", "GET", "/nope", false},
	{"unknown portwing", "GET", "/_portwing/unknown", false},
	{"portwing info", "GET", "/_portwing/info", true},
	{"portwing metrics", "GET", "/_portwing/metrics", true},
	{"audit", "GET", "/_portwing/audit", true},
	{"audit export", "GET", "/_portwing/audit/export", true},
	{"audit POST", "POST", "/_portwing/audit", false},
	{"mcp", "POST", "/_portwing/mcp", true},
	{"networks traversal encoded slash", "GET", "/networks/..%2Fcontainers%2Fabc%2Fjson", false},
	{"volumes traversal encoded slash", "GET", "/volumes/..%2Fcontainers%2Fabc%2Fjson", false},
	{"networks traversal encoded dots and slash", "GET", "/networks/%2e%2e%2fcontainers%2fabc%2fjson", false},
	{"volumes traversal encoded dots", "GET", "/volumes/%2e%2e/containers/abc/json", false},
	{"networks traversal archive", "GET", "/networks/..%2Fcontainers%2Fabc%2Farchive?path=/etc", false},
	{"networks single dot segment", "GET", "/networks/.%2Fn1", false},
	{"container name traversal", "GET", "/containers/x/..%2F..%2Fexec%2Fe1/json", false},
	{"image name traversal", "GET", "/images/x/..%2F..%2Fcontainers%2Fabc%2Fjson", false},
}

func TestReadonlyAllowedMatrix(t *testing.T) {
	t.Parallel()
	for _, prefix := range []string{"", "/v1.47", "/v1.47.0", "/v1"} {
		for _, tc := range roleMatrix {
			path := tc.path
			// The Portwing routes are never versioned.
			if strings.HasPrefix(path, "/_portwing/") && prefix != "" {
				continue
			}
			path = prefix + path
			decoded := path
			if i := strings.IndexByte(decoded, '?'); i >= 0 {
				decoded = decoded[:i]
			}
			// The server hands readonlyAllowed the decoded URL.Path.
			if u, err := url.PathUnescape(decoded); err == nil {
				decoded = u
			}
			if got := readonlyAllowed(tc.method, decoded); got != tc.readonlyAllowed {
				t.Errorf("%s %s: readonlyAllowed = %v, want %v", tc.method, path, got, tc.readonlyAllowed)
			}
		}
	}
}

func TestReadonlyRoleEndToEnd(t *testing.T) {
	t.Parallel()
	rig := newRoleRig(t)
	for _, prefix := range []string{"", "/v1.47"} {
		for _, tc := range roleMatrix {
			if strings.HasPrefix(tc.path, "/_portwing/") && prefix != "" {
				continue
			}
			target := prefix + tc.path
			body := ""
			if tc.method == http.MethodPost {
				body = `{}`
			}
			ro := rig.do(t, rig.readonly, tc.method, target, body)
			if tc.readonlyAllowed {
				if isRoleRefusal(ro) {
					t.Errorf("readonly %s %s: refused, want allowed", tc.method, target)
				}
			} else if !isRoleRefusal(ro) {
				t.Errorf("readonly %s %s: status %d %s, want 403 role_forbidden", tc.method, target, ro.Code, ro.Body.String())
			}
			// The full role is unchanged: never refused by role. The adapter SSE
			// stream stays open for a full key, so it's only checked for readonly.
			if tc.path == "/api/events" {
				continue
			}
			if full := rig.do(t, rig.full, tc.method, target, body); isRoleRefusal(full) {
				t.Errorf("full %s %s: refused by role", tc.method, target)
			}
		}
	}
}

func TestReadonlyInspectStripsEnv(t *testing.T) {
	t.Parallel()
	rig := newRoleRig(t)
	for _, prefix := range []string{"", "/v1.47"} {
		rec := rig.do(t, rig.readonly, http.MethodGet, prefix+"/containers/abc/json", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("inspect: %d %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "hunter2") {
			t.Fatalf("env leaked: %s", rec.Body.String())
		}
		var doc struct {
			ID     string
			Config struct {
				Image  string
				Env    []string
				Labels map[string]string
			}
			HostConfig map[string]string
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Config.Env == nil || len(doc.Config.Env) != 0 {
			t.Errorf("Config.Env = %#v, want empty array", doc.Config.Env)
		}
		if doc.ID != "abc" || doc.Config.Image != "nginx" || doc.Config.Labels["a"] != "b" || doc.HostConfig["NetworkMode"] != "bridge" {
			t.Errorf("other fields changed: %s", rec.Body.String())
		}
		if got := rec.Header().Get("Content-Length"); got != "" && got != strconv.Itoa(rec.Body.Len()) {
			t.Errorf("Content-Length = %s, body is %d bytes", got, rec.Body.Len())
		}

		img := rig.do(t, rig.readonly, http.MethodGet, prefix+"/images/img/json", "")
		if img.Code != http.StatusOK || strings.Contains(img.Body.String(), "s3cret") {
			t.Errorf("image inspect: %d %s", img.Code, img.Body.String())
		}

		// Linked container names and multi-segment image names redact too.
		for _, path := range []string{
			"/containers/web/db/json",
			"/images/library/nginx/json",
			"/images/registry.example/org/app:tag/json",
		} {
			rec := rig.do(t, rig.readonly, http.MethodGet, prefix+path, "")
			if rec.Code != http.StatusOK {
				t.Errorf("%s%s: %d %s", prefix, path, rec.Code, rec.Body.String())
				continue
			}
			if strings.Contains(rec.Body.String(), "hunter2") || strings.Contains(rec.Body.String(), "s3cret") {
				t.Errorf("%s%s leaked a secret: %s", prefix, path, rec.Body.String())
			}
			var doc struct{ Config struct{ Env []string } }
			if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
				t.Fatalf("%s%s: %v", prefix, path, err)
			}
			if doc.Config.Env == nil || len(doc.Config.Env) != 0 {
				t.Errorf("%s%s: Config.Env = %#v, want empty array", prefix, path, doc.Config.Env)
			}
		}
	}

	// The full role still sees the env.
	full := rig.do(t, rig.full, http.MethodGet, "/containers/abc/json", "")
	if !strings.Contains(full.Body.String(), "hunter2") {
		t.Errorf("full role lost its env: %s", full.Body.String())
	}
}

func TestReadonlyRefusalIsAudited(t *testing.T) {
	t.Parallel()
	rig := newRoleRig(t)
	rig.do(t, rig.readonly, http.MethodPost, "/containers/abc/start", "{}")
	rig.do(t, rig.readonly, http.MethodGet, "/containers/json", "")
	rig.do(t, rig.full, http.MethodGet, "/containers/json", "")

	var denied, readonlyAllowedRec, fullRec bool
	for _, r := range rig.s.auditor.Records(0) {
		if r.Event != audit.EventAPIRequest {
			continue
		}
		switch {
		case r.Outcome == audit.OutcomeDenied && r.Reason == audit.ReasonRoleForbidden:
			denied = r.KeyID == rig.roID && r.Role == auth.RoleReadonly && r.Status == http.StatusForbidden && r.Method == http.MethodPost
		case r.Outcome == audit.OutcomeAllowed && r.Role == auth.RoleReadonly:
			readonlyAllowedRec = r.KeyID == rig.roID
		case r.Outcome == audit.OutcomeAllowed && r.Role == auth.RoleFull:
			fullRec = r.KeyID != ""
		}
	}
	if !denied || !readonlyAllowedRec || !fullRec {
		t.Errorf("audit records: denied=%v readonlyAllowed=%v full=%v", denied, readonlyAllowedRec, fullRec)
	}
}

func TestRedactEnvFailsClosed(t *testing.T) {
	t.Parallel()
	for _, in := range []string{"not json", "null", `[1]`, `{"Config":[1]}`} {
		if out, err := redactEnv(strings.NewReader(in)); err == nil {
			t.Errorf("redactEnv(%q) = %s, want an error", in, out)
		}
	}
	out, err := redactEnv(strings.NewReader(`{"Config":null,"ContainerConfig":{"Cmd":["x"]}}`))
	if err != nil || !strings.Contains(string(out), `"Cmd"`) {
		t.Errorf("redactEnv without env = %s, %v", out, err)
	}
}

type roleFailingReader struct{}

func (roleFailingReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

type roleZeroReader struct{}

func (roleZeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestRedactEnvReadAndSizeErrors(t *testing.T) {
	t.Parallel()
	if _, err := redactEnv(roleFailingReader{}); err == nil {
		t.Error("a read error must fail the redaction")
	}
	if _, err := redactEnv(roleZeroReader{}); err == nil || !errors.Is(err, errRedactBody) {
		t.Errorf("an oversized body must fail closed, got %v", err)
	}
}

func TestRedactEnvHugeLengthHintDoesNotPanic(t *testing.T) {
	t.Parallel()
	body := `{"Config":{"Env":["SECRET=1"]}}`
	out, err := redactEnvSized(strings.NewReader(body), int64(^uint64(0)>>1))
	if err != nil {
		t.Fatalf("redaction with a MaxInt64 hint failed: %v", err)
	}
	if strings.Contains(string(out), "SECRET") {
		t.Errorf("env leaked: %s", out)
	}
}

func TestWriteRedactedInspectFailsClosed(t *testing.T) {
	t.Parallel()
	s := &Server{}
	for name, resp := range map[string]*http.Response{
		"not json":         {StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("oops"))},
		"content-encoding": {StatusCode: 200, Header: http.Header{"Content-Encoding": {"gzip"}}, Body: io.NopCloser(strings.NewReader(roleInspectBody))},
	} {
		rec := httptest.NewRecorder()
		s.writeRedactedInspect(rec, resp, false)
		if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "hunter2") {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

// The daemon strips one version prefix, so a second one in front of a route is
// a 404. The role's allowlist must not strip it twice and wave it through.
func TestReadonlyAllowedRefusesDoubleVersionPrefix(t *testing.T) {
	t.Parallel()
	for _, path := range []string{
		"/v1.47/v1.47/containers/abc/json",
		"/v1/v1.47/containers/abc/logs",
		"/v1.47/v1.47/containers/abc/top",
		"/v1.47/v1/images/img/json",
	} {
		if readonlyAllowed(http.MethodGet, path) {
			t.Errorf("readonlyAllowed(GET, %q) = true, want false", path)
		}
	}
	if !readonlyAllowed(http.MethodGet, "/v1.47/containers/abc/json") {
		t.Error("a single prefix must still be allowed")
	}
}

// A name slot takes any non-empty string, so a dot or empty segment would let a
// backend that cleans the path land on a route outside the list. The decoded
// path is judged, so these are the forms the handler sees after Go has decoded
// %2F and %2e. Literal forms never get here through the mux, which redirects
// them, but the allowlist must not depend on that.
func TestReadonlyAllowedRefusesDotSegments(t *testing.T) {
	t.Parallel()
	refused := []string{
		"/networks/../containers/abc/json",
		"/volumes/../containers/abc/json",
		"/networks/../containers/abc/archive",
		"/networks/./n1",
		"/networks//n1",
		"/containers/x/../../exec/e1/json",
		"/containers/x/./json",
		"/containers//abc/json",
		"/images/x/../../containers/abc/json",
		"/networks/n1/..",
		"/volumes/v1/.",
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, prefix := range []string{"", "/v1.47"} {
			for _, path := range refused {
				if readonlyAllowed(method, prefix+path) {
					t.Errorf("readonlyAllowed(%s, %q) = true, want false", method, prefix+path)
				}
			}
			for _, path := range []string{"/networks/n1", "/networks/a.b", "/networks/..name", "/volumes/v1/", "/volumes/v.1", "/containers/a/b/json"} {
				if !readonlyAllowed(method, prefix+path) {
					t.Errorf("readonlyAllowed(%s, %q) = false, want true", method, prefix+path)
				}
			}
		}
	}
}

func TestReadonlyTopPsArgs(t *testing.T) {
	t.Parallel()
	rig := newRoleRig(t)
	cases := []struct {
		target  string
		allowed bool
	}{
		{"/containers/abc/top", true},
		{"/containers/abc/top?stream=false", true},
		{"/v1.47/containers/abc/top", true},
		{"/containers/abc/top?ps_args=eww", false},
		{"/containers/abc/top?ps_args=aux%20eww", false},
		{"/containers/abc/top?ps_args=", false},
		{"/containers/abc/top?ps_args=-ef&ps_args=eww", false},
		{"/containers/abc/top?ps_args", false},
		{"/containers/abc/top?ps%5Fargs=eww", false},
		{"/containers/abc/top?ps%5fARGS=eww", false},
		{"/containers/abc/top?PS_ARGS=eww", false},
		{"/containers/abc/top?ps%5fARGS=%", false},
		{"/containers/abc/top?x=%41", true},
		{"/containers/abc/top?%70s_args=eww", false},
		{"/containers/abc/top?x=1;ps_args=eww", false},
		{"/v1.47/containers/abc/top?ps_args=eww", false},
		{"/v1.47.0/containers/web/db/top?ps_args=eww", false},
		{"/containers/abc/logs?ps_args=eww", true},
	}
	for _, tc := range cases {
		rec := rig.do(t, rig.readonly, http.MethodGet, tc.target, "")
		if tc.allowed && (rec.Code != http.StatusOK || isRoleRefusal(rec)) {
			t.Errorf("GET %s: %d %s, want 200", tc.target, rec.Code, rec.Body.String())
		}
		if !tc.allowed && !isRoleRefusal(rec) {
			t.Errorf("GET %s: %d %s, want 403 role_forbidden", tc.target, rec.Code, rec.Body.String())
		}
		if full := rig.do(t, rig.full, http.MethodGet, tc.target, ""); isRoleRefusal(full) {
			t.Errorf("full GET %s refused by role", tc.target)
		}
	}
}

type roleTimeoutReader struct{}

func (roleTimeoutReader) Read([]byte) (int, error) { return 0, &docker.TimeoutError{} }

func TestWriteRedactedInspectKeepsCodedTimeout(t *testing.T) {
	t.Parallel()
	s := &Server{}
	resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(roleTimeoutReader{})}
	rec := httptest.NewRecorder()
	s.writeRedactedInspect(rec, resp, true)
	if rec.Code != http.StatusGatewayTimeout || rec.Header().Get(protocol.CodeHeader) != protocol.ErrorCodeRequestTimeout {
		t.Errorf("explicit deadline: %d %v", rec.Code, rec.Header())
	}
	resp.Body = io.NopCloser(roleTimeoutReader{})
	rec = httptest.NewRecorder()
	s.writeRedactedInspect(rec, resp, false)
	if rec.Code != http.StatusBadGateway {
		t.Errorf("default deadline: %d", rec.Code)
	}
}

func envOf(t *testing.T, doc []byte, key string) any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(doc, &m); err != nil {
		t.Fatalf("redacted output is not JSON: %v\n%s", err, doc)
	}
	cfg, _ := m[key].(map[string]any)
	return cfg["Env"]
}

func TestRedactEnvRewritesOnlyEnv(t *testing.T) {
	t.Parallel()
	in := `{ "Id":"a\"b", "Config" : {"Image":"x","Env":["S=1"],"Cmd":["a"]}, "ContainerConfig":{"Env":["S=2"]}, "HostConfig":{"Env":["keep"]} }`
	out, err := redactEnv(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"Id":"a\"b", "Config" : {"Image":"x","Env":[],"Cmd":["a"]}, "ContainerConfig":{"Env":[]}, "HostConfig":{"Env":["keep"]} }`
	want = strings.Replace(want, `{"Id"`, `{ "Id"`, 1)
	if string(out) != want {
		t.Errorf("got  %s\nwant %s", out, want)
	}
}

func TestRedactEnvScalarEnvAndEscapedKeys(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		`{"Config":{"Env":7}}`,
		`{"Config":{"Env":null}}`,
		`{"Config":{"Env":"S=1"}}`,
		`{"Config":{"Env":["S=1"]}}`,
		`{"Conf\u0069g":{"Env":["S=1"]}}`,
		`{"ContainerConf\u0069g":{"E\u006ev":["S=1"],"a\nb":1}}`,
	} {
		out, err := redactEnv(strings.NewReader(in))
		if err != nil || strings.Contains(string(out), "S=1") || bytes.Contains(out, []byte("7")) {
			t.Errorf("redactEnv(%s) = %s, %v", in, out, err)
		}
	}
}

func TestRedactEnvDuplicateKeysDoNotLeak(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		`{"Config":{"Env":["S=first"]},"Config":{"Env":["S=second"]}}`,
		`{"Config":{"Env":["S=first"]},"Config":null}`,
		`{"Config":{"Env":["S=first"],"Env":["S=second"]}}`,
		`{"ContainerConfig":{"Env":["S=first"]},"ContainerConfig":{"Env":["S=second"]}}`,
		`{"Config":{"Env":["S=first"]},"Config":{"Env":["S=second"]}}`,
	} {
		out, err := redactEnv(strings.NewReader(in))
		if err != nil {
			t.Errorf("redactEnv(%s): %v", in, err)
			continue
		}
		if strings.Contains(string(out), "S=") {
			t.Errorf("redactEnv(%s) leaked env: %s", in, out)
		}
		if !json.Valid(out) {
			t.Errorf("redactEnv(%s) = %s, not valid JSON", in, out)
		}
	}
	// A non-object duplicate fails closed instead of passing through.
	if out, err := redactEnv(strings.NewReader(`{"Config":{"Env":["S=1"]},"Config":[1]}`)); err == nil {
		t.Errorf("duplicate with a non-object Config = %s, want an error", out)
	}
}

func TestRedactEnvSizeHintAndLimit(t *testing.T) {
	t.Parallel()
	doc := `{"Config":{"Env":["S=1"],"Image":"x"}}`
	for _, hint := range []int64{-1, 0, 1, int64(len(doc)), int64(len(doc)) + 100, 1 << 40} {
		out, err := redactEnvSized(strings.NewReader(doc), hint)
		if err != nil || envOf(t, out, "Config") == nil || len(envOf(t, out, "Config").([]any)) != 0 {
			t.Errorf("hint %d: %s, %v", hint, out, err)
		}
	}
	// Over the cap still fails closed even when the hint claims it is small.
	if _, err := redactEnvSized(roleZeroReader{}, 10); err == nil || !errors.Is(err, errRedactBody) {
		t.Errorf("oversized body with a small hint: %v", err)
	}
	// Exactly at the cap is accepted.
	padded := `{"Config":{"Env":["S=1"]},"p":"` + strings.Repeat("a", maxRedactedBody-len(`{"Config":{"Env":["S=1"]},"p":""}`)) + `"}`
	if len(padded) != maxRedactedBody {
		t.Fatalf("padded is %d bytes", len(padded))
	}
	if out, err := redactEnvSized(strings.NewReader(padded), int64(len(padded))); err != nil || bytes.Contains(out, []byte("S=1")) {
		t.Errorf("document at the cap: %v", err)
	}
	if _, err := redactEnvSized(strings.NewReader(padded+" "), -1); err == nil {
		t.Error("document one byte over the cap must fail")
	}
}

// readRedactBody sizes its buffer from the hint plus one spare byte, so a body
// that matches its hint is read without a regrow. These pin the sizing.
func TestReadRedactBodyBufferSizing(t *testing.T) {
	t.Parallel()
	doc := `{"Config":{"Env":["S=1"],"Image":"x"}}`
	tests := []struct {
		name    string
		hint    int64
		wantCap int
	}{
		{"no hint", -1, 512},
		{"zero hint", 0, 512},
		{"exact hint", int64(len(doc)), len(doc) + 1},
		{"huge hint clamps to the limit", 1 << 62, maxRedactedBody + 1},
	}
	for _, tt := range tests {
		raw, err := readRedactBody(strings.NewReader(doc), tt.hint)
		if err != nil || string(raw) != doc {
			t.Fatalf("%s: %q, %v", tt.name, raw, err)
		}
		if cap(raw) != tt.wantCap {
			t.Errorf("%s: cap %d, want %d", tt.name, cap(raw), tt.wantCap)
		}
	}
}

// A body that reports no length must start from the default buffer, not a
// one-byte one that regrows its way up. Not parallel: AllocsPerRun counts
// every goroutine's allocations.
func TestRedactEnvNoLengthUsesDefaultBuffer(t *testing.T) {
	doc := `{"Config":{"Env":["S=1"],"Image":"` + strings.Repeat("a", 400) + `"}}`
	withLen := testing.AllocsPerRun(20, func() {
		if _, err := redactEnv(strings.NewReader(doc)); err != nil {
			t.Fatal(err)
		}
	})
	noLen := testing.AllocsPerRun(20, func() {
		if _, err := redactEnv(io.MultiReader(strings.NewReader(doc))); err != nil {
			t.Fatal(err)
		}
	})
	if noLen > withLen+3 {
		t.Errorf("a body without a length allocated %v times, one with a length %v", noLen, withLen)
	}
}

// Every verified request records a nonce, including ones the role gate then
// refuses, so a stolen readonly key can fill its share of the nonce cache with
// requests that do nothing. That must refuse the readonly key alone.
func TestReadonlyKeyNonceFloodDoesNotBlockFullKey(t *testing.T) {
	t.Parallel()
	const share = 5
	rig := newRoleRigWith(t, func(cfg *config.Config) { cfg.NonceLRUSize = share })

	for i := 0; i < share; i++ {
		rec := rig.do(t, rig.readonly, http.MethodPost, "/", "")
		if !isRoleRefusal(rec) {
			t.Fatalf("readonly POST / %d = %d %s, want 403 role_forbidden", i, rec.Code, rec.Body.String())
		}
	}
	rec := rig.do(t, rig.readonly, http.MethodPost, "/", "")
	if rec.Code != http.StatusUnauthorized || rec.Header().Get(auth.HeaderReason) != "nonce-capacity" {
		t.Fatalf("readonly request past its share = %d %q, want 401 nonce-capacity", rec.Code, rec.Header().Get(auth.HeaderReason))
	}

	for i := 0; i < share; i++ {
		rec := rig.do(t, rig.full, http.MethodGet, "/_ping", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("full-role request %d with the readonly share exhausted = %d %s (reason %q), want 200",
				i, rec.Code, rec.Body.String(), rec.Header().Get(auth.HeaderReason))
		}
	}
}

// Replay protection holds while the cache is partitioned by key: the same
// signed request is refused the second time, whichever key signed it.
func TestNonceReplayStillRefusedPerKey(t *testing.T) {
	t.Parallel()
	rig := newRoleRig(t)

	for name, priv := range map[string]ed25519.PrivateKey{"full": rig.full, "readonly": rig.readonly} {
		nonce := freshNonce(t)
		send := func() *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, "http://localhost/_ping", nil)
			req.RemoteAddr = "192.0.2.7:4000"
			signEd25519Request(t, req, nil, priv, time.Now().Unix(), nonce)
			rec := httptest.NewRecorder()
			rig.s.httpServer.Handler.ServeHTTP(rec, req)
			return rec
		}
		if rec := send(); rec.Code != http.StatusOK {
			t.Fatalf("%s key first request = %d %s, want 200", name, rec.Code, rec.Body.String())
		}
		rec := send()
		if rec.Code != http.StatusUnauthorized || rec.Header().Get(auth.HeaderReason) != "replay" {
			t.Fatalf("%s key replay = %d %q, want 401 replay", name, rec.Code, rec.Header().Get(auth.HeaderReason))
		}
	}
}

func TestHasUncleanSegmentRootPaths(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"", "/"} {
		if hasUncleanSegment(path) {
			t.Errorf("hasUncleanSegment(%q) = true, want false", path)
		}
	}
	if !hasUncleanSegment("//") {
		t.Error(`hasUncleanSegment("//") = false, want true for its empty segment`)
	}
}

// moby routes GET /networks/{id:.+} and /volumes/{name:.+}, so a name may carry
// slashes and a nested GET is an inspect. connect and disconnect are POST, which
// the readonly role never gets.
func TestReadonlyAllowedNestedNetworkAndVolumeNames(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/networks/a/b", "/v1.47/networks/a/b", "/volumes/a/b", "/v1.47/volumes/a/b/c"} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			if !readonlyAllowed(method, path) {
				t.Errorf("readonlyAllowed(%s, %q) = false, want true", method, path)
			}
		}
	}
	for _, path := range []string{"/networks/a/connect", "/networks/a/disconnect", "/v1.47/networks/a/connect", "/volumes/a/b"} {
		if readonlyAllowed(http.MethodPost, path) {
			t.Errorf("readonlyAllowed(POST, %q) = true, want false", path)
		}
	}
}

// Dot segments are judged after one decode, which is the daemon's single
// decode too. A single-encoded "%2e%2e" decodes to ".." and is refused. A
// double-encoded one decodes to the literal "%2e%2e", which the daemon decodes
// only once and so can never turn into "..": it passes the check and is
// forwarded with RawPath untouched.
func TestReadonlyAllowedDotSegmentsAreJudgedAfterOneDecode(t *testing.T) {
	t.Parallel()
	single := httptest.NewRequest(http.MethodGet, "/networks/%2e%2e/x", nil)
	if single.URL.Path != "/networks/../x" || readonlyAllowed(http.MethodGet, single.URL.Path) {
		t.Errorf("single-encoded dots: path %q allowed=%v, want refused", single.URL.Path, readonlyAllowed(http.MethodGet, single.URL.Path))
	}

	double := httptest.NewRequest(http.MethodGet, "/networks/%252e%252e/x", nil)
	if double.URL.Path != "/networks/%2e%2e/x" {
		t.Fatalf("double-encoded path decoded to %q", double.URL.Path)
	}
	if !readonlyAllowed(http.MethodGet, double.URL.Path) {
		t.Errorf("readonlyAllowed(GET, %q) = false, want true", double.URL.Path)
	}
	proxyReq, err := newDockerProxyRequest(double, nil)
	if err != nil {
		t.Fatal(err)
	}
	if proxyReq.URL.Path != "/networks/%2e%2e/x" || proxyReq.URL.RawPath != double.URL.RawPath ||
		proxyReq.URL.EscapedPath() != "/networks/%252e%252e/x" {
		t.Errorf("forwarded path %q raw %q escaped %q, want RawPath intact", proxyReq.URL.Path, proxyReq.URL.RawPath, proxyReq.URL.EscapedPath())
	}
}
