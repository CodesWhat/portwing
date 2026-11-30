// SPDX-License-Identifier: MIT

package edge

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// maxConnectResponseBytes bounds the proxy's CONNECT reply (status line plus
// headers). The reply arrives before controller TLS and before any websocket
// read limit applies, so without a cap a hostile proxy could stream header
// bytes until the handshake timeout.
const maxConnectResponseBytes = 16 << 10

// dialFunc is the signature of a context-aware network dial.
type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// dialHTTPConnect returns a dial function that reaches addr through an HTTP
// proxy with a CONNECT tunnel.
//
// gorilla/websocket's built-in CONNECT dialer indexes the reply's status text
// without checking it exists, so a proxy answering "HTTP/1.1 403" with no
// reason phrase panics the whole agent, and it reads the reply with no size
// limit. This one reports every refusal as an ordinary dial error, which
// the reconnect loop retries.
//
// An https:// proxy gets its own TLS session, verified against the proxy's
// hostname with proxyRoots (nil means the system roots), before CONNECT is
// written, so Proxy-Authorization never crosses the first hop in clear. That
// session is separate from the controller TLS settings (CA_CERT,
// TLS_SKIP_VERIFY), which apply only to the tunnel inside it.
func dialHTTPConnect(proxyURL *url.URL, forward dialFunc, proxyRoots *x509.CertPool) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		raw, err := forward(ctx, network, proxyHostPort(proxyURL))
		if err != nil {
			return nil, err
		}
		// gorilla applies its handshake deadline only after the dial returns,
		// so the proxy exchange needs the context's deadline of its own.
		if dl, ok := ctx.Deadline(); ok {
			if err := raw.SetDeadline(dl); err != nil {
				_ = raw.Close()
				return nil, err
			}
		}
		stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
		defer stop()

		conn := raw
		if proxyURL.Scheme == "https" {
			tlsConn := tls.Client(raw, &tls.Config{
				MinVersion: tls.VersionTLS12,
				ServerName: proxyURL.Hostname(),
				RootCAs:    proxyRoots,
			})
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				_ = raw.Close()
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, ctxErr
				}
				return nil, fmt.Errorf("TLS handshake with proxy %s failed: %w", proxyURL.Host, err)
			}
			conn = tlsConn
		}

		if err := proxyConnectExchange(conn, proxyURL, addr); err != nil {
			_ = conn.Close()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, err
		}
		if !stop() {
			// The context ended during the exchange and closed the conn.
			_ = conn.Close()
			return nil, ctx.Err()
		}
		if err := conn.SetDeadline(time.Time{}); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	}
}

// proxyHostPort is the proxy's dial address, defaulting to port 80 for http
// (like gorilla's own proxy dialer) and 443 for https.
func proxyHostPort(proxyURL *url.URL) string {
	if proxyURL.Port() != "" {
		return proxyURL.Host
	}
	port := "80"
	if proxyURL.Scheme == "https" {
		port = "443"
	}
	return net.JoinHostPort(proxyURL.Hostname(), port)
}

// proxyConnectExchange sends CONNECT addr and checks the proxy's reply.
func proxyConnectExchange(conn net.Conn, proxyURL *url.URL, addr string) error {
	header := http.Header{}
	if proxyURL.User != nil {
		// Credentials go out only when a password is present, as gorilla does.
		if pass, ok := proxyURL.User.Password(); ok {
			cred := proxyURL.User.Username() + ":" + pass
			header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(cred)))
		}
	}
	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: addr},
		Host:   addr,
		Header: header,
	}
	if err := req.Write(conn); err != nil {
		return fmt.Errorf("proxy CONNECT to %s: %w", addr, err)
	}

	lr := &io.LimitedReader{R: conn, N: maxConnectResponseBytes}
	br := bufio.NewReader(lr)
	resp, err := http.ReadResponse(br, req) //nolint:bodyclose // head-only handshake; the caller closes conn
	if err != nil {
		if lr.N == 0 {
			return fmt.Errorf("proxy CONNECT to %s: response exceeded %d bytes", addr, maxConnectResponseBytes)
		}
		// The parse error can quote the proxy's bytes, which may reflect the
		// Proxy-Authorization header. Report a fixed description instead.
		return fmt.Errorf("proxy CONNECT to %s: malformed or unreadable response", addr)
	}
	if resp.StatusCode != http.StatusOK {
		// Return on the response head. Closing resp.Body would drain the
		// proxy's declared body, which a proxy can withhold until the
		// handshake deadline, hiding the status we already have. The caller
		// closes the connection on any error here.
		// Numeric code only: the reason phrase is proxy-controlled text.
		return fmt.Errorf("proxy refused CONNECT to %s: status %d", addr, resp.StatusCode)
	}
	// A proxy must not speak before the client's TLS ClientHello. Anything
	// already buffered would be lost to the TLS layer, which reads conn itself.
	if br.Buffered() > 0 {
		return fmt.Errorf("proxy CONNECT to %s: unexpected data after the response head", addr)
	}
	return nil
}
