// SPDX-License-Identifier: MIT

package generic

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
)

// waitForClients blocks until n SSE clients are registered on b.
func waitForClients(t *testing.T, b *EventBroadcaster, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b.mu.RLock()
		got := len(b.clients)
		b.mu.RUnlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("registered clients = %d, want %d", got, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitForSSEDataLine polls rec's body until it contains a "data:" line (an
// event, not the ": heartbeat" comment line) or the deadline passes.
func waitForSSEDataLine(t *testing.T, rec *syncRecorder, deadline time.Time) string {
	t.Helper()

	for time.Now().Before(deadline) {
		scanner := bufio.NewScanner(strings.NewReader(rec.BodyString()))
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "data:") {
				return line
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for SSE data line")
	return ""
}

// TestOnDockerEventFansOutToEveryClient pins the fan-out contract now that the
// broadcaster opens no Docker subscription of its own: one OnDockerEvent from
// the process-wide stream reaches every connected SSE client exactly once.
func TestOnDockerEventFansOutToEveryClient(t *testing.T) {
	a := &Adapter{events: NewEventBroadcaster()}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var recs [2]*syncRecorder
	var done [2]chan struct{}
	for i := range recs {
		recs[i] = &syncRecorder{rec: httptest.NewRecorder()}
		done[i] = make(chan struct{})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil).WithContext(ctx)
		go func() {
			defer close(done[i])
			a.events.ServeHTTP(recs[i], req)
		}()
	}

	waitForClients(t, a.events, len(recs))

	deadline := time.Now().Add(5 * time.Second)
	a.OnDockerEvent(context.Background(), nil, docker.DockerEvent{
		Type:   "container",
		Action: "start",
		Actor: docker.Actor{
			ID:         "shared123",
			Attributes: map[string]string{"name": "shared-container", "image": "nginx:latest", "env": "prod"},
		},
		Time: 1700000000,
	})

	want := genericEvent{
		TS:          time.Unix(1700000000, 0).UTC().Format(time.RFC3339),
		Type:        "container",
		Action:      "start",
		ContainerID: "shared123",
		Name:        "shared-container",
		Image:       "nginx:latest",
		Labels:      map[string]string{"env": "prod"},
	}
	for i, rec := range recs {
		line := waitForSSEDataLine(t, rec, deadline)
		var got genericEvent
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &got); err != nil {
			t.Fatalf("client %d: decode %q: %v", i, line, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("client %d: event = %+v, want %+v", i, got, want)
		}
		if n := strings.Count(rec.BodyString(), "data:"); n != 1 {
			t.Fatalf("client %d: data frames = %d, want 1", i, n)
		}
	}

	cancel()
	<-done[0]
	<-done[1]
}

// TestPublishWithoutClientsIsNoop covers the idle path: no client means no
// marshaling and nothing queued.
func TestPublishWithoutClientsIsNoop(t *testing.T) {
	t.Parallel()

	b := NewEventBroadcaster()
	b.marshalEvent = func(any) ([]byte, error) {
		t.Error("marshalEvent called with no clients connected")
		return nil, nil
	}
	b.Publish(docker.DockerEvent{Type: "container", Action: "start"})

	b.mu.RLock()
	n := len(b.clients)
	b.mu.RUnlock()
	if n != 0 {
		t.Fatalf("clients = %d, want 0", n)
	}
}
