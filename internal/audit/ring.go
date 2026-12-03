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
	// Count is how many identical pre-auth denials this record stands for.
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

// ring is a fixed-capacity circular buffer of Records. It is safe for
// concurrent use via its embedded mutex.
type ring struct {
	mu       sync.Mutex
	buf      []Record
	head     int // index of the next write slot
	size     int // number of valid entries currently stored
	capacity int
	next     uint64 // cursor assigned to the next record
	preAuth  int    // number of pre-auth denial records currently stored
}

// newRing creates a ring buffer with the given capacity.
func newRing(capacity int) *ring {
	return &ring{
		buf:      make([]Record, capacity),
		capacity: capacity,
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
	if rb.size == rb.capacity && isPreAuthDenial(rb.buf[rb.head]) {
		rb.preAuth-- // the oldest record is about to be overwritten
	}
	rb.next++
	r.Cursor = rb.next
	rb.buf[rb.head] = r
	rb.head = (rb.head + 1) % rb.capacity
	if rb.size < rb.capacity {
		rb.size++
	}
	if preAuth {
		rb.preAuth++
	}
}

// preAuthBudget is the most ring slots pre-auth denials may hold. It is a floor
// division, so a ring under preAuthBudgetDivisor slots holds none.
func preAuthBudget(capacity int) int {
	return capacity / preAuthBudgetDivisor
}

// coalesceLocked folds r into a stored pre-auth record that is the same denial
// and no more than preAuthCoalesceWindow older, and reports whether it did.
// Records are walked newest first and the walk stops at the first one outside
// the window. The caller must hold rb.mu.
func (rb *ring) coalesceLocked(r Record) bool {
	for i := rb.size - 1; i >= 0; i-- {
		rec := &rb.buf[(rb.head-rb.size+i+rb.capacity)%rb.capacity]
		if r.Time.Sub(rec.Time) >= preAuthCoalesceWindow {
			return false
		}
		if isPreAuthDenial(*rec) && sameDenial(*rec, r) {
			if rec.Count == 0 {
				rec.Count = 1
			}
			rec.Count++
			return true
		}
	}
	return false
}

// removeOldestPreAuthLocked drops the oldest stored pre-auth record, closing
// the gap it leaves so the ring stays contiguous. The caller must hold rb.mu.
func (rb *ring) removeOldestPreAuthLocked() {
	start := (rb.head - rb.size + rb.capacity) % rb.capacity
	for i := 0; i < rb.size; i++ {
		if !isPreAuthDenial(rb.buf[(start+i)%rb.capacity]) {
			continue
		}
		for j := i; j < rb.size-1; j++ {
			rb.buf[(start+j)%rb.capacity] = rb.buf[(start+j+1)%rb.capacity]
		}
		rb.head = (rb.head - 1 + rb.capacity) % rb.capacity
		rb.buf[rb.head] = Record{}
		rb.size--
		rb.preAuth--
		return
	}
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
// detect when a requested cursor has already been overwritten.
func (rb *ring) recordsAfter(after uint64, limit int) ([]Record, uint64, uint64) {
	rb.mu.Lock()
	defer rb.mu.Unlock()

	if rb.size == 0 {
		return []Record{}, 0, rb.next
	}

	oldestIndex := (rb.head - rb.size + rb.capacity) % rb.capacity
	oldestCursor := rb.buf[oldestIndex].Cursor
	latestCursor := rb.next
	out := make([]Record, 0, rb.size)
	for i := 0; i < rb.size; i++ {
		record := rb.buf[(oldestIndex+i)%rb.capacity]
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
		oldestIndex := (rb.head - rb.size + rb.capacity) % rb.capacity
		oldestCursor = rb.buf[oldestIndex].Cursor
	}
	return rb.size, rb.capacity, oldestCursor, rb.next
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
	// The newest entry is at (head-1+capacity)%capacity; walk backwards.
	for i := 0; i < n; i++ {
		idx := (rb.head - 1 - i + rb.capacity) % rb.capacity
		out[i] = rb.buf[idx]
	}
	return out
}
