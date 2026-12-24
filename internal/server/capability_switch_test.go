// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/adapter/drydock"
	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

func newCapabilityServer(t *testing.T, mutate func(*config.Config)) *Server {
	t.Helper()
	client, stop := newStubDockerClient(t)
	t.Cleanup(stop)
	cfg := minimalConfig()
	mutate(cfg)
	s, err := NewServer(cfg, client, drydock.NewAdapter(client, "test-agent", drydock.AgentInfo{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return s
}

func serve(s *Server, method, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://localhost"+target, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)
	return rec
}

func isCapabilityRefusal(rec *httptest.ResponseRecorder) bool {
	if rec.Code != http.StatusForbidden {
		return false
	}
	var body struct {
		Code string `json:"code"`
	}
	return json.Unmarshal(rec.Body.Bytes(), &body) == nil && body.Code == protocol.ErrorCodeCapabilityDisabled
}

var execPaths = []struct {
	name, method, path string
	headers            map[string]string
}{
	{"create", http.MethodPost, "/containers/abc/exec", nil},
	{"create versioned", http.MethodPost, "/v1.47/containers/abc/exec", nil},
	{"create linked name", http.MethodPost, "/containers/web/db/exec", nil},
	{"start", http.MethodPost, "/exec/e1/start", nil},
	{"start versioned", http.MethodPost, "/v1.47/exec/e1/start", nil},
	{"start websocket", http.MethodPost, "/exec/e1/start", map[string]string{"Upgrade": "websocket", "Connection": "Upgrade"}},
	{"resize", http.MethodPost, "/exec/e1/resize?h=1&w=2", nil},
	{"resize versioned", http.MethodPost, "/v1.47/exec/e1/resize", nil},
	{"inspect", http.MethodGet, "/exec/e1/json", nil},
	{"inspect versioned", http.MethodGet, "/v1.47/exec/e1/json", nil},
	{"attach", http.MethodPost, "/containers/abc/attach", nil},
	{"attach versioned", http.MethodPost, "/v1.47/containers/abc/attach", nil},
	{"attach websocket", http.MethodGet, "/containers/abc/attach/ws", map[string]string{"Upgrade": "websocket", "Connection": "Upgrade"}},
	{"attach websocket versioned", http.MethodGet, "/v1.47/containers/abc/attach/ws", map[string]string{"Upgrade": "websocket", "Connection": "Upgrade"}},
	{"attach upgrade tcp", http.MethodPost, "/v1.47/containers/abc/attach", map[string]string{"Upgrade": "tcp", "Connection": "Upgrade"}},
	{"odd version prefix", http.MethodPost, "/v01.47.0/exec/e1/start", nil},
	{"podman dev version exec create", http.MethodPost, "/v5.0.0-dev/containers/x/exec", nil},
	{"podman rc version exec start", http.MethodPost, "/v4.0.0-rc1/exec/e1/start", nil},
	{"letter suffix version attach", http.MethodPost, "/v1a/containers/x/attach", nil},
	{"hyphen version exec inspect", http.MethodGet, "/v5-x/exec/e1/json", nil},
	{"encoded slash in name", http.MethodPost, "/containers/a%2Fexec", nil},
	{"encoded action", http.MethodPost, "/v1.47/containers/abc/%65xec", nil},
	{"start with query", http.MethodPost, "/exec/e1/start?x=1", nil},
}

func TestDisableExecRefusesEveryExecPath(t *testing.T) {
	t.Parallel()
	for _, tc := range execPaths {
		t.Run(tc.name, func(t *testing.T) {
			s := newCapabilityServer(t, func(c *config.Config) { c.DisableExec = true })
			rec := serve(s, tc.method, tc.path, `{}`, tc.headers)
			if !isCapabilityRefusal(rec) {
				t.Fatalf("%s %s = %d %s, want 403 capability_disabled", tc.method, tc.path, rec.Code, rec.Body)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Fatalf("Content-Type = %q", ct)
			}
			var found bool
			for _, r := range s.auditor.Records(0) {
				if r.Reason == audit.ReasonCapabilityDisabled && r.Outcome == audit.OutcomeDenied {
					found = true
				}
			}
			if !found {
				t.Fatalf("no denied record with reason %q: %+v", audit.ReasonCapabilityDisabled, s.auditor.Records(0))
			}
		})
	}
}

func TestDisableExecAuditsExecStartAsExecStart(t *testing.T) {
	t.Parallel()
	s := newCapabilityServer(t, func(c *config.Config) { c.DisableExec = true })
	serve(s, http.MethodPost, "/v1.47/exec/e1/start", `{}`, nil)
	var got []audit.Record
	for _, r := range s.auditor.Records(0) {
		if r.Event == audit.EventExecStart {
			got = append(got, r)
		}
	}
	if len(got) != 1 || got[0].ExecID != "e1" || got[0].Outcome != audit.OutcomeDenied || got[0].Reason != audit.ReasonCapabilityDisabled {
		t.Fatalf("exec_start records = %+v", got)
	}
}

// With signed keys, DISABLE_EXEC refuses a full key as a capability and the
// exec_start record names the key. A readonly key still gets role_forbidden
// (the role gate runs first) and an unsigned request is a 401.
func TestDisableExecWithSignedKeys(t *testing.T) {
	t.Parallel()
	rig := newRoleRigWith(t, func(c *config.Config) { c.DisableExec = true })
	const target = "/v1.47/exec/e1/start"

	full := rig.do(t, rig.full, http.MethodPost, target, `{}`)
	if !isCapabilityRefusal(full) {
		t.Fatalf("full key = %d %s, want 403 capability_disabled", full.Code, full.Body)
	}
	var got []audit.Record
	for _, r := range rig.s.auditor.Records(0) {
		if r.Event == audit.EventExecStart {
			got = append(got, r)
		}
	}
	if len(got) != 1 || got[0].Outcome != audit.OutcomeDenied || got[0].Reason != audit.ReasonCapabilityDisabled {
		t.Fatalf("exec_start records = %+v", got)
	}
	if got[0].KeyID == "" || got[0].KeyID != rig.fullID {
		t.Errorf("exec_start KeyID = %q, want %q", got[0].KeyID, rig.fullID)
	}

	if ro := rig.do(t, rig.readonly, http.MethodPost, target, `{}`); !isRoleRefusal(ro) {
		t.Errorf("readonly key = %d %s, want 403 role_forbidden", ro.Code, ro.Body)
	}
	if un := serve(rig.s, http.MethodPost, target, `{}`, nil); un.Code != http.StatusUnauthorized {
		t.Errorf("unsigned = %d %s, want 401", un.Code, un.Body)
	}
}

func TestExecPathsAllowedByDefault(t *testing.T) {
	t.Parallel()
	for _, tc := range execPaths {
		t.Run(tc.name, func(t *testing.T) {
			s := newCapabilityServer(t, func(*config.Config) {})
			// No hijack on these: the stub daemon answers or the request
			// fails, but it must never be a capability refusal.
			if tc.headers != nil {
				t.Skip("upgrade requests need a hijackable connection; covered by the refusal table")
			}
			rec := serve(s, tc.method, tc.path, `{}`, tc.headers)
			if isCapabilityRefusal(rec) {
				t.Fatalf("%s %s refused with the switch unset: %s", tc.method, tc.path, rec.Body)
			}
		})
	}
}

func TestDisableExecIgnoresNonExecSpellings(t *testing.T) {
	t.Parallel()
	s := newCapabilityServer(t, func(c *config.Config) { c.DisableExec = true })
	for _, path := range []string{"/containers/abc/exec/", "//containers/abc/exec", "/containers/abc/../abc/exec", "/containers/abc/%2565xec"} {
		if rec := serve(s, http.MethodPost, path, `{}`, nil); isCapabilityRefusal(rec) {
			t.Fatalf("POST %s refused as a capability: %s", path, rec.Body)
		}
	}
}

func TestDisableExecLeavesOtherRoutesAlone(t *testing.T) {
	t.Parallel()
	s := newCapabilityServer(t, func(c *config.Config) { c.DisableExec = true })
	for _, path := range []string{"/containers/json", "/v1.47/containers/abc/json", "/containers/exec/json", "/images/json", "/containers/abc/logs"} {
		if rec := serve(s, http.MethodGet, path, "", nil); isCapabilityRefusal(rec) {
			t.Fatalf("GET %s refused by DISABLE_EXEC", path)
		}
	}
}

func TestDisableComposeRefusesCompose(t *testing.T) {
	t.Parallel()
	s := newCapabilityServer(t, func(c *config.Config) { c.DisableCompose = true })
	rec := serve(s, http.MethodPost, "/_portwing/compose", `{"operation":"up","stackName":"s"}`, nil)
	if !isCapabilityRefusal(rec) {
		t.Fatalf("compose = %d %s, want 403 capability_disabled", rec.Code, rec.Body)
	}
	var found bool
	for _, r := range s.auditor.Records(0) {
		if r.Event == audit.EventComposeOp && r.Outcome == audit.OutcomeDenied && r.Reason == audit.ReasonCapabilityDisabled {
			found = true
		}
	}
	if !found {
		t.Fatalf("no denied compose_op record: %+v", s.auditor.Records(0))
	}
	// exec is independent.
	if rec := serve(s, http.MethodPost, "/exec/e1/start", `{}`, nil); isCapabilityRefusal(rec) {
		t.Fatal("DISABLE_COMPOSE refused an exec path")
	}
}

func TestComposeAllowedByDefault(t *testing.T) {
	t.Parallel()
	s := newCapabilityServer(t, func(*config.Config) {})
	rec := serve(s, http.MethodPost, "/_portwing/compose", `not json`, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("compose with the switch unset = %d, want 400 from the decoder", rec.Code)
	}
}

func TestInfoOmitsDisabledCapabilities(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		mutate        func(*config.Config)
		want, missing []string
	}{
		{"default", func(*config.Config) {}, []string{"compose", "exec", "metrics", "events"}, nil},
		{"exec off", func(c *config.Config) { c.DisableExec = true }, []string{"compose", "metrics", "events"}, []string{"exec"}},
		{"compose off", func(c *config.Config) { c.DisableCompose = true }, []string{"exec", "metrics", "events"}, []string{"compose"}},
		{"both off", func(c *config.Config) { c.DisableExec, c.DisableCompose = true, true }, []string{"metrics", "events"}, []string{"exec", "compose"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCapabilityServer(t, tc.mutate)
			rec := serve(s, http.MethodGet, "/_portwing/info", "", nil)
			var body struct {
				Capabilities []string `json:"capabilities"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			for _, c := range tc.want {
				if !slices.Contains(body.Capabilities, c) {
					t.Errorf("capabilities %v missing %q", body.Capabilities, c)
				}
			}
			for _, c := range tc.missing {
				if slices.Contains(body.Capabilities, c) {
					t.Errorf("capabilities %v still has %q", body.Capabilities, c)
				}
			}
		})
	}
}

type hostInfoCompose struct{ composeExecutor }

func (hostInfoCompose) HostInfo() docker.ComposeHost {
	return docker.ComposeHost{Version: "5.8.1", ComposeGo: "v2.17.0"}
}

func TestInfoReportsComposeHostVersions(t *testing.T) {
	t.Parallel()
	s := newCapabilityServer(t, func(*config.Config) {})
	s.compose = hostInfoCompose{s.compose}
	rec := serve(s, http.MethodGet, "/_portwing/info", "", nil)
	var body struct {
		Compose docker.ComposeHost `json:"compose"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Compose.Version != "5.8.1" || body.Compose.ComposeGo != "v2.17.0" {
		t.Fatalf("compose = %+v", body.Compose)
	}

	off := newCapabilityServer(t, func(c *config.Config) { c.DisableCompose = true })
	off.compose = hostInfoCompose{off.compose}
	rec = serve(off, http.MethodGet, "/_portwing/info", "", nil)
	if strings.Contains(rec.Body.String(), `"compose":`) {
		t.Fatalf("info reports compose versions with compose disabled: %s", rec.Body)
	}
}

type sandboxInfoCompose struct{ composeExecutor }

func (sandboxInfoCompose) HostInfo() docker.ComposeHost {
	return docker.ComposeHost{
		Version:   "5.8.1",
		ComposeGo: "v2.17.0",
		Sandbox:   &docker.ComposeSandboxInfo{Mode: "auto", Active: false, ABI: 3, Reason: "the compose binary can't be resolved"},
	}
}

func TestInfoReportsComposeSandbox(t *testing.T) {
	t.Parallel()
	s := newCapabilityServer(t, func(*config.Config) {})
	s.compose = sandboxInfoCompose{s.compose}
	rec := serve(s, http.MethodGet, "/_portwing/info", "", nil)
	var body struct {
		Compose struct {
			Version   string `json:"version"`
			ComposeGo string `json:"composeGo"`
			Sandbox   struct {
				Mode   string `json:"mode"`
				Active bool   `json:"active"`
				ABI    int    `json:"abi"`
				Reason string `json:"reason"`
			} `json:"sandbox"`
		} `json:"compose"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	sb := body.Compose.Sandbox
	if body.Compose.Version != "5.8.1" || sb.Mode != "auto" || sb.Active || sb.ABI != 3 || sb.Reason != "the compose binary can't be resolved" {
		t.Fatalf("compose = %+v", body.Compose)
	}

	off := newCapabilityServer(t, func(c *config.Config) { c.DisableCompose = true })
	off.compose = sandboxInfoCompose{off.compose}
	rec = serve(off, http.MethodGet, "/_portwing/info", "", nil)
	if strings.Contains(rec.Body.String(), `"sandbox"`) {
		t.Fatalf("info reports the sandbox with compose disabled: %s", rec.Body)
	}
}

type partialSandboxCompose struct{ composeExecutor }

func (partialSandboxCompose) HostInfo() docker.ComposeHost {
	return docker.ComposeHost{Sandbox: &docker.ComposeSandboxInfo{Mode: "auto", Active: true, Partial: true, ABI: 2, Reason: "partial: Landlock ABI 2 confines reads and writes but not truncate"}}
}

func TestInfoReportsPartialComposeSandbox(t *testing.T) {
	t.Parallel()
	s := newCapabilityServer(t, func(*config.Config) {})
	s.compose = partialSandboxCompose{s.compose}
	rec := serve(s, http.MethodGet, "/_portwing/info", "", nil)
	var body struct {
		Compose struct {
			Sandbox struct {
				Active  bool   `json:"active"`
				Partial bool   `json:"partial"`
				ABI     int    `json:"abi"`
				Reason  string `json:"reason"`
			} `json:"sandbox"`
		} `json:"compose"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	sb := body.Compose.Sandbox
	if !sb.Active || !sb.Partial || sb.ABI != 2 || !strings.Contains(sb.Reason, "truncate") {
		t.Fatalf("sandbox = %+v", sb)
	}
}
