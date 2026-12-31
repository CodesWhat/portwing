// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/auth"
)

func TestListenAndServeStartsOTLPMetricsExport(t *testing.T) {
	t.Parallel()

	// A ClientHello observes the export attempt without installing a test CA.
	attempt := make(chan struct{}, 1)
	collector := httptest.NewUnstartedServer(nil)
	collector.TLS = &tls.Config{
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			attempt <- struct{}{}
			return nil, nil
		},
	}
	collector.StartTLS()
	t.Cleanup(collector.Close)

	client, stop := newStubDockerClient(t)
	t.Cleanup(stop)
	cfg := minimalConfig()
	cfg.Port = "0"
	cfg.OTLPMetricsEndpoint = collector.URL + "/v1/metrics"
	s, err := NewServer(cfg, client, &stubServerAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	shutdown := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown() = %v", err)
		}
	}
	t.Cleanup(shutdown)

	done := make(chan error, 1)
	go func() { done <- s.ListenAndServe() }()
	select {
	case <-attempt:
	case err := <-done:
		t.Fatalf("ListenAndServe() exited before exporting metrics: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("collector received no TLS handshake")
	}
	shutdown()
	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("ListenAndServe() = %v; want %v", err, http.ErrServerClosed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ListenAndServe() did not exit after shutdown")
	}
}

// TestServerRejectsShortTokenHashAtStartup checks that an imported PHC whose
// derived key is one byte long is refused when the server is built.
func TestServerRejectsShortTokenHashAtStartup(t *testing.T) {
	client, stop := newStubDockerClient(t)
	defer stop()
	cfg := minimalConfig()
	cfg.AllowUnauthenticated = false
	cfg.TokenHash = "$argon2id$v=19$m=64,t=1,p=1$MDEyMzQ1Njc4OWFiY2RlZg$AA"

	s, err := NewServer(cfg, client, &stubServerAdapter{})
	if err == nil {
		_ = s.Shutdown(context.Background())
		t.Fatal("expected NewServer to reject a 1-byte TOKEN_HASH")
	}
	if !strings.Contains(err.Error(), "parsing TOKEN_HASH") {
		t.Fatalf("error = %v, want it to name TOKEN_HASH", err)
	}
}

func TestNewServerPlaintextEnrollmentWarning(t *testing.T) {
	for _, tc := range []struct {
		name       string
		enrollment bool
		tls        bool
		certOnly   bool
		keyOnly    bool
		burned     bool
		wantWarn   bool
	}{
		{name: "armed plaintext", enrollment: true, wantWarn: true},
		{name: "armed TLS", enrollment: true, tls: true},
		{name: "armed with a certificate but no key", enrollment: true, certOnly: true, wantWarn: true},
		{name: "armed with a key but no certificate", enrollment: true, keyOnly: true, wantWarn: true},
		{name: "disabled plaintext"},
		{name: "already used plaintext", enrollment: true, burned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, stop := newStubDockerClient(t)
			defer stop()
			cfg := minimalConfig()
			cfg.AuthorizedKeysFile = filepath.Join(t.TempDir(), "authorized_keys")
			var state string
			if tc.burned {
				state = fmt.Sprintf("# portwing-enrollment-burned sha256:%x\n", sha256.Sum256([]byte("bootstrap-secret")))
			}
			if err := os.WriteFile(cfg.AuthorizedKeysFile, []byte(state), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.enrollment {
				cfg.EnrollmentToken = "bootstrap-secret"
			}
			if tc.tls {
				cfg.TLSCert, cfg.TLSKey = "cert.pem", "key.pem"
			}
			if tc.certOnly {
				cfg.TLSCert = "cert.pem"
			}
			if tc.keyOnly {
				cfg.TLSKey = "key.pem"
			}
			logs := installLogCapture(t)
			s, err := NewServer(cfg, client, &stubServerAdapter{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
			if got := logs.has("enrollment is armed without TLS"); got != tc.wantWarn {
				t.Errorf("plaintext enrollment warning = %v, want %v", got, tc.wantWarn)
			}
			if logs.has("bootstrap-secret") {
				t.Error("startup log exposed the enrollment secret")
			}
		})
	}
}

func TestNewServerPlaintextTokenWarning(t *testing.T) {
	for _, tc := range []struct {
		name     string
		bind     string
		tls      bool
		certOnly bool
		keyOnly  bool
		hash     bool
		wantWarn bool
	}{
		{name: "all interfaces", bind: "0.0.0.0", wantWarn: true},
		{name: "certificate without key", bind: "0.0.0.0", certOnly: true, wantWarn: true},
		{name: "key without certificate", bind: "0.0.0.0", keyOnly: true, wantWarn: true},
		{name: "empty host", bind: ":3000", wantWarn: true},
		{name: "token hash all interfaces", bind: "0.0.0.0", hash: true, wantWarn: true},
		{name: "loopback v4", bind: "127.0.0.1"},
		{name: "loopback v6", bind: "::1"},
		{name: "TLS all interfaces", bind: "0.0.0.0", tls: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, stop := newStubDockerClient(t)
			defer stop()
			cfg := minimalConfig()
			cfg.AllowUnauthenticated = false
			cfg.BindAddress = tc.bind
			if tc.hash {
				phc, err := HashToken("s3cret-value")
				if err != nil {
					t.Fatal(err)
				}
				cfg.TokenHash = phc
			} else {
				cfg.Token = "s3cret-value"
			}
			if tc.tls {
				cfg.TLSCert, cfg.TLSKey = "cert.pem", "key.pem"
			}
			if tc.certOnly {
				cfg.TLSCert = "cert.pem"
			}
			if tc.keyOnly {
				cfg.TLSKey = "key.pem"
			}
			logs := installLogCapture(t)
			s, err := NewServer(cfg, client, &stubServerAdapter{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
			if got := logs.has("token authentication is enabled without TLS"); got != tc.wantWarn {
				t.Errorf("plaintext token warning = %v, want %v", got, tc.wantWarn)
			}
			if logs.has("s3cret-value") {
				t.Error("startup log exposed the token")
			}
		})
	}
}

// TestStripPortwingAuthHeaders verifies that every Portwing credential header is
// removed before a request is proxied to the Docker socket, while unrelated
// headers are preserved.
func TestStripPortwingAuthHeaders(t *testing.T) {
	h := http.Header{}
	stripped := []string{
		"Authorization",
		"X-Portwing-Token",
		"X-Dd-Agent-Secret",
		auth.HeaderKeyID,
		auth.HeaderTimestamp,
		auth.HeaderNonce,
		auth.HeaderSignature,
		auth.HeaderSignatureVersion,
		auth.HeaderAudience,
	}
	for _, name := range stripped {
		h.Set(name, "secret")
	}
	h.Set("Content-Type", "application/json")
	h.Set("X-Registry-Auth", "keep-me") // a legitimate Docker header

	stripPortwingAuthHeaders(h)

	for _, name := range stripped {
		if got := h.Get(name); got != "" {
			t.Errorf("auth header %q leaked to Docker: %q", name, got)
		}
	}
	if h.Get("Content-Type") != "application/json" {
		t.Error("Content-Type was wrongly stripped")
	}
	if h.Get("X-Registry-Auth") != "keep-me" {
		t.Error("X-Registry-Auth (a Docker header) was wrongly stripped")
	}
}

// TestListenerBindsIPv6BindAddress is a regression test for the address the
// standard-mode listener is built from: joining BIND_ADDRESS and PORT with a
// bare colon turned the documented "::1" into "::1:3000", which net.Listen
// rejects with "too many colons in address", so an IPv6 bind never came up.
func TestListenerBindsIPv6BindAddress(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bind   string
		remote bool
	}{
		{name: "ipv4 loopback", bind: "127.0.0.1"},
		{name: "ipv6 loopback", bind: "::1"},
		{name: "ipv6 wildcard", bind: "::", remote: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, stop := newStubDockerClient(t)
			defer stop()

			cfg := minimalConfig()
			cfg.BindAddress = tc.bind
			cfg.Port = "0"
			cfg.AllowUnauthenticatedRemote = tc.remote

			s, err := NewServer(cfg, client, &stubServerAdapter{})
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = s.Shutdown(ctx)
			})

			errCh := make(chan error, 1)
			go func() { errCh <- s.ListenAndServe() }()

			deadline := time.Now().Add(3 * time.Second)
			var addr net.Addr
			for time.Now().Before(deadline) {
				if addr = s.Addr(); addr != nil {
					break
				}
				select {
				case err := <-errCh:
					if (tc.bind == "::1" || tc.bind == "::") && errors.Is(err, syscall.EAFNOSUPPORT) {
						t.Skipf("IPv6 address family unavailable: %v", err)
					}
					t.Fatalf("ListenAndServe(%q) failed instead of binding: %v", cfg.BindAddress, err)
				default:
				}
				time.Sleep(2 * time.Millisecond)
			}
			if addr == nil {
				t.Fatalf("ListenAndServe(%q) never bound a listener", cfg.BindAddress)
			}

			tcpAddr, ok := addr.(*net.TCPAddr)
			if !ok {
				t.Fatalf("bound address %v is not a *net.TCPAddr", addr)
			}
			want := net.ParseIP(strings.Trim(tc.bind, "[]"))
			if !tcpAddr.IP.Equal(want) {
				t.Fatalf("bound IP = %v, want %v (from BIND_ADDRESS %q)", tcpAddr.IP, want, tc.bind)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := s.Shutdown(ctx); err != nil {
				t.Errorf("Shutdown: %v", err)
			}
			select {
			case err := <-errCh:
				if err != nil && !errors.Is(err, http.ErrServerClosed) {
					t.Errorf("ListenAndServe returned unexpectedly: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("ListenAndServe did not return after Shutdown")
			}
		})
	}
}
