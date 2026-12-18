// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A request the pool refuses mid-read is answered at once. Closing its body
// before the reply would have net/http read the unsent remainder to keep the
// connection reusable, and a client that stopped sending would hold the 429,
// the pool charge and the pre-auth slot until the read deadline.
func TestPreAuthBodyRefusalRepliesWithoutWaitingOutTheReadDeadline(t *testing.T) {
	const deadline = 8 * time.Second
	shrinkAuthBodyReadDeadline(t, deadline)
	ed, priv := setupEd25519(t)
	rl := NewRateLimiter()
	defer rl.Stop()
	// 1 MiB pool, 256 KiB per source. The source already holds 100 KiB, so a
	// 200 KiB body is refused once about 150 KiB of it has arrived.
	rl.SetPreAuthBodyBudget(1 << 20)
	release, ok := rl.reservePreAuthBody("127.0.0.1", 100<<10)
	if !ok {
		t.Fatal("setup refused")
	}
	defer release()
	var got atomic.Int64
	srv := httptest.NewServer(boundPreAuthBody(rl.AuthMiddlewareWithEd25519(nil, ed, noAudit(t), nil, drainHandler(&got))))
	defer srv.Close()

	const declared = 200 << 10
	const sent = 180 << 10
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/", pr)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = declared
	signEd25519Request(t, req, nil, priv, time.Now().Unix(), freshNonce(t))

	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(srv.URL, "http://"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// The client writes headers and part of the body, then goes quiet.
	go func() { _ = req.Write(conn) }()
	go func() { _, _ = pw.Write(make([]byte, sent)) }()

	start := time.Now()
	if err := conn.SetReadDeadline(start.Add(deadline - time.Second)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		t.Fatalf("no reply before the read deadline would have expired: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status %d, want 429", resp.StatusCode)
	}
	if elapsed := time.Since(start); elapsed > deadline/2 {
		t.Fatalf("429 took %v with a %v read deadline: the refusal waited on the unread body", elapsed, deadline)
	}
	if !resp.Close {
		t.Fatal("the refusal left the connection open with a half-sent body on it")
	}
}
