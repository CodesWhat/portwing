// SPDX-License-Identifier: MIT

package edge

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// flushFailWriter is a ResponseWriter whose FlushError fails.
type flushFailWriter struct {
	*httptest.ResponseRecorder
	err error
}

func (w flushFailWriter) FlushError() error { return w.err }

// The ops listener's write-deadline wrapper has to hand a flush failure on to
// http.ResponseController callers, not turn it into success.
func TestDeadlineResponseWriterFlushErrorReportsFailure(t *testing.T) {
	t.Parallel()
	want := errors.New("client gone")
	var got error
	handler := renewWriteDeadline(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		got = http.NewResponseController(w).Flush()
	}), func() time.Duration { return time.Second })
	handler.ServeHTTP(flushFailWriter{ResponseRecorder: httptest.NewRecorder(), err: want}, httptest.NewRequest(http.MethodGet, "/", nil))
	if !errors.Is(got, want) {
		t.Fatalf("Flush through the wrapper = %v, want %v", got, want)
	}

	got = errors.New("unset")
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if got != nil {
		t.Fatalf("Flush on a healthy writer = %v, want nil", got)
	}
}
