// SPDX-License-Identifier: MIT

package audit

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// exportQueryMetrics counts the export outcomes. It is declared here and not
// shared with the other tests: ClusterFuzzLite builds this file alone.
type exportQueryMetrics struct{ successes, errors int }

func (m *exportQueryMetrics) IncAuditExport(success bool) {
	if success {
		m.successes++
		return
	}
	m.errors++
}

func (m *exportQueryMetrics) SetAuditState(int, int, bool) {}

// exportQueryCursor is the cursor grammar, written apart from parseCursor: an
// optional non-empty epoch and a dot, then decimal digits.
var exportQueryCursor = regexp.MustCompile(`(?s)^(?:(.*)(\.))?([0-9]+)$`)

// FuzzServeExportQuery drives ServeExportHTTP through httptest with an
// arbitrary raw query string against a small ring that has wrapped, so the
// limit, the cursor and every other parameter get parsed the way a real request
// parses them. "EPOCH" in the query stands for the logger's buffer generation,
// which is random, so a cursor can reach the retained window.
//
// The status is fixed by the query: 400 for a cursor that does not parse or a
// limit that is not a non-negative integer, 409 for a cursor of another
// generation or outside the retained window, and 200 otherwise. A 200 holds
// exactly the records after the cursor, oldest first, up to the limit (absent
// or 0 means all), every body line is a JSON record, and the record-count
// header matches the body. Asking twice returns the same status, headers and
// body.
func FuzzServeExportQuery(f *testing.F) {
	f.Add("")
	f.Add("limit=1")
	f.Add("limit=0")
	f.Add("limit=3&limit=1")
	f.Add("limit=8")
	f.Add("limit=9999999999")
	f.Add("limit=9223372036854775807")
	f.Add("limit=9223372036854775808")
	f.Add("limit=-1")
	f.Add("limit=+2")
	f.Add("limit=%202")
	f.Add("limit=1.5")
	f.Add("limit=0x10")
	f.Add("limit=")
	f.Add("limit")
	f.Add("limit=abc&format=json&pretty=1")
	f.Add("limit=%zz")
	f.Add("limit=2;limit=1")
	f.Add("cursor=0&limit=2")
	f.Add("cursor=bad.cursor&limit=2")
	f.Add("limit=3&cursor=")
	f.Add("%00=%00&limit=%00")
	f.Add("cursor=EPOCH.0")
	f.Add("cursor=EPOCH.2")
	f.Add("cursor=EPOCH.3")
	f.Add("cursor=EPOCH.3&limit=2")
	f.Add("cursor=EPOCH.7&limit=0")
	f.Add("cursor=EPOCH.9&limit=8")
	f.Add("cursor=EPOCH.11")
	f.Add("cursor=EPOCH.12")
	f.Add("cursor=EPOCH.18446744073709551615")
	f.Add("cursor=EPOCH.18446744073709551616")
	f.Add("cursor=.4")
	f.Add("cursor=4")
	f.Add("cursor=xEPOCH.4")
	f.Add("cursor=EPOCH.4&cursor=bad")

	f.Fuzz(func(t *testing.T, rawQuery string) {
		logger, closeLogger, err := New("", 8)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer closeLogger()
		// Eleven records in a ring of eight: cursors 4 to 11 are retained.
		const capacity, pushed, oldest = 8, 11, 4
		for i := 0; i < pushed; i++ {
			logger.APIRequest("agent", http.MethodGet, "/containers/"+strconv.Itoa(i), OutcomeAllowed, 200, 0)
		}
		epoch := logger.Stats().Epoch
		query := strings.ReplaceAll(rawQuery, "EPOCH", epoch)

		serve := func() *httptest.ResponseRecorder {
			metrics := &exportQueryMetrics{}
			req := httptest.NewRequest(http.MethodGet, "/_portwing/audit/export", nil)
			req.URL.RawQuery = query
			rr := httptest.NewRecorder()
			ServeExportHTTP(rr, req, logger, metrics)
			switch rr.Code {
			case http.StatusOK:
				if metrics.successes != 1 || metrics.errors != 0 {
					t.Fatalf("query %q: 200 with metrics successes:%d errors:%d", rawQuery, metrics.successes, metrics.errors)
				}
			case http.StatusBadRequest, http.StatusConflict:
				if metrics.successes != 0 || metrics.errors != 1 {
					t.Fatalf("query %q: %d with metrics successes:%d errors:%d", rawQuery, rr.Code, metrics.successes, metrics.errors)
				}
			default:
				t.Fatalf("query %q: unexpected status %d", rawQuery, rr.Code)
			}
			return rr
		}

		first := serve()

		values, _ := url.ParseQuery(query)
		rawLimit := values.Get("limit")
		limit, limitErr := strconv.Atoi(rawLimit)
		limitBad := rawLimit != "" && (limitErr != nil || limit < 0)

		wantStatus, after := http.StatusOK, uint64(0)
		if cursors, ok := values["cursor"]; ok {
			m := exportQueryCursor.FindStringSubmatch(cursors[0])
			var seq uint64
			parsed := m != nil && (m[2] == "" || m[1] != "")
			if parsed {
				var seqErr error
				seq, seqErr = strconv.ParseUint(m[3], 10, 64)
				parsed = seqErr == nil
			}
			switch {
			case !parsed:
				wantStatus = http.StatusBadRequest
			case m[1] != epoch || seq < oldest-1 || seq > pushed:
				wantStatus = http.StatusConflict
			default:
				after = seq
			}
		}
		// A cursor that does not parse is refused first, then a bad limit, and
		// only then the generation and window.
		if limitBad {
			wantStatus = http.StatusBadRequest
		}
		if first.Code != wantStatus {
			t.Fatalf("query %q answered %d, want %d: %s", query, first.Code, wantStatus, first.Body.String())
		}

		if first.Code == http.StatusOK {
			if got := first.Header().Get("Content-Type"); got != "application/x-ndjson" {
				t.Fatalf("query %q: content type %q", query, got)
			}
			next := max(after, oldest-1)
			want := pushed - int(next)
			if rawLimit != "" && limit > 0 {
				want = min(want, limit)
			}
			lines := 0
			scanner := bufio.NewScanner(strings.NewReader(first.Body.String()))
			scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
			for scanner.Scan() {
				var rec Record
				if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
					t.Fatalf("query %q: body line %d is not a JSON record: %v", query, lines, err)
				}
				next++
				if rec.Cursor != next {
					t.Fatalf("query %q: line %d has cursor %d, want %d", query, lines, rec.Cursor, next)
				}
				lines++
			}
			if err := scanner.Err(); err != nil {
				t.Fatalf("query %q: scan body: %v", query, err)
			}
			if count := first.Header().Get("X-Portwing-Record-Count"); count != strconv.Itoa(lines) {
				t.Fatalf("query %q: record count header %q, body has %d lines", query, count, lines)
			}
			if lines != want {
				t.Fatalf("query %q: %d records, want %d", query, lines, want)
			}
		}

		second := serve()
		if second.Code != first.Code || second.Body.String() != first.Body.String() {
			t.Fatalf("query %q: repeat differs: %d %q vs %d %q", rawQuery, first.Code, first.Body.String(), second.Code, second.Body.String())
		}
		for _, h := range []string{"Content-Type", "X-Portwing-Next-Cursor", "X-Portwing-Record-Count", "X-Portwing-Oldest-Cursor", "X-Portwing-Latest-Cursor"} {
			if first.Header().Get(h) != second.Header().Get(h) {
				t.Fatalf("query %q: header %s differs on repeat: %q vs %q", rawQuery, h, first.Header().Get(h), second.Header().Get(h))
			}
		}
	})
}
