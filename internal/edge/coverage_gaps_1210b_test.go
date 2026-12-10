// SPDX-License-Identifier: MIT

package edge

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/protocol"
)

// closeOnMessageHandler is a slog handler that runs onMatch the first time a
// record carries msg, so a test can break the connection at an exact point in
// connect's straight-line code.
type closeOnMessageHandler struct {
	slog.Handler
	msg     string
	onMatch func()
}

func (h *closeOnMessageHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *closeOnMessageHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == h.msg {
		h.onMatch()
	}
	return h.Handler.Handle(ctx, r)
}

// TestConnectFailsWhenSteadyStateReadDeadlineCannotBeSet closes the socket in
// the window between the welcome parse and the switch to the steady-state read
// deadline. The welcome payload is deliberately unparseable, which makes connect
// log "could not parse welcome payload" just before that switch; the handler
// below drops the connection at that log line, so SetReadDeadline hits a closed
// conn and connect must report it instead of carrying on with a dead socket.
// Not parallel: it swaps the process-wide default logger.
func TestConnectFailsWhenSteadyStateReadDeadlineCannotBeSet(t *testing.T) {
	srvURL := newControllerServer(t, func(ctrl *websocket.Conn) {
		readAndAckHello(t, ctrl)
		env := protocol.Envelope{Type: protocol.TypeWelcome, Data: json.RawMessage(`"not-a-welcome-object"`)}
		_ = ctrl.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if err := ctrl.WriteJSON(env); err != nil {
			t.Errorf("send welcome: %v", err)
			return
		}
		_ = ctrl.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, _, _ = ctrl.ReadMessage()
	})

	c := newWireClient(t, &config.Config{
		DrydockURL:        srvURL,
		HeartbeatInterval: 30,
		WelcomeTimeout:    5,
		DDPollInterval:    300,
		SkipDFCollection:  true,
	})

	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	slog.SetDefault(slog.New(&closeOnMessageHandler{
		Handler: slog.NewTextHandler(discardWriter{}, nil),
		msg:     "could not parse welcome payload",
		onMatch: func() {
			c.connMu.Lock()
			conn := c.conn
			c.connMu.Unlock()
			_ = conn.Close()
		},
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	established, err := c.connect(ctx)
	if established {
		t.Fatal("connect: established = true, want false when the read deadline cannot be set")
	}
	if err == nil || !strings.Contains(err.Error(), "setting read deadline") {
		t.Fatalf("connect error = %v, want setting read deadline", err)
	}
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }
