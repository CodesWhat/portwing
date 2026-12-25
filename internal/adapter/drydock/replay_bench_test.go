// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

func benchEventMsg(i int) protocol.DDContainerEventMessage {
	code := 1
	return protocol.DDContainerEventMessage{
		ContainerID: fmt.Sprintf("%064x", i),
		Name:        fmt.Sprintf("service-%d", i),
		Action:      "die",
		ExitCode:    &code,
		Time:        int64(1765320000000 + i),
		TimeNano:    fmt.Sprintf("%d", 1765320000000000000+int64(i)),
		DedupeKey:   fmt.Sprintf("%064x:%d:die", i, 1765320000000000000+int64(i)),
	}
}

// BenchmarkEventRingAdd measures recording an event into a ring that is already
// full, so every add also evicts, which is the steady state on a busy host.
func BenchmarkEventRingAdd(b *testing.B) {
	for _, dedupe := range []bool{true, false} {
		b.Run(fmt.Sprintf("dedupe_%v", dedupe), func(b *testing.B) {
			r := newEventRing()
			msgs := make([]protocol.DDContainerEventMessage, 4096)
			for i := range msgs {
				msgs[i] = benchEventMsg(i)
			}
			// Fill to the count bound.
			for i := 0; i < defaultReplayMaxEvents+8; i++ {
				r.add(msgs[i], dedupe)
			}
			b.ReportAllocs()
			i := defaultReplayMaxEvents + 8
			for b.Loop() {
				r.add(msgs[i%len(msgs)], dedupe)
				i++
			}
		})
	}
}

// BenchmarkEventRingAfter measures the catch-up read of a full ring.
func BenchmarkEventRingAfter(b *testing.B) {
	r := newEventRing()
	for i := 0; i < defaultReplayMaxEvents; i++ {
		r.add(benchEventMsg(i), true)
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = r.after(0)
	}
}

// BenchmarkRecordEvent measures the Docker-event to ring path, with the mapping
// from the raw event.
func BenchmarkRecordEvent(b *testing.B) {
	a := &Adapter{}
	ev := docker.DockerEvent{
		Type: "container", Action: "die", TimeNano: 1765320000000000000,
		Actor: docker.Actor{ID: fmt.Sprintf("%064x", 1), Attributes: map[string]string{"name": "web", "exitCode": "1"}},
	}
	b.ReportAllocs()
	i := int64(0)
	for b.Loop() {
		ev.TimeNano = 1765320000000000000 + i
		a.recordEvent(context.Background(), ev)
		i++
	}
}

// BenchmarkContainerEventDelivered measures the per-frame watermark update the
// send pump runs after writing a dd:container_event.
func BenchmarkContainerEventDelivered(b *testing.B) {
	a := &Adapter{}
	for i := 0; i < defaultReplayMaxEvents; i++ {
		a.eventRing().add(benchEventMsg(i), true)
	}
	frame, err := json.Marshal(benchEventMsg(defaultReplayMaxEvents - 1))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		a.ContainerEventDelivered(frame)
	}
}

// BenchmarkSSEBroadcastContainerEvent measures fanning one event out to ten
// connected SSE clients whose buffers a drain goroutine keeps empty.
func BenchmarkSSEBroadcastContainerEvent(b *testing.B) {
	// A slow drain logs "buffer full" into the middle of the result line. The
	// records are still formatted, so their cost stays in the measurement.
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	b.Cleanup(func() { slog.SetDefault(prev) })
	br := NewSSEBroadcaster(fakeContainerProvider{}, "v-test", AgentInfo{})
	stop := make(chan struct{})
	b.Cleanup(func() { close(stop) })
	for i := 0; i < 10; i++ {
		c := &SSEClient{id: fmt.Sprintf("c%d", i), events: make(chan sseFrame, 64)}
		br.clients[c.id] = c
		go func() {
			for {
				select {
				case <-c.events:
				case <-stop:
					return
				}
			}
		}()
	}
	msg := benchEventMsg(1)
	b.ReportAllocs()
	for b.Loop() {
		br.BroadcastContainerEvent(msg)
	}
}

// discardBulkSender accepts every frame, so a replay benchmark measures the
// drain loop and not a transport.
type discardBulkSender struct{ n int }

func (s *discardBulkSender) SendTypedMessage(string, any) error { s.n++; return nil }
func (s *discardBulkSender) SendBulkTypedMessage(_ context.Context, _ string, _ any) error {
	s.n++
	return nil
}

// BenchmarkReplayReconnectDrain measures the catch-up after a reconnect: a full
// ring of 512 events, none yet delivered, drained through the bulk send path
// until the session flips live.
func BenchmarkReplayReconnectDrain(b *testing.B) {
	a := &Adapter{}
	// A frozen clock keeps the ring full however long the run is, instead of
	// the age bound evicting entries mid-benchmark.
	frozen := time.Now()
	a.eventRing().now = func() time.Time { return frozen }
	for i := 0; i < defaultReplayMaxEvents; i++ {
		a.eventRing().add(benchEventMsg(i), true)
	}
	if got := len(a.eventRing().after(0)); got != defaultReplayMaxEvents {
		b.Fatalf("ring holds %d events, want %d", got, defaultReplayMaxEvents)
	}
	sender := &discardBulkSender{}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		s := a.beginReplaySession(ctx, sender)
		a.runReplay(s)
	}
	if sender.n != defaultReplayMaxEvents*b.N {
		b.Fatalf("sent %d frames, want %d", sender.n, defaultReplayMaxEvents*b.N)
	}
}
