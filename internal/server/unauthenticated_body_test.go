// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"
)

func TestUnauthenticatedRoutesRejectUnreadBodies(t *testing.T) {
	s, handler := newRouteTestServer(t, routeTestServerOpts{token: "health-secret", enroll: true, insecureEnrollment: true})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	for _, path := range []string{"/health", "/ready", "/_portwing/health"} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			for _, framing := range []string{"Content-Length: 1\r\n", "Transfer-Encoding: chunked\r\n"} {
				t.Run(method+path+strings.TrimSpace(framing), func(t *testing.T) {
					assertUnreadBodyRejected(t, ts.URL, method, path, framing, "", http.StatusBadRequest)
				})
			}
		}
	}
	t.Run("enrollment wrong method", func(t *testing.T) {
		assertUnreadBodyRejected(t, ts.URL, http.MethodGet, "/api/portwing/enroll", "Content-Length: 1\r\n", "", http.StatusMethodNotAllowed)
	})
	t.Run("enrollment malformed body", func(t *testing.T) {
		assertUnreadBodyRejected(t, ts.URL, http.MethodPost, "/api/portwing/enroll", "Content-Length: 2\r\n", "!", http.StatusBadRequest)
	})
	t.Run("enrollment admission", func(t *testing.T) {
		for i := 0; i < 10; i++ {
			s.rateLimiter.recordAuthFailure("127.0.0.1")
		}
		assertUnreadBodyRejected(t, ts.URL, http.MethodPost, "/api/portwing/enroll", "Content-Length: 1\r\n", "", http.StatusTooManyRequests)
	})
}

// TestEnrollmentWrongCredentialReachesLockoutOnRegisteredRoute drives the real
// Enroller on the registered route with a wrong bootstrap credential until the
// per-source lockout trips, then checks the 429 arrives before any body is
// read and the enrollment credential is untouched.
func TestEnrollmentWrongCredentialReachesLockoutOnRegisteredRoute(t *testing.T) {
	s, handler := newRouteTestServer(t, routeTestServerOpts{enroll: true, insecureEnrollment: true})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	body, err := json.Marshal(map[string]string{
		"enrollment_token": "wrong",
		"public_key":       base64.StdEncoding.EncodeToString(pub),
	})
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < s.rateLimiter.maxFails; i++ {
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/portwing/enroll", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "localhost"
		resp, err := newTestHTTPClient(t).Do(req)
		if err != nil {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status = %d, want 401", i+1, resp.StatusCode)
		}
	}

	assertUnreadBodyRejected(t, ts.URL, http.MethodPost, "/api/portwing/enroll", "Content-Length: 1\r\n", "", http.StatusTooManyRequests)
	if !s.enroller.Armed() {
		t.Fatal("wrong credentials consumed the enrollment credential")
	}
}

func TestEnrollmentTransportRejectsUnreadBodyAfterAdmission(t *testing.T) {
	s, handler := newRouteTestServer(t, routeTestServerOpts{enroll: true})
	ts := httptest.NewServer(handler)
	defer ts.Close()
	assertUnreadBodyRejected(t, ts.URL, http.MethodPost, "/api/portwing/enroll", "Content-Length: 1\r\n", "", http.StatusForbidden)
	if !s.enroller.Armed() {
		t.Fatal("transport refusal consumed enrollment credential")
	}
	for i := 0; i < 10; i++ {
		s.rateLimiter.recordAuthFailure("127.0.0.1")
	}
	assertUnreadBodyRejected(t, ts.URL, http.MethodPost, "/api/portwing/enroll", "Content-Length: 1\r\n", "", http.StatusTooManyRequests)
}

func TestAuthenticationRejectsUnreadBodies(t *testing.T) {
	for _, tc := range []struct {
		name       string
		opts       routeTestServerOpts
		credential string
	}{
		{name: "missing bearer", opts: routeTestServerOpts{token: "expected-secret"}},
		{name: "invalid bearer", opts: routeTestServerOpts{token: "expected-secret"}, credential: "Authorization: Bearer wrong\r\n"},
		{name: "missing signature", opts: routeTestServerOpts{enroll: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, handler := newRouteTestServer(t, tc.opts)
			ts := httptest.NewServer(handler)
			defer ts.Close()
			for _, framing := range []string{"Content-Length: 1\r\n", "Transfer-Encoding: chunked\r\n"} {
				t.Run(strings.TrimSpace(framing), func(t *testing.T) {
					assertUnreadBodyRejected(t, ts.URL, http.MethodPost, "/v1.47/containers/create", framing+tc.credential, "", http.StatusUnauthorized)
				})
			}
		})
	}
}

func assertUnreadBodyRejected(t *testing.T, baseURL, method, path, framing, prefix string, status int) {
	t.Helper()
	assertUnreadBodyRejectedOnHost(t, baseURL, "localhost", method, path, framing, prefix, status)
}

func assertUnreadBodyRejectedOnHost(t *testing.T, baseURL, host, method, path, framing, prefix string, status int) {
	t.Helper()
	c, err := net.DialTimeout("tcp", strings.TrimPrefix(baseURL, "http://"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(c, "%s %s HTTP/1.1\r\nHost: %s\r\n%s\r\n%s", method, path, host, framing, prefix); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(c)
	resp, err := http.ReadResponse(reader, &http.Request{Method: method})
	if err != nil {
		t.Fatalf("rejection blocked on unread body: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != status || !resp.Close {
		t.Fatalf("status/close = %d/%v, want %d/true", resp.StatusCode, resp.Close, status)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		t.Fatalf("connection not released: %v", err)
	}
}

func TestHTTP2AuthenticationRejectionsPreserveConnection(t *testing.T) {
	for _, tc := range []struct {
		name       string
		opts       routeTestServerOpts
		credential string
	}{
		{name: "missing bearer", opts: routeTestServerOpts{token: "expected-secret"}},
		{name: "invalid bearer", opts: routeTestServerOpts{token: "expected-secret"}, credential: "Bearer wrong"},
		{name: "missing signature", opts: routeTestServerOpts{enroll: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, handler := newRouteTestServer(t, tc.opts)
			ts := httptest.NewUnstartedServer(handler)
			ts.EnableHTTP2 = true
			ts.StartTLS()
			defer ts.Close()
			client := ts.Client()
			client.Timeout = 2 * time.Second
			reader, writer := io.Pipe()
			defer func() { _ = writer.Close() }()
			var firstConnection net.Conn
			for i, path := range []string{"/v1.47/containers/create", "/health"} {
				method := http.MethodGet
				var body io.Reader
				if i == 0 {
					method, body = http.MethodPost, reader
				}
				req, err := http.NewRequest(method, ts.URL+path, body)
				if err != nil {
					t.Fatal(err)
				}
				if i == 0 {
					req.Header.Set("Authorization", tc.credential)
					req.ContentLength = 1
				}
				var connection net.Conn
				req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
					GotConn: func(info httptrace.GotConnInfo) { connection = info.Conn },
				}))
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				if connection == nil {
					t.Fatal("HTTP2 request did not report its connection")
				}
				defer resp.Body.Close()
				if _, err := io.Copy(io.Discard, resp.Body); err != nil {
					t.Fatal(err)
				}
				if err := resp.Body.Close(); err != nil {
					t.Fatal(err)
				}
				want := http.StatusOK
				if i == 0 {
					want = http.StatusUnauthorized
				}
				if resp.StatusCode != want || resp.ProtoMajor != 2 {
					t.Fatalf("status/protocol = %d/%s, want %d/HTTP2", resp.StatusCode, resp.Proto, want)
				}
				if i == 0 {
					firstConnection = connection
				} else if connection != firstConnection {
					t.Fatal("HTTP2 auth rejection closed the shared connection")
				}
			}
		})
	}
}
