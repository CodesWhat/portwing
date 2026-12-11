// SPDX-License-Identifier: MIT

package drydock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

var errChunkSend = errors.New("chunk send refused")

// failingChunkSender accepts chunks until call number failOn (1-based), which
// and every later call return errChunkSend. signal, when set, is poked after
// each call so a test can wait for a ticker-driven send.
type failingChunkSender struct {
	mu     sync.Mutex
	failOn int
	calls  int
	got    []recordedChunk
	signal chan struct{}
}

func (f *failingChunkSender) SendTypedMessage(_ string, data any) error {
	chunk := data.(protocol.DDContainerLogChunkMessage)
	f.mu.Lock()
	f.calls++
	fail := f.failOn > 0 && f.calls >= f.failOn
	if !fail {
		f.got = append(f.got, recordedChunk{stream: chunk.Stream, logs: chunk.Logs})
	}
	f.mu.Unlock()
	if f.signal != nil {
		select {
		case f.signal <- struct{}{}:
		default:
		}
	}
	if fail {
		return errChunkSend
	}
	return nil
}

func (f *failingChunkSender) snapshot() ([]recordedChunk, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedChunk(nil), f.got...), f.calls
}

func runLogFrames(t *testing.T, sender *failingChunkSender, frames ...[]byte) error {
	t.Helper()
	a := &Adapter{}
	return a.forwardContainerLogStream(context.Background(), sender,
		protocol.DDContainerLogRequestMessage{RequestID: "r", ContainerID: "c"},
		bytes.NewReader(bytes.Join(frames, nil)))
}

// TestForwardContainerLogStreamStreamSwitchFlushFailure fails the flush that a
// change of stream forces: the error surfaces, nothing is sent twice, and the
// frame that triggered the flush is not delivered after the failure.
func TestForwardContainerLogStreamStreamSwitchFlushFailure(t *testing.T) {
	t.Parallel()

	sender := &failingChunkSender{failOn: 1}
	err := runLogFrames(t, sender, muxFrame(1, "out-1\n"), muxFrame(2, "err-1\n"), muxFrame(1, "out-2\n"))
	if !errors.Is(err, errChunkSend) {
		t.Fatalf("err = %v, want errChunkSend", err)
	}
	got, calls := sender.snapshot()
	if len(got) != 0 || calls != 1 {
		t.Fatalf("got %+v after %d calls, want no delivery and exactly one attempt", got, calls)
	}
}

// TestForwardContainerLogStreamSizeCapFlushFailure fails the flush that the
// size cap forces after earlier chunks went out fine.
func TestForwardContainerLogStreamSizeCapFlushFailure(t *testing.T) {
	t.Parallel()

	half := strings.Repeat("a", logChunkCoalesceMax/2+1)
	sender := &failingChunkSender{failOn: 2}
	err := runLogFrames(t, sender,
		muxFrame(1, half), muxFrame(1, half), // second frame overflows: flushes the first
		muxFrame(1, half), // overflows again: this flush fails
	)
	if !errors.Is(err, errChunkSend) {
		t.Fatalf("err = %v, want errChunkSend", err)
	}
	got, calls := sender.snapshot()
	if len(got) != 1 || got[0].logs != half || got[0].stream != "stdout" || calls != 2 {
		t.Fatalf("got %d chunks after %d calls, want the first frame once and one failed attempt", len(got), calls)
	}
}

// TestForwardContainerLogStreamFullChunkSentDirectly sends a frame of exactly
// logChunkCoalesceMax bytes between small ones: it goes out whole, after the
// pending bytes and before the later ones.
func TestForwardContainerLogStreamFullChunkSentDirectly(t *testing.T) {
	t.Parallel()

	big := strings.Repeat("b", logChunkCoalesceMax)
	sender := &failingChunkSender{}
	err := runLogFrames(t, sender, muxFrame(1, "head\n"), muxFrame(1, big), muxFrame(1, "tail\n"))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := sender.snapshot()
	want := []string{"head\n", big, "tail\n"}
	if len(got) != len(want) {
		t.Fatalf("chunks = %d, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].logs != w || got[i].stream != "stdout" {
			t.Fatalf("chunk %d mismatch (len %d, stream %q)", i, len(got[i].logs), got[i].stream)
		}
	}
}

// TestForwardContainerLogStreamFullChunkSendFailure fails the direct send of a
// full-size frame.
func TestForwardContainerLogStreamFullChunkSendFailure(t *testing.T) {
	t.Parallel()

	big := strings.Repeat("b", logChunkCoalesceMax+10)
	sender := &failingChunkSender{failOn: 1}
	err := runLogFrames(t, sender, muxFrame(1, big), muxFrame(1, "after\n"))
	if !errors.Is(err, errChunkSend) {
		t.Fatalf("err = %v, want errChunkSend", err)
	}
	if got, calls := sender.snapshot(); len(got) != 0 || calls != 1 {
		t.Fatalf("got %d chunks after %d calls, want none and one attempt", len(got), calls)
	}
}

// startFailingFollow opens a follow stream whose first send fails, writes one
// frame, and returns once the ticker's flush has failed.
func startFailingFollow(t *testing.T) (*failingChunkSender, *io.PipeWriter, chan error) {
	t.Helper()
	pr, pw := io.Pipe()
	sender := &failingChunkSender{failOn: 1, signal: make(chan struct{}, 4)}
	a := &Adapter{}
	done := make(chan error, 1)
	go func() {
		done <- a.forwardContainerLogStream(context.Background(), sender,
			protocol.DDContainerLogRequestMessage{RequestID: "r", ContainerID: "c", Follow: true},
			docker.LimitContainerLogStream(pr, 1<<20))
	}()
	if _, err := pw.Write(muxFrame(1, "held line\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sender.signal:
	case <-time.After(20 * logChunkFlushInterval):
		t.Fatal("ticker never attempted the flush")
	}
	return sender, pw, done
}

// TestForwardContainerLogStreamFollowTickerFlushFailureStopsNextFrame lets the
// ticker's flush fail, then feeds another frame: the callback must return the
// ticker's error and nothing more is sent.
func TestForwardContainerLogStreamFollowTickerFlushFailureStopsNextFrame(t *testing.T) {
	t.Parallel()

	sender, pw, done := startFailingFollow(t)
	defer func() { _ = pw.Close() }()
	// The ticker holds mu while it stores tickErr, so the callback for this
	// frame either sees it or waits for it.
	_, _ = pw.Write(muxFrame(1, "next line\n"))
	select {
	case err := <-done:
		if !errors.Is(err, errChunkSend) {
			t.Fatalf("err = %v, want errChunkSend", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("forward did not return")
	}
	if got, calls := sender.snapshot(); len(got) != 0 || calls != 1 {
		t.Fatalf("got %d chunks after %d calls, want none and one attempt", len(got), calls)
	}
}

// TestForwardContainerLogStreamFollowTickerFlushFailureAtEOF lets the ticker's
// flush fail and then ends the body cleanly: the ticker's error is the result.
func TestForwardContainerLogStreamFollowTickerFlushFailureAtEOF(t *testing.T) {
	t.Parallel()

	sender, pw, done := startFailingFollow(t)
	_ = pw.Close()
	select {
	case err := <-done:
		if !errors.Is(err, errChunkSend) {
			t.Fatalf("err = %v, want errChunkSend", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("forward did not return")
	}
	if got, calls := sender.snapshot(); len(got) != 0 || calls != 1 {
		t.Fatalf("got %d chunks after %d calls, want none and one attempt", len(got), calls)
	}
}
