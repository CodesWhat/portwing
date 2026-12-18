// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/config"
)

// readCounter reports whether anything read the request body.
type readCounter struct {
	r     *strings.Reader
	reads atomic.Int64
}

func (b *readCounter) Read(p []byte) (int, error) {
	b.reads.Add(1)
	return b.r.Read(p)
}

func TestAllowedCIDRsGuard(t *testing.T) {
	t.Parallel()

	const (
		forbidden = http.StatusForbidden
		ok        = http.StatusOK
	)
	cases := []struct {
		name    string
		cidrs   []string
		proxies []string
		peer    string
		xff     []string
		realIP  string
		path    string
		want    int
	}{
		{name: "outside v4", cidrs: []string{"10.0.0.0/8"}, peer: "192.0.2.10:4000", want: forbidden},
		{name: "outside v6", cidrs: []string{"10.0.0.0/8", "2001:db8::/32"}, peer: "[2001:4860::1]:4000", want: forbidden},
		{name: "inside v4", cidrs: []string{"10.0.0.0/8"}, peer: "10.1.2.3:4000", want: ok},
		{name: "inside v6", cidrs: []string{"2001:db8::/32"}, peer: "[2001:db8::7]:4000", want: ok},
		{name: "bare v4 entry", cidrs: []string{"192.0.2.10"}, peer: "192.0.2.10:4000", want: ok},
		{name: "bare v4 entry neighbour", cidrs: []string{"192.0.2.10"}, peer: "192.0.2.11:4000", want: forbidden},
		{name: "bare v6 entry", cidrs: []string{"2001:db8::7"}, peer: "[2001:db8::7]:4000", want: ok},
		{name: "loopback v4 outside list", cidrs: []string{"10.0.0.0/8"}, peer: "127.0.0.1:4000", path: "/health", want: ok},
		{name: "loopback v6 outside list", cidrs: []string{"10.0.0.0/8"}, peer: "[::1]:4000", path: "/health", want: ok},
		{name: "loopback 127.5 outside list", cidrs: []string{"10.0.0.0/8"}, peer: "127.5.5.5:4000", path: "/health", want: ok},
		{name: "health from outside", cidrs: []string{"10.0.0.0/8"}, peer: "192.0.2.10:4000", path: "/health", want: forbidden},
		{name: "mapped peer in v4 list", cidrs: []string{"10.0.0.0/8"}, peer: "[::ffff:10.0.0.5]:4000", want: ok},
		{name: "mapped entry matches plain peer", cidrs: []string{"::ffff:10.0.0.5"}, peer: "10.0.0.5:4000", want: ok},
		{name: "mapped prefix matches plain peer", cidrs: []string{"::ffff:10.0.0.0/104"}, peer: "10.9.9.9:4000", want: ok},
		{name: "mapped entry rejects other peer", cidrs: []string{"::ffff:10.0.0.5"}, peer: "10.0.0.6:4000", want: forbidden},
		{
			name: "spoofed XFF from untrusted peer ignored (allowed claim)", cidrs: []string{"10.0.0.0/8"},
			proxies: []string{"172.16.0.0/12"}, peer: "192.0.2.10:4000", xff: []string{"10.0.0.5"}, want: forbidden,
		},
		{
			name: "XFF from untrusted peer ignored (denied claim)", cidrs: []string{"192.0.2.0/24"},
			proxies: []string{"172.16.0.0/12"}, peer: "192.0.2.10:4000", xff: []string{"203.0.113.9"}, want: ok,
		},
		{
			name: "trusted proxy XFF allowed client", cidrs: []string{"10.0.0.0/8"},
			proxies: []string{"172.16.0.0/12"}, peer: "172.16.0.2:4000", xff: []string{"10.0.0.5"}, want: ok,
		},
		{
			name: "trusted proxy XFF outside client", cidrs: []string{"10.0.0.0/8"},
			proxies: []string{"172.16.0.0/12"}, peer: "172.16.0.2:4000", xff: []string{"203.0.113.9"}, want: forbidden,
		},
		{
			name: "trusted proxy address outside the list is not judged", cidrs: []string{"10.0.0.0/8"},
			proxies: []string{"172.16.0.0/12"}, peer: "172.16.0.2:4000", xff: []string{"10.0.0.5"}, want: ok,
		},
		{
			name: "forwarded loopback is not exempt", cidrs: []string{"10.0.0.0/8"},
			proxies: []string{"172.16.0.0/12"}, peer: "172.16.0.2:4000", xff: []string{"127.0.0.1"}, want: forbidden,
		},
		{
			name: "forwarded mapped loopback is not exempt", cidrs: []string{"10.0.0.0/8"},
			proxies: []string{"172.16.0.0/12"}, peer: "172.16.0.2:4000", xff: []string{"::ffff:127.0.0.1"}, want: forbidden,
		},
		{
			name: "forwarded v6 loopback is not exempt", cidrs: []string{"10.0.0.0/8"},
			proxies: []string{"172.16.0.0/12"}, peer: "172.16.0.2:4000", xff: []string{"::1"}, want: forbidden,
		},
		{
			name: "loopback trusted proxy forwarding an outside client", cidrs: []string{"10.0.0.0/8"},
			proxies: []string{"127.0.0.1/32"}, peer: "127.0.0.1:4000", xff: []string{"203.0.113.9"}, want: forbidden,
		},
		{
			name: "loopback trusted proxy forwarding a listed client", cidrs: []string{"10.0.0.0/8"},
			proxies: []string{"127.0.0.1/32"}, peer: "127.0.0.1:4000", xff: []string{"10.0.0.5"}, want: ok,
		},
		{
			name: "loopback trusted proxy without a forwarded client is direct loopback", cidrs: []string{"10.0.0.0/8"},
			proxies: []string{"127.0.0.1/32"}, peer: "127.0.0.1:4000", want: ok,
		},
		{
			name: "X-Real-IP from an untrusted peer is ignored", cidrs: []string{"10.0.0.0/8"},
			proxies: []string{"172.16.0.0/12"}, peer: "192.0.2.10:4000", realIP: "10.0.0.5", want: forbidden,
		},
		{
			name: "X-Real-IP from a trusted peer with no XFF is the client", cidrs: []string{"10.0.0.0/8"},
			proxies: []string{"172.16.0.0/12"}, peer: "172.16.0.2:4000", realIP: "10.0.0.5", want: ok,
		},
		{
			name: "X-Real-IP outside the list from a trusted peer", cidrs: []string{"10.0.0.0/8"},
			proxies: []string{"172.16.0.0/12"}, peer: "172.16.0.2:4000", realIP: "203.0.113.9", want: forbidden,
		},
		{
			name: "X-Real-IP loopback from a trusted peer is not exempt", cidrs: []string{"10.0.0.0/8"},
			proxies: []string{"172.16.0.0/12"}, peer: "172.16.0.2:4000", realIP: "127.0.0.1", want: forbidden,
		},
		{name: "zone-scoped peer in list", cidrs: []string{"fe80::/10"}, peer: "[fe80::1%eth0]:1", want: ok},
		{name: "zone-scoped peer outside list", cidrs: []string{"10.0.0.0/8"}, peer: "[fe80::1%eth0]:1", want: forbidden},
		{name: "unparseable peer", cidrs: []string{"10.0.0.0/8"}, peer: "garbage", want: forbidden},
		{name: "peer with no port", cidrs: []string{"10.0.0.0/8"}, peer: "192.0.2.10", want: forbidden},
		{
			name: "trusted proxy without XFF is judged as the peer", cidrs: []string{"10.0.0.0/8"},
			proxies: []string{"172.16.0.0/12"}, peer: "172.16.0.2:4000", want: forbidden,
		},
		{name: "empty list", cidrs: nil, peer: "192.0.2.10:4000", want: ok},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newOriginFixture(t, func(c *config.Config) {
				c.AllowedCIDRs = tc.cidrs
				c.TrustedProxies = tc.proxies
			})
			path := tc.path
			if path == "" {
				path = "/v1.47/containers/json"
			}
			body := &readCounter{r: strings.NewReader(`{"x":1}`)}
			req := httptest.NewRequest(http.MethodPost, path, body)
			req.RemoteAddr = tc.peer
			req.Host = "127.0.0.1:3000"
			for _, v := range tc.xff {
				req.Header.Add("X-Forwarded-For", v)
			}
			if tc.realIP != "" {
				req.Header.Set("X-Real-IP", tc.realIP)
			}
			rec := httptest.NewRecorder()
			f.handler.ServeHTTP(rec, req)

			if tc.want == http.StatusForbidden {
				if rec.Code != http.StatusForbidden {
					t.Fatalf("status %d, want 403", rec.Code)
				}
				if got := body.reads.Load(); got != 0 {
					t.Errorf("body read %d times before the 403", got)
				}
				if got := f.daemon.Load(); got != 0 {
					t.Errorf("daemon reached %d times, want 0", got)
				}
				return
			}
			if rec.Code == http.StatusForbidden {
				t.Fatalf("status 403, want the request admitted: %q", rec.Body.String())
			}
		})
	}
}

// TestAllowedCIDRsRejectionOverARealSocket sends the refusal through a real
// connection: a forwarded outside client behind a loopback proxy with a body
// that is declared but never sent. The server must answer 403 and close the
// connection without waiting on the body.
func TestAllowedCIDRsRejectionOverARealSocket(t *testing.T) {
	t.Parallel()

	f := newOriginFixture(t, func(c *config.Config) {
		c.AllowedCIDRs = []string{"10.0.0.0/8"}
		c.TrustedProxies = []string{"127.0.0.1/32"}
	})
	srv := httptest.NewServer(f.handler)
	t.Cleanup(srv.Close)

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, err = fmt.Fprintf(conn, "POST /v1.47/containers/create HTTP/1.1\r\nHost: 127.0.0.1:3000\r\n"+
		"X-Forwarded-For: 203.0.113.9\r\nContent-Length: 1048576\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status %d, want 403", resp.StatusCode)
	}
	if !resp.Close {
		t.Error("response did not announce Connection: close")
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	// The server closes without ever having been sent the body, so the next
	// read ends in EOF rather than the deadline.
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Errorf("connection read after the 403 = %v, want EOF", err)
	}
	if got := f.daemon.Load(); got != 0 {
		t.Errorf("daemon reached %d times, want 0", got)
	}
}

func TestAllowedCIDRsRejectionIsAuditedAndCounted(t *testing.T) {
	t.Parallel()

	f := newOriginFixture(t, func(c *config.Config) { c.AllowedCIDRs = []string{"10.0.0.0/8"} })
	for i := 0; i < 3; i++ {
		rec := f.do(http.MethodGet, "/api/v1/containers", "", nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status %d, want 403", rec.Code)
		}
	}
	var prom strings.Builder
	f.s.metrics.WritePrometheus(&prom, func(s string) string { return s })
	if !strings.Contains(prom.String(), `portwing_auth_failures_total{reason="source_not_allowed"} 3`) {
		t.Errorf("source denial not counted:\n%s", prom.String())
	}
	if len(f.s.auditor.Records(0)) == 0 {
		t.Error("no audit record for the refused source")
	}
}

func TestNewServerRejectsInvalidAllowedCIDRs(t *testing.T) {
	t.Parallel()

	client, stop := newStubDockerClient(t)
	defer stop()
	cfg := minimalConfig()
	cfg.AllowedCIDRs = []string{"10.0.0.0/33"}
	_, err := NewServer(cfg, client, &stubServerAdapter{})
	if err == nil || !strings.Contains(err.Error(), "ALLOWED_CIDRS") {
		t.Fatalf("NewServer error = %v, want ALLOWED_CIDRS error", err)
	}
}
