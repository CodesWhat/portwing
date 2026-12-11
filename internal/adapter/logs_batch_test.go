// SPDX-License-Identifier: MIT

package adapter

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestServeContainerLogsNonFollowBatchesMixedFrames feeds thousands of mixed
// stdout and stderr frames, some larger than the write buffer, and checks the
// body is the frames' payloads in order with no per-payload flush.
func TestServeContainerLogsNonFollowBatchesMixedFrames(t *testing.T) {
	t.Parallel()

	var body, want bytes.Buffer
	for i := range 3000 {
		payload := []byte(fmt.Sprintf("line %d\n", i))
		if i%500 == 0 {
			payload = bytes.Repeat([]byte("L"), logWriteBufferSize+17)
		}
		st := byte(1)
		if i%3 == 0 {
			st = 2
		}
		body.Write(dockerLogFrame(st, payload))
		want.Write(payload)
	}
	client, _, shutdown := newLogDaemonClient(t, http.StatusOK, body.Bytes())
	defer shutdown()

	rec := &flushRecorder{ResponseRecorder: httptest.NewRecorder()}
	ServeContainerLogs(rec, logRequest("/logs?tail=5"), ContainerLogOptions{Client: client})

	if !bytes.Equal(rec.Body.Bytes(), want.Bytes()) {
		t.Fatalf("body differs from the concatenated payloads (got %d bytes, want %d)", rec.Body.Len(), want.Len())
	}
	if rec.flushes != 0 {
		t.Fatalf("flushes = %d, want 0 for a non-follow dump", rec.flushes)
	}
	if got := rec.Header().Get("Transfer-Encoding"); got != "" {
		t.Fatalf("transfer-encoding = %q, want unset", got)
	}
}

// TestServeContainerLogsNonFollowAbortKeepsBufferedBytes pins that bytes read
// before an upstream failure are still written ahead of the abort.
func TestServeContainerLogsNonFollowAbortKeepsBufferedBytes(t *testing.T) {
	t.Parallel()

	body := append(dockerLogFrame(1, []byte("before\n")), 1, 0, 0, 0, 0, 0, 0, 9, 'p')
	client, _, shutdown := newLogDaemonClient(t, http.StatusOK, body)
	defer shutdown()

	rec := httptest.NewRecorder()
	func() {
		defer func() {
			if r, ok := recover().(error); !ok || !errors.Is(r, http.ErrAbortHandler) {
				t.Fatalf("recover = %v, want http.ErrAbortHandler", r)
			}
		}()
		ServeContainerLogs(rec, logRequest("/logs"), ContainerLogOptions{Client: client})
	}()
	if got := rec.Body.String(); got != "before\np" {
		t.Fatalf("body = %q, want %q", got, "before\np")
	}
}

// TestServeContainerLogsNonFollowAbortDeliversBytesOverHTTP runs the handler
// behind a real server, where an abort skips net/http's normal completion and
// would drop anything not flushed. The client must get the bytes read before the
// failure and then a transfer error, not a clean 200.
func TestServeContainerLogsNonFollowAbortDeliversBytesOverHTTP(t *testing.T) {
	t.Parallel()

	body := append(dockerLogFrame(1, []byte("before\n")), 1, 0, 0, 0, 0, 0, 0, 9, 'p')
	client, _, shutdown := newLogDaemonClient(t, http.StatusOK, body)
	defer shutdown()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /containers/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		ServeContainerLogs(w, r, ContainerLogOptions{Client: client})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/containers/container-1/logs")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	got, readErr := io.ReadAll(resp.Body)
	if readErr == nil {
		t.Fatalf("read error = nil, want a broken transfer (body %q)", got)
	}
	if !strings.HasPrefix(string(got), "before\n") {
		t.Fatalf("body = %q, want it to start with %q", got, "before\n")
	}
}

// TestLogResponseWriterFollowFlushesQuietLine proves a single buffered line is
// delivered within the flush interval even though the buffer is nowhere near
// full and no further payload arrives.
func TestLogResponseWriterFollowFlushesQuietLine(t *testing.T) {
	t.Parallel()

	rec := &syncFlushRecorder{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 8)}
	lw := newLogResponseWriter(rec, true)
	start := time.Now()
	if err := lw.write([]byte("one line\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	select {
	case <-rec.flushed:
	case <-time.After(10 * logFollowFlushInterval):
		t.Fatal("line was not flushed within the follow interval")
	}
	if elapsed := time.Since(start); elapsed > 5*logFollowFlushInterval {
		t.Fatalf("line took %v, want about %v", elapsed, logFollowFlushInterval)
	}
	if got := rec.bodyString(); got != "one line\n" {
		t.Fatalf("body = %q", got)
	}
	if err := lw.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

type syncFlushRecorder struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
}

func (r *syncFlushRecorder) Flush() {
	r.ResponseRecorder.Flush()
	select {
	case r.flushed <- struct{}{}:
	default:
	}
}

func (r *syncFlushRecorder) bodyString() string { return r.Body.String() }
