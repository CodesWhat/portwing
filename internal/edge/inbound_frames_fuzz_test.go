// SPDX-License-Identifier: MIT

package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/protocol"
)

// inboundFuzzAdapter answers every adapter-owned frame with "not handled", so
// the readPump default branch and the dd:cancel fall-through run without an
// adapter behind them.
type inboundFuzzAdapter struct {
	adapter.EdgeAdapter
}

func (inboundFuzzAdapter) HandleMessage(context.Context, adapter.MessageSender, string, json.RawMessage) bool {
	return false
}

// FuzzEdgeInboundFrames drives readPump, the entry point for every frame the
// controller sends, over a real WebSocket. The input is a run of
// newline-separated frames, so one input exercises envelope decode, the typed
// payload decode for each message type and the request-body reassembly state
// across frames. The agent must survive any sequence: readPump has to return
// once the controller drops the connection, and the reassembly accounting has
// to stay inside its limits however the chunks, ids and sizes line up.
//
// Frames that would reach Docker (exec_start) are not sent, and the request
// slots are held full so a reassembled or inline request is refused as busy
// instead of dispatched. Everything else is the production code path.
func FuzzEdgeInboundFrames(f *testing.F) {
	for _, seed := range []string{
		`{"type":"ping","data":{"timestamp":1700000000}}`,
		`{"type":"request","data":{"requestId":"r1","method":"POST","path":"/build","bodyStream":true,"headers":{"Content-Length":"11"}}}` + "\n" +
			`{"type":"stream","data":{"requestId":"r1","data":"aGVsbG8gd29ybGQ="}}` + "\n" +
			`{"type":"stream_end","data":{"requestId":"r1"}}`,
		`{"type":"request","data":{"requestId":"r2","method":"POST","path":"/build","bodyStream":true}}` + "\n" +
			`{"type":"stream","data":{"requestId":"r2","data":"!!not base64!!"}}` + "\n" +
			`{"type":"stream","data":{"requestId":"r2","data":"aGk="}}`,
		`{"type":"request","data":{"requestId":"r3","method":"POST","path":"/build","bodyStream":true}}` + "\n" +
			`{"type":"request","data":{"requestId":"r3","method":"POST","path":"/build","bodyStream":true}}` + "\n" +
			`{"type":"dd:cancel","data":{"requestId":"r3","reason":"timeout"}}` + "\n" +
			`{"type":"stream_end","data":{"requestId":"r3"}}`,
		`{"type":"request","data":{"requestId":"","method":"POST","path":"/build","bodyStream":true}}`,
		`{"type":"request","data":{"requestId":"r4","method":"GET","path":"containers/json"}}`,
		`{"type":"error","data":{"requestId":"r5","code":"request-cancelled","message":"gone"}}`,
		`{"type":"exec_input","data":{"execId":"e1","data":"aGVsbG8="}}` + "\n" +
			`{"type":"exec_resize","data":{"execId":"e1","cols":80,"rows":24}}` + "\n" +
			`{"type":"exec_end","data":{"execId":"e1","reason":"done"}}`,
		`{"type":"dd:watch_request","data":{"watcherType":"docker"}}`,
		`{"type":"welcome","data":{"pollInterval":"30"}}`,
		`{"type":"stream","data":"not an object"}` + "\n" + `{"type":"ping","data":null}` + "\n" + `{}` + "\n" + `not json`,
		"",
	} {
		f.Add([]byte(seed))
	}

	upgrader := websocket.Upgrader{}
	accepted := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		accepted <- conn
	}))
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	f.Fuzz(func(t *testing.T, data []byte) {
		// Small limits put the per-request and aggregate overflow paths
		// within reach of a fuzz-sized input. The limits are package vars.
		origPer, origAgg := maxRequestBodyStream, maxStreamedRequestBodyBytes
		maxRequestBodyStream, maxStreamedRequestBodyBytes = 6000, 10000
		prevLog := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer func() {
			maxRequestBodyStream, maxStreamedRequestBodyBytes = origPer, origAgg
			slog.SetDefault(prevLog)
		}()

		agentConn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err != nil {
			t.Fatalf("dial controller: %v", err)
		}
		defer func() { _ = agentConn.Close() }()
		var ctrlConn *websocket.Conn
		select {
		case ctrlConn = <-accepted:
		case <-time.After(10 * time.Second):
			t.Fatal("controller never upgraded the connection")
		}
		defer func() { _ = ctrlConn.Close() }()

		auditor, closeAudit, err := audit.New("", 0)
		if err != nil {
			t.Fatalf("audit.New: %v", err)
		}
		defer closeAudit()

		c := &Client{
			cfg:       &config.Config{},
			auditor:   auditor,
			adapter:   inboundFuzzAdapter{},
			streamSem: make(chan struct{}, maxStreams),
			conn:      agentConn,
		}
		// Every request slot taken: a request is answered "busy" and never
		// reaches the Docker client, which this harness does not have.
		for len(c.streamSem) < cap(c.streamSem) {
			c.streamSem <- struct{}{}
		}
		defer c.failAllPendingBodies()

		sendCh := make(chan protocol.Envelope, sendQueueSize)
		c.connMu.Lock()
		c.sendCh = sendCh
		c.sendState = &outboundQueueState{}
		c.connMu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var pumps sync.WaitGroup
		pumps.Add(1)
		go func() {
			defer pumps.Done()
			c.sendPump(ctx, context.Background(), agentConn, sendCh)
		}()
		defer pumps.Wait()
		defer cancel()

		// Nothing reads what the agent answers, so drain it.
		go func() {
			for {
				if _, _, err := ctrlConn.ReadMessage(); err != nil {
					return
				}
			}
		}()

		pumpDone := make(chan error, 1)
		go func() { pumpDone <- c.readPump(ctx) }()

		frames := bytes.Split(data, []byte("\n"))
		if len(frames) > 64 {
			frames = frames[:64]
		}
		for _, frame := range frames {
			var env protocol.Envelope
			if json.Unmarshal(frame, &env) == nil && env.Type == protocol.TypeExecStart {
				continue
			}
			if err := ctrlConn.WriteMessage(websocket.TextMessage, frame); err != nil {
				break
			}
		}
		_ = ctrlConn.Close()

		select {
		case err := <-pumpDone:
			if err == nil {
				t.Fatal("readPump returned nil after the controller dropped the connection")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("readPump did not return after the controller dropped the connection")
		}

		c.pendingBodiesMu.Lock()
		defer c.pendingBodiesMu.Unlock()
		if charged := c.streamedBodyBytesLocked(); charged > maxStreamedRequestBodyBytes {
			t.Fatalf("streamed bodies are charged %d bytes, over the %d byte aggregate limit", charged, maxStreamedRequestBodyBytes)
		}
		if len(c.pendingBodies) > maxPendingRequestBodies {
			t.Fatalf("%d pending bodies, over the %d limit", len(c.pendingBodies), maxPendingRequestBodies)
		}
		for id, pb := range c.pendingBodies {
			// len <= cap always holds for a slice, so only the backing array's
			// capacity can show a per-request allocation past the limit.
			if int64(len(pb.buf)) > maxRequestBodyStream || int64(cap(pb.buf)) > maxRequestBodyStream {
				t.Fatalf("pending body %q holds %d bytes (cap %d), over the %d byte per-request limit", id, len(pb.buf), cap(pb.buf), maxRequestBodyStream)
			}
		}
	})
}
