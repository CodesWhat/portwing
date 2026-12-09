// SPDX-License-Identifier: MIT

package auth

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// FuzzEnrollerServeHTTP drives the unauthenticated enrollment handler with an
// arbitrary body, method, Content-Type and Content-Length. It runs each input
// against two enrollers, one armed and one already spent, and checks that the
// handler:
//
//   - never panics;
//   - answers 401 from a spent enroller for every POST, without touching
//     authorized_keys;
//   - answers 200 from an armed enroller only when the body carries the
//     configured secret and a valid 32-byte public key, burns the secret on
//     that 200, and refuses an immediate replay;
//   - leaves authorized_keys unchanged on every response other than a 200;
//   - never leaves a line in authorized_keys that is not a burn comment or a
//     key that parses.
//
// The file is self-contained on purpose: ClusterFuzzLite compiles only the
// _test.go file that declares the target, so helpers live here.
func FuzzEnrollerServeHTTP(f *testing.F) {
	const secret = "fuzz-enrollment-secret"
	parent := f.TempDir()
	iteration := 0

	pub := ed25519.NewKeyFromSeed([]byte("portwing-auth-enroll-fuzz-seed01")).Public().(ed25519.PublicKey)
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	validBody := `{"enrollment_token":"` + secret + `","public_key":"` + pubB64 + `"}`

	f.Add([]byte(validBody), http.MethodPost, "application/json", int64(len(validBody)))
	f.Add([]byte(validBody), http.MethodPost, "", int64(-1))
	f.Add([]byte(validBody), http.MethodGet, "application/json", int64(len(validBody)))
	f.Add([]byte(validBody), http.MethodPost, "text/plain", int64(0))
	f.Add([]byte(validBody), "", "application/json", int64(1<<40))
	f.Add([]byte(`{"enrollment_token":"wrong","public_key":"`+pubB64+`"}`), http.MethodPost, "application/json", int64(-1))
	f.Add([]byte(`{"enrollment_token":"`+secret+`","public_key":"not base64!"}`), http.MethodPost, "application/json", int64(-1))
	f.Add([]byte(`{"enrollment_token":"`+secret+`","public_key":"`+base64.StdEncoding.EncodeToString(pub[:16])+`"}`), http.MethodPost, "application/json", int64(-1))
	f.Add([]byte(`{"enrollment_token":"`+secret+`","public_key":"`+pubB64+`"} {}`), http.MethodPost, "application/json", int64(-1))
	f.Add([]byte(`{"ENROLLMENT_TOKEN":"`+secret+`","Public_Key":"`+pubB64+`"}`), http.MethodPost, "application/json", int64(-1))
	f.Add([]byte(`{"enrollment_token":"wrong","enrollment_token":"`+secret+`","public_key":"`+pubB64+`"}`), http.MethodPost, "application/json", int64(-1))
	f.Add([]byte(`{"enrollment_token":null,"public_key":null}`), http.MethodPost, "application/json", int64(-1))
	f.Add([]byte(`{"enrollment_token":"`+secret+`","public_key":"`+pubB64+`","extra":[1,2,{"a":null}]}`), http.MethodPost, "application/json", int64(-1))
	f.Add([]byte(`{"enrollment_token":"`+secret+`","public_key":"`+pubB64+"\n"+`ed25519 AAAA"}`), http.MethodPost, "application/json", int64(-1))
	f.Add([]byte(`[]`), http.MethodPost, "application/json", int64(2))
	f.Add([]byte(`{"enrollment_token":`), http.MethodPost, "application/json", int64(-1))
	f.Add([]byte("\xff\xfe\x00{"), http.MethodPost, "application/json", int64(-1))
	f.Add([]byte{}, http.MethodPost, "application/json", int64(0))
	f.Add([]byte{}, http.MethodPost, "", int64(-1))
	f.Add([]byte(validBody+strings.Repeat(" ", int(maxEnrollmentBodyBytes))), http.MethodPost, "application/json", int64(-1))
	f.Add([]byte(`{"enrollment_token":"`+strings.Repeat("a", int(maxEnrollmentBodyBytes)+1)+`"}`), http.MethodPost, "application/json", int64(-1))
	f.Add(bytes.Repeat([]byte("{"), 100000), http.MethodPost, "application/json", int64(-1))

	f.Fuzz(func(t *testing.T, body []byte, method, contentType string, contentLength int64) {
		// The handler logs a warning for every refusal, and the recorder has no
		// read deadline to set. Keep that out of the fuzz output.
		prevLog := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer slog.SetDefault(prevLog)

		iteration++
		dir := filepath.Join(parent, strconv.Itoa(iteration))
		// Bound the shared tree: every iteration cleans up behind itself.
		defer func() { _ = os.RemoveAll(dir) }()

		existingKey := AuthorizedKeyLine(ed25519.PublicKey(bytes.Repeat([]byte{7}, 32)), "existing")
		burnLine := enrollmentBurnLine(sha256.Sum256([]byte(secret)))

		newEnroller := func(name, contents string) (*Enroller, string) {
			sub := filepath.Join(dir, name)
			if err := os.MkdirAll(sub, 0o700); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			path := filepath.Join(sub, "authorized_keys")
			if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			registry := NewKeyRegistry(path)
			if err := registry.Load(); err != nil {
				t.Fatalf("Load: %v", err)
			}
			return NewEnroller(secret, path, registry), path
		}
		armed, armedPath := newEnroller("armed", existingKey+"\n")
		spent, spentPath := newEnroller("spent", burnLine+"\n"+existingKey+"\n")
		if !armed.Armed() {
			t.Fatal("armed enroller did not start armed")
		}
		if spent.Armed() {
			t.Fatal("spent enroller started armed")
		}

		readFile := func(path string) string {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			return string(data)
		}
		serve := func(e *Enroller) int {
			req := &http.Request{
				Method:        method,
				URL:           &url.URL{Path: "/api/portwing/enroll"},
				Header:        make(http.Header),
				Body:          io.NopCloser(bytes.NewReader(body)),
				ContentLength: contentLength,
				RemoteAddr:    "192.0.2.1:4242",
			}
			if contentType != "" {
				req.Header["Content-Type"] = []string{contentType}
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			return rec.Code
		}
		checkFile := func(label, contents string) {
			for _, line := range strings.Split(contents, "\n") {
				if strings.TrimSpace(line) == "" {
					continue
				}
				if strings.HasPrefix(line, "# "+enrollmentBurnMarker+" ") {
					continue
				}
				if _, err := parseKeyLine(line); err != nil {
					t.Fatalf("%s authorized_keys gained invalid line %q: %v", label, line, err)
				}
			}
		}

		// The spent enroller refuses every POST with 401 and never writes.
		spentBefore := readFile(spentPath)
		spentCode := serve(spent)
		if method == http.MethodPost && spentCode != http.StatusUnauthorized {
			t.Fatalf("spent enroller answered %d to a POST, want 401", spentCode)
		}
		if method != http.MethodPost && spentCode != http.StatusMethodNotAllowed {
			t.Fatalf("spent enroller answered %d to %q, want 405", spentCode, method)
		}
		if after := readFile(spentPath); after != spentBefore {
			t.Fatalf("spent enroller changed authorized_keys:\nbefore %q\nafter  %q", spentBefore, after)
		}
		if spent.Armed() {
			t.Fatal("spent enroller re-armed")
		}

		// The armed enroller answers from a closed set of statuses. A 200
		// needs a body that carries the secret and a valid public key.
		armedBefore := readFile(armedPath)
		code := serve(armed)
		armedAfter := readFile(armedPath)
		checkFile("armed", armedAfter)
		switch code {
		case http.StatusOK:
			if method != http.MethodPost {
				t.Fatalf("armed enroller answered 200 to %q", method)
			}
			var req struct {
				EnrollmentToken string `json:"enrollment_token"`
				PublicKey       string `json:"public_key"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				t.Fatalf("armed enroller answered 200 to a body that is not JSON: %v", err)
			}
			if req.EnrollmentToken != secret {
				t.Fatalf("armed enroller answered 200 without the secret: %q", req.EnrollmentToken)
			}
			raw, err := base64.StdEncoding.DecodeString(req.PublicKey)
			if err != nil || len(raw) != ed25519.PublicKeySize {
				t.Fatalf("armed enroller answered 200 for public key %q", req.PublicKey)
			}
			if int64(len(body)) > maxEnrollmentBodyBytes {
				t.Fatalf("armed enroller answered 200 to a %d byte body", len(body))
			}
			if armed.Armed() {
				t.Fatal("a 200 did not burn the enroller")
			}
			wantLines := burnLine + "\n" + AuthorizedKeyLine(ed25519.PublicKey(raw), "enrolled:"+KeyIDForPublicKey(ed25519.PublicKey(raw))) + "\n"
			if armedAfter != armedBefore+wantLines {
				t.Fatalf("a 200 wrote unexpected lines:\nbefore %q\nafter  %q", armedBefore, armedAfter)
			}
			if again := serve(armed); again != http.StatusUnauthorized && again != http.StatusMethodNotAllowed {
				t.Fatalf("replay after a 200 answered %d, want 401", again)
			}
			if readFile(armedPath) != armedAfter {
				t.Fatal("replay after a 200 changed authorized_keys")
			}
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusMethodNotAllowed,
			http.StatusRequestTimeout, http.StatusRequestEntityTooLarge:
			if armedAfter != armedBefore {
				t.Fatalf("armed enroller changed authorized_keys on a %d:\nbefore %q\nafter  %q", code, armedBefore, armedAfter)
			}
			if !armed.Armed() {
				t.Fatalf("armed enroller burned itself on a %d", code)
			}
		default:
			t.Fatalf("armed enroller answered unexpected status %d", code)
		}
	})
}
