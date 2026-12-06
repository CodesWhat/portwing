// SPDX-License-Identifier: MIT

package audit

import (
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Record holds a single structured audit event captured in the ring buffer.
// Field names match the stable on-wire JSON schema documented in the package comment.
type Record struct {
	Cursor     uint64    `json:"cursor"`
	Time       time.Time `json:"ts"`
	Event      string    `json:"event"`
	Actor      string    `json:"actor,omitempty"`
	Method     string    `json:"method,omitempty"`
	Path       string    `json:"path,omitempty"`
	Outcome    string    `json:"outcome,omitempty"`
	Status     int       `json:"status,omitempty"`
	DurationMs float64   `json:"duration_ms,omitempty"`
	Operation  string    `json:"operation,omitempty"`
	Stack      string    `json:"stack,omitempty"`
	Container  string    `json:"container,omitempty"`
	ExecID     string    `json:"exec_id,omitempty"`
	KeyID      string    `json:"key_id,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	// Count is how many identical pre-auth denials this record stands for,
	// counting only denials not yet exported: once an export has returned the
	// record it is never folded into again, so summing Count across export pages
	// is exact.
	// It is omitted for a record that stands for one, so a missing count means
	// 1, and it is only written on a coalesced record, which always has 2 or
	// more. Ts is the first of them. See ring.push.
	Count int `json:"count,omitempty"`
	// Budgeted marks a record the ring treats under the pre-auth budget even
	// though it is not a denial: a request that authenticated only with the
	// read-only metrics credential. It is never written to the sink or the
	// export; it only decides ring admission.
	Budgeted bool `json:"-"`
}

const (
	// preAuthCoalesceWindow is how long after a pre-auth denial an identical
	// one is folded into it instead of taking its own slot.
	preAuthCoalesceWindow = time.Duration(10e9) // 10s, spelled without arithmetic: a constant expression is never in the coverage profile
	// preAuthBudgetDivisor caps pre-auth records at 1/preAuthBudgetDivisor of
	// the ring.
	preAuthBudgetDivisor = 4
)

// isPreAuthDenial reports whether r is a refusal an unauthenticated caller can
// trigger at will: a failed credential, a rate-limit block, a request the
// origin or host guard turned away before authentication ran, or a denied
// enrollment (wrong or spent credential, or a refused transport). Such records
// are coalesced and budgeted so a flood of them can't push out the records that
// describe what authenticated callers did. A successful enrollment stays
// privileged. A request that authenticated only with the read-only metrics
// credential is budgeted the same way, so a scrape flood can't push control
// records out either.
func isPreAuthDenial(r Record) bool {
	if r.Budgeted {
		return true
	}
	switch r.Event {
	case EventAuthFailure, EventRateLimited:
		return true
	case EventEnrollment:
		return r.Outcome == OutcomeDenied
	case EventAPIRequest:
		return r.Outcome == OutcomeDenied && r.KeyID == ""
	}
	return false
}

// sameDenial reports whether a and b are the same refusal for coalescing:
// same event, reason, source, route, outcome, status and budgeted flag. The
// last three keep a budgeted 200 metrics scrape and a 403 guard denial on the
// same route from folding into one record that reports the wrong result.
func sameDenial(a, b Record) bool {
	return a.Event == b.Event && a.Reason == b.Reason && a.Actor == b.Actor &&
		a.Method == b.Method && a.Path == b.Path &&
		a.Outcome == b.Outcome && a.Status == b.Status && a.Budgeted == b.Budgeted
}

// denialKey is the identity coalesceLocked compares: the fields sameDenial
// checks. It keys the index of the newest foldable record for each denial.
type denialKey struct {
	event, reason, actor, method, path, outcome string
	status                                      int
	budgeted                                    bool
}

func keyOf(r *Record) denialKey {
	return denialKey{r.Event, r.Reason, r.Actor, r.Method, r.Path, r.Outcome, r.Status, r.Budgeted}
}

// ring is a fixed-capacity buffer of Records kept in insertion order. It is
// safe for concurrent use via its embedded mutex.
//
// Records live in fixed slots and are threaded oldest-to-newest through
// prev/next, so a record can leave from the middle (a pre-auth eviction) in
// O(1) without shifting its neighbours. Pre-auth records are also queued by
// slot in insertion order, so the oldest of them is always at the queue front
// instead of being found by walking the ring. A pre-auth record leaves the ring
// only as the oldest pre-auth record (budget eviction, or being the oldest
// record overall when the ring wraps), which is why a plain FIFO is enough.
//
// byDenial maps each denial identity to the slot of its newest stored pre-auth
// record, so a fold looks its target up in O(1). Because records leave oldest
// first, the entry for an identity only ever goes when its newest record goes.
// Record times are assumed non-decreasing in insertion order, as they are for
// time.Now stamps, which makes the newest match the same record a newest-first
// walk would have found.
//
// exported is the export watermark: the highest cursor any export response has
// returned. A record at or below it is never folded into, because an exporter
// may already be past it and would miss the increment. A later identical denial
// takes a new record instead, so each record's Count covers only denials not
// yet exported and summing counts across export pages is exact.
type ring struct {
	mu       sync.Mutex
	buf      []Record
	prev     []int // slot of the next-older record, or -1
	next     []int // slot of the next-newer record, or -1
	first    int   // slot of the oldest record, or -1 when empty
	last     int   // slot of the newest record, or -1 when empty
	used     int   // slots ever handed out; slots at or past it are untouched
	free     []int // slots vacated by an eviction, reused before untouched ones
	size     int   // number of valid entries currently stored
	capacity int
	nextCur  uint64 // cursor assigned to the next record
	preAuth  int    // number of pre-auth denial records currently stored

	pre     []int // FIFO of pre-auth record slots, oldest first
	preHead int   // index in pre of the oldest queued slot
	preLen  int   // queued slots; always equal to preAuth

	byDenial map[denialKey]int // newest stored pre-auth record slot per identity
	exported uint64            // export watermark: highest cursor returned by an export
}

// newRing creates a ring buffer with the given capacity.
func newRing(capacity int) *ring {
	return &ring{
		buf:      make([]Record, capacity),
		prev:     make([]int, capacity),
		next:     make([]int, capacity),
		first:    -1,
		last:     -1,
		capacity: capacity,
		pre:      make([]int, preAuthBudget(capacity)),
		byDenial: make(map[denialKey]int, preAuthBudget(capacity)),
	}
}

// push appends r to the buffer, overwriting the oldest entry when full.
//
// Pre-auth denials are admitted under two extra rules, because anyone who can
// reach the port can write them. An identical denial (same event, reason,
// source, route, outcome, status and budgeted flag) within preAuthCoalesceWindow of a stored one only raises
// that record's Count. And pre-auth records never hold more than a quarter of
// the ring (none, in a ring under four slots): past that, the oldest pre-auth record makes room, so a flood can
// cost privileged records at most that quarter, and only once the ring is full.
// Every denial is still written to the sink and counted by the caller's
// metrics; only the ring's copy is folded or dropped.
func (rb *ring) push(r Record) {
	r.Path = retainedDisplay(r.Path, 4096)
	r.Method = retainedDisplay(r.Method, 64)
	r.Actor = retainedDisplay(r.Actor, 256)
	r.Operation = retainedDisplay(r.Operation, 256)
	r.Stack = retainedDisplay(r.Stack, 4096)
	r.Container = retainedDisplay(r.Container, 4096)
	r.ExecID = retainedDisplay(r.ExecID, 256)
	r.KeyID = retainedDisplay(r.KeyID, 256)
	preAuth := isPreAuthDenial(r)
	rb.mu.Lock()
	defer rb.mu.Unlock()
	if preAuth {
		budget := preAuthBudget(rb.capacity)
		if budget == 0 {
			// Too small a ring to spare a slot: the sink and counters still
			// have the record, but it must not displace a privileged one.
			return
		}
		if rb.coalesceLocked(r) {
			return
		}
		if rb.preAuth >= budget {
			rb.removeOldestPreAuthLocked()
		}
	}
	var slot int
	if rb.size == rb.capacity {
		// Full: the oldest record is overwritten. If it is a pre-auth record
		// it is the oldest pre-auth record, so it is the queue front.
		slot = rb.first
		if isPreAuthDenial(rb.buf[slot]) {
			rb.preAuth--
			rb.popPreAuth()
			rb.forgetDenial(slot)
		}
		rb.unlink(slot)
	} else {
		slot = rb.allocSlot()
	}
	rb.nextCur++
	r.Cursor = rb.nextCur
	rb.buf[slot] = r
	rb.linkNewest(slot)
	if preAuth {
		rb.preAuth++
		rb.pre[(rb.preHead+rb.preLen)%len(rb.pre)] = slot
		rb.preLen++
		rb.byDenial[keyOf(&r)] = slot
	}
}

// preAuthBudget is the most ring slots pre-auth denials may hold. It is a floor
// division, so a ring under preAuthBudgetDivisor slots holds none.
func preAuthBudget(capacity int) int {
	return capacity / preAuthBudgetDivisor
}

// allocSlot returns a slot for a new record. The ring must not be full.
func (rb *ring) allocSlot() int {
	if n := len(rb.free); n > 0 {
		slot := rb.free[n-1]
		rb.free = rb.free[:n-1]
		return slot
	}
	slot := rb.used
	rb.used++
	return slot
}

// linkNewest makes slot the newest record.
func (rb *ring) linkNewest(slot int) {
	rb.prev[slot] = rb.last
	rb.next[slot] = -1
	if rb.last >= 0 {
		rb.next[rb.last] = slot
	} else {
		rb.first = slot
	}
	rb.last = slot
	rb.size++
}

// unlink removes slot from the order, closing the gap it leaves. The slot's
// contents are the caller's to clear or overwrite.
func (rb *ring) unlink(slot int) {
	p, n := rb.prev[slot], rb.next[slot]
	if p >= 0 {
		rb.next[p] = n
	} else {
		rb.first = n
	}
	if n >= 0 {
		rb.prev[n] = p
	} else {
		rb.last = p
	}
	rb.size--
}

// popPreAuth drops the front of the pre-auth queue and returns its slot.
func (rb *ring) popPreAuth() int {
	slot := rb.pre[rb.preHead]
	rb.preHead = (rb.preHead + 1) % len(rb.pre)
	rb.preLen--
	return slot
}

// forgetDenial drops slot's index entry when slot is the newest record of its
// identity. Records leave oldest first, so an older record of the same identity
// is never left behind. The caller must hold rb.mu and call it before the slot's
// contents change.
func (rb *ring) forgetDenial(slot int) {
	key := keyOf(&rb.buf[slot])
	if rb.byDenial[key] == slot {
		delete(rb.byDenial, key)
	}
}

// coalesceLocked folds r into the newest stored pre-auth record that is the
// same denial, no more than preAuthCoalesceWindow older, and above the export
// watermark, and reports whether it did. A record at or below the watermark may
// already have been exported, so it is left as it was and the caller stores r
// as a new record. The caller must hold rb.mu.
func (rb *ring) coalesceLocked(r Record) bool {
	slot, ok := rb.byDenial[keyOf(&r)]
	if !ok {
		return false
	}
	rec := &rb.buf[slot]
	if r.Time.Sub(rec.Time) >= preAuthCoalesceWindow || rec.Cursor <= rb.exported {
		return false
	}
	if rec.Count == 0 {
		rec.Count = 1
	}
	rec.Count++
	return true
}

// removeOldestPreAuthLocked drops the oldest stored pre-auth record in O(1):
// it is the pre-auth queue front, and unlinking it leaves the ring ordered and
// contiguous. The caller must hold rb.mu.
func (rb *ring) removeOldestPreAuthLocked() {
	if rb.preLen == 0 {
		return
	}
	slot := rb.popPreAuth()
	rb.forgetDenial(slot)
	rb.unlink(slot)
	rb.buf[slot] = Record{}
	rb.free = append(rb.free, slot)
	rb.preAuth--
}

// retainedDisplay owns its storage so even a short request-line substring cannot
// keep the entire input allocation alive. The marker counts toward the byte cap.
func retainedDisplay(value string, limit int) string {
	if len(value) <= limit {
		return strings.Clone(value)
	}
	const marker = "[truncated]"
	end := limit - len(marker)
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end] + marker
}

// recordsAfter returns records with a cursor greater than after, oldest-first,
// capped at limit. It also returns the retained cursor window so callers can
// detect when a requested cursor has already been overwritten. It only reads;
// exportAfter is the variant an export response uses.
func (rb *ring) recordsAfter(after uint64, limit int) ([]Record, uint64, uint64) {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	return rb.recordsAfterLocked(after, limit)
}

// exportAfter is recordsAfter for an export response: it also raises the export
// watermark to the highest cursor it returns, under the same lock, so no fold
// can land in a record between it being read and the watermark covering it.
func (rb *ring) exportAfter(after uint64, limit int) ([]Record, uint64, uint64) {
	return rb.exportAfterChecked(after, limit, false)
}

// exportAfterChecked is exportAfter for a request that supplied a cursor. When
// validate is set and after is outside the retained window, the request will be
// answered 409 and nothing is delivered, so the watermark stays where it was
// and a later identical denial still folds. The window check and the raise
// share one lock hold, so no fold slips in between a delivered read and the
// raise.
func (rb *ring) exportAfterChecked(after uint64, limit int, validate bool) ([]Record, uint64, uint64) {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	out, oldest, latest := rb.recordsAfterLocked(after, limit)
	if validate && (cursorBehindWindow(after, oldest) || cursorAheadOfWindow(after, latest)) {
		return out, oldest, latest
	}
	if n := len(out); n > 0 && out[n-1].Cursor > rb.exported {
		rb.exported = out[n-1].Cursor
	}
	return out, oldest, latest
}

// cursorBehindWindow reports whether cursor is older than the oldest retained
// record by more than the one cursor an exporter legitimately sits just below.
func cursorBehindWindow(cursor, oldest uint64) bool {
	return oldest > 0 && cursor < oldest-1
}

// cursorAheadOfWindow reports whether cursor is newer than anything this buffer
// generation has issued.
func cursorAheadOfWindow(cursor, latest uint64) bool {
	return cursor > latest
}

func (rb *ring) recordsAfterLocked(after uint64, limit int) ([]Record, uint64, uint64) {
	if rb.size == 0 {
		return []Record{}, 0, rb.nextCur
	}

	oldestCursor := rb.buf[rb.first].Cursor
	latestCursor := rb.nextCur
	out := make([]Record, 0, rb.size)
	for slot := rb.first; slot >= 0; slot = rb.next[slot] {
		record := rb.buf[slot]
		if record.Cursor <= after {
			continue
		}
		out = append(out, record)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, oldestCursor, latestCursor
}

func (rb *ring) stats() (records, capacity int, oldestCursor, latestCursor uint64) {
	rb.mu.Lock()
	defer rb.mu.Unlock()

	if rb.size > 0 {
		oldestCursor = rb.buf[rb.first].Cursor
	}
	return rb.size, rb.capacity, oldestCursor, rb.nextCur
}

// records returns a copy of the buffered records, newest-first, capped at
// min(limit, size). A limit <= 0 means "return all currently buffered".
func (rb *ring) records(limit int) []Record {
	rb.mu.Lock()
	defer rb.mu.Unlock()

	n := rb.size
	if limit > 0 && limit < n {
		n = limit
	}
	if n == 0 {
		return []Record{}
	}

	out := make([]Record, n)
	slot := rb.last
	for i := 0; i < n; i++ {
		out[i] = rb.buf[slot]
		slot = rb.prev[slot]
	}
	return out
}
