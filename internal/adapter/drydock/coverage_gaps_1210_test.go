// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/codeswhat/portwing/internal/protocol"
)

func TestHandleMessageContainerLogCancelRejectsMalformedPayload(t *testing.T) {
	t.Parallel()

	a := NewAdapter(nil, "test-agent", AgentInfo{})
	canceled := false
	a.logStreams["request"] = activeContainerLogStream{
		containerID: "container",
		cancel:      func() { canceled = true },
	}
	sender := newLogStreamTestSender()

	if !a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerLogCancel, json.RawMessage(`{"requestId":`)) {
		t.Fatal("malformed dd:container_log_cancel must still be reported as handled")
	}
	if canceled {
		t.Fatal("malformed cancel payload canceled an active stream")
	}
	select {
	case event := <-sender.events:
		t.Fatalf("unexpected message %q for malformed cancel", event.msgType)
	default:
	}
}

func TestStartContainerLogStreamInitializesNilRegistry(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	a := &Adapter{dockerClient: client}
	sender := newLogStreamTestSender()
	a.startContainerLogStream(context.Background(), sender, protocol.DDContainerLogRequestMessage{
		RequestID:   "nil-registry",
		ContainerID: "../invalid",
		Stream:      true,
	})

	event := waitForLogStreamEvent(t, sender)
	if event.msgType != protocol.TypeDDContainerLogError {
		t.Fatalf("message type = %q, want %q", event.msgType, protocol.TypeDDContainerLogError)
	}
	waitForLogCondition(t, "stream registry cleanup", func() bool {
		a.logStreamsMu.Lock()
		defer a.logStreamsMu.Unlock()
		return a.logStreams != nil && len(a.logStreams) == 0
	})
}

func TestRunContainerLogStreamOpenFailureWithCanceledContextEndsCanceled(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newRouteTestDockerClient(t)
	defer shutdown()

	a := NewAdapter(client, "test-agent", AgentInfo{})
	sender := newLogStreamTestSender()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	a.runContainerLogStream(ctx, func() {}, sender, protocol.DDContainerLogRequestMessage{
		RequestID:   "canceled-open",
		ContainerID: "container-1",
		Stream:      true,
	})

	event := waitForLogStreamEvent(t, sender)
	if event.msgType != protocol.TypeDDContainerLogEnd {
		t.Fatalf("message type = %q, want %q", event.msgType, protocol.TypeDDContainerLogEnd)
	}
	var got protocol.DDContainerLogEndMessage
	if err := json.Unmarshal(event.data, &got); err != nil {
		t.Fatalf("decode end: %v", err)
	}
	if got.RequestID != "canceled-open" || got.Reason != "canceled" {
		t.Fatalf("end = %+v, want requestId canceled-open reason canceled", got)
	}
}
