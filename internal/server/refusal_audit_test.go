// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/auth"
	"github.com/codeswhat/portwing/internal/config"
)

type sinkRecord struct {
	Event      string  `json:"event"`
	Actor      string  `json:"actor"`
	Outcome    string  `json:"outcome"`
	Status     int     `json:"status"`
	DurationMs float64 `json:"duration_ms"`
	KeyID      string  `json:"key_id"`
	Role       string  `json:"role"`
	Reason     string  `json:"reason"`
}

// Every request Portwing refuses has exactly one api_request record, and it says
// denied. Requests that merely fail keep their single allowed record. The file
// sink is read because the ring folds identical denials together.
func TestRefusalWritesOneDeniedAPIRequest(t *testing.T) {
	t.Parallel()

	const clientIP = "192.0.2.7"
	off := func(c *config.Config) { c.DisableExec, c.DisableCompose = true, true }
	upgrade := map[string]string{"Upgrade": "tcp", "Connection": "Upgrade"}
	cases := []struct {
		name, method, target, body string
		headers                    map[string]string
		mutate                     func(*config.Config)
		busy                       func(*Server)
		status                     int
		reason                     string // "" means the request stays allowed
		execStarts, composeOps     int
	}{
		{name: "libpod", method: http.MethodGet, target: "/v5.0.0/libpod/info", status: 403, reason: audit.ReasonUnsupportedAPI},
		{name: "libpod with exec off", method: http.MethodPost, target: "/libpod/exec/e1/start", mutate: off, status: 403, reason: audit.ReasonUnsupportedAPI},
		{name: "exec start", method: http.MethodPost, target: "/v1.47/exec/e1/start", mutate: off, status: 403, reason: audit.ReasonCapabilityDisabled, execStarts: 1},
		{name: "exec start upgrade", method: http.MethodPost, target: "/exec/e1/start", headers: upgrade, mutate: off, status: 403, reason: audit.ReasonCapabilityDisabled, execStarts: 1},
		{name: "exec create", method: http.MethodPost, target: "/containers/abc/exec", mutate: off, status: 403, reason: audit.ReasonCapabilityDisabled},
		{name: "exec resize", method: http.MethodPost, target: "/exec/e1/resize?h=1&w=2", mutate: off, status: 403, reason: audit.ReasonCapabilityDisabled},
		{name: "attach", method: http.MethodPost, target: "/containers/abc/attach", mutate: off, status: 403, reason: audit.ReasonCapabilityDisabled},
		{name: "compose off", method: http.MethodPost, target: "/_portwing/compose", body: `{"operation":"up","stackName":"s"}`, mutate: off, status: 403, reason: audit.ReasonCapabilityDisabled, composeOps: 1},
		{name: "allowed request", method: http.MethodGet, target: "/v1.44/containers/json", status: 200},
		{name: "docker 404", method: http.MethodGet, target: "/containers/nope/json", status: 404},
		{name: "bad compose request", method: http.MethodPost, target: "/_portwing/compose", body: `{`, status: 400},
		{
			name: "exec sessions busy", method: http.MethodPost, target: "/exec/e1/start", status: 503, execStarts: 1,
			mutate: func(c *config.Config) { c.MaxExecSessions = 1 },
			busy:   func(s *Server) { s.execSem.acquire() },
		},
		{
			name: "streams busy", method: http.MethodGet, target: "/containers/abc/logs", status: 503,
			mutate: func(c *config.Config) { c.MaxStreamSessions = 1 },
			busy:   func(s *Server) { s.streamSem.acquire() },
		},
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyID := auth.KeyIDForPublicKey(pub)

	for _, mode := range []string{"no auth", "token", "ed25519"} {
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				sink := filepath.Join(t.TempDir(), "audit.log")
				client, stop := newStubDockerClient(t)
				t.Cleanup(stop)
				cfg := minimalConfig()
				cfg.AuditLog = sink
				switch mode {
				case "token":
					cfg.Token, cfg.AllowUnauthenticated = "proxy-secret", false
				case "ed25519":
					cfg.AuthorizedKeysFile, cfg.AllowUnauthenticated = writeAuthorizedKeys(t, pub), false
				}
				if tc.mutate != nil {
					tc.mutate(cfg)
				}
				s, err := NewServer(cfg, client, &stubServerAdapter{})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
				if tc.busy != nil {
					tc.busy(s)
				}

				req := httptest.NewRequest(tc.method, "http://localhost"+tc.target, bytes.NewBufferString(tc.body))
				req.RemoteAddr = clientIP + ":4000"
				for k, v := range tc.headers {
					req.Header.Set(k, v)
				}
				wantKey, wantRole, wantActor := "", "", clientIP
				switch mode {
				case "no auth":
					if tc.reason == "" {
						wantActor = ""
					}
				case "token":
					req.Header.Set(headerPortwingToken, "proxy-secret")
				case "ed25519":
					signEd25519Request(t, req, []byte(tc.body), priv, time.Now().Unix(), freshNonce(t))
					wantKey, wantRole = keyID, auth.RoleFull
				}
				rec := httptest.NewRecorder()
				s.httpServer.Handler.ServeHTTP(rec, req)
				if rec.Code != tc.status {
					t.Fatalf("status = %d %s, want %d", rec.Code, rec.Body, tc.status)
				}

				var api []sinkRecord
				counts := map[string]int{}
				for _, r := range readSink(t, sink) {
					counts[r.Event]++
					if r.Event == audit.EventAPIRequest {
						api = append(api, r)
					}
				}
				if len(api) != 1 {
					t.Fatalf("api_request records = %+v, want exactly one", api)
				}
				if counts[audit.EventExecStart] != tc.execStarts || counts[audit.EventComposeOp] != tc.composeOps {
					t.Errorf("records by event = %v, want %d exec_start and %d compose_op", counts, tc.execStarts, tc.composeOps)
				}
				got := api[0]
				wantOutcome := audit.OutcomeAllowed
				if tc.reason != "" {
					wantOutcome = audit.OutcomeDenied
				}
				if got.Outcome != wantOutcome || got.Reason != tc.reason || got.Status != tc.status {
					t.Errorf("record = %+v, want outcome %q reason %q status %d", got, wantOutcome, tc.reason, tc.status)
				}
				if got.Actor != wantActor || got.KeyID != wantKey || got.Role != wantRole {
					t.Errorf("record = %+v, want actor %q key %q role %q", got, wantActor, wantKey, wantRole)
				}
				if got.DurationMs <= 0 {
					t.Errorf("duration_ms = %v, want the measured duration", got.DurationMs)
				}
			})
		}
	}
}

func readSink(t *testing.T, path string) []sinkRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var records []sinkRecord
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var r sinkRecord
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatalf("decode sink line %q: %v", line, err)
		}
		records = append(records, r)
	}
	return records
}

// The rotation endpoint's 403s are refusals too: a caller that did not sign with
// a key, and a key that may not perform the step.
func TestRotationRefusalWritesOneDeniedAPIRequest(t *testing.T) {
	t.Parallel()
	s, old := newRotationServer(t, true)
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{"public_key":%q}`, base64.StdEncoding.EncodeToString(pub))

	refused := func(name string, serve func() int) {
		t.Helper()
		before := len(s.auditor.Records(0))
		if code := serve(); code != http.StatusForbidden {
			t.Fatalf("%s = %d, want 403", name, code)
		}
		records := s.auditor.Records(0)
		var api []audit.Record
		for _, r := range records[:len(records)-before] {
			if r.Event == audit.EventAPIRequest {
				api = append(api, r)
			}
		}
		if len(api) != 1 || api[0].Outcome != audit.OutcomeDenied || api[0].Reason != audit.ReasonRotationForbidden || api[0].Status != http.StatusForbidden {
			t.Errorf("%s: api_request records = %+v, want one denied %q", name, api, audit.ReasonRotationForbidden)
		}
	}

	refused("token caller", func() int {
		req := httptest.NewRequest(http.MethodGet, "/_portwing/auth/rotation", nil)
		req.Header.Set(headerPortwingToken, "secondary-credential")
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, req)
		return rec.Code
	})
	if rec := rotationRequest(t, s, old, http.MethodPost, "/_portwing/auth/rotation/prepare", payload); rec.Code != http.StatusOK {
		t.Fatalf("prepare = %d %s", rec.Code, rec.Body)
	}
	refused("commit by the outgoing key", func() int {
		return rotationRequest(t, s, old, http.MethodPost, "/_portwing/auth/rotation/commit", "{}").Code
	})
}

// A refusing handler called without the middleware has no record to mark, so it
// writes the denied record itself.
func TestRefusalWithoutMiddlewareWritesItsOwnRecord(t *testing.T) {
	t.Parallel()
	auditor, closeAudit, err := audit.New("", 8)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAudit()
	rl := NewRateLimiter()
	defer rl.Stop()
	s := &Server{rateLimiter: rl, auditor: auditor}

	s.refuseLibpod(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/libpod/info", nil))
	s.refuseExec(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/containers/abc/exec", nil))

	records := auditor.Records(0)
	if len(records) != 2 {
		t.Fatalf("records = %+v, want two", records)
	}
	for i, reason := range []string{audit.ReasonCapabilityDisabled, audit.ReasonUnsupportedAPI} {
		if r := records[i]; r.Event != audit.EventAPIRequest || r.Outcome != audit.OutcomeDenied || r.Reason != reason || r.Status != http.StatusForbidden {
			t.Errorf("record %d = %+v, want a denied api_request with reason %q", i, r, reason)
		}
	}
}

// A refused caller that authenticated with the shared credential has no key_id,
// but its refusals are not pre-auth denials: each keeps its own record and the
// pre-auth budget doesn't evict them. With authentication off they stay folded.
func TestRefusalRingRetention(t *testing.T) {
	t.Parallel()
	const refusals = 10 // over the pre-auth budget, a quarter of the ring
	for _, tc := range []struct {
		name          string
		credential    string
		records, each int // each is the records' count field
		// probes are auth failures sent afterwards: more than the budget,
		// which would evict a budgeted refusal.
		probes int
	}{
		{"shared credential", "proxy-secret", refusals, 0, 20},
		{"authentication off", "", 1, refusals, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newCapabilityServer(t, func(c *config.Config) {
				if tc.credential != "" {
					c.Token, c.AllowUnauthenticated = tc.credential, false
				}
			})
			for range refusals {
				headers := map[string]string{}
				if tc.credential != "" {
					headers[headerPortwingToken] = tc.credential
				}
				if rec := serve(s, http.MethodGet, "/libpod/info", "", headers); rec.Code != http.StatusForbidden {
					t.Fatalf("status = %d, want 403", rec.Code)
				}
			}
			for i := range tc.probes {
				s.auditor.AuthFailure("198.51.100.1", http.MethodGet, fmt.Sprintf("/probe/%d", i))
			}
			var got []audit.Record
			for _, r := range s.auditor.Records(0) {
				if r.Event == audit.EventAPIRequest {
					got = append(got, r)
				}
			}
			if len(got) != tc.records {
				t.Fatalf("api_request records = %d, want %d: %+v", len(got), tc.records, got)
			}
			for _, r := range got {
				if r.Outcome != audit.OutcomeDenied || r.Count != tc.each {
					t.Fatalf("record = %+v, want denied with count %d", r, tc.each)
				}
			}
		})
	}
}
