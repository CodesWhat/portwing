package edge

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/protocol"
)

// TestRunShutdownSendsNormalCloseFrame pins the documented shutdown contract:
// cancelling Run's context (what SIGTERM does) delivers a close frame with
// code 1000 and reason "shutdown" to the controller, not a bare TCP drop that
// the controller sees as 1006.
func TestRunShutdownSendsNormalCloseFrame(t *testing.T) {
	connected := make(chan struct{})
	connectedOnce := make(chan struct{}, 1)
	closeSeen := make(chan error, 1)

	srv := newControllerServer(t, func(ctrl *websocket.Conn) {
		readAndAckHello(t, ctrl)
		sendWelcomeMsg(t, ctrl, protocol.WelcomeMessage{})
		select {
		case connectedOnce <- struct{}{}:
			close(connected)
		default:
		}
		if err := ctrl.SetReadDeadline(time.Now().Add(runReturnBackstop)); err != nil {
			closeSeen <- err
			return
		}
		for {
			if _, _, err := ctrl.ReadMessage(); err != nil {
				select {
				case closeSeen <- err:
				default:
				}
				return
			}
		}
	})

	addr := freeAddr(t)
	cfg := &config.Config{
		DrydockURL:        srv,
		HeartbeatInterval: 30,
		WelcomeTimeout:    5,
		ReconnectDelay:    1,
		MaxReconnectDelay: 60,
		DDPollInterval:    300,
		BindAddress:       "127.0.0.1",
		Port:              portFrom(addr),
		SkipDFCollection:  true,
	}
	c := newWireClient(t, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	runDone := make(chan error, 1)
	go func() { runDone <- c.Run(ctx) }()

	select {
	case <-connected:
	case <-time.After(runReturnBackstop):
		t.Fatal("agent never completed the welcome handshake")
	}
	// Let the pumps come up so cancel lands on a steady-state connection.
	time.Sleep(200 * time.Millisecond)
	cancel()

	select {
	case err := <-closeSeen:
		var ce *websocket.CloseError
		if !errors.As(err, &ce) {
			t.Fatalf("controller read ended with %v, want a close frame", err)
		}
		if ce.Code != websocket.CloseNormalClosure || ce.Text != "shutdown" {
			t.Fatalf("controller saw close %d %q, want 1000 \"shutdown\"", ce.Code, ce.Text)
		}
	case <-time.After(runReturnBackstop):
		t.Fatal("controller never saw the connection end")
	}

	select {
	case err := <-runDone:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run returned %v, want context.Canceled", err)
		}
	case <-time.After(runReturnBackstop):
		t.Fatal("Run did not return after context cancel")
	}
}
