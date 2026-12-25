// SPDX-License-Identifier: MIT

package audit

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A ring with no slots has no oldest record to read a cursor from.
func TestStatsOfAZeroCapacityRing(t *testing.T) {
	t.Parallel()
	records, capacity, oldest, latest := newRing(0).stats()
	if records != 0 || capacity != 0 || oldest != 0 || latest != 0 {
		t.Fatalf("stats() = %d, %d, %d, %d, want all zero", records, capacity, oldest, latest)
	}
}

func TestLoggerCloseRunsCloserOnce(t *testing.T) {
	t.Parallel()
	calls := 0
	l := &Logger{closer: func() { calls++ }}
	l.Close()
	if calls != 1 {
		t.Fatalf("closer calls = %d, want 1", calls)
	}
	// A zero Logger has no closer and must not panic.
	(&Logger{}).Close()
}

// A logger with a sink and no ring still writes the enrollment line.
func TestEnrollmentWritesSinkWithoutRing(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "audit.log")
	logger, cleanup, err := New(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	logger.Enrollment("10.0.0.9", "key-9", OutcomeAllowed)
	cleanup()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"event":"` + EventEnrollment + `"`, `"key_id":"key-9"`, `"outcome":"` + OutcomeAllowed + `"`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("sink line %q missing %s", data, want)
		}
	}
}

// A logger with neither sink nor ring drops the call without panicking.
func TestEnrollmentNoSinkNoRingIsNoop(t *testing.T) {
	t.Parallel()
	(&Logger{}).Enrollment("a", "k", OutcomeDenied)
}

func TestRetainedDisplayTruncatesWithoutRuneStart(t *testing.T) {
	t.Parallel()
	// Nothing but continuation bytes: the walk back reaches index 0 and must
	// stop there instead of slicing with -1.
	got := retainedDisplay(strings.Repeat("\x80", 40), 20)
	if got != "[truncated]" {
		t.Fatalf("retainedDisplay = %q, want just the marker", got)
	}
}

func TestServeExportHTTPAcceptsZeroLimit(t *testing.T) {
	t.Parallel()
	logger := newExportTestLogger(t, 8)
	for i := 0; i < 3; i++ {
		logger.ring.push(privilegedRecord(preAuthTestEpoch, i))
	}
	rr := httptest.NewRecorder()
	ServeExportHTTP(rr, httptest.NewRequest(http.MethodGet, "/_portwing/audit/export?limit=0", nil), logger, &exportMetricsRecorder{})
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	if got := rr.Header().Get("X-Portwing-Record-Count"); got != "3" {
		t.Fatalf("record count = %q, want 3 (limit=0 means no cap)", got)
	}
}

// A cursor one behind the oldest retained record has missed nothing, so it is
// served; one further back has lost records and is a conflict.
func TestServeExportHTTPCursorJustBehindOldestIsServed(t *testing.T) {
	t.Parallel()
	logger := newExportTestLogger(t, 3)
	for i := 0; i < 5; i++ { // cursors 1..5, ring retains 3..5
		logger.ring.push(privilegedRecord(preAuthTestEpoch, i))
	}
	epoch := logger.Stats().Epoch

	rr := httptest.NewRecorder()
	url := "/_portwing/audit/export?cursor=" + FormatCursor(epoch, 2)
	ServeExportHTTP(rr, httptest.NewRequest(http.MethodGet, url, nil), logger, &exportMetricsRecorder{})
	if rr.Code != http.StatusOK {
		t.Fatalf("cursor 2 status = %d, want 200", rr.Code)
	}
	if got := rr.Header().Get("X-Portwing-Record-Count"); got != "3" {
		t.Fatalf("record count = %q, want 3", got)
	}

	rr = httptest.NewRecorder()
	url = "/_portwing/audit/export?cursor=" + FormatCursor(epoch, 1)
	ServeExportHTTP(rr, httptest.NewRequest(http.MethodGet, url, nil), logger, &exportMetricsRecorder{})
	if rr.Code != http.StatusConflict {
		t.Fatalf("cursor 1 status = %d, want 409", rr.Code)
	}
}

// An empty ring has no oldest cursor, so a same-generation cursor against it
// is served an empty page instead of being called stale.
func TestServeExportHTTPCursorOnEmptyRingIsServed(t *testing.T) {
	t.Parallel()
	logger := newExportTestLogger(t, 4)
	epoch := logger.Stats().Epoch

	rr := httptest.NewRecorder()
	url := "/_portwing/audit/export?cursor=" + FormatCursor(epoch, 0)
	ServeExportHTTP(rr, httptest.NewRequest(http.MethodGet, url, nil), logger, &exportMetricsRecorder{})
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	if got := rr.Header().Get("X-Portwing-Record-Count"); got != "0" {
		t.Fatalf("record count = %q, want 0", got)
	}
}

// An empty ring reports a zero oldest cursor and does not index the slot table.
func TestRingStatsEmptyHasNoOldestCursor(t *testing.T) {
	t.Parallel()
	logger := newExportTestLogger(t, 4)
	if s := logger.Stats(); s.Records != 0 || s.OldestCursor != 0 || s.LatestCursor != 0 {
		t.Fatalf("empty stats = %+v, want zero records and cursors", s)
	}
	logger.ring.push(privilegedRecord(preAuthTestEpoch, 0))
	if s := logger.Stats(); s.Records != 1 || s.OldestCursor != 1 || s.LatestCursor != 1 {
		t.Fatalf("one-record stats = %+v, want oldest=latest=1", s)
	}
}

// A cursor that starts with the epoch separator has an empty epoch, which is
// rejected with the bare syntax error before the sequence is parsed. The
// sequence part is a valid number, so only the empty-epoch check can refuse it.
func TestParseCursorRejectsLeadingSeparatorWithSyntaxError(t *testing.T) {
	t.Parallel()
	epoch, seq, err := parseCursor(".5")
	if !errors.Is(err, strconv.ErrSyntax) {
		t.Fatalf("err = %#v, want strconv.ErrSyntax", err)
	}
	// ParseUint wraps the same sentinel in a NumError; the empty-epoch check
	// returns it bare.
	var numErr *strconv.NumError
	if errors.As(err, &numErr) {
		t.Fatalf("err = %#v came from ParseUint, want the empty-epoch rejection", err)
	}
	if epoch != "" || seq != 0 {
		t.Fatalf("got (%q, %d), want empty epoch and zero sequence", epoch, seq)
	}
}
