// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/adapter/drydock"
	"github.com/codeswhat/portwing/internal/docker"
)

// sseSink is a ResponseWriter whose flush can be made to fail. It has a plain
// Flush for http.Flusher and a FlushError for http.ResponseController.
type sseSink struct {
	mu        sync.Mutex
	header    http.Header
	body      strings.Builder
	flushErr  error
	flushes   int
	okFlushes int
}

func (s *sseSink) Header() http.Header {
	if s.header == nil {
		s.header = http.Header{}
	}
	return s.header
}
func (s *sseSink) WriteHeader(int) {}
func (s *sseSink) Flush()          {}

func (s *sseSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.body.Write(p)
}

func (s *sseSink) FlushError() error {
	s.flushes++
	if s.flushes <= s.okFlushes {
		return nil
	}
	return s.flushErr
}

func (s *sseSink) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.body.String()
}

// The SSE handler runs behind statusRecorder in Standard mode. A flush that
// fails underneath it has to reach the handler, or the replay watermark moves
// past an event the controller never received and the next session skips it.
func TestSSEFlushFailureThroughStatusRecorderDoesNotAdvanceWatermark(t *testing.T) {
	t.Parallel()
	dd := drydock.NewAdapter((*docker.Client)(nil), "agent", drydock.AgentInfo{})
	mux := http.NewServeMux()
	dd.RegisterRoutes(mux, func(h http.HandlerFunc) http.Handler { return h }, nil)

	// An event with no controller connected: held for replay.
	dd.OnDockerEvent(context.Background(), nil, docker.DockerEvent{
		Type: "container", Action: "die", Time: 1_700_000_000, TimeNano: 1_700_000_000_000_000_001,
		Actor: docker.Actor{ID: "web", Attributes: map[string]string{"name": "web"}},
	})

	broken := &sseSink{flushErr: errors.New("client gone"), okFlushes: 3}
	done := make(chan struct{})
	go func() {
		defer close(done)
		mux.ServeHTTP(&statusRecorder{ResponseWriter: broken, code: http.StatusOK}, httptest.NewRequest(http.MethodGet, "/api/events", nil))
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("SSE handler kept streaming after its flush failed")
	}

	// The next controller still gets the event, flagged replayed.
	healthy := &sseSink{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mux.ServeHTTP(&statusRecorder{ResponseWriter: healthy, code: http.StatusOK},
		httptest.NewRequest(http.MethodGet, "/api/events", nil).WithContext(ctx))
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(healthy.text(), "web:1700000000000000001:die") {
		if time.Now().After(deadline) {
			t.Fatalf("event was not replayed to the next client:\n%s", healthy.text())
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !strings.Contains(healthy.text(), `"replayed":true`) {
		t.Fatalf("replayed event not flagged:\n%s", healthy.text())
	}
}

func TestStatusRecorderFlushErrorReportsUnderlyingFailure(t *testing.T) {
	t.Parallel()
	want := errors.New("boom")
	sr := &statusRecorder{ResponseWriter: &sseSink{flushErr: want}}
	if err := sr.FlushError(); !errors.Is(err, want) {
		t.Fatalf("FlushError = %v, want %v", err, want)
	}
	if err := (&statusRecorder{ResponseWriter: &sseSink{}}).FlushError(); err != nil {
		t.Fatalf("FlushError on a healthy writer = %v", err)
	}
}
