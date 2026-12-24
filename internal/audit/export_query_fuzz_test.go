// SPDX-License-Identifier: MIT

package audit

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// FuzzServeExportQuery drives ServeExportHTTP through httptest with an
// arbitrary raw query string against a small ring that has wrapped, so the
// limit parameter and every other non-cursor parameter get parsed the way a
// real request parses them. It may not panic. Without a cursor, a limit that
// is not a non-negative integer must answer 400 and nothing else may, and a
// 200 never carries more records than the limit or the ring retains, every
// body line is a JSON record, and the record-count header matches the body.
// With a cursor present the status may be 200, 400 or 409, but the response
// still has to be well formed. Asking twice returns the same status, headers
// and body.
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

	f.Fuzz(func(t *testing.T, rawQuery string) {
		logger, closeLogger, err := New("", 8)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer closeLogger()
		for i := 0; i < 11; i++ {
			logger.APIRequest("agent", http.MethodGet, "/containers/"+strconv.Itoa(i), OutcomeAllowed, 200, 0)
		}
		retained := logger.Stats().Records

		serve := func() *httptest.ResponseRecorder {
			metrics := &exportMetricsRecorder{}
			req := httptest.NewRequest(http.MethodGet, "/_portwing/audit/export", nil)
			req.URL.RawQuery = rawQuery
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

		values, _ := url.ParseQuery(rawQuery)
		_, hasCursor := values["cursor"]
		rawLimit := values.Get("limit")
		limit, limitErr := strconv.Atoi(rawLimit)
		limitBad := rawLimit != "" && (limitErr != nil || limit < 0)

		if !hasCursor {
			switch {
			case limitBad && first.Code != http.StatusBadRequest:
				t.Fatalf("query %q: invalid limit %q answered %d, want 400", rawQuery, rawLimit, first.Code)
			case !limitBad && first.Code != http.StatusOK:
				t.Fatalf("query %q: valid query answered %d, want 200: %s", rawQuery, first.Code, first.Body.String())
			}
		}
		if hasCursor && limitBad && first.Code == http.StatusOK {
			t.Fatalf("query %q: invalid limit %q answered 200", rawQuery, rawLimit)
		}

		if first.Code == http.StatusOK {
			if got := first.Header().Get("Content-Type"); got != "application/x-ndjson" {
				t.Fatalf("query %q: content type %q", rawQuery, got)
			}
			lines := 0
			scanner := bufio.NewScanner(strings.NewReader(first.Body.String()))
			scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
			for scanner.Scan() {
				var rec Record
				if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
					t.Fatalf("query %q: body line %d is not a JSON record: %v", rawQuery, lines, err)
				}
				lines++
			}
			if err := scanner.Err(); err != nil {
				t.Fatalf("query %q: scan body: %v", rawQuery, err)
			}
			if count := first.Header().Get("X-Portwing-Record-Count"); count != strconv.Itoa(lines) {
				t.Fatalf("query %q: record count header %q, body has %d lines", rawQuery, count, lines)
			}
			if lines > retained {
				t.Fatalf("query %q: %d records exceeds the %d retained", rawQuery, lines, retained)
			}
			if rawLimit != "" && limit > 0 && lines > limit {
				t.Fatalf("query %q: %d records exceeds limit %d", rawQuery, lines, limit)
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
