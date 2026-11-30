// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/metrics"
)

// Enrollment denials (a wrong credential, a spent one, a refused transport)
// are counted in portwing_auth_failures_total under fixed reasons, before the
// audit ring can fold or drop their records.
func TestEnrollmentDenialsIncrementAuthFailures(t *testing.T) {
	t.Parallel()

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	keyPath := writeAuthorizedKeys(t, pub)
	client, stop := newDockerClientWithPing(t, true)
	defer stop()

	cfg := minimalConfig()
	cfg.AuthorizedKeysFile = keyPath
	cfg.EnrollmentToken = "enrollsecret"
	s, err := NewServer(cfg, client, &stubServerAdapter{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	}()

	mux := http.NewServeMux()
	s.registerRoutes(mux)
	tlsServer := httptest.NewTLSServer(mux)
	defer tlsServer.Close()
	plainServer := httptest.NewServer(mux)
	defer plainServer.Close()

	newKey, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	enroll := func(srv *httptest.Server, credential string) int {
		t.Helper()
		body := fmt.Sprintf(`{"enrollment_token":%q,"public_key":%q}`, credential, base64.StdEncoding.EncodeToString(newKey))
		resp, err := srv.Client().Post(srv.URL+"/api/portwing/enroll", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST enroll: %v", err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	read := func() string {
		var out strings.Builder
		s.metrics.WritePrometheus(&out, metrics.EscapeLabelValue)
		return out.String()
	}
	want := func(reason string, n int) {
		t.Helper()
		line := fmt.Sprintf(`portwing_auth_failures_total{reason=%q} %d`, reason, n)
		if got := read(); !strings.Contains(got, line) {
			t.Fatalf("metrics missing %q:\n%s", line, got)
		}
	}

	if got := enroll(plainServer, "enrollsecret"); got != http.StatusForbidden {
		t.Fatalf("plaintext enrollment: status %d, want 403", got)
	}
	want("enrollment_transport_refused", 1)

	for i := 1; i <= 2; i++ {
		if got := enroll(tlsServer, "wrong"); got != http.StatusUnauthorized {
			t.Fatalf("wrong credential: status %d, want 401", got)
		}
		want("enrollment_bad_credential", i)
	}

	if got := enroll(tlsServer, "enrollsecret"); got != http.StatusOK {
		t.Fatalf("valid enrollment: status %d, want 200", got)
	}
	if got := enroll(tlsServer, "enrollsecret"); got != http.StatusUnauthorized {
		t.Fatalf("spent enrollment: status %d, want 401", got)
	}
	want("enrollment_spent", 1)
	// A successful enrollment is not a denial.
	want("enrollment_bad_credential", 2)
	want("enrollment_transport_refused", 1)
}
