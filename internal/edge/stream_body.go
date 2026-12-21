// SPDX-License-Identifier: MIT

package edge

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/codeswhat/portwing/internal/protocol"
)

// pendingRequestBody accumulates the stream/stream_end frames that follow a
// request.bodyStream=true request until it can be dispatched to
// handleRequestTo with a fully reassembled Body.
type pendingRequestBody struct {
	req    protocol.RequestMessage
	target outboundTarget
	// buf is the reassembly buffer. Its len is the bytes received and its cap
	// is what the aggregate budget charges, because cap is the memory actually
	// held. It is grown only by growPendingBodyLocked, which prices the growth
	// against the budget before it allocates.
	buf []byte
	// declared is the Content-Length the request announced, or 0 when it gave
	// none. It sizes the first allocation so a declared upload is assembled in
	// one backing array instead of being doubled up to size.
	declared int64
	timer    *time.Timer
	// gen counts how many times the idle timer has been armed for this
	// entry. time.Timer.Reset does not cancel an AfterFunc whose deadline
	// already elapsed, so a timeout callback can still be in flight when a
	// chunk re-arms the timer; each callback carries the gen it was armed
	// with and no-ops when it no longer matches. Guarded by pendingBodiesMu.
	//
	// It separates armings of this entry and nothing more. Every entry
	// starts at 0, so it cannot separate this entry from a later one
	// registered under the same RequestID; that is the entry-pointer half of
	// failPendingBody's match.
	gen uint64
}

// registerPendingBody records a request.bodyStream=true request and starts
// its idle timeout, deferring dispatch until finishPendingBody sees the
// matching stream_end. A duplicate RequestID (a second bodyStream=true
// request arriving before the first finished), or a request that would push
// the agent past maxPendingRequestBodies concurrent reassemblies, is
// rejected with a TypeError instead of silently clobbering the in-flight
// reassembly or growing the map without bound.
func (c *Client) registerPendingBody(req protocol.RequestMessage, target outboundTarget) {
	if req.RequestID == "" {
		slog.Warn("streamed request body missing requestId, rejecting")
		_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
			Message: "streamed request body requires requestId",
		})
		return
	}

	c.pendingBodiesMu.Lock()
	if c.pendingBodies == nil {
		c.pendingBodies = make(map[string]*pendingRequestBody)
	}
	if _, exists := c.pendingBodies[req.RequestID]; exists {
		c.pendingBodiesMu.Unlock()
		slog.Warn("duplicate requestId for streamed request body, rejecting", "request_id", c.logControllerText(req.RequestID))
		_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
			Message:   "duplicate requestId for streamed request body",
			RequestID: req.RequestID,
		})
		return
	}
	if len(c.pendingBodies) >= maxPendingRequestBodies {
		c.pendingBodiesMu.Unlock()
		slog.Warn("concurrent streamed request body limit reached, rejecting", "max", maxPendingRequestBodies, "request_id", c.logControllerText(req.RequestID))
		c.auditRefusedRawExecStart(req.Method, req.Path, target.auditKeyID())
		_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
			Message:   "agent busy: too many concurrent streamed request bodies",
			RequestID: req.RequestID,
		})
		return
	}
	pb := &pendingRequestBody{req: req, target: target, declared: declaredBodySize(req.Headers)}
	// The callback names the entry it was armed for, not just the RequestID
	// it is filed under: the ID is freed and re-registered while a callback
	// for it may already be running (the teardown drain then the controller's
	// retry, or stream_end then a second request under the same ID), and the
	// successor starts at gen 0 exactly like this one. gen 0 is this first
	// timer's arming generation; appendPendingBody bumps it on every re-arm
	// so a callback that already fired can tell it lost the race and must not
	// fail a live upload.
	pb.timer = time.AfterFunc(requestBodyStreamIdleTimeout, func() {
		c.failPendingBody(req.RequestID, pb, 0)
	})
	c.pendingBodies[req.RequestID] = pb
	c.pendingBodiesMu.Unlock()
}

// cancelPendingBody abandons an upload without ever dispatching a partial body.
// Older agents ignore the cancellation frame and expire the upload normally.
// It reports whether a pending upload was registered under requestID.
func (c *Client) cancelPendingBody(requestID string) bool {
	c.pendingBodiesMu.Lock()
	pb := c.pendingBodies[requestID]
	delete(c.pendingBodies, requestID)
	c.pendingBodiesMu.Unlock()
	if pb == nil {
		return false
	}
	pb.timer.Stop()
	return true
}

// appendPendingBody decodes and appends one stream chunk to the pending body
// registered under requestID. It reports false when requestID has no
// registered pending body (an adapter-owned stream, or a chunk that lost its
// race with an already-finished/failed/timed-out one), leaving env.Data
// untouched so the caller can fall through to adapter.HandleMessage. It
// reports true for everything else, including a decode failure or a
// per-request/aggregate size overflow — all of those fail the request
// (TypeError) and clean up, but the chunk was still consumed as belonging to
// this path.
func (c *Client) appendPendingBody(requestID, encodedChunk string) bool {
	c.pendingBodiesMu.Lock()
	pb, ok := c.pendingBodies[requestID]
	if !ok {
		c.pendingBodiesMu.Unlock()
		return false
	}

	decoded, err := base64.StdEncoding.DecodeString(encodedChunk)
	if err != nil {
		delete(c.pendingBodies, requestID)
		timer, target := pb.timer, pb.target
		c.pendingBodiesMu.Unlock()
		timer.Stop()
		_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
			Message:   "invalid base64 in streamed request body chunk",
			RequestID: requestID,
		})
		return true
	}

	if len(decoded) == 0 {
		c.pendingBodiesMu.Unlock()
		return true
	}

	// Two ceilings: this body on its own, and every streamed body the agent
	// is holding added together. The aggregate one is what bounds agent
	// memory, since the per-request cap multiplies by however many requests
	// are open, and it counts dispatched bodies too — those bytes are still
	// resident for the whole Docker round trip. The aggregate is charged by
	// backing capacity, so growth is priced and admitted before it allocates.
	overflow := c.growPendingBodyLocked(pb, len(decoded))
	if overflow != "" {
		delete(c.pendingBodies, requestID)
		timer, target := pb.timer, pb.target
		c.pendingBodiesMu.Unlock()
		timer.Stop()
		_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
			Message:   overflow,
			RequestID: requestID,
		})
		return true
	}

	pb.buf = append(pb.buf, decoded...)
	// Re-arm on forward progress, so a slow-but-steady multi-chunk upload
	// isn't held to the same deadline as a stalled one. Reset alone is not
	// enough: it cannot recall an AfterFunc whose deadline already elapsed,
	// so a callback queued while this chunk held the lock would still find
	// the entry and fail an upload that was making progress. Bump gen and
	// arm a fresh timer, which leaves any in-flight callback stale.
	pb.gen++
	gen := pb.gen
	pb.timer.Stop()
	pb.timer = time.AfterFunc(requestBodyStreamIdleTimeout, func() {
		c.failPendingBody(requestID, pb, gen)
	})
	c.pendingBodiesMu.Unlock()
	return true
}

// streamedBodyBytesLocked sums every streamed request body the agent is
// currently holding: the reassembly buffers still filling in pendingBodies,
// plus the reassembled bodies dispatchingBodies is holding open across their
// Docker round trip. The caller must hold pendingBodiesMu, which is also what
// makes the sum safe to read: every removal path deletes its entry before
// releasing the lock, so an entry visible here is one nobody else is writing
// to.
//
// Summing two maps instead of maintaining one int64 counter is deliberate,
// and the reason survived adding the dispatch stage. pendingBodies has four
// removal sites (stream_end, a base64 decode failure, either size cap, and
// the idle timeout) and every one of them already deletes its entry, so no
// bookkeeping can drift there however many more get added. Only the dispatch
// stage needs an explicit reservation, and it has exactly one insert
// (finishPendingBody, under this lock) and one release (the sole defer in
// dispatchStreamedBody). Don't "simplify" this back into a counter: that puts
// a decrement on all five paths, and delete is idempotent where a subtraction
// is not, so a double release here is a no-op instead of silent negative
// drift. O(len(pendingBodies) + len(dispatchingBodies)); the first is capped
// by maxPendingRequestBodies and the second by the streamed requests in
// flight to Docker (streamSem) plus the short-lived rejections readPump has
// just spawned.
func (c *Client) streamedBodyBytesLocked() int64 {
	var total int64
	for _, pb := range c.pendingBodies {
		total += int64(cap(pb.buf))
	}
	for _, n := range c.dispatchingBodies {
		total += n
	}
	return total
}

// declaredBodySize returns the Content-Length a streamed request announced in
// its headers, or 0 when it gave none or an unusable one. It is only a sizing
// hint: the real limits are enforced on the bytes that arrive.
func declaredBodySize(headers map[string]string) int64 {
	for k, v := range headers {
		if !strings.EqualFold(k, "Content-Length") {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return 0
		}
		// A negative length is unusable and reads as none, the same as zero.
		return max(n, 0)
	}
	return 0
}

// nextBodyCap picks the backing capacity for a buffer that has to hold need
// bytes and currently has oldCap. A declared size sets the first allocation
// outright, so an upload that tells the truth is assembled in one array with
// no regrowth. Otherwise small buffers double and large ones grow by a
// quarter: append's doubling would leave up to half of a large buffer unused
// while the budget charged for all of it.
func nextBodyCap(oldCap, need int, declared int64) int {
	// Plain ifs, not a switch: Go's coverage profile has no block for a case
	// expression, so the mutation tool reads those as uncovered.
	if oldCap == 0 && declared > 0 && declared <= maxRequestBodyStream {
		return max(need, int(declared))
	}
	if oldCap < 1<<20 {
		return max(need, 2*oldCap, 4096)
	}
	return max(need, oldCap+oldCap/4)
}

// growPendingBodyLocked makes room in pb.buf for extra more bytes and returns
// the rejection message when the upload may not grow, leaving pb.buf as it
// was. The caller must hold pendingBodiesMu.
//
// The budget is charged for what is allocated. Growing copies, so the old and
// the new array are both resident until the copy finishes: the check prices
// that peak (everything already charged, which includes the old array, plus
// the new one) and drops to an exact fit when the preferred headroom does not
// fit, rather than allocating past the limit. A buffer that already has room takes the bytes
// with no allocation.
func (c *Client) growPendingBodyLocked(pb *pendingRequestBody, extra int) string {
	need := int64(len(pb.buf)) + int64(extra)
	if need > maxRequestBodyStream {
		return fmt.Sprintf("streamed request body exceeds %d byte limit", maxRequestBodyStream)
	}
	if need <= int64(cap(pb.buf)) {
		return ""
	}
	newCap := int64(nextBodyCap(cap(pb.buf), int(need), pb.declared))
	newCap = min(newCap, maxRequestBodyStream)
	allowed := maxStreamedRequestBodyBytes - c.streamedBodyBytesLocked()
	if allowed < need {
		return fmt.Sprintf("streamed request bodies exceed the %d byte aggregate in-memory limit", maxStreamedRequestBodyBytes)
	}
	if newCap > allowed {
		// The preferred headroom does not fit beside what is already held.
		// Take exactly what the bytes need instead of the whole remainder, so
		// one upload under pressure cannot starve the rest of the budget.
		newCap = need
	}
	grown := make([]byte, len(pb.buf), newCap)
	copy(grown, pb.buf)
	pb.buf = grown
	return ""
}

// finishPendingBody removes and returns the reassembled request for
// requestID, ready for handleRequestTo, when stream_end names a registered
// pending body. It reports false for an unregistered requestID, so the
// caller can fall through to adapter.HandleMessage unchanged.
//
// The returned reservation is the dispatchingBodies key holding this body's
// bytes against maxStreamedRequestBodyBytes for as long as the caller keeps
// req.Body alive. Only dispatchStreamedBody may release it; a caller that
// takes a reservation and drops it on the floor leaks that many bytes of
// budget for the life of the process.
func (c *Client) finishPendingBody(requestID string) (protocol.RequestMessage, outboundTarget, uint64, bool) {
	c.pendingBodiesMu.Lock()
	pb, ok := c.pendingBodies[requestID]
	if !ok {
		c.pendingBodiesMu.Unlock()
		return protocol.RequestMessage{}, outboundTarget{}, 0, false
	}
	delete(c.pendingBodies, requestID)
	// Move the reservation from the reassembly stage to the dispatch stage
	// under the same lock as the delete above, so the aggregate sum never
	// dips between the two and no concurrent chunk can be admitted into a
	// gap. The charge is the buffer's capacity, the memory it really holds,
	// and the body below is that same array rather than a copy, so the
	// reservation stays accurate for as long as the request is in flight.
	if c.dispatchingBodies == nil {
		c.dispatchingBodies = make(map[uint64]int64)
	}
	c.nextDispatchSeq++
	reservation := c.nextDispatchSeq
	c.dispatchingBodies[reservation] = int64(cap(pb.buf))
	timer := pb.timer
	c.pendingBodiesMu.Unlock()
	timer.Stop()

	req := pb.req
	// Hand the assembled array over instead of copying it: pb is discarded
	// here and nothing else writes to pb.buf once it has left pendingBodies.
	req.Body = json.RawMessage(pb.buf)
	req.BodyStream = false
	return req, pb.target, reservation, true
}

// releaseDispatchingBody drops the reservation finishPendingBody made for one
// dispatched body, once the bytes are no longer held. Deleting a map key is
// idempotent, so a double release is a no-op rather than the negative drift a
// counter decrement would leave behind.
func (c *Client) releaseDispatchingBody(reservation uint64) {
	c.pendingBodiesMu.Lock()
	delete(c.dispatchingBodies, reservation)
	c.pendingBodiesMu.Unlock()
}

// failPendingBody is the idle-timeout callback for a pending body: it
// removes the entry and reports the timeout to the controller as a
// TypeError, but only when the entry filed under requestID is still the one
// this callback was armed for (want), at the generation it was armed with
// (gen).
//
// Both halves of that match are needed, and they cover different races.
//
// The entry pointer is what stops a fired callback from killing a successor.
// time.Timer.Stop does not wait for a callback that has already started, so
// one can be parked on this mutex while its entry is removed and the same
// RequestID is registered again: failAllPendingBodies then the controller's
// retry on the new connection is the reachable case, and finishPendingBody or
// appendPendingBody's cleanup paths followed by a re-use of the ID is the
// same shape within one connection. The successor is a fresh entry at gen 0,
// so requestID and gen alone match it and this callback would delete a live
// upload and time it out on the wire. Comparing the entry instead cannot
// match a successor: a successor is always a different allocation, and the
// closure holds want alive, so its address is not recycled underneath the
// comparison.
//
// The generation covers what identity cannot: the same entry re-arming its
// timer on each nonempty chunk. Reset cannot recall an AfterFunc whose deadline
// already elapsed, so a callback queued before the chunk landed still points
// at the live entry and must drop its firing.
//
// (The size-cap and decode-failure paths clean up inline in
// appendPendingBody.)
func (c *Client) failPendingBody(requestID string, want *pendingRequestBody, gen uint64) {
	c.pendingBodiesMu.Lock()
	pb, ok := c.pendingBodies[requestID]
	if !ok || pb != want || pb.gen != gen {
		c.pendingBodiesMu.Unlock()
		return
	}
	delete(c.pendingBodies, requestID)
	timer, target := pb.timer, pb.target
	c.pendingBodiesMu.Unlock()
	timer.Stop()
	_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
		Message:   fmt.Sprintf("streamed request body timed out after %s waiting for stream_end", requestBodyStreamIdleTimeout),
		RequestID: requestID,
	})
}

// failAllPendingBodies drops every streamed request body still reassembling
// and releases its RequestID. It is closeAllExecSessions' sibling on the same
// teardown path: both own per-connection state that the next connection must
// not inherit.
//
// Without it a dropped tunnel leaves the entries registered with their idle
// timers running, so the controller's retry of the same RequestID after
// reconnect is answered with a duplicate-requestId rejection until
// requestBodyStreamIdleTimeout expires — up to 30 seconds of a request that
// can never succeed, on a connection that is otherwise healthy.
//
// Nothing goes on the wire. sendPump has already returned by the time teardown
// runs, so its queue reports closed and every send would take the eviction
// branch instead: a spurious "evicting controller connection" warning and a
// second Close on the conn that connect is about to close anyway, per pending
// body. closeAllExecSessions is silent for the same reason.
//
// Swapping the map out under the lock before touching any timer is what makes
// this safe against a timeout callback racing it: failPendingBody looks the
// entry up under the same lock, finds nothing, and returns without sending.
// Stopping an already-fired timer is a no-op, so the two cannot double-fail
// one request.
//
// The swap is not enough on its own once the controller reconnects, because
// by then the table is not empty: the retry has registered a fresh entry
// under the same RequestID, at the same gen 0 the drained one was armed at.
// What keeps a callback parked since the old connection from deleting it is
// that failPendingBody matches on the entry it was armed for, not on the
// RequestID.
func (c *Client) failAllPendingBodies() {
	c.pendingBodiesMu.Lock()
	dropped := c.pendingBodies
	c.pendingBodies = nil
	c.pendingBodiesMu.Unlock()

	if len(dropped) == 0 {
		return
	}
	for requestID, pb := range dropped {
		pb.timer.Stop()
		slog.Debug("dropping streamed request body: controller connection lost",
			"request_id", c.logControllerText(requestID))
	}
	slog.Warn("controller connection lost with streamed request bodies in flight",
		"count", len(dropped))
}
