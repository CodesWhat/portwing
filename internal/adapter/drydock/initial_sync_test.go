// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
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
	return s.SendTypedMessage(msgType, data)
}

func TestOnConnectStopsWhenInventoryBuildFails(t *testing.T) {
	t.Parallel()

	client, err := docker.NewClient(shortSocketPath(t), 2)
	if err != nil {
		t.Fatalf("new Docker client: %v", err)
	}
	a := NewAdapter(client, "agent", AgentInfo{})
	a.pipe.inline = true
	a.RecordDockerEvent(replayEvent("die", "web", time.Now().UnixNano()))
	sender := &collectingSender{}

	err = a.OnConnect(t.Context(), sender)
	if !errors.Is(err, os.ErrNotExist) || !strings.HasPrefix(err.Error(), "building initial container sync:") {
		t.Fatalf("OnConnect = %v, want initial inventory error wrapping missing socket", err)
	}
	want := []string{protocol.TypeDDComponentSync}
	if !slices.Equal(sender.sent, want) {
		t.Fatalf("sent frames = %v, want %v", sender.sent, want)
	}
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
