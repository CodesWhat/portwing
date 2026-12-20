// SPDX-License-Identifier: MIT

package edge

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/auth"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/protocol"
)

// rotFuzzPendingMarker in a fuzzed body is replaced with the id of the key
// that is pending at that moment, so an activation that names it is reachable
// without the fuzzer having to guess a random key id.
const rotFuzzPendingMarker = "@PENDING@"

// rotFuzzEdge is one Client with managed rotation over a fresh bootstrap key
// and rotation directory, and an outbound queue the reply lands in.
type rotFuzzEdge struct {
	c      *Client
	target outboundTarget
	sendCh chan protocol.Envelope
	file   string
}

func newRotFuzzEdge(t *testing.T, stage uint8, base64Reply bool) *rotFuzzEdge {
	t.Helper()
	dir := t.TempDir()
	bootstrap := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))
	pem, err := auth.MarshalPrivateKeyPEM(bootstrap)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(dir, "bootstrap.pem")
	if err := os.WriteFile(keyFile, pem, 0o400); err != nil {
		t.Fatal(err)
	}
	rotDir := filepath.Join(dir, "managed")
	logger, closeAudit, err := audit.New("", 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeAudit)
	c := &Client{
		cfg:       &config.Config{PrivateKeyFile: keyFile, KeyRotationDir: rotDir, DrydockURL: "wss://controller.test/api/portwing/ws"},
		auditor:   logger,
		streamSem: make(chan struct{}, maxStreams),
	}
	if base64Reply {
		c.controllerCaps = []string{protocol.CapResponseBodyBase64}
	}
	sendCh := make(chan protocol.Envelope, sendQueueSize)
	c.connMu.Lock()
	c.sendCh = sendCh
	c.sendState = &outboundQueueState{}
	c.connMu.Unlock()
	if err := c.initKeyRotation(); err != nil {
		t.Fatal(err)
	}
	// Starting states: nothing rotated, a prepared replacement, a replacement
	// being tried, a confirmed replacement, and a prepared one that was
	// aborted.
	switch stage % 5 {
	case 1, 2, 3:
		status, err := c.keyRotation.Prepare()
		if err != nil {
			t.Fatal(err)
		}
		if stage%5 >= 2 {
			if _, err := c.keyRotation.Activate(status.PendingKeyID); err != nil {
				t.Fatal(err)
			}
		}
		if stage%5 == 3 {
			if _, err := c.keyRotation.Confirm(); err != nil {
				t.Fatal(err)
			}
		}
	case 4:
		if _, err := c.keyRotation.Prepare(); err != nil {
			t.Fatal(err)
		}
		if _, err := c.keyRotation.Abort(); err != nil {
			t.Fatal(err)
		}
	}
	return &rotFuzzEdge{c: c, target: c.currentOutboundTarget(), sendCh: sendCh, file: filepath.Join(rotDir, "edge-credentials.json")}
}

// setCaller picks the key id the session claims to have signed its hello with.
func (e *rotFuzzEdge) setCaller(sel uint8) {
	status := e.c.keyRotation.Status()
	caller := []string{status.CurrentKeyID, status.PendingKeyID, "", "not-a-key-id"}[int(sel)%4]
	e.c.keyIDMu.Lock()
	e.c.signedHelloKeyID = caller
	e.c.keyIDMu.Unlock()
	e.target = e.c.currentOutboundTarget()
}

// rotFuzzEdgeState is what a rejected request must leave alone.
type rotFuzzEdgeState struct {
	status auth.EdgeRotationStatus
	file   []byte
	exists bool
	signer string
}

func (e *rotFuzzEdge) state(t *testing.T) rotFuzzEdgeState {
	t.Helper()
	st := rotFuzzEdgeState{status: e.c.keyRotation.Status()}
	st.signer = auth.KeyIDForPublicKey(e.c.keyRotation.SigningKey().Public().(ed25519.PublicKey))
	data, err := os.ReadFile(e.file)
	if err == nil {
		st.file, st.exists = data, true
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return st
}

func (a rotFuzzEdgeState) equal(b rotFuzzEdgeState) bool {
	return a.status == b.status && a.signer == b.signer && a.exists == b.exists && bytes.Equal(a.file, b.file)
}

type rotFuzzEdgeResult struct {
	handled bool
	replies []protocol.ResponseMessage
	body    string
	before  rotFuzzEdgeState
	after   rotFuzzEdgeState
}

func (e *rotFuzzEdge) call(t *testing.T, req protocol.RequestMessage) rotFuzzEdgeResult {
	t.Helper()
	res := rotFuzzEdgeResult{before: e.state(t)}
	res.handled = e.c.handleKeyRotationRequest(context.Background(), req, e.target)
	res.after = e.state(t)
	for {
		select {
		case env := <-e.sendCh:
			if env.Type != protocol.TypeResponse {
				t.Fatalf("handler sent a %q frame", env.Type)
			}
			var reply protocol.ResponseMessage
			if err := json.Unmarshal(env.Data, &reply); err != nil {
				t.Fatalf("undecodable response frame: %v", err)
			}
			res.replies = append(res.replies, reply)
		default:
			if len(res.replies) == 1 {
				reply := res.replies[0]
				body := reply.Body
				if reply.BodyBase64 != "" {
					if len(reply.Body) != 0 {
						t.Fatal("reply carries both body and bodyBase64")
					}
					decoded, err := base64.StdEncoding.DecodeString(reply.BodyBase64)
					if err != nil {
						t.Fatalf("bodyBase64 does not decode: %v", err)
					}
					body = decoded
				}
				res.body = string(body)
			}
			return res
		}
	}
}

// rotFuzzMask hides the randomly generated keys (a pending one, and the current
// one once a replacement was confirmed) so two runs of the same input compare
// equal.
func rotFuzzMask(s string, st rotFuzzEdgeState) string {
	pairs := []string{st.status.CurrentKeyID, "CURRENT"}
	if st.status.PendingKeyID != "" {
		pairs = append(pairs, st.status.PendingKeyID, "PENDING", st.status.PendingPublicKey, "PENDING-PUB")
	}
	return strings.NewReplacer(pairs...).Replace(s)
}

// FuzzEdgeKeyRotationRequest drives handleKeyRotationRequest, the edge-mode
// handler for the controller's /_portwing/auth/rotation/edge requests, with a
// fuzzed method, path and body. The starting rotation state and the session's
// signing key are inputs too, so prepare, activate and abort are reachable
// from every state. "@PENDING@" in a body stands for the pending key id.
//
// A path outside the rotation prefix is declined without a reply. Anything
// else gets exactly one response for the request, and a response that is not a
// 200 leaves the credential state, the signing key and the persisted file as
// they were. A 200 is a valid transition: status changes nothing, prepare only
// adds a pending key, activate only starts a trial of the pending key and
// abort drops it. None of them changes the current key (only Confirm does,
// after a welcome), and the signing key is always the current key or, during
// a trial, the pending one. The same input from the same starting state gives
// the same answer.
func FuzzEdgeKeyRotationRequest(f *testing.F) {
	const edgePath = protocol.KeyRotationPath + "/edge"
	type seed struct {
		stage, caller uint8
		base64Reply   bool
		method, path  string
		body          []byte
	}
	for _, s := range []seed{
		{0, 0, false, "GET", edgePath, nil},
		{0, 0, true, "GET", edgePath, nil},
		{0, 0, false, "POST", edgePath + "/prepare", []byte(`{}`)},
		{0, 0, false, "POST", edgePath + "/prepare", nil},
		{1, 0, false, "POST", edgePath + "/prepare", []byte(`{}`)},
		{1, 0, false, "POST", edgePath + "/activate", []byte(`{"key_id":"` + rotFuzzPendingMarker + `"}`)},
		{2, 1, false, "POST", edgePath + "/activate", []byte(`{"key_id":"` + rotFuzzPendingMarker + `"}`)},
		{1, 0, false, "POST", edgePath + "/activate", []byte(`{"key_id":"wrong"}`)},
		{0, 0, false, "POST", edgePath + "/activate", []byte(`{"key_id":""}`)},
		{1, 0, false, "POST", edgePath + "/abort", []byte(`{}`)},
		{2, 0, false, "POST", edgePath + "/abort", []byte(`{}`)},
		{3, 0, false, "POST", edgePath + "/prepare", []byte(`{}`)},
		{1, 1, false, "POST", edgePath + "/prepare", []byte(`{}`)},
		{0, 2, false, "POST", edgePath + "/prepare", []byte(`{}`)},
		{0, 3, false, "POST", edgePath + "/abort", []byte(`{}`)},
		{0, 0, false, "GET", edgePath + "/prepare", nil},
		{0, 0, false, "POST", edgePath, []byte(`{}`)},
		{0, 0, false, "", edgePath + "/abort", nil},
		{0, 0, false, "POST", edgePath + "/unknown", []byte(`{}`)},
		{0, 0, false, "POST", protocol.KeyRotationPath + "/unknown", []byte(`{}`)},
		{0, 0, false, "POST", protocol.KeyRotationPath, []byte(`{}`)},
		{0, 0, false, "GET", "/containers/json", nil},
		{0, 0, false, "GET", "", nil},
		{0, 0, false, "GET", edgePath + "?query=1", nil},
		{0, 0, false, "POST", edgePath + "/prepare?", []byte(`{}`)},
		{0, 0, false, "POST", edgePath + "/prepare#frag", []byte(`{}`)},
		{0, 0, false, "POST", edgePath + "/pre%70are", []byte(`{}`)},
		{0, 0, false, "POST", edgePath + "/prepare", []byte(`{`)},
		{0, 0, false, "POST", edgePath + "/prepare", []byte(`{"extra":true}`)},
		{0, 0, false, "POST", edgePath + "/prepare", []byte(`{} {}`)},
		{0, 0, false, "POST", edgePath + "/prepare", []byte(`{"key_id":"x"}`)},
		{0, 0, false, "POST", edgePath + "/prepare", []byte(`{"key_id":1}`)},
		{0, 0, false, "POST", edgePath + "/prepare", []byte(`null`)},
		{0, 0, false, "POST", edgePath + "/prepare", []byte(`[]`)},
		{0, 0, false, "POST", edgePath + "/prepare", []byte("{}" + strings.Repeat(" ", 4094))},
		{0, 0, false, "POST", edgePath + "/prepare", []byte("{}" + strings.Repeat(" ", 4095))},
		{0, 0, false, "POST", edgePath + "/activate", []byte(`{"key_id":"` + strings.Repeat("a", 4000) + `"}`)},
	} {
		f.Add(s.stage, s.caller, s.base64Reply, s.method, s.path, s.body)
	}

	f.Fuzz(func(t *testing.T, stage, callerSel uint8, base64Reply bool, method, path string, body []byte) {
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer slog.SetDefault(prev)

		run := func() (rotFuzzEdgeResult, protocol.RequestMessage, string) {
			e := newRotFuzzEdge(t, stage, base64Reply)
			e.setCaller(callerSel)
			caller := e.c.signedHelloKeyID
			pending := e.c.keyRotation.Status().PendingKeyID
			req := protocol.RequestMessage{
				RequestID: "rotation-fuzz",
				Method:    method,
				Path:      path,
				Body:      json.RawMessage(bytes.ReplaceAll(body, []byte(rotFuzzPendingMarker), []byte(pending))),
			}
			return e.call(t, req), req, caller
		}
		got, req, caller := run()
		again, _, _ := run()

		if wantHandled := strings.HasPrefix(path, protocol.KeyRotationPath); got.handled != wantHandled {
			t.Fatalf("handled = %v for path %q, want %v", got.handled, path, wantHandled)
		}
		if !got.handled {
			if len(got.replies) != 0 || !got.before.equal(got.after) {
				t.Fatalf("declined request replied or changed state: %d replies", len(got.replies))
			}
			return
		}
		if len(got.replies) != 1 {
			t.Fatalf("got %d replies, want exactly one", len(got.replies))
		}
		reply := got.replies[0]
		if reply.RequestID != req.RequestID || reply.ContentType != "application/json" || reply.Headers["Cache-Control"] != "no-store" {
			t.Fatalf("reply does not correlate or is cacheable: %+v", reply)
		}
		if !json.Valid([]byte(got.body)) {
			t.Fatalf("reply body is not JSON: %q", got.body)
		}

		// Same input from the same starting state, same answer.
		if len(again.replies) != 1 || again.replies[0].StatusCode != reply.StatusCode ||
			rotFuzzMask(again.body, again.after) != rotFuzzMask(got.body, got.after) ||
			(again.after.status.PendingKeyID == "") != (got.after.status.PendingKeyID == "") ||
			again.after.status.ActivationPending != got.after.status.ActivationPending {
			t.Fatalf("not deterministic: first %d %q, second %+v", reply.StatusCode, got.body, again.replies)
		}

		// The current key is never replaced by a handler, only by Confirm.
		if got.after.status.RootKeyID != got.before.status.RootKeyID || got.after.status.CurrentKeyID != got.before.status.CurrentKeyID {
			t.Fatalf("handler replaced the root or current key: %+v -> %+v", got.before.status, got.after.status)
		}
		// The signing key is the current key, or the pending one during a trial.
		switch got.after.signer {
		case got.after.status.CurrentKeyID:
			if got.after.status.ActivationPending {
				t.Fatalf("signing with the current key during a trial: %+v", got.after.status)
			}
		case got.after.status.PendingKeyID:
			if !got.after.status.ActivationPending {
				t.Fatalf("signing with the pending key outside a trial: %+v", got.after.status)
			}
		default:
			t.Fatalf("signing key %s is neither current nor pending: %+v", got.after.signer, got.after.status)
		}

		if reply.StatusCode != http.StatusOK {
			if !got.before.equal(got.after) {
				t.Fatalf("rejected request (%d) changed credential state:\nbefore %+v\nafter  %+v", reply.StatusCode, got.before, got.after)
			}
			return
		}
		var shown auth.EdgeRotationStatus
		if err := json.Unmarshal([]byte(got.body), &shown); err != nil {
			t.Fatalf("accepted reply is not a status: %v: %q", err, got.body)
		}
		if shown != got.after.status {
			t.Fatalf("reply %+v does not match the state %+v", shown, got.after.status)
		}
		before, after := got.before.status, got.after.status
		u, err := url.ParseRequestURI(path)
		if err != nil {
			t.Fatalf("accepted a path that does not parse: %v", err)
		}
		action := strings.TrimPrefix(u.Path, protocol.KeyRotationPath+"/edge")
		if action != "" && caller != before.CurrentKeyID {
			t.Fatalf("%s accepted from %q, current key is %q", action, caller, before.CurrentKeyID)
		}
		switch action {
		case "":
			if !got.before.equal(got.after) {
				t.Fatalf("status request changed state: %+v -> %+v", before, after)
			}
		case "/prepare":
			if after.PendingKeyID == "" || after.ActivationPending != before.ActivationPending ||
				(before.PendingKeyID != "" && after.PendingKeyID != before.PendingKeyID) {
				t.Fatalf("prepare: %+v -> %+v", before, after)
			}
		case "/activate":
			var asked struct {
				KeyID string `json:"key_id"`
			}
			if err := json.Unmarshal(req.Body, &asked); err != nil || asked.KeyID != before.PendingKeyID || before.PendingKeyID == "" ||
				!after.ActivationPending || after.PendingKeyID != before.PendingKeyID {
				t.Fatalf("activate %q: %+v -> %+v", asked.KeyID, before, after)
			}
		case "/abort":
			if after.PendingKeyID != "" || after.ActivationPending {
				t.Fatalf("abort left a pending key or a trial: %+v -> %+v", before, after)
			}
		default:
			t.Fatalf("accepted unknown action %q", action)
		}
	})
}
