// SPDX-License-Identifier: MIT

package edge

// Tests for the controller dial's proxy support. http.ProxyFromEnvironment
// caches the environment on first use and never proxies loopback, so the
// dial is exercised through the injectable hook, and the default hook's
// environment behaviour runs in a child process with a fresh environment.

import (
	"bufio"
	"context"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/protocol"
)

// connectProxy is an httptest CONNECT proxy that records each requested
// target and tunnels it to the real controller address.
type connectProxy struct {
	*httptest.Server
	mu       sync.Mutex
	connects []string
}

func (p *connectProxy) targets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.connects...)
}

func newConnectProxy(t *testing.T, upstream string) *connectProxy {
	t.Helper()
	p := &connectProxy{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		p.mu.Lock()
		p.connects = append(p.connects, r.Host)
		p.mu.Unlock()

		up, err := net.Dial("tcp", upstream)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			_ = up.Close()
			http.Error(w, "no hijack", http.StatusInternalServerError)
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
	t.Cleanup(p.Close)
	return p
}

func proxyTestController(t *testing.T) string {
	t.Helper()
	return newControllerServer(t, func(ctrl *websocket.Conn) {
		readAndAckHello(t, ctrl)
		sendWelcomeMsg(t, ctrl, protocol.WelcomeMessage{PollInterval: 7})
		_ = ctrl.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, _, _ = ctrl.ReadMessage()
	})
}

func proxyTestConfig(controllerURL string) *config.Config {
	return &config.Config{
		DrydockURL:        controllerURL,
		HeartbeatInterval: 30,
		WelcomeTimeout:    5,
		ReconnectDelay:    1,
		MaxReconnectDelay: 60,
		DDPollInterval:    300,
		SkipDFCollection:  true,
	}
}

// TestConnectGoesThroughProxy points the controller URL at a hostname that
// only the proxy can reach. The handshake completing proves the dial went
// through the proxy, and the recorded CONNECT proves it asked for that host.
func TestConnectGoesThroughProxy(t *testing.T) {
	t.Parallel()

	controller := proxyTestController(t)
	controllerAddr := strings.TrimPrefix(controller, "http://")
	proxy := newConnectProxy(t, controllerAddr)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}

	_, port, _ := net.SplitHostPort(controllerAddr)
	const host = "controller.proxy-test.invalid"
	c := newWireClient(t, proxyTestConfig("http://"+net.JoinHostPort(host, port)))
	c.proxy = func(*http.Request) (*url.URL, error) { return proxyURL, nil }

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	established, err := c.connect(ctx)
	if !established {
		t.Fatalf("established = false, want true (err=%v)", err)
	}
	if c.welcomePollInterval != 7 {
		t.Errorf("welcomePollInterval = %d, want 7", c.welcomePollInterval)
	}
	got := proxy.targets()
	want := net.JoinHostPort(host, port)
	if len(got) != 1 || got[0] != want {
		t.Errorf("proxy CONNECT targets = %v, want [%s]", got, want)
	}
}

// TestConnectBypassesProxyWhenHookReturnsNil covers the NO_PROXY outcome: the
// hook declines to proxy, so the dial goes straight to the controller and the
// proxy sees nothing.
func TestConnectBypassesProxyWhenHookReturnsNil(t *testing.T) {
	t.Parallel()

	controller := proxyTestController(t)
	proxy := newConnectProxy(t, strings.TrimPrefix(controller, "http://"))

	c := newWireClient(t, proxyTestConfig(controller))
	var asked sync.Map
	c.proxy = func(r *http.Request) (*url.URL, error) {
		asked.Store(r.URL.Host, true)
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	established, err := c.connect(ctx)
	if !established {
		t.Fatalf("established = false, want true (err=%v)", err)
	}
	if got := proxy.targets(); len(got) != 0 {
		t.Errorf("proxy saw %v, want no connections", got)
	}
	if _, ok := asked.Load(strings.TrimPrefix(controller, "http://")); !ok {
		t.Error("proxy hook was never consulted for the controller host")
	}
}

// TestProxyFuncDefaultsToEnvironment pins the default wiring: with no
// injected hook the dial uses http.ProxyFromEnvironment.
func TestProxyFuncDefaultsToEnvironment(t *testing.T) {
	t.Parallel()

	c := &Client{}
	got := reflect.ValueOf(c.proxySelector()).Pointer()
	want := reflect.ValueOf(http.ProxyFromEnvironment).Pointer()
	if got != want {
		t.Errorf("default proxyFunc is not http.ProxyFromEnvironment")
	}

	injected := func(*http.Request) (*url.URL, error) { return nil, nil }
	c.proxy = injected
	if reflect.ValueOf(c.proxySelector()).Pointer() != reflect.ValueOf(injected).Pointer() {
		t.Errorf("injected proxy hook not returned by proxyFunc")
	}
}

const proxyEnvHelper = "PORTWING_PROXY_ENV_HELPER"

// TestProxyFuncEnvironment runs the default hook in a child process whose
// environment is set before first use, so the sync.Once cache inside
// net/http cannot leak between cases or from the parent.
func TestProxyFuncEnvironment(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		scheme string
		env    []string
		want   string
	}{
		{"https proxy", "https", []string{"HTTPS_PROXY=http://proxy.example:3128"}, "http://proxy.example:3128"},
		{"http proxy for plain scheme", "http", []string{"HTTP_PROXY=http://plain.example:8080"}, "http://plain.example:8080"},
		{"proxy credentials in url", "https", []string{"HTTPS_PROXY=https://user:pw@proxy.example:3128"}, "https://user:pw@proxy.example:3128"},
		{"no_proxy exact host", "https", []string{"HTTPS_PROXY=http://proxy.example:3128", "NO_PROXY=controller.corp"}, "direct"},
		{"no_proxy domain suffix", "https", []string{"HTTPS_PROXY=http://proxy.example:3128", "NO_PROXY=.corp"}, "direct"},
		{"no_proxy other host", "https", []string{"HTTPS_PROXY=http://proxy.example:3128", "NO_PROXY=other.corp"}, "http://proxy.example:3128"},
		{"nothing set", "https", nil, "direct"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// #nosec G204 G702 -- re-executes this test binary with a fixed -test.run filter.
			cmd := exec.Command(os.Args[0], "-test.run=^TestProxyEnvHelperProcess$")
			cmd.Env = append(cleanProxyEnv(), tc.env...)
			cmd.Env = append(cmd.Env, proxyEnvHelper+"="+tc.scheme)
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("helper process: %v\n%s", err, out)
			}
			if got := proxyHelperResult(string(out)); got != tc.want {
				t.Errorf("proxy for %s://controller.corp = %q, want %q", tc.scheme, got, tc.want)
			}
		})
	}
}

func cleanProxyEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k := strings.ToUpper(strings.SplitN(kv, "=", 2)[0])
		if k == "HTTP_PROXY" || k == "HTTPS_PROXY" || k == "NO_PROXY" || k == "REQUEST_METHOD" {
			continue
		}
		env = append(env, kv)
	}
	return env
}

func proxyHelperResult(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, "PROXY="); ok {
			return v
		}
	}
	return "missing"
}

// TestProxyEnvHelperProcess is the child half of TestProxyFuncEnvironment. It
// is a no-op unless the parent set the marker variable.
func TestProxyEnvHelperProcess(t *testing.T) {
	scheme := os.Getenv(proxyEnvHelper)
	if scheme == "" {
		t.Skip("child process helper")
	}
	req, err := http.NewRequest(http.MethodGet, scheme+"://controller.corp/api/portwing/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	u, err := (&Client{}).proxyFunc()(req)
	if err != nil {
		t.Fatal(err)
	}
	result := "direct"
	if u != nil {
		result = u.String()
	}
	_, _ = os.Stdout.WriteString("PROXY=" + result + "\n")
}

// rawProxy is a listener that answers each CONNECT with a scripted reply and
// records the CONNECT request head it received.
type rawProxy struct {
	addr string
	mu   sync.Mutex
	head []string
}

func (p *rawProxy) heads() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.head...)
}

// newRawProxy listens on loopback. reply gets each accepted conn after the
// request head has been read; the helper closes the conn when reply returns.
func newRawProxy(t *testing.T, reply func(conn net.Conn, head string)) *rawProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &rawProxy{addr: ln.Addr().String()}
	var wg sync.WaitGroup
	t.Cleanup(func() { _ = ln.Close(); wg.Wait() })
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer conn.Close()
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				var head strings.Builder
				buf := make([]byte, 1)
				for !strings.HasSuffix(head.String(), "\r\n\r\n") {
					if _, err := conn.Read(buf); err != nil {
						return
					}
					head.WriteByte(buf[0])
				}
				p.mu.Lock()
				p.head = append(p.head, head.String())
				p.mu.Unlock()
				reply(conn, head.String())
			}()
		}
	}()
	return p
}

func connectViaRawProxy(t *testing.T, proxyAddr, controller string, timeout time.Duration) (bool, time.Duration, error) {
	t.Helper()
	proxyURL, err := url.Parse("http://" + proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	return connectViaProxyURL(t, proxyURL, controller, timeout)
}

func connectViaProxyURL(t *testing.T, proxyURL *url.URL, controller string, timeout time.Duration) (bool, time.Duration, error) {
	t.Helper()
	return connectViaProxyConfig(t, proxyURL, proxyTestConfig(controller), nil, timeout)
}

// connectViaProxyConfig is connectViaProxyURL with the config and the https
// proxy trust pool under the caller's control.
func connectViaProxyConfig(t *testing.T, proxyURL *url.URL, cfg *config.Config, proxyRoots *x509.CertPool, timeout time.Duration) (bool, time.Duration, error) {
	t.Helper()
	c := newWireClient(t, cfg)
	c.proxyRootCAs = proxyRoots
	c.proxy = func(*http.Request) (*url.URL, error) { return proxyURL, nil }
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	start := time.Now()
	established, err := c.connect(ctx)
	return established, time.Since(start), err
}

// TestConnectProxyRefusalWithoutReasonReturnsError: a status line with no
// reason phrase used to panic inside the websocket dialer and take the agent
// down. It has to come back as a retryable dial error.
func TestConnectProxyRefusalWithoutReasonReturnsError(t *testing.T) {
	t.Parallel()

	proxy := newRawProxy(t, func(conn net.Conn, _ string) {
		_, _ = io.WriteString(conn, "HTTP/1.1 403\r\n\r\n")
	})
	established, _, err := connectViaRawProxy(t, proxy.addr, proxyTestController(t), 3*time.Second)
	if established {
		t.Fatal("established = true through a refusing proxy")
	}
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("err = %v, want an error mentioning 403", err)
	}
	if errors.Is(err, errFatal) {
		t.Fatalf("proxy refusal must stay retryable, got fatal: %v", err)
	}
}

func TestConnectProxyAuthRequiredReturnsError(t *testing.T) {
	t.Parallel()

	proxy := newRawProxy(t, func(conn net.Conn, _ string) {
		_, _ = io.WriteString(conn, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"x\"\r\nContent-Length: 0\r\n\r\n")
	})
	established, _, err := connectViaRawProxy(t, proxy.addr, proxyTestController(t), 3*time.Second)
	if established {
		t.Fatal("established = true through a refusing proxy")
	}
	if err == nil || !strings.Contains(err.Error(), "status 407") {
		t.Fatalf("err = %v, want the numeric 407 status", err)
	}
	if errors.Is(err, errFatal) {
		t.Fatalf("proxy refusal must stay retryable, got fatal: %v", err)
	}
}

// A proxy that sends a definite refusal head and then withholds the declared
// body must not hold the exchange until the handshake deadline: the status is
// already known.
func TestProxyConnectExchangeReturnsOnRefusalHeadWithoutDrainingBody(t *testing.T) {
	t.Parallel()

	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	go func() {
		_, _ = bufio.NewReader(server).ReadString('\n')
		_, _ = io.WriteString(server, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 1000\r\n\r\n")
		// Never send the body; keep the connection open.
	}()

	errCh := make(chan error, 1)
	go func() {
		errCh <- proxyConnectExchange(client, &url.URL{Scheme: "http", Host: "proxy.test:3128"}, "controller.test:443")
	}()
	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), "status 407") {
			t.Fatalf("err = %v, want the numeric 407 status", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("proxyConnectExchange blocked draining the withheld refusal body")
	}
}

func TestConnectProxyCredentialsSentAsProxyAuthorizationWithOptIn(t *testing.T) {
	t.Parallel()

	controller := proxyTestController(t)
	upstream := strings.TrimPrefix(controller, "http://")
	proxy := newRawProxy(t, func(conn net.Conn, _ string) {
		up, err := net.Dial("tcp", upstream)
		if err != nil {
			return
		}
		defer up.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
		done := make(chan struct{}, 2)
		go func() { _, _ = io.Copy(up, conn); done <- struct{}{} }()
		go func() { _, _ = io.Copy(conn, up); done <- struct{}{} }()
		<-done
	})
	proxyURL := &url.URL{Scheme: "http", Host: proxy.addr, User: url.UserPassword("user", "pw")}
	cfg := proxyTestConfig(controller)
	cfg.AllowInsecureProxyAuth = true
	established, _, err := connectViaProxyConfig(t, proxyURL, cfg, nil, 3*time.Second)
	if !established {
		t.Fatalf("established = false, want true (err=%v)", err)
	}

	heads := proxy.heads()
	if len(heads) != 1 {
		t.Fatalf("proxy saw %d CONNECTs, want 1", len(heads))
	}
	want := "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("user:pw"))
	if !strings.Contains(heads[0], want) {
		t.Errorf("CONNECT head lacks %q:\n%s", want, heads[0])
	}
	if !strings.HasPrefix(heads[0], "CONNECT "+upstream+" HTTP/1.1\r\n") {
		t.Errorf("unexpected CONNECT request line:\n%s", heads[0])
	}
}

// TestConnectProxyResponseOverLimitFailsFast: a reply that never ends its
// header block must be cut off at the byte cap, not at the handshake timeout.
func TestConnectProxyResponseOverLimitFailsFast(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"oversized header line": "HTTP/1.1 200 OK\r\nX-Pad: " + strings.Repeat("a", 64<<10) + "\r\n\r\n",
		"oversized status line": "HTTP/1.1 200 " + strings.Repeat("a", 64<<10) + "\r\n\r\n",
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			proxy := newRawProxy(t, func(conn net.Conn, _ string) {
				_, _ = io.WriteString(conn, reply)
			})
			established, elapsed, err := connectViaRawProxy(t, proxy.addr, proxyTestController(t), 8*time.Second)
			if established {
				t.Fatal("established = true through an oversized proxy reply")
			}
			if err == nil || !strings.Contains(err.Error(), "exceeded") {
				t.Fatalf("err = %v, want a response-size error", err)
			}
			if elapsed > 3*time.Second {
				t.Fatalf("took %s, want well under the 10s handshake timeout", elapsed)
			}
		})
	}
}

// TestConnectProxyResponseUnderLimitEstablishes: a legitimate reply with a few
// KiB of headers still opens the tunnel.
func TestConnectProxyResponseUnderLimitEstablishes(t *testing.T) {
	t.Parallel()

	controller := proxyTestController(t)
	upstream := strings.TrimPrefix(controller, "http://")
	proxy := newRawProxy(t, func(conn net.Conn, _ string) {
		up, err := net.Dial("tcp", upstream)
		if err != nil {
			return
		}
		defer up.Close()
		var b strings.Builder
		b.WriteString("HTTP/1.1 200 Connection established\r\n")
		for i := 0; i < 8; i++ {
			fmt.Fprintf(&b, "X-Pad-%d: %s\r\n", i, strings.Repeat("a", 1000))
		}
		b.WriteString("\r\n")
		_, _ = io.WriteString(conn, b.String())
		done := make(chan struct{}, 2)
		go func() { _, _ = io.Copy(up, conn); done <- struct{}{} }()
		go func() { _, _ = io.Copy(conn, up); done <- struct{}{} }()
		<-done
	})
	established, _, err := connectViaRawProxy(t, proxy.addr, controller, 3*time.Second)
	if !established {
		t.Fatalf("established = false, want true (err=%v)", err)
	}
}

// TestConnectProxyDataBeforeClientHelloFailsClosed: bytes the proxy sends right
// behind its 200 would be swallowed by the response reader, so refuse them.
func TestConnectProxyDataBeforeClientHelloFailsClosed(t *testing.T) {
	t.Parallel()

	proxy := newRawProxy(t, func(conn net.Conn, _ string) {
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\nearly tunnel bytes")
	})
	established, _, err := connectViaRawProxy(t, proxy.addr, proxyTestController(t), 3*time.Second)
	if established {
		t.Fatal("established = true despite data before the ClientHello")
	}
	if err == nil || !strings.Contains(err.Error(), "unexpected data") {
		t.Fatalf("err = %v, want the unexpected-data error", err)
	}
}
