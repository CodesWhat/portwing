// SPDX-License-Identifier: MIT

package drydock

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/protocol"
)

// syncBuffer is a log sink the replay goroutine and the test can both touch.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// The byte bound is inclusive: a ring holding exactly maxBytes keeps every
// entry, and one byte over drops the oldest.
func TestEventRingKeepsEntriesAtExactlyMaxBytes(t *testing.T) {
	t.Parallel()

	r := newEventRing()
	for i := 0; i < 3; i++ {
		r.add(protocol.DDContainerEventMessage{Action: "die", ContainerID: fmt.Sprintf("c%d", i)}, false)
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	r.maxBytes = r.bytes
	r.evictLocked()
	if len(r.entries) != 3 {
		t.Fatalf("held %d entries at maxBytes == bytes, want all 3", len(r.entries))
	}

	r.maxBytes = r.bytes - 1
	r.evictLocked()
	if len(r.entries) != 2 {
		t.Fatalf("held %d entries one byte over maxBytes, want 2", len(r.entries))
	}
}

// A delivery frame with no dedupeKey advances nothing, even when the ring holds
// an event with no key (a seconds-only Docker event is stored without one).
func TestContainerEventDeliveredWithoutKeyLeavesWatermark(t *testing.T) {
	t.Parallel()

	for _, frame := range []string{`{}`, `{"dedupeKey":""}`} {
		a := NewAdapter(nil, "agent", AgentInfo{})
		a.eventRing().add(protocol.DDContainerEventMessage{Action: "die", ContainerID: "web"}, false)
		a.ContainerEventDelivered([]byte(frame))
		if got := a.eventRing().deliveredSeq(); got != 0 {
			t.Errorf("frame %s moved the watermark to %d, want 0", frame, got)
		}
	}
}

// A replay that stops on a sender error while the session is still live logs
// the interruption. (Cancellation is the quiet case.)
func TestReplayInterruptedBySenderErrorIsLogged(t *testing.T) {
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	a := replayAdapter(t)
	a.RecordDockerEvent(replayEvent("die", "web", 1_700_000_000_000_000_001))
	sink := &eventSink{err: errors.New("boom")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.OnConnect(ctx, sink); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the interruption warning", func() bool {
		return strings.Contains(logs.String(), "container event replay interrupted")
	})
}

// With no replay ring there is no watermark to advance, so a sequenced frame
// still streams and the connection stays up for the next one.
func TestSSESequencedFrameWithoutReplayRingKeepsStreaming(t *testing.T) {
	t.Parallel()

	b := NewSSEBroadcaster(fakeContainerProvider{}, "v-test", AgentInfo{})
	if b.replay != nil {
		t.Fatal("a bare broadcaster has a replay ring")
	}
	srv := httptest.NewServer(b)
	defer srv.Close()
	resp, err := http.Get(srv.URL) //nolint:bodyclose // closed below
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				lines <- data
			}
		}
		close(lines)
	}()
	// waitLine reads frames until want arrives, skipping the ack and snapshot.
	waitLine := func(want string) {
		t.Helper()
		timeout := time.After(3 * time.Second)
		for {
			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatalf("stream closed before %s", want)
				}
				if line == want {
					return
				}
			case <-timeout:
				t.Fatalf("timed out waiting for %s", want)
			}
		}
	}

	waitFor(t, "client registration", func() bool {
		b.mu.RLock()
		defer b.mu.RUnlock()
		return len(b.clients) == 1
	})
	b.broadcastFrame([]byte(`{"n":1}`), 5)
	waitLine(`{"n":1}`)
	b.broadcastFrame([]byte(`{"n":2}`), 6)
	waitLine(`{"n":2}`) // the stream must survive the first sequenced frame
}

// A replaying client is skipped for a sequenced frame without ending the walk
// over the other clients. Map order is random, so many replaying bystanders make
// a loop that quits at the first one miss the live client almost every time.
func TestBroadcastFrameKeepsGoingPastReplayingClients(t *testing.T) {
	t.Parallel()

	const bystanders = 24

	for round := 0; round < 4; round++ {
		b := NewSSEBroadcaster(fakeContainerProvider{}, "v-test", AgentInfo{})
		live := &SSEClient{id: "live", events: make(chan sseFrame, 4)}
		b.clients[live.id] = live
		for i := 0; i < bystanders; i++ {
			c := &SSEClient{id: fmt.Sprintf("replaying-%d", i), events: make(chan sseFrame, 4)}
			c.replaying.Store(true)
			b.clients[c.id] = c
		}
		b.broadcastFrame([]byte(`{}`), 1)
		if len(live.events) != 1 {
			t.Fatalf("round %d: live client got %d frames, want 1", round, len(live.events))
		}
	}
}
