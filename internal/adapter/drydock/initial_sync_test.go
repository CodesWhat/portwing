// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/protocol"
)

type failedSyncSender struct {
	collectingSender
	failType string
	failErr  error
}

func (s *failedSyncSender) SendBulkTypedMessage(_ context.Context, msgType string, data any) error {
	if msgType == s.failType {
		return s.failErr
	}
	return s.collectingSender.SendTypedMessage(msgType, data)
}

func TestOnConnectRetainsReplayAfterSyncSendFailure(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{protocol.TypeDDComponentSync, protocol.TypeDDContainerSync} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			a := replayAdapter(t)
			a.RecordDockerEvent(replayEvent("die", "web", time.Now().UnixNano()))
			cause := errors.New("send queue stopped")
			failed := &failedSyncSender{failType: kind, failErr: cause}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if err := a.OnConnect(ctx, failed); !errors.Is(err, cause) {
				t.Fatalf("OnConnect = %v, want %v", err, cause)
			}
			wantSent := 0
			if kind == protocol.TypeDDContainerSync {
				wantSent = 1
			}
			if len(failed.sent) != wantSent {
				t.Fatalf("failed session sent %v, want %d frames", failed.sent, wantSent)
			}

			cancel()
			next := &collectingSender{}
			if err := a.OnConnect(t.Context(), next); err != nil {
				t.Fatal(err)
			}
			want := []string{protocol.TypeDDComponentSync, protocol.TypeDDContainerSync, protocol.TypeDDContainerEvent}
			if !slices.Equal(next.sent, want) {
				t.Fatalf("next session sent %v, want %v", next.sent, want)
			}
		})
	}
}
