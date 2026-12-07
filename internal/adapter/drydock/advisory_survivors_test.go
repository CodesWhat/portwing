// SPDX-License-Identifier: MIT

package drydock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/protocol"
)

// A truncated final frame makes the decoder return an error after emitting the
// bytes it did read. Those bytes end mid-character, so they sit in pending and
// the end-of-stream flush sends them. If that send also fails, the decode error
// is still the one reported: it is what made the stream end, and the flush
// error only keeps the first failure. Kills the INVERT_LOGICAL mutant at
// adapter.go:653:61 (`flushErr != nil && err == nil` as `||`), which lets the
// flush error replace the decode error.
func TestForwardContainerLogStreamKeepsDecodeErrorWhenFlushAlsoFails(t *testing.T) {
	t.Parallel()

	// The header promises 10 bytes; only the first two bytes of a 3-byte
	// character follow.
	frame := append(routeTestDockerLogHeader(1, 10), 0xE2, 0x82)
	sendErr := errors.New("transport closed")
	a := &Adapter{}
	err := a.forwardContainerLogStream(
		context.Background(),
		&failingSender{err: sendErr},
		protocol.DDContainerLogRequestMessage{RequestID: "cut", ContainerID: "c"},
		bytes.NewReader(frame),
	)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want it to wrap the decode error %v", err, io.ErrUnexpectedEOF)
	}
	if errors.Is(err, sendErr) {
		t.Fatalf("err = %v, the flush error replaced the decode error", err)
	}
}

// Stdout and stderr each hold their own incomplete tail. An empty stdout tail
// must skip to stderr's, not end the flush. Kills the INVERT_LOOPCTRL mutant at
// adapter.go:651:5.
func TestForwardContainerLogStreamFlushesStderrTailWhenStdoutIsEmpty(t *testing.T) {
	t.Parallel()

	got, _ := forwardLogFrames(t, routeTestDockerLogFrame(2, []byte("err\xe2\x82")))
	if want := "err��"; got["stderr"] != want {
		t.Fatalf("stderr = %q, want %q (tail flushed past the empty stdout slot)", got["stderr"], want)
	}
}

// Kills the INVERT_LOGICAL mutant at adapter.go:317:15 (`!spawned &&
// ctx.Err() == nil` as `||`) from both sides: an admitted delete must not also
// be answered "busy", and a refused one on a canceled context must stay silent.
func TestContainerDeleteBusyResponseOnlyWhenRefusedOnLiveContext(t *testing.T) {
	t.Parallel()

	deleteMsg := json.RawMessage(`{"requestId":"req-busy","containerId":"container-1"}`)
	const busy = "agent busy: too many active requests"

	t.Run("admitted request is not told busy", func(t *testing.T) {
		t.Parallel()

		client, _, shutdown := newDeleteTestDockerClient(t, http.StatusNoContent)
		defer shutdown()
		a := &Adapter{dockerClient: client}
		sender := &logStreamTestSender{events: make(chan logStreamTestEvent, 16)}

		if !a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerDeleteRequest, deleteMsg) {
			t.Fatal("HandleMessage = false, want handled")
		}
		// The handler's own response proves it ran. The slot is released right
		// after, so wait for that before counting what was sent.
		var resp protocol.DDContainerDeleteResponseMessage
		if err := json.Unmarshal(waitForLogStreamEvent(t, sender).data, &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for len(a.getMessageSemaphore()) != 0 {
			if time.Now().After(deadline) {
				t.Fatal("handler never released its slot")
			}
			time.Sleep(time.Millisecond)
		}
		if resp.Error == busy {
			t.Fatalf("admitted delete was answered %q", busy)
		}
		if extra := len(sender.events); extra != 0 {
			t.Fatalf("%d extra message(s) after the delete response", extra)
		}
	})

	t.Run("refused on a live context is told busy", func(t *testing.T) {
		t.Parallel()

		a := &Adapter{messageSem: make(chan struct{}, 1)}
		a.messageSem <- struct{}{}
		sender := &logStreamTestSender{events: make(chan logStreamTestEvent, 16)}

		a.HandleMessage(context.Background(), sender, protocol.TypeDDContainerDeleteRequest, deleteMsg)
		var resp protocol.DDContainerDeleteResponseMessage
		if err := json.Unmarshal(waitForLogStreamEvent(t, sender).data, &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Success || resp.Error != busy {
			t.Fatalf("response = %+v, want a failure carrying %q", resp, busy)
		}
	})

	t.Run("refused on a canceled context is silent", func(t *testing.T) {
		t.Parallel()

		a := &Adapter{messageSem: make(chan struct{}, 1)}
		a.messageSem <- struct{}{}
		sender := &logStreamTestSender{events: make(chan logStreamTestEvent, 16)}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		a.HandleMessage(ctx, sender, protocol.TypeDDContainerDeleteRequest, deleteMsg)
		if n := len(sender.events); n != 0 {
			t.Fatalf("%d message(s) sent for a canceled request, want none", n)
		}
	})
}
