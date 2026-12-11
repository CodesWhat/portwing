// SPDX-License-Identifier: MIT

package adapter

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
)

// countingResponseWriter discards the body but counts Write and Flush calls,
// standing in for the per-chunk cost of a real connection.
type countingResponseWriter struct {
	header  http.Header
	writes  int
	flushes int
	bytes   int
}

func (w *countingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *countingResponseWriter) Write(p []byte) (int, error) {
	w.writes++
	w.bytes += len(p)
	return len(p), nil
}

func (w *countingResponseWriter) WriteHeader(int) {}
func (w *countingResponseWriter) Flush()          { w.flushes++ }

func BenchmarkServeContainerLogsNonFollowSmallFrames(b *testing.B) {
	line := []byte(strings.Repeat("x", 79) + "\n")
	var body bytes.Buffer
	for i := range 100_000 {
		st := byte(1)
		if i%10 == 9 {
			st = 2
		}
		body.Write(dockerLogFrame(st, line))
	}
	client, _, shutdown := newLogDaemonClient(b, http.StatusOK, body.Bytes())
	defer shutdown()

	b.ReportAllocs()
	var w *countingResponseWriter
	for b.Loop() {
		w = &countingResponseWriter{}
		ServeContainerLogs(w, logRequest("/logs"), ContainerLogOptions{Client: client})
		if w.bytes != 100_000*80 {
			b.Fatalf("bytes = %d", w.bytes)
		}
	}
	b.ReportMetric(float64(w.writes), "writes/op")
	b.ReportMetric(float64(w.flushes), "flushes/op")
}
