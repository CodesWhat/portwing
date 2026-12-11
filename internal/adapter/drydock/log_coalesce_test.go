// SPDX-License-Identifier: MIT

package drydock

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

type recordedChunk struct {
	stream string
	logs   string
	at     time.Time
}

type chunkRecorder struct {
	mu     sync.Mutex
	chunks []recordedChunk
	signal chan struct{}
}

func (r *chunkRecorder) SendTypedMessage(msgType string, data any) error {
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	var chunk protocol.DDContainerLogChunkMessage
	if err := json.Unmarshal(encoded, &chunk); err != nil {
		return err
	}
	r.mu.Lock()
	r.chunks = append(r.chunks, recordedChunk{stream: chunk.Stream, logs: chunk.Logs, at: time.Now()})
	r.mu.Unlock()
	if r.signal != nil {
		select {
		case r.signal <- struct{}{}:
		default:
		}
	}
	return nil
}

func (r *chunkRecorder) snapshot() []recordedChunk {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedChunk(nil), r.chunks...)
}

func muxFrame(stream byte, payload string) []byte {
	hdr := []byte{stream, 0, 0, 0, 0, 0, 0, 0}
	hdr[4], hdr[5], hdr[6], hdr[7] = byte(len(payload)>>24), byte(len(payload)>>16), byte(len(payload)>>8), byte(len(payload))
	return append(hdr, payload...)
}

// TestForwardContainerLogStreamCoalescesWithoutReordering checks that the
// per-stream text and the cross-stream order a controller sees match one
// message per frame, while the message count drops.
func TestForwardContainerLogStreamCoalescesWithoutReordering(t *testing.T) {
	t.Parallel()

	var body bytes.Buffer
	type piece struct{ stream, text string }
	var wantOrder []piece
	for i := range 2000 {
		stream, name := byte(1), "stdout"
		if i%7 < 2 {
			stream, name = 2, "stderr"
		}
		text := fmt.Sprintf("line %d é€\n", i)
		body.Write(muxFrame(stream, text))
		wantOrder = append(wantOrder, piece{name, text})
	}

	rec := &chunkRecorder{}
	a := &Adapter{}
	err := a.forwardContainerLogStream(context.Background(), rec,
		protocol.DDContainerLogRequestMessage{RequestID: "r", ContainerID: "c"}, bytes.NewReader(body.Bytes()))
	if err != nil {
		t.Fatalf("forwardContainerLogStream: %v", err)
	}

	chunks := rec.snapshot()
	if len(chunks) >= 2000 {
		t.Fatalf("chunks = %d, want fewer than one per frame", len(chunks))
	}
	// Rebuild the per-frame sequence: every chunk holds whole frames of one
	// stream, so walking the expected frames against the chunks must match.
	pos := 0
	for _, c := range chunks {
		rest := c.logs
		for rest != "" {
			if pos >= len(wantOrder) {
				t.Fatalf("more data than frames sent")
			}
			w := wantOrder[pos]
			if w.stream != c.stream || !strings.HasPrefix(rest, w.text) {
				t.Fatalf("frame %d: chunk stream %q text %q, want %q %q", pos, c.stream, rest, w.stream, w.text)
			}
			rest = rest[len(w.text):]
			pos++
		}
	}
	if pos != len(wantOrder) {
		t.Fatalf("delivered %d frames, want %d", pos, len(wantOrder))
	}
}

// TestForwardContainerLogStreamChunksDoNotAliasDecoderBuffer holds the sender
// output until after the stream finishes, so any chunk that shared the
// decoder's reused buffer or the coalescing buffer would show later frames.
func TestForwardContainerLogStreamChunksDoNotAliasDecoderBuffer(t *testing.T) {
	t.Parallel()

	var body bytes.Buffer
	var want strings.Builder
	for i := range 300 {
		text := fmt.Sprintf("frame-%04d\n", i)
		body.Write(muxFrame(1, text))
		want.WriteString(text)
	}
	body.Write(muxFrame(2, "tail-err\n"))

	var held []protocol.DDContainerLogChunkMessage
	sender := funcSender(func(_ string, data any) error {
		held = append(held, data.(protocol.DDContainerLogChunkMessage))
		return nil
	})
	a := &Adapter{}
	if err := a.forwardContainerLogStream(context.Background(), sender,
		protocol.DDContainerLogRequestMessage{RequestID: "r", ContainerID: "c"}, bytes.NewReader(body.Bytes())); err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	for _, m := range held[:len(held)-1] {
		if m.Stream != "stdout" {
			t.Fatalf("stream = %q", m.Stream)
		}
		got.WriteString(m.Logs)
	}
	if got.String() != want.String() {
		t.Fatal("stdout chunks changed after being handed off")
	}
	if last := held[len(held)-1]; last.Stream != "stderr" || last.Logs != "tail-err\n" {
		t.Fatalf("last chunk = %+v", last)
	}
}

type funcSender func(string, any) error

func (f funcSender) SendTypedMessage(t string, d any) error { return f(t, d) }

// TestForwardContainerLogStreamFollowDeliversQuietLineWithinInterval writes one
// frame into an open stream and expects its chunk without any further input.
func TestForwardContainerLogStreamFollowDeliversQuietLineWithinInterval(t *testing.T) {
	t.Parallel()

	pr, pw := io.Pipe()
	rec := &chunkRecorder{signal: make(chan struct{}, 4)}
	a := &Adapter{}
	done := make(chan error, 1)
	go func() {
		done <- a.forwardContainerLogStream(context.Background(), rec,
			protocol.DDContainerLogRequestMessage{RequestID: "r", ContainerID: "c", Follow: true},
			docker.LimitContainerLogStream(pr, 1<<20))
	}()

	start := time.Now()
	if _, err := pw.Write(muxFrame(1, "quiet line\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-rec.signal:
	case <-time.After(10 * logChunkFlushInterval):
		t.Fatal("quiet line was not delivered within the follow interval")
	}
	if elapsed := time.Since(start); elapsed > 5*logChunkFlushInterval {
		t.Fatalf("line took %v, want about %v", elapsed, logChunkFlushInterval)
	}
	if c := rec.snapshot(); len(c) != 1 || c[0].logs != "quiet line\n" || c[0].stream != "stdout" {
		t.Fatalf("chunks = %+v", c)
	}
	_ = pw.Close()
	if err := <-done; err != nil {
		t.Fatalf("forward: %v", err)
	}
}
