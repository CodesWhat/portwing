// SPDX-License-Identifier: MIT

package drydock

import (
	"encoding/json"
	"fmt"
	"testing"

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
		a.recordEvent(ev)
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
