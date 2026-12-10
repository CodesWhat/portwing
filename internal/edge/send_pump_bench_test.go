// SPDX-License-Identifier: MIT

package edge

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/protocol"
)

// benchPumpClient runs a Client's sendPump against a controller end that reads
// and counts every frame. wait blocks until the controller has read n of them.
func benchPumpClient(b *testing.B) (c *Client, target outboundTarget, wait func(n int64)) {
	b.Helper()
	upgrader := websocket.Upgrader{}
	srvCh := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			srvCh <- conn
		}
	}))
	b.Cleanup(srv.Close)
	dialer := newControllerDialer(nil)
	agent, resp, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		b.Fatal(err)
	}
	ctrl := <-srvCh
	b.Cleanup(func() { _ = agent.Close(); _ = ctrl.Close() })

	var read atomic.Int64
	go func() {
		for {
			if _, _, err := ctrl.ReadMessage(); err != nil {
				return
			}
			read.Add(1)
		}
	}()

	c = &Client{cfg: &config.Config{}, streamSem: make(chan struct{}, maxStreams), conn: agent}
	ch := make(chan protocol.Envelope, sendQueueSize)
	state := &outboundQueueState{}
	c.connMu.Lock()
	c.sendCh, c.sendState = ch, state
	c.connMu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	go c.sendPump(ctx, context.Background(), agent, ch)
	b.Cleanup(cancel)

	wait = func(n int64) {
		deadline := time.Now().Add(30 * time.Second)
		for read.Load() < n {
			if time.Now().After(deadline) {
				b.Fatalf("controller read %d of %d frames", read.Load(), n)
			}
			time.Sleep(50 * time.Microsecond)
		}
	}
	return c, outboundTarget{conn: agent, ch: ch, state: state}, wait
}

// BenchmarkSendPumpStream measures one proxied stream chunk end to end on the
// agent: base64, JSON encode of the stream message, the bulk enqueue, and the
// pump's write of the envelope. The controller drains on its own goroutine.
func BenchmarkSendPumpStream(b *testing.B) {
	for _, size := range []int{512, 32 << 10} {
		b.Run(sizeName(size), func(b *testing.B) {
			c, target, wait := benchPumpClient(b)
			chunk := make([]byte, size)
			_, _ = rand.Read(chunk)
			ctx := context.Background()
			b.SetBytes(int64(size))
			b.ReportAllocs()
			var sent int64
			for b.Loop() {
				encoded := base64.StdEncoding.EncodeToString(chunk)
				if err := c.sendBulkTypedMessageTo(ctx, target, protocol.TypeStream, protocol.StreamMessage{
					RequestID: "req-1",
					Data:      encoded,
				}); err != nil {
					b.Fatal(err)
				}
				sent++
			}
			wait(sent)
		})
	}
}

// BenchmarkSendPumpControl measures a small control frame (a container event
// envelope) through the non-blocking path.
func BenchmarkSendPumpControl(b *testing.B) {
	c, target, wait := benchPumpClient(b)
	msg := protocol.DDContainerEventMessage{
		ContainerID: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Name:        "web",
		Action:      "die",
		Time:        1765320000000,
		TimeNano:    "1765320000000000000",
		DedupeKey:   "0123456789abcdef:1765320000000000000:die",
	}
	b.ReportAllocs()
	var sent int64
	for b.Loop() {
		if err := c.sendLossyTypedMessageTo(target, protocol.TypeDDContainerEvent, msg); err != nil {
			// Queue above the bulk mark; let the pump catch up.
			wait(sent)
			continue
		}
		sent++
	}
	wait(sent)
}

func sizeName(n int) string {
	if n >= 1<<10 {
		return strconv.Itoa(n>>10) + "KiB"
	}
	return strconv.Itoa(n) + "B"
}
