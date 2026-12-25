// SPDX-License-Identifier: MIT

package audit

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var preAuthTestEpoch = time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)

// preAuthDenial is an auth_failure record at t from actor for path.
func preAuthDenial(at time.Time, actor, path string) Record {
	return Record{Time: at, Event: EventAuthFailure, Actor: actor, Method: "GET", Path: path, Outcome: OutcomeDenied}
}

// privilegedRecord is an authenticated api_request, the kind a flood must not evict.
func privilegedRecord(at time.Time, n int) Record {
	return Record{Time: at, Event: EventAPIRequest, Actor: "10.0.0.1", Method: "POST",
		Path: fmt.Sprintf("/containers/%d/restart", n), Outcome: OutcomeAllowed, Status: 204, KeyID: "key-1"}
}

func countPreAuth(recs []Record) (preAuth, privileged int) {
	for _, r := range recs {
		if isPreAuthDenial(r) {
			preAuth++
		} else {
			privileged++
		}
	}
	return preAuth, privileged
}

// A flood of distinct pre-auth denials fills the ring only up to its quarter
// budget, so privileged records that fit in the rest are never evicted.
func TestRingPreAuthFloodCannotEvictPrivilegedRecords(t *testing.T) {
	t.Parallel()
	const capacity = 256
	logger, cleanup, err := New("", capacity)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	const privileged = 150
	for i := 0; i < privileged; i++ {
		logger.ring.push(privilegedRecord(preAuthTestEpoch, i))
	}
	for i := 0; i < 5000; i++ {
		// Distinct sources, so none of them coalesce.
		logger.AuthFailure(fmt.Sprintf("198.51.100.%d:%d", i%250, i), "GET", "/_portwing/info")
	}

	recs := logger.Records(0)
	preAuth, kept := countPreAuth(recs)
	if kept != privileged {
		t.Fatalf("privileged records kept = %d, want all %d", kept, privileged)
	}
	if want := preAuthBudget(capacity); preAuth != want {
		t.Fatalf("pre-auth records = %d, want exactly the budget %d", preAuth, want)
	}
	if got := logger.ring.preAuth; got != preAuth {
		t.Fatalf("ring pre-auth tally = %d, want %d", got, preAuth)
	}
}

// With the ring already full of privileged records, a flood may displace only
// the oldest quarter of them. The newest three quarters stay.
func TestRingPreAuthFloodOnFullRingCostsAtMostOneQuarter(t *testing.T) {
	t.Parallel()
	const capacity = 256
	rb := newRing(capacity)
	for i := 0; i < capacity; i++ {
		rb.push(privilegedRecord(preAuthTestEpoch, i))
	}
	for i := 0; i < 2000; i++ {
		rb.push(preAuthDenial(preAuthTestEpoch, fmt.Sprintf("src-%d", i), "/x"))
	}

	recs := rb.records(0) // newest first
	preAuth, privileged := countPreAuth(recs)
	budget := preAuthBudget(capacity)
	if preAuth != budget {
		t.Fatalf("pre-auth = %d, want %d", preAuth, budget)
	}
	if privileged != capacity-budget {
		t.Fatalf("privileged = %d, want %d", privileged, capacity-budget)
	}
	// The survivors are the newest privileged records, in order.
	next := capacity - 1
	for _, r := range recs {
		if isPreAuthDenial(r) {
			continue
		}
		if want := fmt.Sprintf("/containers/%d/restart", next); r.Path != want {
			t.Fatalf("privileged survivor %q, want %q", r.Path, want)
		}
		next--
	}
}

// The budget drops the oldest pre-auth record first and leaves the ring
// ordered by cursor.
func TestRingPreAuthBudgetEvictsOldestPreAuthFirst(t *testing.T) {
	t.Parallel()
	rb := newRing(8) // budget 2
	rb.push(preAuthDenial(preAuthTestEpoch, "a", "/1"))
	rb.push(privilegedRecord(preAuthTestEpoch, 1))
	rb.push(preAuthDenial(preAuthTestEpoch, "b", "/2"))
	rb.push(privilegedRecord(preAuthTestEpoch, 2))
	rb.push(preAuthDenial(preAuthTestEpoch, "c", "/3")) // over budget: "a" goes

	recs, oldest, latest := rb.recordsAfter(0, 0)
	var got []string
	for _, r := range recs {
		if isPreAuthDenial(r) {
			got = append(got, r.Actor)
		} else {
			got = append(got, r.Path)
		}
	}
	want := []string{"/containers/1/restart", "b", "/containers/2/restart", "c"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("ring = %v, want %v", got, want)
	}
	if oldest != 2 || latest != 5 {
		t.Fatalf("window = %d..%d, want 2..5", oldest, latest)
	}
	for i := 1; i < len(recs); i++ {
		if recs[i].Cursor <= recs[i-1].Cursor {
			t.Fatalf("cursors out of order: %d then %d", recs[i-1].Cursor, recs[i].Cursor)
		}
	}
}

// A flood of denied enrollment attempts (wrong or spent credential, refused
// transport) is budgeted and coalesced like any other pre-auth denial, so it
// can't push out control records, while a successful enrollment is kept.
func TestRingDeniedEnrollmentFloodCannotEvictPrivilegedRecords(t *testing.T) {
	t.Parallel()
	const capacity = 256
	logger, cleanup, err := New("", capacity)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	const privileged = 150
	for i := 0; i < privileged; i++ {
		logger.ring.push(privilegedRecord(preAuthTestEpoch, i))
	}
	logger.Enrollment("192.0.2.1", "key-new", OutcomeAllowed)
	for i := 0; i < 5000; i++ {
		// Distinct sources, so none of them coalesce.
		logger.Enrollment(fmt.Sprintf("198.51.100.%d:%d", i%250, i), "", OutcomeDenied)
	}

	recs := logger.Records(0)
	preAuth, kept := countPreAuth(recs)
	if kept != privileged+1 {
		t.Fatalf("privileged records kept = %d, want all %d, including the successful enrollment", kept, privileged+1)
	}
	if want := preAuthBudget(capacity); preAuth != want {
		t.Fatalf("denied enrollment records = %d, want exactly the budget %d", preAuth, want)
	}

	// One source repeating the same refusal folds into one record.
	rb := newRing(16)
	for i := 0; i < 4; i++ {
		rb.push(Record{Time: preAuthTestEpoch.Add(time.Duration(i) * time.Second), Event: EventEnrollment, Actor: "203.0.113.9", Outcome: OutcomeDenied})
	}
	if got := rb.records(0); len(got) != 1 || got[0].Count != 4 {
		t.Fatalf("repeated denied enrollment = %+v, want one record with count 4", got)
	}
}

func TestRingPreAuthCoalescesSameReasonSourceAndRoute(t *testing.T) {
	t.Parallel()
	rb := newRing(16)
	rb.push(preAuthDenial(preAuthTestEpoch, "203.0.113.9", "/_portwing/info"))
	for i := 1; i <= 4; i++ {
		rb.push(preAuthDenial(preAuthTestEpoch.Add(time.Duration(i)*time.Second), "203.0.113.9", "/_portwing/info"))
	}
	recs := rb.records(0)
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1 coalesced", len(recs))
	}
	if recs[0].Count != 5 {
		t.Fatalf("count = %d, want 5", recs[0].Count)
	}
	if !recs[0].Time.Equal(preAuthTestEpoch) {
		t.Fatalf("ts = %v, want the first denial's %v", recs[0].Time, preAuthTestEpoch)
	}
	if recs[0].Cursor != 1 {
		t.Fatalf("cursor = %d, want 1 (a fold doesn't take a cursor)", recs[0].Cursor)
	}
}

func TestRingPreAuthDoesNotCoalesceDifferentKeys(t *testing.T) {
	t.Parallel()
	base := preAuthDenial(preAuthTestEpoch, "203.0.113.9", "/a")
	variants := map[string]Record{
		"event":  {Time: base.Time, Event: EventRateLimited, Actor: base.Actor, Method: base.Method, Path: base.Path, Outcome: base.Outcome},
		"reason": {Time: base.Time, Event: base.Event, Actor: base.Actor, Method: base.Method, Path: base.Path, Outcome: base.Outcome, Reason: "timestamp-skew"},
		"source": preAuthDenial(base.Time, "203.0.113.10", "/a"),
		"path":   preAuthDenial(base.Time, "203.0.113.9", "/b"),
		"method": {Time: base.Time, Event: base.Event, Actor: base.Actor, Method: "POST", Path: base.Path, Outcome: base.Outcome},
	}
	for name, other := range variants {
		rb := newRing(16)
		rb.push(base)
		rb.push(other)
		if got := len(rb.records(0)); got != 2 {
			t.Errorf("%s: records = %d, want 2 (not the same denial)", name, got)
		}
	}
}

// A budgeted 200 metrics scrape and a 403 guard denial from the same source on
// the same route are different records: folding them reports one result for both.
func TestRingPreAuthDoesNotCoalesceOutcomeOrStatus(t *testing.T) {
	t.Parallel()
	scrape := Record{Time: preAuthTestEpoch, Event: EventAPIRequest, Actor: "203.0.113.9", Method: "GET",
		Path: "/metrics", Outcome: OutcomeAllowed, Status: 200, Budgeted: true}
	denied := Record{Time: preAuthTestEpoch.Add(time.Second), Event: EventAPIRequest, Actor: "203.0.113.9", Method: "GET",
		Path: "/metrics", Outcome: OutcomeDenied, Status: 403}
	for name, pair := range map[string][2]Record{
		"scrape then denial": {scrape, denied},
		"denial then scrape": {denied, scrape},
	} {
		rb := newRing(16)
		rb.push(pair[0])
		rb.push(pair[1])
		recs := rb.records(0)
		if len(recs) != 2 {
			t.Fatalf("%s: records = %d, want 2", name, len(recs))
		}
		if recs[0].Count > 1 || recs[1].Count > 1 {
			t.Fatalf("%s: counts = %d, %d, want no fold", name, recs[0].Count, recs[1].Count)
		}
	}

	// Same outcome, different status, and same status, different budgeted flag.
	a := preAuthDenial(preAuthTestEpoch, "203.0.113.9", "/x")
	a.Status = 401
	b := a
	b.Status = 403
	c := a
	c.Budgeted = true
	for name, other := range map[string]Record{"status": b, "budgeted": c} {
		rb := newRing(16)
		rb.push(a)
		rb.push(other)
		if got := len(rb.records(0)); got != 2 {
			t.Errorf("%s: records = %d, want 2", name, got)
		}
	}
}

func TestRingPreAuthCoalesceWindowEdge(t *testing.T) {
	t.Parallel()
	rb := newRing(16)
	rb.push(preAuthDenial(preAuthTestEpoch, "a", "/x"))
	rb.push(preAuthDenial(preAuthTestEpoch.Add(preAuthCoalesceWindow-time.Nanosecond), "a", "/x"))
	if got := rb.records(0); len(got) != 1 || got[0].Count != 2 {
		t.Fatalf("just inside the window: %+v, want one record with count 2", got)
	}
	rb.push(preAuthDenial(preAuthTestEpoch.Add(preAuthCoalesceWindow), "a", "/x"))
	got := rb.records(0)
	if len(got) != 2 {
		t.Fatalf("at the window: %d records, want a new one", len(got))
	}
	if got[0].Count != 0 || got[1].Count != 2 {
		t.Fatalf("counts newest-first = %d, %d; want 0 (single) then 2", got[0].Count, got[1].Count)
	}
}

// A privileged record between two identical denials doesn't stop them folding,
// and an identical denial from a privileged-looking source never folds into a
// privileged record.
func TestRingPreAuthCoalesceSkipsOverPrivilegedRecords(t *testing.T) {
	t.Parallel()
	rb := newRing(16)
	rb.push(preAuthDenial(preAuthTestEpoch, "a", "/x"))
	rb.push(privilegedRecord(preAuthTestEpoch, 1))
	rb.push(preAuthDenial(preAuthTestEpoch.Add(time.Second), "a", "/x"))
	recs, _, _ := rb.recordsAfter(0, 0)
	if len(recs) != 2 || recs[0].Count != 2 || recs[1].Count != 0 {
		t.Fatalf("records = %+v, want the denial folded to count 2 and the privileged record untouched", recs)
	}
}

// The sink still gets one line per denial, so totals stay exact there, and the
// folded ring record's count agrees with it.
func TestPreAuthCountersStayExactAcrossSinkAndRing(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "audit.log")
	logger, cleanup, err := New(path, 64)
	if err != nil {
		t.Fatal(err)
	}
	const denials = 40
	for i := 0; i < denials; i++ {
		logger.AuthFailure("203.0.113.9", "GET", "/_portwing/info")
	}
	logger.RateLimited("203.0.113.9", "GET", "/_portwing/info")
	cleanup()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Count(string(data), "\n")
	if lines != denials+1 {
		t.Fatalf("sink lines = %d, want %d", lines, denials+1)
	}

	recs := logger.Records(0)
	total := 0
	for _, r := range recs {
		total += max(1, r.Count)
	}
	if total != denials+1 {
		t.Fatalf("sum of ring counts = %d, want %d", total, denials+1)
	}
	if len(recs) != 2 {
		t.Fatalf("ring records = %d, want 2 (one per event)", len(recs))
	}
}

func TestExportIncludesCountOnlyOnCoalescedRecords(t *testing.T) {
	t.Parallel()
	logger, cleanup, err := New("", 16)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	for i := 0; i < 3; i++ {
		logger.AuthFailure("203.0.113.9", "GET", "/_portwing/info")
	}
	logger.AuthFailure("203.0.113.10", "GET", "/_portwing/info")

	rr := httptest.NewRecorder()
	ServeExportHTTP(rr, httptest.NewRequest(http.MethodGet, "/_portwing/audit/export", nil), logger, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	if got := rr.Header().Get("X-Portwing-Record-Count"); got != "2" {
		t.Fatalf("record count header = %q, want 2", got)
	}
	var lines []string
	sc := bufio.NewScanner(rr.Body)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if len(lines) != 2 {
		t.Fatalf("lines = %v", lines)
	}
	if !strings.Contains(lines[0], `"count":3`) {
		t.Fatalf("coalesced line %s lacks count 3", lines[0])
	}
	if strings.Contains(lines[1], `"count"`) {
		t.Fatalf("single record line %s carries a count", lines[1])
	}
	var decoded Record
	if err := json.Unmarshal([]byte(lines[0]), &decoded); err != nil || decoded.Count != 3 {
		t.Fatalf("decoded = %+v, err %v", decoded, err)
	}
}

// Random pushes against small rings keep the bookkeeping honest: the pre-auth
// tally matches the contents, never passes the budget, the size never passes
// the capacity, and cursors stay strictly increasing.
func TestRingPreAuthBookkeepingUnderRandomPushes(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(1))
	for _, capacity := range []int{1, 2, 3, 4, 7, 8, 16, 64} {
		rb := newRing(capacity)
		now := preAuthTestEpoch
		for i := 0; i < 3000; i++ {
			now = now.Add(time.Duration(rng.Intn(4000)) * time.Millisecond)
			switch rng.Intn(3) {
			case 0:
				rb.push(privilegedRecord(now, i))
			case 1:
				rb.push(preAuthDenial(now, fmt.Sprintf("src-%d", rng.Intn(6)), "/x"))
			default:
				rb.push(preAuthDenial(now, fmt.Sprintf("src-%d", i), fmt.Sprintf("/p%d", i)))
			}
			recs, _, _ := rb.recordsAfter(0, 0)
			if len(recs) > capacity {
				t.Fatalf("cap %d step %d: %d records", capacity, i, len(recs))
			}
			preAuth, _ := countPreAuth(recs)
			if preAuth != rb.preAuth {
				t.Fatalf("cap %d step %d: tally %d, contents %d", capacity, i, rb.preAuth, preAuth)
			}
			if preAuth > preAuthBudget(capacity) {
				t.Fatalf("cap %d step %d: %d pre-auth records over budget %d", capacity, i, preAuth, preAuthBudget(capacity))
			}
			for j := 1; j < len(recs); j++ {
				if recs[j].Cursor <= recs[j-1].Cursor {
					t.Fatalf("cap %d step %d: cursors %d then %d", capacity, i, recs[j-1].Cursor, recs[j].Cursor)
				}
			}
		}
	}
}

func TestPreAuthBudget(t *testing.T) {
	t.Parallel()
	for capacity, want := range map[int]int{1: 0, 2: 0, 3: 0, 4: 1, 7: 1, 8: 2, 256: 64, 257: 64} {
		if got := preAuthBudget(capacity); got != want {
			t.Errorf("preAuthBudget(%d) = %d, want %d", capacity, got, want)
		}
	}
}

func TestIsPreAuthDenial(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		r    Record
		want bool
	}{
		{"auth failure", Record{Event: EventAuthFailure, Outcome: OutcomeDenied}, true},
		{"rate limited", Record{Event: EventRateLimited, Outcome: OutcomeDenied}, true},
		{"origin guard refusal", Record{Event: EventAPIRequest, Outcome: OutcomeDenied, Status: 403}, true},
		{"authenticated denial", Record{Event: EventAPIRequest, Outcome: OutcomeDenied, KeyID: "k"}, false},
		{"allowed request", Record{Event: EventAPIRequest, Outcome: OutcomeAllowed}, false},
		{"shared-credential denial", Record{Event: EventAPIRequest, Outcome: OutcomeDenied, Status: 403, Authenticated: true}, false},
		{"budgeted wins over authenticated", Record{Event: EventAPIRequest, Outcome: OutcomeDenied, Authenticated: true, Budgeted: true}, true},
		{"metrics-only scrape", Record{Event: EventAPIRequest, Outcome: OutcomeAllowed, Status: 200, Budgeted: true}, true},
		{"denied enrollment", Record{Event: EventEnrollment, Outcome: OutcomeDenied}, true},
		{"successful enrollment", Record{Event: EventEnrollment, Outcome: OutcomeAllowed, KeyID: "k"}, false},
		{"denied exec start", Record{Event: EventExecStart, Outcome: OutcomeDenied}, false},
		{"compose op", Record{Event: EventComposeOp, Outcome: OutcomeDenied}, false},
	}
	for _, tc := range cases {
		if got := isPreAuthDenial(tc.r); got != tc.want {
			t.Errorf("%s: isPreAuthDenial = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Budgeted decides ring admission only. It is not part of the record's wire
// shape, so the export and the sink are unchanged.
func TestBudgetedIsNotExported(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(Record{Event: EventAPIRequest, Outcome: OutcomeAllowed, Budgeted: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(b)), "budget") {
		t.Fatalf("record JSON exposes the budget flag: %s", b)
	}
}

// WithAuthenticated decides ring admission only: the record keeps its place in
// a ring with no pre-auth budget, and neither the export nor the sink shows it.
func TestAuthenticatedDenialIsKeptAndNotExported(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "audit.log")
	l, cleanup, err := New(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	l.APIRequest("192.0.2.1", "GET", "/libpod/info", OutcomeDenied, 403, 1, WithAuthenticated())

	records := l.Records(0)
	if len(records) != 1 || !records[0].Authenticated {
		t.Fatalf("records = %+v, want the one authenticated denial", records)
	}
	exported, err := json.Marshal(records[0])
	if err != nil {
		t.Fatal(err)
	}
	sink, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{string(exported), string(sink)} {
		if strings.Contains(strings.ToLower(out), "authenticated") {
			t.Errorf("output exposes the authenticated mark: %s", out)
		}
	}
}

// In a ring too small to spare a quarter, pre-auth records are not stored at
// all: with AUDIT_BUFFER_SIZE=1 one ordinary denial used to evict the only
// privileged record. The sink still gets every denial.
func TestRingTooSmallForPreAuthKeepsPrivilegedRecords(t *testing.T) {
	t.Parallel()
	for _, capacity := range []int{1, 2, 3} {
		path := filepath.Join(t.TempDir(), "audit.log")
		logger, cleanup, err := New(path, capacity)
		if err != nil {
			t.Fatal(err)
		}
		logger.ring.push(privilegedRecord(preAuthTestEpoch, 1))
		const denials = 5
		for i := 0; i < denials; i++ {
			logger.AuthFailure(fmt.Sprintf("203.0.113.%d", i), "GET", "/_portwing/info")
		}
		logger.RateLimited("203.0.113.9", "GET", "/_portwing/info")
		logger.Enrollment("203.0.113.9", "", OutcomeDenied)
		cleanup()

		recs := logger.Records(0)
		if len(recs) != 1 || recs[0].Path != "/containers/1/restart" {
			t.Fatalf("capacity %d: ring = %+v, want only the privileged record", capacity, recs)
		}
		if got := logger.ring.preAuth; got != 0 {
			t.Fatalf("capacity %d: pre-auth tally = %d, want 0", capacity, got)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if lines := strings.Count(string(data), "\n"); lines != denials+2 {
			t.Fatalf("capacity %d: sink lines = %d, want %d (every denial)", capacity, lines, denials+2)
		}
	}
}
