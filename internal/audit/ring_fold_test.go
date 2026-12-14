// SPDX-License-Identifier: MIT

package audit

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// refWatermarkRing extends the linear-scan reference with the export watermark:
// a fold only lands in a record whose cursor is above it.
type refWatermarkRing struct {
	refRing
	exported uint64
}

func (m *refWatermarkRing) push(r Record) {
	if isPreAuthDenial(r) && preAuthBudget(m.capacity) > 0 {
		for i := len(m.recs) - 1; i >= 0; i-- {
			rec := &m.recs[i]
			if r.Time.Sub(rec.Time) >= preAuthCoalesceWindow {
				break
			}
			if isPreAuthDenial(*rec) && sameDenial(*rec, r) {
				if rec.Cursor <= m.exported {
					break
				}
				if rec.Count == 0 {
					rec.Count = 1
				}
				rec.Count++
				return
			}
		}
		m.insertNoFold(r)
		return
	}
	m.refRing.push(r)
}

// insertNoFold applies the budget and wrap rules of refRing.push without the
// coalescing scan.
func (m *refWatermarkRing) insertNoFold(r Record) {
	budget := preAuthBudget(m.capacity)
	n := 0
	for _, rec := range m.recs {
		if isPreAuthDenial(rec) {
			n++
		}
	}
	if n >= budget {
		for i, rec := range m.recs {
			if isPreAuthDenial(rec) {
				m.recs = append(m.recs[:i], m.recs[i+1:]...)
				break
			}
		}
	}
	if len(m.recs) == m.capacity {
		m.recs = m.recs[1:]
	}
	m.next++
	r.Cursor = m.next
	m.recs = append(m.recs, r)
}

func (m *refWatermarkRing) export(after uint64, limit int) {
	n := 0
	for _, rec := range m.recs {
		if rec.Cursor <= after {
			continue
		}
		if rec.Cursor > m.exported {
			m.exported = rec.Cursor
		}
		n++
		if limit > 0 && n >= limit {
			break
		}
	}
}

// checkIndex verifies byDenial holds exactly the newest stored pre-auth record
// of each identity, which is what a newest-first linear scan would find.
func checkIndex(t *testing.T, rb *ring, label string) {
	t.Helper()
	want := map[denialKey]int{}
	for i, slot := 0, rb.first; i < rb.size && slot >= 0; i, slot = i+1, rb.next[slot] {
		if isPreAuthDenial(rb.buf[slot]) {
			want[keyOf(&rb.buf[slot])] = slot
		}
	}
	if len(want) != len(rb.byDenial) {
		t.Fatalf("%s: index has %d entries, scan finds %d", label, len(rb.byDenial), len(want))
	}
	for k, slot := range want {
		if got, ok := rb.byDenial[k]; !ok || got != slot {
			t.Fatalf("%s: index slot for %+v = %d (present %v), scan finds %d", label, k, got, ok, slot)
		}
	}
}

// The index must never diverge from a linear scan, with exports moving the
// watermark, repeated identities, window expiry, budget eviction and wrap.
func TestRingFoldIndexMatchesLinearScan(t *testing.T) {
	t.Parallel()
	for _, capacity := range []int{1, 4, 5, 8, 16, 64} {
		rng := rand.New(rand.NewSource(int64(1000 + capacity)))
		rb := newRing(capacity)
		ref := &refWatermarkRing{refRing: refRing{capacity: capacity}}
		now := preAuthTestEpoch
		for step := 0; step < 6000; step++ {
			now = now.Add(time.Duration(rng.Intn(3000)) * time.Millisecond)
			var r Record
			switch rng.Intn(6) {
			case 0:
				r = privilegedRecord(now, step)
			case 1, 2:
				r = preAuthDenial(now, fmt.Sprintf("src-%d", rng.Intn(3)), "/same")
			case 3:
				r = preAuthDenial(now, "src-0", "/same")
				r.Status = 400 + rng.Intn(2)
				r.Budgeted = rng.Intn(2) == 0
			case 4:
				// Same identity fields as a pre-auth denial but authenticated,
				// so it must neither fold nor block a fold.
				r = Record{Time: now, Event: EventAPIRequest, Actor: "src-0", Method: "GET", Path: "/same", Outcome: OutcomeDenied, KeyID: fmt.Sprintf("k%d", rng.Intn(2))}
			default:
				r = preAuthDenial(now, fmt.Sprintf("src-%d", step), "/x")
			}
			rb.push(r)
			ref.push(r)
			if rng.Intn(5) == 0 {
				after := uint64(0)
				if ref.next > 3 {
					after = ref.next - uint64(rng.Intn(4))
				}
				limit := rng.Intn(3)
				rb.exportAfterChecked(after, limit, false)
				ref.export(after, limit)
			}

			got, _, latest := rb.recordsAfter(0, 0)
			if len(got) != len(ref.recs) || latest != ref.next {
				t.Fatalf("cap %d step %d: %d records latest %d, reference %d/%d", capacity, step, len(got), latest, len(ref.recs), ref.next)
			}
			for i := range got {
				if got[i] != ref.recs[i] {
					t.Fatalf("cap %d step %d: record %d = %+v, reference %+v", capacity, step, i, got[i], ref.recs[i])
				}
			}
			if rb.exported != ref.exported {
				t.Fatalf("cap %d step %d: watermark %d, reference %d", capacity, step, rb.exported, ref.exported)
			}
			checkIndex(t, rb, fmt.Sprintf("cap %d step %d", capacity, step))
		}
	}
}

func sumCounts(recs []Record) int {
	total := 0
	for _, r := range recs {
		if r.Count == 0 {
			total++
		} else {
			total += r.Count
		}
	}
	return total
}

// Export a page, add more identical denials, export the next page: counts add
// up to the number of denials.
func TestExportCountsSumAcrossPages(t *testing.T) {
	t.Parallel()
	logger, cleanup, err := New("", 16)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	const first, second, third = 5, 7, 3
	for i := 0; i < first; i++ {
		logger.AuthFailure("203.0.113.9", "GET", "/_portwing/info")
	}
	page1, stats := logger.RecordsAfter(0, 0)
	if sumCounts(page1) != first {
		t.Fatalf("page 1 sum = %d, want %d", sumCounts(page1), first)
	}
	for i := 0; i < second; i++ {
		logger.AuthFailure("203.0.113.9", "GET", "/_portwing/info")
	}
	page2, _ := logger.RecordsAfter(stats.LatestCursor, 0)
	if len(page2) != 1 || sumCounts(page2) != second {
		t.Fatalf("page 2 = %+v, want one record standing for %d", page2, second)
	}
	// An exporter paging over HTTP sees the next batch the same way.
	for i := 0; i < third; i++ {
		logger.AuthFailure("203.0.113.9", "GET", "/_portwing/info")
	}
	rr := httptest.NewRecorder()
	ServeExportHTTP(rr, httptest.NewRequest(http.MethodGet, "/x?cursor="+FormatCursor(stats.Epoch, page2[0].Cursor), nil), logger, nil)
	if rr.Code != http.StatusOK || rr.Header().Get("X-Portwing-Record-Count") != "1" {
		t.Fatalf("page 3 status %d count %q", rr.Code, rr.Header().Get("X-Portwing-Record-Count"))
	}
	var rec Record
	if err := json.Unmarshal(rr.Body.Bytes(), &rec); err != nil || sumCounts([]Record{rec}) != third {
		t.Fatalf("page 3 record %+v err %v, want a count standing for %d", rec, err, third)
	}
}

// A record no export has returned still folds, and one an export returned is
// left alone.
func TestFoldStillHappensBeforeExport(t *testing.T) {
	t.Parallel()
	rb := newRing(16)
	d := preAuthDenial(preAuthTestEpoch, "a", "/a")
	rb.push(d)
	rb.push(d)
	rb.push(d)
	if recs := rb.records(0); len(recs) != 1 || recs[0].Count != 3 {
		t.Fatalf("records = %+v, want one with count 3", recs)
	}
	recs, _, _ := rb.exportAfterChecked(0, 0, false)
	if len(recs) != 1 || recs[0].Count != 3 {
		t.Fatalf("export = %+v", recs)
	}
	rb.push(d)
	all := rb.records(0)
	if len(all) != 2 {
		t.Fatalf("records after export = %d, want a new one", len(all))
	}
	// Newest first: the new record, then the exported one, untouched.
	if all[0].Count != 0 || all[1].Count != 3 {
		t.Fatalf("counts = %d, %d; want 0 (one denial) and 3", all[0].Count, all[1].Count)
	}
	// The new record is unexported, so it folds again.
	rb.push(d)
	if got := rb.records(0)[0].Count; got != 2 {
		t.Fatalf("new record count = %d, want 2", got)
	}
}

// With the watermark in play a new record still obeys the pre-auth budget.
func TestExportedRecordsRespectBudget(t *testing.T) {
	t.Parallel()
	rb := newRing(8) // budget 2
	d := preAuthDenial(preAuthTestEpoch, "a", "/a")
	for i := 0; i < 10; i++ {
		rb.push(d)
		rb.exportAfterChecked(0, 0, false)
	}
	if preAuth, _ := countPreAuth(rb.records(0)); preAuth != 2 || rb.preAuth != 2 {
		t.Fatalf("pre-auth records = %d (tally %d), want 2", preAuth, rb.preAuth)
	}
	checkIndex(t, rb, "budget")
}

// BenchmarkRingFold times a push of a denial with no match and one that folds,
// with many distinct identities inside the window. Cost must stay flat from 256
// to 65536 slots.
func BenchmarkRingFold(b *testing.B) {
	for _, capacity := range []int{256, 65536} {
		setup := func() *ring {
			rb := newRing(capacity)
			for i := 0; i < capacity; i++ {
				rb.push(privilegedRecord(preAuthTestEpoch, i))
			}
			for i := 0; i < preAuthBudget(capacity); i++ {
				rb.push(preAuthDenial(preAuthTestEpoch, fmt.Sprintf("seed-%d", i), "/x"))
			}
			return rb
		}
		b.Run(fmt.Sprintf("miss/size=%d", capacity), func(b *testing.B) {
			rb := setup()
			recs := make([]Record, b.N)
			for i := range recs {
				recs[i] = preAuthDenial(preAuthTestEpoch, fmt.Sprintf("miss-%d", i), "/x")
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rb.push(recs[i])
			}
		})
		b.Run(fmt.Sprintf("hit/size=%d", capacity), func(b *testing.B) {
			rb := setup()
			d := preAuthDenial(preAuthTestEpoch, fmt.Sprintf("seed-%d", preAuthBudget(capacity)-1), "/x")
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rb.push(d)
			}
		})
	}
}

// An export answered 409 delivers nothing, so it must not freeze the records it
// would have returned: a later identical denial still folds into its record.
func TestRejectedExportDoesNotFreezeRecords(t *testing.T) {
	t.Parallel()
	logger, cleanup, err := New("", 8)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	for i := 0; i < 12; i++ {
		logger.APIRequest("10.0.0.1", "POST", fmt.Sprintf("/containers/%d/restart", i), OutcomeAllowed, 204, 1)
	}
	logger.AuthFailure("203.0.113.9", "GET", "/_portwing/info")
	stats := logger.Stats()
	if stats.OldestCursor < 3 {
		t.Fatalf("oldest cursor %d: the ring never wrapped, so the cursor below can't be stale", stats.OldestCursor)
	}

	rr := httptest.NewRecorder()
	ServeExportHTTP(rr, httptest.NewRequest(http.MethodGet, "/x?cursor="+FormatCursor(stats.Epoch, 1), nil), logger, nil)
	if rr.Code != http.StatusConflict {
		t.Fatalf("stale cursor: status %d, want 409", rr.Code)
	}
	rr = httptest.NewRecorder()
	ServeExportHTTP(rr, httptest.NewRequest(http.MethodGet, "/x?cursor="+FormatCursor(stats.Epoch, stats.LatestCursor+5), nil), logger, nil)
	if rr.Code != http.StatusConflict {
		t.Fatalf("cursor ahead of the buffer: status %d, want 409", rr.Code)
	}

	logger.AuthFailure("203.0.113.9", "GET", "/_portwing/info")
	denials := authFailures(logger)
	if len(denials) != 1 || sumCounts(denials) != 2 {
		t.Fatalf("denials = %+v, want one record standing for 2 after the rejected exports", denials)
	}

	// A delivered export does freeze them, as before.
	rr = httptest.NewRecorder()
	ServeExportHTTP(rr, httptest.NewRequest(http.MethodGet, "/x?cursor="+FormatCursor(stats.Epoch, stats.OldestCursor-1), nil), logger, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("in-window cursor: status %d, want 200", rr.Code)
	}
	logger.AuthFailure("203.0.113.9", "GET", "/_portwing/info")
	if got := len(authFailures(logger)); got != 2 {
		t.Fatalf("denial records after a delivered export = %d, want a new record", got)
	}
}

func authFailures(logger *Logger) []Record {
	var out []Record
	for _, rec := range logger.Records(0) {
		if rec.Event == EventAuthFailure {
			out = append(out, rec)
		}
	}
	return out
}

// sameDenial reports whether a and b share a denial identity.
func sameDenial(a, b Record) bool { return keyOf(&a) == keyOf(&b) }
