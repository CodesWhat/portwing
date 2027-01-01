// SPDX-License-Identifier: MIT

package edge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/metrics"
	"github.com/codeswhat/portwing/internal/protocol"
)

type gatedHostCollector struct {
	stallAt int32
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (c *gatedHostCollector) Collect() (*metrics.HostMetrics, error) {
	call := c.calls.Add(1)
	if call == c.stallAt {
		close(c.entered)
		<-c.release
	}
	return &metrics.HostMetrics{CPUCores: int(call)}, nil
}

func TestConnectWithBlockedMetricsCollection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		stallAt int32
	}{
		{name: "startup", stallAt: 1},
		{name: "heartbeat", stallAt: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			collector := &gatedHostCollector{stallAt: tc.stallAt, entered: make(chan struct{}), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(collector.release) })
			defer release()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			sessions := make(chan *websocket.Conn, 1)
			url := newControllerServer(t, func(ctrl *websocket.Conn) {
				readAndAckHello(t, ctrl)
				sendWelcomeMsg(t, ctrl, protocol.WelcomeMessage{})
				sessions <- ctrl
				<-ctx.Done()
			})
			cfg := syncTestConfig(url)
			cfg.HeartbeatInterval = 1
			c := newWireClient(t, cfg)

			c.collector = collector
			//nolint:bodyclose // The response is consumed and closed by handleRequest.
			c.dockerClient = &fakeDocker{doResp: mkResp(http.StatusOK, "application/json", `{"ok":true}`)}

			connect := func() (*websocket.Conn, context.CancelFunc, <-chan struct{}) {
				t.Helper()
				connCtx, stop := context.WithCancel(ctx)
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, _ = c.connect(connCtx)
				}()
				select {
				case ctrl := <-sessions:
					return ctrl, stop, done
				case <-time.After(5 * time.Second):
					stop()
					t.Fatal("controller handshake did not finish")
					return nil, nil, nil
				}
			}
			waitStopped := func(done <-chan struct{}) {
				t.Helper()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("cancellation waited for the host metrics collector")
				}
			}

			ctrl, stop, done := connect()
			defer stop()
			select {
			case <-collector.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("collector did not reach the stalled sample")
			}
			ping := protocol.Envelope{Type: protocol.TypePing, Data: json.RawMessage(`{"timestamp":7}`)}
			if err := ctrl.WriteJSON(ping); err != nil {
				t.Fatal(err)
			}
			if _, err := readUntilType(ctrl, protocol.TypePong); err != nil {
				t.Fatalf("controller ping while collecting metrics: %v", err)
			}
			req := protocol.Envelope{
				Type: protocol.TypeRequest,
				Data: json.RawMessage(`{"requestId":"r1","method":"GET","path":"/_ping"}`),
			}
			if err := ctrl.WriteJSON(req); err != nil {
				t.Fatal(err)
			}
			env, err := readUntilType(ctrl, protocol.TypeResponse)
			if err != nil {
				t.Fatalf("request while collecting metrics: %v", err)
			}
			var resp protocol.ResponseMessage
			if err := json.Unmarshal(env.Data, &resp); err != nil || resp.RequestID != "r1" || resp.StatusCode != http.StatusOK {
				t.Fatalf("response = %+v, decode err = %v", resp, err)
			}
			if _, err := readUntilType(ctrl, protocol.TypePing); err != nil {
				t.Fatalf("keepalive while collecting metrics: %v", err)
			}
			stop()
			waitStopped(done)

			ctrl, stop, done = connect()
			defer stop()
			if _, err := readUntilType(ctrl, protocol.TypePing); err != nil {
				t.Fatalf("reconnected keepalive while collecting metrics: %v", err)
			}
			if got := collector.calls.Load(); got != tc.stallAt {
				t.Fatalf("started %d collections with sample %d still blocked", got, tc.stallAt)
			}

			release()
			env, err = readUntilType(ctrl, protocol.TypeMetrics)
			if err != nil {
				t.Fatal(fmt.Errorf("fresh metrics after recovery: %w", err))
			}
			var snapshot protocol.MetricsMessage
			if err := json.Unmarshal(env.Data, &snapshot); err != nil || snapshot.CPUCores != int(tc.stallAt)+1 {
				t.Fatalf("fresh metrics = %s, want sample %d (decode err = %v)", env.Data, tc.stallAt+1, err)
			}
			stop()
			waitStopped(done)
		})
	}
}
