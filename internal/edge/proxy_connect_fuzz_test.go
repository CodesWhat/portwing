// SPDX-License-Identifier: MIT

package edge

import (
	"bytes"
	"encoding/base64"
	"net"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// proxyConnectOKHead is the only reply head the exchange may accept: an HTTP
// status line carrying 200, with the head closed by a blank line.
var proxyConnectOKHead = regexp.MustCompile(`^HTTP/[0-9]+\.[0-9]+ +200(?: |\r?\n)`)

// proxyConnectBlankLine ends a response head, with either line ending.
var proxyConnectBlankLine = regexp.MustCompile(`\n\r?\n`)

// proxyConnectFixedError is every error text the exchange may return for a
// reply it refuses. The proxy's bytes can reflect Proxy-Authorization, so an
// error may carry a numeric status code and nothing the proxy chose.
var proxyConnectFixedError = regexp.MustCompile(`^(?:` +
	`proxy CONNECT to controller\.example:443: response exceeded 16384 bytes|` +
	`proxy CONNECT to controller\.example:443: malformed or unreadable response|` +
	`proxy CONNECT to controller\.example:443: unexpected data after the response head|` +
	`proxy refused CONNECT to controller\.example:443: status -?[0-9]+)$`)

// proxyConnectPlainHead is a reply that must be accepted: a complete 200 head
// of printable ASCII with nothing after it. It is narrower than what an HTTP
// parser takes, and the header names that change how a response is framed are
// left to it, so a match is never a reply the exchange may refuse.
var (
	proxyConnectPlainHead = regexp.MustCompile(`^HTTP/1\.[01] 200(?: [ -~]*)?\r?\n(?:[A-Za-z0-9-]+: [ -~]*\r?\n)*\r?\n$`)
	proxyConnectFraming   = regexp.MustCompile(`(?i)\n(?:content-length|transfer-encoding|trailer):`)
)

// fuzzConnectConn is a net.Conn that serves a canned proxy reply and records
// what the agent writes. Only Read and Write are used by the exchange.
type fuzzConnectConn struct {
	net.Conn
	in   *bytes.Reader
	read int
	out  bytes.Buffer
}

func (c *fuzzConnectConn) Read(p []byte) (int, error) {
	n, err := c.in.Read(p)
	c.read += n
	return n, err
}

func (c *fuzzConnectConn) Write(p []byte) (int, error) { return c.out.Write(p) }

// FuzzProxyConnectExchange feeds arbitrary bytes as the HTTP proxy's reply to
// the agent's CONNECT request. The reply comes from a network device the
// operator configured but does not control, and it can reflect the
// Proxy-Authorization header. The exchange may not panic and:
//
//   - reads no more than maxConnectResponseBytes from the proxy;
//   - accepts a reply only if it opens with an HTTP 200 status line, its head
//     is closed by a blank line, and nothing it read follows that line;
//   - accepts every reply of at most 16 KiB that is a plain, complete 200 head
//     with nothing after it;
//   - on any refusal returns one of the fixed error texts, so nothing the
//     proxy sent, and so nothing it reflected of the credentials, reaches the
//     error;
//   - writes a CONNECT for the target, with a Proxy-Authorization header only
//     when the proxy URL carries a password, holding exactly the base64 of
//     user:password.
//
// The file is self-contained on purpose: ClusterFuzzLite lifts only the
// _test.go file that holds the Fuzz function into a package build.
func FuzzProxyConnectExchange(f *testing.F) {
	f.Add([]byte("HTTP/1.1 200 Connection established\r\n\r\n"), "")
	f.Add([]byte("HTTP/1.0 200 OK\r\nProxy-Agent: squid\r\n\r\n"), "")
	f.Add([]byte("HTTP/1.1 200\r\n\r\n"), "hunter2")
	f.Add([]byte("HTTP/1.1 200 OK\n\n"), "hunter2")
	f.Add([]byte("HTTP/1.1 403\r\n\r\n"), "")
	f.Add([]byte("HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n"), "hunter2")
	f.Add([]byte("HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"x\"\r\n\r\n"), "hunter2")
	f.Add([]byte("HTTP/1.1 502 Bad Gateway: got Proxy-Authorization: Basic YWdlbnQ6aHVudGVyMg==\r\n\r\n"), "hunter2")
	f.Add([]byte("HTTP/1.1 200 OK\r\n\r\n\x16\x03\x01\x02\x00"), "")
	f.Add([]byte("HTTP/1.1 200 OK\r\n\r\n"+strings.Repeat("x", 64)), "")
	f.Add([]byte("HTTP/1.1 200 OK\r\nX-Pad: "+strings.Repeat("a", 20000)+"\r\n\r\n"), "")
	f.Add([]byte("HTTP/1.1 200 OK\r\n"), "")
	f.Add([]byte("HTTP/1.1 200 OK"), "")
	f.Add([]byte("HTTP/1.1 200"), "")
	f.Add([]byte("HTTP/1.1 2000 OK\r\n\r\n"), "")
	f.Add([]byte("HTTP/1.1  200 OK\r\n\r\n"), "")
	f.Add([]byte("HTTP/1.1 200\tOK\r\n\r\n"), "")
	f.Add([]byte("HTTP/1.1 -200 OK\r\n\r\n"), "")
	f.Add([]byte("HTTP/9.9 200 OK\r\n\r\n"), "")
	f.Add([]byte("HTTPS/1.1 200 OK\r\n\r\n"), "")
	f.Add([]byte("200 OK\r\n\r\n"), "")
	f.Add([]byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n"), "")
	f.Add([]byte("HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 200 OK\r\n\r\n"), "")
	f.Add([]byte("\x00\x00\x00"), "")
	f.Add([]byte(nil), "")
	f.Add([]byte("\r\n\r\n"), "")

	f.Fuzz(func(t *testing.T, reply []byte, password string) {
		const addr = "controller.example:443"
		proxyURL := &url.URL{Scheme: "http", Host: "proxy.example:3128"}
		if password != "" {
			proxyURL.User = url.UserPassword("agent", password)
		}
		conn := &fuzzConnectConn{in: bytes.NewReader(reply)}

		err := proxyConnectExchange(conn, proxyURL, addr)

		if conn.read > maxConnectResponseBytes {
			t.Fatalf("read %d bytes from the proxy, limit is %d", conn.read, maxConnectResponseBytes)
		}

		sent := conn.out.String()
		if !strings.HasPrefix(sent, "CONNECT "+addr+" HTTP/1.1\r\n") {
			t.Fatalf("request does not start with the CONNECT line: %q", sent)
		}
		wantAuth := ""
		if password != "" {
			wantAuth = "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("agent:"+password)) + "\r\n"
		}
		if got := strings.Contains(sent, "Proxy-Authorization:"); got != (password != "") {
			t.Fatalf("Proxy-Authorization present = %v with password %q: %q", got, password, sent)
		}
		if wantAuth != "" && !strings.Contains(sent, wantAuth) {
			t.Fatalf("request lacks %q: %q", wantAuth, sent)
		}

		if err != nil {
			if len(reply) <= 16<<10 && proxyConnectPlainHead.Match(reply) && !proxyConnectFraming.Match(reply) {
				t.Fatalf("refused a complete 200 reply: %v (reply %q)", err, reply)
			}
			if !proxyConnectFixedError.MatchString(err.Error()) {
				t.Fatalf("error is not one of the fixed texts: %q (reply %q)", err.Error(), reply)
			}
			return
		}
		if !proxyConnectOKHead.Match(reply) {
			t.Fatalf("accepted a reply without an HTTP 200 status line: %q", reply)
		}
		end := proxyConnectBlankLine.FindIndex(reply)
		if end == nil {
			t.Fatalf("accepted a reply whose head is never closed: %q", reply)
		}
		// Bytes read past the head would be lost to the TLS layer.
		if conn.read != end[1] {
			t.Fatalf("accepted a reply after reading %d bytes, head is %d: %q", conn.read, end[1], reply)
		}
	})
}
