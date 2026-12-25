// SPDX-License-Identifier: MIT

package audit

import (
	"encoding/binary"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	applog "github.com/codeswhat/portwing/internal/log"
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
	StackDir   string    `json:"stack_dir,omitempty"`
	Container  string    `json:"container,omitempty"`
	ExecID     string    `json:"exec_id,omitempty"`
	KeyID      string    `json:"key_id,omitempty"`
	Role       string    `json:"role,omitempty"`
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
	// Authenticated marks a denial of a caller that had authenticated without
	// an Ed25519 key, so the empty KeyID doesn't make the ring take it for a
	// pre-auth denial. Like Budgeted it only decides ring admission.
	Authenticated bool `json:"-"`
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
		return r.Outcome == OutcomeDenied && r.KeyID == "" && !r.Authenticated
	}
	return false
}

// denialKey is the identity coalesceLocked compares: event, reason, source,
// route, outcome, status and budgeted flag. The last three keep a budgeted 200
// metrics scrape and a 403 guard denial on the same route from folding into one
// record that reports the wrong result. It keys the index of the newest foldable
// record for each denial.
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
	preAuth  int    // pre-auth denial records stored; also the length of the pre queue

	pre     []int // FIFO of pre-auth record slots, oldest first
	preHead int   // index in pre of the oldest queued slot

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
	r.Path = retainedDisplay(r.Path, maxTextBytes)
	r.Method = retainedDisplay(r.Method, maxMethodBytes)
	r.Actor = retainedDisplay(r.Actor, maxActorBytes)
	r.Operation = retainedDisplay(r.Operation, maxOperationBytes)
	r.Stack = retainedDisplay(r.Stack, maxTextBytes)
	r.StackDir = retainedDisplay(r.StackDir, maxTextBytes)
	r.Container = retainedDisplay(r.Container, maxTextBytes)
	r.ExecID = retainedDisplay(r.ExecID, maxIDBytes)
	r.KeyID = retainedDisplay(r.KeyID, maxIDBytes)
	r.Role = retainedDisplay(r.Role, maxRoleBytes)
	r.Reason = retainedDisplay(r.Reason, maxTextBytes)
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
		rb.pre[(rb.preHead+rb.preAuth)%len(rb.pre)] = slot
		rb.preAuth++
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

// popPreAuth drops the front of the pre-auth queue, decrements the pre-auth
// tally, and returns its slot.
func (rb *ring) popPreAuth() int {
	slot := rb.pre[rb.preHead]
	rb.preHead = (rb.preHead + 1) % len(rb.pre)
	rb.preAuth--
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
	if rb.preAuth == 0 {
		return
	}
	slot := rb.popPreAuth()
	rb.forgetDenial(slot)
	rb.unlink(slot)
	rb.buf[slot] = Record{}
	rb.free = append(rb.free, slot)
}

// Byte limits for the caller-supplied string fields of an audit record. They
// are applied once, in the Logger methods and option resolution, before the
// sink line or the ring record is built, so the file sink, the in-memory ring
// and the export all carry the same bounded record. The ring applies them again
// on push, which is a no-op for a value the Logger already bounded.
//
// maxTextBytes covers the free-form fields: request path or typed-op target,
// container ID, stack name, stack directory and reason. 4096 is PATH_MAX on
// Linux, which bounds a real stack directory or Docker path, and it is the
// limit pre-auth records already carried. Container and image IDs are 64 bytes,
// stack names are Compose project names, and a Docker API path with a long
// filters query stays well under it. The remaining limits match what each field
// holds: a peer URL, an HTTP method, an exec or key ID, an operation name.
const (
	maxTextBytes      = 4096
	maxActorBytes     = 256
	maxOperationBytes = 256
	maxIDBytes        = 256
	maxMethodBytes    = 64
	maxRoleBytes      = 32
)

// truncationMarker ends a field that was cut to its limit, so a truncated value
// can be told apart from one that was that long. It counts toward the limit.
const truncationMarker = "[truncated]"

// boundField returns the value the ring stores and the sink writes for a
// caller-supplied field: line breaks escaped the way applog.Sanitize writes
// them (LF as \n, CR as \r), then capped at limit bytes with the escape bytes
// counted. A value that fits is returned unchanged apart from the escaping.
// Otherwise it is cut on a UTF-8 boundary and never inside an escape pair,
// followed by truncationMarker, for at most limit bytes in total. The result
// holds no raw LF or CR, so the sink's own Sanitize is a no-op on it and the
// ring and the sink agree. A second pass over its own output changes nothing.
// limit must exceed len(truncationMarker).
func boundField(value string, limit int) string {
	// Fields are mostly a few bytes to a few dozen, so the common sizes are
	// checked a word at a time in straight-line code, here, so a clean field
	// that fits costs this one call. Longer ones go to indexLineBreak.
	if n := len(value); n <= limit {
		switch {
		case n < 8:
			if scanLineBreak(value, 0, n) < 0 {
				return value
			}
		case n <= 32:
			// Up to four words, the last overlapping the one before it.
			if !lowByte(value, 0) && !lowByte(value, n-8) && (n <= 16 || !lowByte(value, 8)) && (n <= 24 || !lowByte(value, 16)) {
				return value
			}
			if scanLineBreak(value, 0, n) < 0 {
				return value
			}
		default:
			if indexLineBreak(value) < 0 {
				return value
			}
		}
	}
	return boundFieldSlow(value, limit)
}

// boundFieldSlow is boundField for a value that is over the limit or holds a
// line break. boundField itself stays small enough to inline, so the common
// field that fits and is clean costs one call.
func boundFieldSlow(value string, limit int) string {
	if len(value) <= limit {
		escaped := applog.Sanitize(value)
		if len(escaped) <= limit {
			return escaped
		}
	}
	// The escaped value exceeds limit. Every consumed item counts toward the
	// smaller budget, so the walk must stop before the end of the input.
	budget := limit - len(truncationMarker)
	var out strings.Builder
	out.Grow(limit)
	// The part of the value before the first line break and well short of the
	// cut costs one byte per byte and can't be where the cut lands, so it goes
	// in whole. Only the tail is walked rune by rune.
	i := cleanPrefixLen(value, budget)
	out.WriteString(value[:i])
	// The walk fills a small stack buffer and hands it to out in one write, so
	// a run of short items (an escaped line break every few bytes) doesn't pay
	// a builder call per byte. base bytes are in out and n more in scratch.
	var scratch [walkScratchLen]byte
	n := 0
	base := out.Len()
	lastStart := base // out length before the most recent item that began on a rune start
	clean := 0        // items in a row since the last line break
	for i < len(value) {
		// ASCII items while there is room for two bytes in both the buffer and
		// the budget, which is the most any of them costs, so none of the
		// checks the edge needs apply. The tight loop is what keeps a value
		// with a line break every few bytes cheap.
		// Each item costs at most two bytes, so this many fit with room to
		// spare, and the loop has no edge checks. It stops at a non-ASCII byte.
		fast := min(len(scratch), budget-base)
		n0 := n
		start := i
		run := value[i:min(len(value), i+(fast-n)/2)]
		for j := 0; j < len(run); j++ {
			// One table entry holds the item's two output bytes in the low half
			// and its cost in the next byte, zero for a non-ASCII byte. A plain
			// byte's second output byte is overwritten by the next item or
			// left past n. The mask drops the buffer's bounds check.
			t := asciiItem[run[j]]
			adv := int(t >> 16)
			if adv == 0 {
				break
			}
			binary.LittleEndian.PutUint16(scratch[n&(walkScratchLen-1):], uint16(t&0xffff))
			n += adv
			i++
		}
		if i > start {
			if processed := i - start; n-n0 == processed {
				clean += processed // no line break among them
			} else {
				// Only a long clean stretch is worth copying whole, so a mixed
				// one just restarts the count.
				clean = 0
			}
			// The last item began where it ended minus its cost.
			if lineBreakLetter[value[i-1]] != 0 {
				lastStart = base + n - 2
			} else {
				lastStart = base + n - 1
			}
		}
		if clean >= cleanRunTrigger {
			// A long stretch with no line break: copy it as a run, the way the
			// prefix is, and go back to walking at the next line break or the
			// edge of the budget.
			out.Write(scratch[:n])
			base += n
			n = 0
			if run := cleanPrefixLen(value[i:], budget-base); run > 0 {
				out.WriteString(value[i : i+run])
				i += run
				base += run
			}
			clean = 0
			continue
		}
		if n > len(scratch)-utf8.UTFMax {
			out.Write(scratch[:n])
			base += n
			n = 0
			continue
		}
		// The edge of the budget, or a non-ASCII item: one item the careful way.
		r, size := utf8.DecodeRuneInString(value[i:])
		cost := size
		if r == '\n' || r == '\r' {
			cost = 2
		}
		if base+n+cost > budget {
			break
		}
		if utf8.RuneStart(value[i]) {
			lastStart = base + n
		}
		switch r {
		case '\n':
			n += copy(scratch[n:], `\n`)
			clean = 0
		case '\r':
			n += copy(scratch[n:], `\r`)
			clean = 0
		default:
			n += copy(scratch[n:], value[i:i+size])
			clean++
		}
		i += size
	}
	out.Write(scratch[:n])
	// A cut that lands on a stray continuation byte backs up to the rune start
	// before it, so a malformed tail never survives next to the marker.
	if i < len(value) && !utf8.RuneStart(value[i]) {
		return out.String()[:lastStart] + truncationMarker
	}
	out.WriteString(truncationMarker)
	return out.String()
}

// lineBreakLetter maps LF to 'n' and CR to 'r', the letter after the backslash
// of its escape, and every other byte to zero.
var lineBreakLetter = [256]byte{'\n': 'n', '\r': 'r'}

// asciiItem is the cut walk's table for an ASCII byte: the two bytes it writes
// (the byte and a zero, or a backslash and the letter of its escape) in the low
// 16 bits, little endian, and its cost in the byte above. A byte from 0x80 up
// is zero, for the careful path.
var asciiItem = func() (t [256]uint32) {
	for c := 0; c < utf8.RuneSelf; c++ {
		t[c] = uint32(c) | 1<<16
	}
	t['\n'] = uint32('\\') | uint32('n')<<8 | 2<<16
	t['\r'] = uint32('\\') | uint32('r')<<8 | 2<<16
	return t
}()

// walkScratchLen is the size of the stack buffer boundField's cut walk fills
// before it writes to the builder. It is a power of two of at least
// utf8.UTFMax bytes.
const walkScratchLen = 512

// cleanRunTrigger is how many line-break-free items the cut walk takes one at a
// time before it looks for a long run to copy whole.
const cleanRunTrigger = 32

// indexLineBreak returns the index of the first LF or CR in s, or -1. Short
// fields are checked eight bytes at a time with plain integer arithmetic, which
// beats the call overhead of a vectorised search at the few-dozen-byte sizes
// most fields have. Long ones go to the vectorised search.
func indexLineBreak(s string) int {
	if len(s) > swarMaxLen {
		lf := strings.IndexByte(s, '\n')
		if lf == 0 {
			return 0
		}
		if lf > 0 {
			s = s[:lf]
		}
		if cr := strings.IndexByte(s, '\r'); cr >= 0 {
			return cr
		}
		return lf
	}
	n := len(s)
	if n < 8 {
		return scanLineBreak(s, 0, n)
	}
	if n <= 32 {
		// Up to four words, the last overlapping the one before it, in
		// straight-line code with no loop to carry.
		if lowByte(s, 0) || lowByte(s, n-8) || (n > 16 && lowByte(s, 8)) || (n > 24 && lowByte(s, 16)) {
			return scanLineBreak(s, 0, n)
		}
		return -1
	}
	for i := 0; i < n; i += 8 {
		if i+8 > n {
			i = n - 8
		}
		if lowByte(s, i) {
			if j := scanLineBreak(s, i, i+8); j >= 0 {
				return j
			}
		}
	}
	return -1
}

// lowByte reports whether any of the eight bytes of s from i is below 0x0E,
// which is a superset of LF and CR. s must hold eight bytes from i.
func lowByte(s string, i int) bool {
	s = s[i : i+8]
	x := uint64(s[0]) | uint64(s[1])<<8 | uint64(s[2])<<16 | uint64(s[3])<<24 |
		uint64(s[4])<<32 | uint64(s[5])<<40 | uint64(s[6])<<48 | uint64(s[7])<<56
	return (x-0x0e0e0e0e0e0e0e0e)&^x&0x8080808080808080 != 0
}

// scanLineBreak returns the index of the first LF or CR in s[from:to], or -1.
func scanLineBreak(s string, from, to int) int {
	for i := from; i < to; i++ {
		if c := s[i]; c == '\n' || c == '\r' {
			return i
		}
	}
	return -1
}

// swarMaxLen is the length up to which indexLineBreak scans eight bytes at a
// time.
const swarMaxLen = 64

// cleanPrefixLen returns how many leading bytes of value boundField can copy
// without looking at them: no line break among them, every one of them at least
// utf8.UTFMax short of the budget so the cut can't fall inside, and ending on a
// rune start so no sequence is split. A rune start is always the first byte of
// a decoded item, so the per-rune walk resumes exactly where it would have
// been.
func cleanPrefixLen(value string, budget int) int {
	end := min(len(value), budget-utf8.UTFMax)
	if end <= 0 {
		return 0
	}
	if lb := indexLineBreak(value[:end]); lb >= 0 {
		end = lb
	}
	for end > 0 && end < len(value) && !utf8.RuneStart(value[end]) {
		end--
	}
	return end
}

// retainedDisplay owns its storage so even a short request-line substring cannot
// keep the entire input allocation alive. The marker counts toward the byte cap.
func retainedDisplay(value string, limit int) string {
	if len(value) <= limit {
		return strings.Clone(value)
	}
	return boundField(value, limit)
}

// recordsAfter returns records with a cursor greater than after, oldest-first,
// capped at limit. It also returns the retained cursor window so callers can
// detect when a requested cursor has already been overwritten. It only reads;
// exportAfterChecked is the variant an export response uses.
func (rb *ring) recordsAfter(after uint64, limit int) ([]Record, uint64, uint64) {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	return rb.recordsAfterLocked(after, limit)
}

// exportAfterChecked is the export read: it raises the export watermark to the
// highest cursor it returns, under the same lock, so no fold can land in a
// record between it being read and the watermark covering it. validate is false
// for a request without a cursor. When validate is set and after is outside the
// retained window, the request will be answered 409 and nothing is delivered,
// so the watermark stays where it was and a later identical denial still folds. The window check and the raise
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

// recordsAfterLocked collects the records with a cursor above after, oldest
// first, up to limit (limit <= 0 means all). Cursors rise along the list, so it
// finds the first such record from whichever end is nearer in cursor terms and
// walks forward from there. The cost follows the records it returns and the
// distance from that end, not the ring size, and the result is sized to what it
// returns instead of to the ring.
func (rb *ring) recordsAfterLocked(after uint64, limit int) ([]Record, uint64, uint64) {
	if rb.size == 0 {
		return []Record{}, 0, rb.nextCur
	}

	oldestCursor := rb.buf[rb.first].Cursor
	latestCursor := rb.nextCur
	if rb.buf[rb.last].Cursor <= after {
		return []Record{}, oldestCursor, latestCursor
	}

	// avail is how many records the walk can yield: exact when the start was
	// found walking back from the tip, an upper bound otherwise.
	start, avail := rb.first, rb.size
	if after >= oldestCursor {
		if after-oldestCursor < latestCursor-after {
			for rb.buf[start].Cursor <= after {
				start = rb.next[start]
			}
		} else {
			start, avail = rb.last, 1
			for p := rb.prev[start]; p >= 0 && rb.buf[p].Cursor > after; p = rb.prev[p] {
				start = p
				avail++
			}
		}
	}

	n := avail
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([]Record, 0, n)
	// n bounds the walk, so a corrupt next link can't grow out without limit.
	for slot := start; slot >= 0 && len(out) < n; slot = rb.next[slot] {
		out = append(out, rb.buf[slot])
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
