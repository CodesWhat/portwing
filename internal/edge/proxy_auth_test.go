// SPDX-License-Identifier: MIT

package edge

// Tests for proxy credential handling on the controller dial: credentials
// stay off a plaintext first hop unless ALLOW_INSECURE_PROXY_AUTH is set, an
// https:// proxy carries them under verified TLS, and proxy-controlled reply
// text never reaches errors.

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/protocol"
)

const authTestSecret = "s3cr3tPW"

func TestProxyFuncRefusesPlaintextCredentials(t *testing.T) {
	t.Parallel()
	req, err := http.NewRequest(http.MethodGet, "https://controller.example/api/portwing/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		proxy   string
		allow   bool
		wantErr bool
	}{
		{"http://user:pass@proxy.example:3128", false, true},
		{"http://user:pass@proxy.example:3128", true, false},
		{"http://user:@proxy.example:3128", false, true},
		{"socks5://user:pass@proxy.example:1080", false, true},
		{"socks5://user:pass@proxy.example:1080", true, false},
		{"socks5://user@proxy.example:1080", false, true},
		{"http://proxy.example:3128", false, false},
		{"socks5://proxy.example:1080", false, false},
		{"https://user:pass@proxy.example:3128", false, false},
		// gorilla and this dialer send no credentials without a password.
		{"http://user@proxy.example:3128", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.proxy, func(t *testing.T) {
			t.Parallel()
			want, err := url.Parse(tc.proxy)
			if err != nil {
				t.Fatal(err)
			}
			c := &Client{
				cfg:   &config.Config{AllowInsecureProxyAuth: tc.allow},
				proxy: func(*http.Request) (*url.URL, error) { return want, nil },
			}
			_, err = c.proxyFunc()(req)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("unexpected error %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("want a refusal, got none")
			}
			if !strings.Contains(err.Error(), "ALLOW_INSECURE_PROXY_AUTH") {
				t.Fatalf("error %q does not name the opt-in", err)
			}
			if strings.Contains(err.Error(), "pass") && strings.Contains(err.Error(), "user:") {
				t.Fatalf("error %q leaks the credential", err)
			}
		})
	}
}

// TestConnectRefusesPlaintextProxyCredentialsBeforeDialing: without the
// opt-in nothing may reach the proxy, not even the TCP connection.
func TestConnectRefusesPlaintextProxyCredentialsBeforeDialing(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	accepted := 0
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			accepted++
			mu.Unlock()
			_ = conn.Close()
		}
	}()

	proxyURL := &url.URL{Scheme: "http", Host: ln.Addr().String(), User: url.UserPassword("user", authTestSecret)}
	established, _, err := connectViaProxyURL(t, proxyURL, proxyTestController(t), 3*time.Second)
	if established {
		t.Fatal("established = true without the opt-in")
	}
	if err == nil || !strings.Contains(err.Error(), "ALLOW_INSECURE_PROXY_AUTH") {
		t.Fatalf("err = %v, want the refusal naming ALLOW_INSECURE_PROXY_AUTH", err)
	}
	if strings.Contains(err.Error(), authTestSecret) {
		t.Fatalf("err leaks the credential: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if accepted != 0 {
		t.Fatalf("proxy accepted %d connections, want 0", accepted)
	}
}

// tlsConnectProxy is an https:// CONNECT proxy that records the request heads
// it sees and tunnels to upstream.
type tlsConnectProxy struct {
	*httptest.Server
	mu    sync.Mutex
	auths []string
	hosts []string
}

func (p *tlsConnectProxy) seen() (auths, hosts []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.auths...), append([]string(nil), p.hosts...)
}

func newTLSConnectProxy(t *testing.T, leaf tls.Certificate, upstream string) *tlsConnectProxy {
	t.Helper()
	p := &tlsConnectProxy{}
	p.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.auths = append(p.auths, r.Header.Get("Proxy-Authorization"))
		p.hosts = append(p.hosts, r.Host)
		p.mu.Unlock()
		up, err := net.Dial("tcp", upstream)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			_ = up.Close()
			return
		}
		client, _, err := hj.Hijack()
		if err != nil {
			_ = up.Close()
			return
		}
		_, _ = client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		go func() { _, _ = io.Copy(up, client); _ = up.Close() }()
		go func() { _, _ = io.Copy(client, up); _ = client.Close() }()
	}))
	p.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	// httptest serves h2 only when asked; keep CONNECT on HTTP/1.1.
	p.StartTLS()
	t.Cleanup(p.Close)
	return p
}

func poolFor(t *testing.T, caPEM []byte) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("bad CA PEM")
	}
	return pool
}

// TestConnectAuthenticatedHTTPSProxyReachesController: credentials ride an
// https:// proxy with no opt-in, and only the proxy ever sees them.
func TestConnectAuthenticatedHTTPSProxyReachesController(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var controllerAuth []string
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	ctrlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		controllerAuth = append(controllerAuth, r.Header.Get("Proxy-Authorization"), r.Header.Get("Authorization"))
		mu.Unlock()
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		readAndAckHello(t, conn)
		sendWelcomeMsg(t, conn, protocol.WelcomeMessage{PollInterval: 7})
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, _, _ = conn.ReadMessage()
	}))
	t.Cleanup(ctrlSrv.Close)

	caPEM, caCert, caKey := generateTestCA(t)
	proxy := newTLSConnectProxy(t, generateTestLeafCert(t, caCert, caKey), strings.TrimPrefix(ctrlSrv.URL, "http://"))

	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL.User = url.UserPassword("user", authTestSecret)

	established, _, err := connectViaProxyConfig(t, proxyURL, proxyTestConfig(ctrlSrv.URL), poolFor(t, caPEM), 3*time.Second)
	if !established {
		t.Fatalf("established = false, want true (err=%v)", err)
	}

	auths, hosts := proxy.seen()
	if len(auths) != 1 {
		t.Fatalf("proxy saw %d CONNECTs, want 1", len(auths))
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:"+authTestSecret))
	if auths[0] != want {
		t.Errorf("proxy Proxy-Authorization = %q, want %q", auths[0], want)
	}
	if hosts[0] != strings.TrimPrefix(ctrlSrv.URL, "http://") {
		t.Errorf("CONNECT target = %q, want the controller address", hosts[0])
	}
	mu.Lock()
	defer mu.Unlock()
	for _, v := range controllerAuth {
		if v != "" {
			t.Errorf("controller saw an auth header %q, want none", v)
		}
	}
}

// TestConnectHTTPSProxyRejectsBadCertificateBeforeConnect: the proxy's
// certificate is verified against system or proxy roots, never the controller
// TLS settings, and CONNECT (with its credentials) is not written on failure.
func TestConnectHTTPSProxyRejectsBadCertificateBeforeConnect(t *testing.T) {
	t.Parallel()

	caPEM, caCert, caKey := generateTestCA(t)
	otherPEM, _, _ := generateTestCA(t)
	leaf := generateTestLeafCert(t, caCert, caKey)

	cases := []struct {
		name  string
		host  func(addr string) string
		roots *x509.CertPool
	}{
		{"untrusted issuer", func(a string) string { return a }, poolFor(t, otherPEM)},
		{"system roots", func(a string) string { return a }, nil},
		{"wrong host", func(a string) string {
			_, port, _ := net.SplitHostPort(a)
			return "localhost:" + port
		}, poolFor(t, caPEM)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			controller := proxyTestController(t)
			proxy := newTLSConnectProxy(t, leaf, strings.TrimPrefix(controller, "http://"))
			proxyURL := &url.URL{
				Scheme: "https",
				Host:   tc.host(strings.TrimPrefix(proxy.URL, "https://")),
				User:   url.UserPassword("user", authTestSecret),
			}
			cfg := proxyTestConfig(controller)
			// Controller TLS_SKIP_VERIFY must not weaken the proxy hop.
			cfg.TLSSkipVerify = true
			established, _, err := connectViaProxyConfig(t, proxyURL, cfg, tc.roots, 3*time.Second)
			if established {
				t.Fatal("established = true through an unverifiable proxy")
			}
			if err == nil || !strings.Contains(err.Error(), "TLS handshake with proxy") {
				t.Fatalf("err = %v, want a proxy TLS handshake failure", err)
			}
			if auths, _ := proxy.seen(); len(auths) != 0 {
				t.Fatalf("proxy saw %d CONNECTs, want 0", len(auths))
			}
		})
	}
}

// TestConnectProxyReplyTextNeverReachesErrors: a proxy that echoes the
// Proxy-Authorization header (or its decoded form) in its reply must not get
// that text into the dial error, and so not into the reconnect log.
func TestConnectProxyReplyTextNeverReachesErrors(t *testing.T) {
	t.Parallel()

	encoded := base64.StdEncoding.EncodeToString([]byte("user:" + authTestSecret))
	cases := map[string]func(conn net.Conn, head string){
		"reason phrase": func(conn net.Conn, head string) {
			_, _ = io.WriteString(conn, "HTTP/1.1 407 "+encoded+" user:"+authTestSecret+"\r\nContent-Length: 0\r\n\r\n")
		},
		"malformed status": func(conn net.Conn, head string) {
			_, _ = io.WriteString(conn, "HTTP/1.1 "+authTestSecret+" "+encoded+"\r\n\r\n")
		},
		"garbage": func(conn net.Conn, head string) {
			_, _ = io.WriteString(conn, strings.ReplaceAll(head, "CONNECT", "REFLECT"))
		},
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			proxy := newRawProxy(t, reply)
			proxyURL := &url.URL{Scheme: "http", Host: proxy.addr, User: url.UserPassword("user", authTestSecret)}
			cfg := proxyTestConfig(proxyTestController(t))
			cfg.AllowInsecureProxyAuth = true
			established, _, err := connectViaProxyConfig(t, proxyURL, cfg, nil, 3*time.Second)
			if established {
				t.Fatal("established = true through a bad proxy reply")
			}
			if err == nil {
				t.Fatal("want an error")
			}
			for _, leak := range []string{authTestSecret, encoded} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("err %q contains proxy-controlled text %q", err, leak)
				}
			}
		})
	}
}
