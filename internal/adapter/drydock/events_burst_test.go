// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

// newSlowInspectDaemon serves container inspect after delay. The container id
// "cN" answers exited with exit code N, so a test can tell which inspect a
// recorded event got. The second return counts the inspects in flight at once
// at the most.
func newSlowInspectDaemon(t *testing.T, delay time.Duration) (*docker.Client, *atomic.Int32) {
	t.Helper()

	listener, err := net.Listen("unix", shortSocketPath(t))
	if err != nil {
		t.Fatalf("listen on unix socket: %v", err)
	}
	var inflight, peak atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(docker.VersionResponse{Version: "26.0.0", APIVersion: "1.44"})
	})
	mux.HandleFunc("/v1.44/containers/", func(w http.ResponseWriter, r *http.Request) {
		n := inflight.Add(1)
		defer inflight.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1.44/containers/"), "/json")
		code, _ := strconv.Atoi(strings.TrimPrefix(id, "c"))
		_ = json.NewEncoder(w).Encode(docker.ContainerInspect{ID: id, Name: "/" + id, State: docker.ContainerState{Status: "exited", ExitCode: code}})
	})

	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		_ = listener.Close()
	})

	client, err := docker.NewClient(listener.Addr().String(), 5)
	if err != nil {
		t.Fatalf("new docker client: %v", err)
	}
	return client, &peak
}

// TestDieBurstDoesNotStallEventLoop feeds a burst of die events to the same
// loop the server and edge client run (adapter.RunContainerEvents) while the
// daemon answers every inspect slowly. The loop must keep taking events, and
// the ring must still hold them in arrival order, each with the exit code its
// own inspect returned.
func TestDieBurstDoesNotStallEventLoop(t *testing.T) {
	t.Parallel()

	const (
		dies  = 50
		delay = 200 * time.Millisecond
	)
	client, peak := newSlowInspectDaemon(t, delay)
	a := NewAdapter(client, "test-agent", AgentInfo{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan docker.DockerEvent)
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		adapter.RunContainerEvents(ctx, func(context.Context) (<-chan docker.DockerEvent, error) { return events, nil },
			func(ev docker.DockerEvent) { a.OnDockerEvent(ctx, nil, ev) })
	}()

	start := time.Now()
	for i := range dies {
		ev := containerEvent("die", fmt.Sprintf("c%d", i), map[string]string{"exitCode": "255"})
		ev.TimeNano += int64(i)
		events <- ev
	}
	stop := containerEvent("stop", "after", nil)
	stop.TimeNano += dies
	events <- stop
	handedOver := time.Since(start)
	if serial := dies * delay; handedOver > serial/4 {
		t.Fatalf("the event loop took %v to take %d die events and one stop, which is on the order of the serial inspect time %v", handedOver, dies, serial)
	}

	waitEventsIdle(t, a)
	entries := a.eventRing().after(0)
	if len(entries) != dies+1 {
		t.Fatalf("ring holds %d entries, want %d", len(entries), dies+1)
	}
	for i, e := range entries[:dies] {
		if want := fmt.Sprintf("c%d", i); e.msg.ContainerID != want {
			t.Fatalf("entry %d is %q, want %q (events reordered)", i, e.msg.ContainerID, want)
		}
		if e.msg.ExitCode == nil || *e.msg.ExitCode != i {
			t.Fatalf("entry %d exit code = %v, want %d from its own inspect", i, e.msg.ExitCode, i)
		}
	}
	if last := entries[dies]; last.msg.Action != "stop" {
		t.Fatalf("last entry is %q, want the stop event after every die", last.msg.Action)
	}
	if p := peak.Load(); p > dieInspectConcurrency {
		t.Fatalf("%d inspects ran at once, want at most %d", p, dieInspectConcurrency)
	}
	t.Logf("%d dies at %v inspect latency: loop took %v, peak %d inspects in flight", dies, delay, handedOver, peak.Load())
}

// TestDieBurstSendsLiveEventsInOrder is the same burst with a sender: the
// frames leave in arrival order, a die behind a slower inspect does not let a
// later event pass it, and a non-die event queued behind dies waits its turn.
func TestDieBurstSendsLiveEventsInOrder(t *testing.T) {
	t.Parallel()

	client, _ := newSlowInspectDaemon(t, 50*time.Millisecond)
	a := NewAdapter(client, "test-agent", AgentInfo{})
	sender := &orderedSender{}

	for i := range 12 {
		ev := containerEvent("die", fmt.Sprintf("c%d", i), nil)
		ev.TimeNano += int64(i)
		a.OnDockerEvent(context.Background(), sender, ev)
	}
	stop := containerEvent("stop", "after", nil)
	stop.TimeNano += 12
	a.OnDockerEvent(context.Background(), sender, stop)
	waitEventsIdle(t, a)

	got := sender.snapshot()
	if len(got) != 13 {
		t.Fatalf("sent %d frames, want 13", len(got))
	}
	for i, m := range got[:12] {
		msg, ok := m.data.(protocol.DDContainerEventMessage)
		if !ok || msg.ContainerID != fmt.Sprintf("c%d", i) || msg.ExitCode == nil || *msg.ExitCode != i {
			t.Fatalf("frame %d = %+v, want c%d with exit code %d", i, m.data, i, i)
		}
	}
	if msg, _ := got[12].data.(protocol.DDContainerEventMessage); msg.Action != "stop" {
		t.Fatalf("last frame = %+v, want the stop event", got[12].data)
	}
}
