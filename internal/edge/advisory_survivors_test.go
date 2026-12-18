// SPDX-License-Identifier: MIT

package edge

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/auth"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/protocol"
)

// The lossy path needs both the flag and a pinned target. Kills the
// INVERT_LOGICAL mutant at client.go:226:13 (`s.lossy && s.target != nil` as
// `||`) from both sides: a pinned target without the flag must take the
// evicting send, and the flag without a target must follow the client's current
// queue instead of dereferencing a nil target.
func TestEdgeMessageSenderLossyNeedsFlagAndTarget(t *testing.T) {
	t.Parallel()

	t.Run("pinned target without the flag is not dropped at the bulk mark", func(t *testing.T) {
		t.Parallel()

		sender, target := lossyTestSender(t, 256)
		sender.lossy = false
		for i := 0; i < bulkFrameLimit(target.ch); i++ {
			if r := target.state.enqueue(target.ch, protocol.Envelope{Type: "bulk"}); r != outboundEnqueued {
				t.Fatalf("seed bulk frame %d: %v", i, r)
			}
		}
		before := len(target.ch)
		if err := sender.SendTypedMessage(protocol.TypePong, protocol.PongMessage{Timestamp: 1}); err != nil {
			t.Fatalf("send: %v", err)
		}
		if got := len(target.ch); got != before+1 {
			t.Fatalf("queue depth = %d, want %d (a non-lossy send uses the control headroom)", got, before+1)
		}
	})

	t.Run("flag without a target follows the current queue", func(t *testing.T) {
		t.Parallel()

		c, ctrl := newTestClient(t)
		sender := &edgeMessageSender{client: c, lossy: true}
		if err := sender.SendTypedMessage(protocol.TypePing, protocol.PingMessage{Timestamp: 7}); err != nil {
			t.Fatalf("send: %v", err)
		}
		expectType(t, ctrl, protocol.TypePing)
	})
}

// A lossy send needs a queue and its accounting state; with either missing it
// drops quietly rather than touching the missing half. Kills the INVERT_LOGICAL
// mutant at client.go:2399:22 (`target.ch == nil || target.state == nil` as
// `&&`), which goes on to lock a nil state when only the state is missing.
func TestSendLossyTypedMessageToDropsWhenEitherHalfIsMissing(t *testing.T) {
	t.Parallel()

	c, _ := newHandshakeTestClient(t)
	data := map[string]int{"n": 1}

	t.Run("queue without state", func(t *testing.T) {
		t.Parallel()

		ch := make(chan protocol.Envelope, 4)
		if err := c.sendLossyTypedMessageTo(outboundTarget{ch: ch}, protocol.TypeDDContainerEvent, data); !errors.Is(err, adapter.ErrMessageDropped) {
			t.Fatalf("send: %v", err)
		}
		if len(ch) != 0 {
			t.Fatalf("queue holds %d frames, want 0", len(ch))
		}
	})
	t.Run("state without queue", func(t *testing.T) {
		t.Parallel()

		state := &outboundQueueState{}
		if err := c.sendLossyTypedMessageTo(outboundTarget{state: state}, protocol.TypeDDContainerEvent, data); !errors.Is(err, adapter.ErrMessageDropped) {
			t.Fatalf("send: %v", err)
		}
		if state.bytes != 0 {
			t.Fatalf("state reserved %d bytes for a message with no queue", state.bytes)
		}
	})
}

// enqueueBelowBulkMark adds each frame's size to the reserved total. Kills the
// INVERT_ASSIGNMENTS (`-=`) and REMOVE_SELF_ASSIGNMENTS (`=`) mutants at
// client.go:2462:10.
func TestOutboundQueueEnqueueBelowBulkMarkAccumulatesReservedBytes(t *testing.T) {
	t.Parallel()

	ch := make(chan protocol.Envelope, 4)
	state := &outboundQueueState{}
	first := protocol.Envelope{Type: "ab", Data: json.RawMessage(`1234`)} // 6 bytes
	second := protocol.Envelope{Type: "c", Data: json.RawMessage(`12`)}   // 3 bytes
	if got := state.enqueueBelowBulkMark(ch, first); got != outboundEnqueued {
		t.Fatalf("first enqueue = %d", got)
	}
	if state.bytes != 6 {
		t.Fatalf("bytes after one frame = %d, want 6", state.bytes)
	}
	if got := state.enqueueBelowBulkMark(ch, second); got != outboundEnqueued {
		t.Fatalf("second enqueue = %d", got)
	}
	if state.bytes != 9 {
		t.Fatalf("bytes after two frames = %d, want 9", state.bytes)
	}
}

// An established connection whose welcome time reads as the zero time has no
// stability window to measure, so the backoff must keep growing. Kills the
// INVERT_LOGICAL mutant at client.go:534:18 (`established &&
// !c.welcomedAt.IsZero()` as `||`), which measures from the zero time and so
// always finds the connection stable.
// Not parallel: runWelcomeThenDropReconnectsClock swaps package-level vars.
func TestBackoffNotResetWhenWelcomeTimeIsUnset(t *testing.T) {
	delays := runWelcomeThenDropReconnectsClock(t, 4, 0, func() time.Time { return time.Time{} })

	nominal := time.Second
	for i, d := range delays {
		if d < time.Duration(float64(nominal)*0.75) || d > time.Duration(float64(nominal)*1.25) {
			t.Fatalf("delay[%d] = %v, want about %v (no welcome time, no stable connection)", i, d, nominal)
		}
		nominal = min(nominal*2, 4*time.Second)
	}
}

// managedTrialClient builds a client with managed key rotation, optionally with
// a replacement key activated and awaiting proof.
func managedTrialClient(t *testing.T, trial bool) (*Client, string) {
	t.Helper()

	pem, _, err := auth.GenerateKeyPair("bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "bootstrap.pem")
	if err := os.WriteFile(file, pem, 0o400); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		PrivateKeyFile:    file,
		KeyRotationDir:    filepath.Join(t.TempDir(), "managed"),
		HeartbeatInterval: 30,
		WelcomeTimeout:    3,
		DDPollInterval:    300,
		SkipDFCollection:  true,
	}
	c := newWireClient(t, cfg)
	if err := c.initKeyRotation(); err != nil {
		t.Fatal(err)
	}
	pendingID := ""
	if trial {
		pending, err := c.keyRotation.Prepare()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.keyRotation.Activate(pending.PendingKeyID); err != nil {
			t.Fatal(err)
		}
		pendingID = pending.PendingKeyID
	}
	return c, pendingID
}

// Only a terminal rejection may roll a trial key back. A transient one leaves
// the trial pending so the next attempt proves the same key again. Kills the
// INVERT_LOGICAL mutant at client.go:817:13 (`parsed && isTerminalHelloRejection`
// as `||`), which rolls back on any parsed rejection.
func TestHandshakeTransientRejectionKeepsTheTrialKey(t *testing.T) {
	t.Parallel()

	c, pendingID := managedTrialClient(t, true)
	c.cfg.DrydockURL = newControllerServer(t, func(ctrl *websocket.Conn) {
		readAndAckHello(t, ctrl)
		if err := ctrl.WriteJSON(protocol.Envelope{Type: protocol.TypeError, Data: json.RawMessage(`{"code":"rate-limited","message":"slow down"}`)}); err != nil {
			t.Error(err)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	established, err := c.connect(ctx)
	status := c.keyRotation.Status()
	if established || err == nil || errors.Is(err, errFatal) {
		t.Fatalf("connect = (%v, %v), want a retryable rejection", established, err)
	}
	if !status.ActivationPending || status.PendingKeyID != pendingID {
		t.Fatalf("a transient rejection touched the trial key: %+v", status)
	}
}

// Confirming a trial key is audited, and a welcome with no trial in flight is
// not. Kills the INVERT_LOGICAL mutant at client.go:917:21 (`changed &&
// c.auditor != nil` as `||`), which audits a confirmation that never happened.
func TestHandshakeAuditsKeyConfirmationOnlyWhenOneHappened(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		trial bool
		want  int
	}{
		{name: "no trial in flight", trial: false, want: 0},
		{name: "trial confirmed by the welcome", trial: true, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c, _ := managedTrialClient(t, tc.trial)
			logger, closeAudit, err := audit.New("", 8)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(closeAudit)
			c.auditor = logger
			c.cfg.DrydockURL = newControllerServer(t, func(ctrl *websocket.Conn) {
				readAndAckHello(t, ctrl)
				sendWelcomeMsg(t, ctrl, protocol.WelcomeMessage{})
			})

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if _, err := c.connect(ctx); err == nil {
				t.Fatal("connect returned nil after the controller hung up")
			}

			got := 0
			for _, record := range logger.Records(0) {
				if record.Event == audit.EventKeyRotation {
					got++
					if record.Operation != "confirm" {
						t.Fatalf("key rotation audit = %+v, want a confirm", record)
					}
				}
			}
			if got != tc.want {
				t.Fatalf("%d key rotation audit record(s), want %d", got, tc.want)
			}
		})
	}
}
