// SPDX-License-Identifier: MIT

package adapter

import (
	"bufio"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
)

// StreamLimitRejectionMessage is the body returned when a long-lived adapter
// stream is rejected for want of a free concurrency slot. Matches the
// Docker-proxy stream rejection in internal/server/http.go so a client (or a
// test) can't tell the two rejection paths apart.
const StreamLimitRejectionMessage = "agent busy: too many concurrent streams"

// ContainerLogOptions carries the parts of a container-log request that differ
// between adapters. Everything else about the lifecycle is identical, so it
// lives in ServeContainerLogs.
type ContainerLogOptions struct {
	// Client reads the logs from the daemon.
	Client *docker.Client

	// Admit gates follow-mode streams against the server's shared stream
	// concurrency limit (SPEC 7.3). The nil zero value always admits.
	Admit StreamAdmitter

	// Timestamps asks the daemon to prefix each line with its timestamp.
	// This is the only behavioural difference between the two adapters: the
	// Drydock routes derive it from the request's `timestamps` query
	// parameter, and the generic REST surface has no such parameter, so it
	// always serves lines as the daemon wrote them.
	Timestamps bool
}

const (
	// logWriteBufferSize is how much decoded log text is gathered before it is
	// written to the response. Docker emits roughly one frame per log line, so
	// without it every 80-byte line cost its own write and flush.
	logWriteBufferSize = 32 << 10

	// logFollowFlushInterval bounds how long a follower waits for a line that
	// is sitting in the buffer when the container goes quiet.
	logFollowFlushInterval = 25 * time.Millisecond
)

// logResponseWriter batches decoded log payloads into larger response writes.
// Follow streams add a ticker that flushes whatever is buffered, so a quiet
// container's line still reaches the client within logFollowFlushInterval.
type logResponseWriter struct {
	mu      sync.Mutex
	bw      *bufio.Writer
	flusher http.Flusher
	err     error
	stop    chan struct{}
	done    chan struct{}
}

func newLogResponseWriter(w http.ResponseWriter, follow bool) *logResponseWriter {
	lw := &logResponseWriter{bw: bufio.NewWriterSize(w, logWriteBufferSize)}
	lw.flusher, _ = w.(http.Flusher)
	if follow {
		lw.stop = make(chan struct{})
		lw.done = make(chan struct{})
		go lw.tick()
	}
	return lw
}

func (lw *logResponseWriter) tick() {
	defer close(lw.done)
	t := time.NewTicker(logFollowFlushInterval)
	defer t.Stop()
	for {
		select {
		case <-lw.stop:
			return
		case <-t.C:
			lw.flush()
		}
	}
}

// write copies payload into the buffer, so the decoder may reuse it at once.
func (lw *logResponseWriter) write(payload []byte) error {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	_, err := lw.bw.Write(payload)
	return err
}

// flush pushes buffered bytes to the client. Only follow streams flush the
// connection itself; a non-follow dump leaves that to net/http at handler end.
func (lw *logResponseWriter) flush() {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	if lw.bw.Buffered() == 0 {
		return
	}
	if err := lw.bw.Flush(); err != nil {
		lw.err = err
		return
	}
	if lw.flusher != nil && lw.stop != nil {
		lw.flusher.Flush()
	}
}

// close stops the ticker, if any, flushes what is left and returns the first
// error writing to the client, or nil.
func (lw *logResponseWriter) close() error {
	if lw.stop != nil {
		close(lw.stop)
		<-lw.done
	}
	lw.flush()
	lw.mu.Lock()
	defer lw.mu.Unlock()
	if lw.err != nil {
		return lw.err
	}
	// A write error is sticky in bufio, so an error seen only by write (the
	// buffer filled mid-stream) is still reported here.
	_, err := lw.bw.Write(nil)
	return err
}

// streamLeftOut reports whether a `stdout` or `stderr` query value turns that
// stream off. Anything else, including an absent value, keeps it.
func streamLeftOut(value string) bool {
	return value == "false" || value == "0"
}

// ServeContainerLogs serves an adapter's GET .../containers/{id}/logs. It
// validates `tail` and the `stdout`/`stderr` selection, gates follow-mode
// requests on the shared stream limit, then streams the daemon's response through docker.DecodeContainerLogStream,
// batching payloads into 32 KiB writes. A non-follow dump is written out when
// the buffer fills and once at the end. A follow stream is also flushed every
// 25 ms, so a follower sees a line from a quiet container promptly.
//
// The container ID comes from the request's "id" path value, so the route
// pattern must name it.
func ServeContainerLogs(w http.ResponseWriter, r *http.Request, opts ContainerLogOptions) {
	containerID := r.PathValue("id")
	tail := r.URL.Query().Get("tail")
	since := r.URL.Query().Get("since")
	until := r.URL.Query().Get("until")
	follow := r.URL.Query().Get("follow") == "1" || r.URL.Query().Get("follow") == "true"

	if tail != "" {
		n, err := strconv.Atoi(tail)
		if err != nil || n <= 0 {
			http.Error(w, "invalid tail: must be a positive integer", http.StatusBadRequest)
			return
		}
		tail = strconv.Itoa(n)
	}
	omitStdout := streamLeftOut(r.URL.Query().Get("stdout"))
	omitStderr := streamLeftOut(r.URL.Query().Get("stderr"))
	if omitStdout && omitStderr {
		http.Error(w, "invalid stream selection: stdout and stderr cannot both be false", http.StatusBadRequest)
		return
	}

	// Bound concurrent follow-mode log streams against the shared stream
	// limit (SPEC 7.3), before the daemon call so a rejected follow request
	// costs nothing. Non-follow requests are a single bounded read and are
	// never gated.
	if follow {
		release, ok := opts.Admit.Admit()
		if !ok {
			slog.Warn("concurrent stream limit reached, rejecting log follow", "containerId", containerID)
			http.Error(w, StreamLimitRejectionMessage, http.StatusServiceUnavailable)
			return
		}
		defer release()
	}

	body, err := opts.Client.GetContainerLogs(r.Context(), containerID, docker.LogOptions{
		Tail:       tail,
		Since:      since,
		Until:      until,
		Follow:     follow,
		Timestamps: opts.Timestamps,
		OmitStdout: omitStdout,
		OmitStderr: omitStderr,
	})
	if err != nil {
		http.Error(w, fmt.Sprintf("getting logs: %v", err), docker.StatusCodeForError(err))
		return
	}
	defer body.Close()

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if follow {
		w.Header().Set("Transfer-Encoding", "chunked")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}

	lw := newLogResponseWriter(w, follow)
	err = docker.DecodeContainerLogStream(body, func(_ docker.ContainerLogStream, payload []byte) error {
		return lw.write(payload)
	})
	// Flush before any abort below, so the bytes read before a failure still
	// reach the client as they did when every payload was written directly.
	writeErr := lw.close()
	writeFailed := writeErr != nil
	if err == nil {
		err = writeErr
	}
	if err != nil {
		slog.Debug("log stream ended", "error", err)
		// An upstream failure mid-body would otherwise end the response as a
		// clean, shorter 200. Abort so the client sees a broken transfer. A
		// client that went away or canceled needs nothing.
		if !writeFailed && r.Context().Err() == nil {
			// A non-follow close only fills net/http's own buffer, and an
			// abort skips its normal completion, so push those bytes out.
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			panic(http.ErrAbortHandler)
		}
	}
}
