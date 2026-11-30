// SPDX-License-Identifier: MIT

package edge

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// scriptedConn wraps a net.Conn so a test can fail or hook individual calls.
type scriptedConn struct {
	net.Conn
	setDeadline func(time.Time) error
	onRead      func()
}

func (c *scriptedConn) SetDeadline(t time.Time) error {
	if c.setDeadline != nil {
		return c.setDeadline(t)
	}
	return c.Conn.SetDeadline(t)
}

func (c *scriptedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.onRead != nil {
		c.onRead()
	}
	return n, err
}

// servePipe returns the dial side of an in-memory conn and runs serve on the
// other end, closing it when serve returns.
func servePipe(t *testing.T, serve func(net.Conn)) net.Conn {
	t.Helper()
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close()
		serve(server)
	}()
	t.Cleanup(func() { _ = client.Close(); <-done })
	return client
}

// readHead consumes one CONNECT request head.
func readHead(c net.Conn) {
	buf := make([]byte, 1)
	var head strings.Builder
	for !strings.HasSuffix(head.String(), "\r\n\r\n") {
		if _, err := c.Read(buf); err != nil {
			return
		}
		head.WriteByte(buf[0])
	}
}

func forwardTo(conn net.Conn) dialFunc {
	return func(context.Context, string, string) (net.Conn, error) { return conn, nil }
}

func TestDialHTTPConnectForwardFailure(t *testing.T) {
	t.Parallel()
	want := errors.New("no route to proxy")
	dial := dialHTTPConnect(&url.URL{Scheme: "http", Host: "proxy.test:3128"}, func(context.Context, string, string) (net.Conn, error) {
		return nil, want
	}, nil)
	if _, err := dial(context.Background(), "tcp", "controller.test:443"); !errors.Is(err, want) {
		t.Fatalf("err = %v, want the forward dial error", err)
	}
}

func TestDialHTTPConnectDeadlineFailureClosesConn(t *testing.T) {
	t.Parallel()
	want := errors.New("deadline refused")
	client := servePipe(t, func(net.Conn) {})
	conn := &scriptedConn{Conn: client, setDeadline: func(time.Time) error { return want }}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dial := dialHTTPConnect(&url.URL{Scheme: "http", Host: "proxy.test:3128"}, forwardTo(conn), nil)
	if _, err := dial(ctx, "tcp", "controller.test:443"); !errors.Is(err, want) {
		t.Fatalf("err = %v, want the SetDeadline error", err)
	}
	if _, err := client.Write([]byte("x")); err == nil {
		t.Fatal("the proxy conn must be closed after a deadline failure")
	}
}

func TestDialHTTPConnectCancelDuringProxyTLSHandshake(t *testing.T) {
	t.Parallel()
	// The proxy accepts the connection and never answers the ClientHello.
	client := servePipe(t, func(c net.Conn) { _, _ = io.Copy(io.Discard, c) })
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	dial := dialHTTPConnect(&url.URL{Scheme: "https", Host: "proxy.test:3128"}, forwardTo(client), nil)
	if _, err := dial(ctx, "tcp", "controller.test:443"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestDialHTTPConnectCancelDuringExchange(t *testing.T) {
	t.Parallel()
	// The proxy reads the CONNECT and then goes silent.
	client := servePipe(t, func(c net.Conn) { readHead(c); _, _ = io.Copy(io.Discard, c) })
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	dial := dialHTTPConnect(&url.URL{Scheme: "http", Host: "proxy.test:3128"}, forwardTo(client), nil)
	if _, err := dial(ctx, "tcp", "controller.test:443"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestDialHTTPConnectCancelAfterReplyClosesTunnel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := servePipe(t, func(c net.Conn) {
		readHead(c)
		_, _ = c.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		_, _ = io.Copy(io.Discard, c)
	})
	// The context ends as the reply is read, before the dial can disarm its
	// close hook, so the dial must not hand back a conn the hook has closed.
	conn := &scriptedConn{Conn: client, onRead: cancel}
	dial := dialHTTPConnect(&url.URL{Scheme: "http", Host: "proxy.test:3128"}, forwardTo(conn), nil)
	got, err := dial(ctx, "tcp", "controller.test:443")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got != nil {
		t.Fatal("no conn may be returned once the context ended")
	}
}

func TestDialHTTPConnectClearDeadlineFailure(t *testing.T) {
	t.Parallel()
	want := errors.New("cannot clear deadline")
	client := servePipe(t, func(c net.Conn) {
		readHead(c)
		_, _ = c.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		_, _ = io.Copy(io.Discard, c)
	})
	conn := &scriptedConn{Conn: client, setDeadline: func(t time.Time) error {
		if t.IsZero() {
			return want
		}
		return nil
	}}
	dial := dialHTTPConnect(&url.URL{Scheme: "http", Host: "proxy.test:3128"}, forwardTo(conn), nil)
	if _, err := dial(context.Background(), "tcp", "controller.test:443"); !errors.Is(err, want) {
		t.Fatalf("err = %v, want the deadline-clear error", err)
	}
}

func TestProxyHostPortDefaults(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"http://proxy.test":      "proxy.test:80",
		"https://proxy.test":     "proxy.test:443",
		"http://proxy.test:3128": "proxy.test:3128",
		"https://[2001:db8::1]":  "[2001:db8::1]:443",
	} {
		u, err := url.Parse(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := proxyHostPort(u); got != want {
			t.Errorf("proxyHostPort(%s) = %q, want %q", in, got, want)
		}
	}
}

func TestProxyConnectExchangeWriteFailure(t *testing.T) {
	t.Parallel()
	client, server := net.Pipe()
	_ = server.Close()
	err := proxyConnectExchange(client, &url.URL{Scheme: "http", Host: "proxy.test:3128"}, "controller.test:443")
	if err == nil || !strings.Contains(err.Error(), "proxy CONNECT to controller.test:443") {
		t.Fatalf("err = %v, want a CONNECT write failure", err)
	}
}

func TestControllerProxyMalformedURLLeftForDialer(t *testing.T) {
	t.Parallel()
	c := &Client{}
	u, err := c.controllerProxy("ws://bad host/ws")
	if u != nil || err != nil {
		t.Fatalf("controllerProxy = %v, %v; want nil, nil so the dialer reports it", u, err)
	}
}

func TestConnectViaSocks5ProxyFailureIsRetryable(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens, so the dial is refused
	proxyURL, err := url.Parse("socks5://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	established, _, err := connectViaProxyURL(t, proxyURL, proxyTestController(t), 5*time.Second)
	if established || err == nil {
		t.Fatalf("established = %v, err = %v; want an unestablished dial error", established, err)
	}
}

func TestDeadlineResponseWriterFlush(t *testing.T) {
	t.Parallel()
	h := renewWriteDeadline(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "part")
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, "-rest")
	}), func() time.Duration { return time.Minute })
	ts := httptest.NewServer(h)
	defer ts.Close()
	resp, err := http.Get(ts.URL) //nolint:noctx // loopback test server
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "part-rest" {
		t.Fatalf("body = %q", body)
	}
}
