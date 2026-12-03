// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// These tests are not parallel: they swap nonceCacheStart, which the rest of
// the package pins to a zero start so its floor is off.

// useRealStartupFloor makes servers built in this test start a real nonce
// cache floor (and so replay marks), and restores the package default after.
func useRealStartupFloor(t *testing.T) {
	t.Helper()
	prev := nonceCacheStart
	nonceCacheStart = time.Now
	t.Cleanup(func() { nonceCacheStart = prev })
}

// newMarksServer builds a standard-mode Ed25519 server over stateDir that
// trusts every key in keys.
func newMarksServer(t *testing.T, stateDir string, keys ...ed25519.PublicKey) *Server {
	t.Helper()
	var lines string
	for _, pub := range keys {
		lines += "ed25519 " + base64.StdEncoding.EncodeToString(pub) + " testkey\n"
	}
	path := filepath.Join(t.TempDir(), "authorized_keys")
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := minimalConfig()
	cfg.AuthorizedKeysFile = path
	cfg.AllowUnauthenticated = false
	cfg.AuditBufferSize = 64
	cfg.AgentID = v3TestAgentID
	cfg.StateDir = stateDir
	cfg.MaxClockSkewSeconds = 60
	client, stop := newStubDockerClient(t)
	t.Cleanup(stop)
	s, err := NewServer(cfg, client, &stubServerAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	return s
}

func newKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func signedInfo(t *testing.T, priv ed25519.PrivateKey, ts int64) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/_portwing/info", nil)
	signEd25519Request(t, req, nil, priv, ts, freshNonce(t))
	return req
}

func wantTimestampSkew(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("X-Portwing-Reason") != "timestamp-skew" {
		t.Fatalf("status %d reason %q, want 401 timestamp-skew", rec.Code, rec.Header().Get("X-Portwing-Reason"))
	}
}

// A forward-dated request one server accepted is refused by the next server
// over the same state directory, with A never shut down (a crash). A second
// key's normally dated request, sent right after the restart, is accepted.
func TestReplayMarks_ServerRefusesForwardDatedReplayAfterCrash(t *testing.T) {
	useRealStartupFloor(t)
	pub1, priv1 := newKey(t)
	pub2, priv2 := newKey(t)
	dir := t.TempDir()

	a := newMarksServer(t, dir, pub1, pub2)
	replay := signedInfo(t, priv1, time.Now().Unix()+30)
	if rec := doV3(a, replay); rec.Code != http.StatusOK {
		t.Fatalf("server A refused the original: %d", rec.Code)
	}

	b := newMarksServer(t, dir, pub1, pub2)
	wantTimestampSkew(t, doV3(b, replay.Clone(context.Background())))
	if rec := doV3(b, signedInfo(t, priv2, time.Now().Unix())); rec.Code != http.StatusOK {
		t.Fatalf("a second key's fresh request after the restart: %d", rec.Code)
	}
}

// A graceful shutdown persists present-dated requests too.
func TestReplayMarks_ServerShutdownFlushes(t *testing.T) {
	useRealStartupFloor(t)
	pub, priv := newKey(t)
	dir := t.TempDir()

	a := newMarksServer(t, dir, pub)
	replay := signedInfo(t, priv, time.Now().Unix())
	if rec := doV3(a, replay); rec.Code != http.StatusOK {
		t.Fatalf("server A refused the original: %d", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(dir, "replay-marks.json")); err == nil {
		t.Fatal("a present-dated request must not write the marks file before shutdown")
	}
	if err := a.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "replay-marks.json")); err != nil {
		t.Fatalf("shutdown should have written the marks file: %v", err)
	}

	b := newMarksServer(t, dir, pub)
	wantTimestampSkew(t, doV3(b, replay.Clone(context.Background())))
}

// Without a state directory the server starts and present-dated requests
// verify.
func TestReplayMarks_ServerWithoutStateDir(t *testing.T) {
	useRealStartupFloor(t)
	pub, priv := newKey(t)
	s := newMarksServer(t, "", pub)
	if rec := doV3(s, signedInfo(t, priv, time.Now().Unix())); rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200", rec.Code)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

// A state directory that can't hold marks is reported, and the server still
// starts and verifies requests on the start-time check.
func TestReplayMarks_ServerWarnsWhenStateDirIsMissing(t *testing.T) {
	useRealStartupFloor(t)
	logs := installAttrLogCapture(t)
	pub, priv := newKey(t)
	s := newMarksServer(t, filepath.Join(t.TempDir(), "missing"), pub)
	if !logs.find("replay marks are not fully active", "state_dir=") {
		t.Fatal("a state directory that can't hold marks was not reported")
	}
	if rec := doV3(s, signedInfo(t, priv, time.Now().Unix())); rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200", rec.Code)
	}
}

// A shutdown whose flush fails logs it and still completes.
func TestReplayMarks_ServerShutdownLogsAFailedFlush(t *testing.T) {
	useRealStartupFloor(t)
	logs := installAttrLogCapture(t)
	pub, priv := newKey(t)
	dir := t.TempDir()
	s := newMarksServer(t, dir, pub)
	if rec := doV3(s, signedInfo(t, priv, time.Now().Unix())); rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200", rec.Code)
	}
	// With the directory gone the flush can't create its temporary file.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatalf("a failed flush must not fail Shutdown: %v", err)
	}
	if !logs.find("could not persist replay marks at shutdown") {
		t.Fatal("the failed flush was not logged")
	}
}
