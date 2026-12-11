// SPDX-License-Identifier: MIT

package edge

import (
	"context"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/protocol"
)

type outboundQueueState struct {
	mu     sync.Mutex
	bytes  int64
	closed bool
	// wake is closed (and cleared) whenever the sendPump finishes a frame or
	// the queue closes, so blocked bulk producers re-check capacity without
	// polling. Created lazily by the first waiter.
	wake chan struct{}
	// progress counts pump releases and closes. enqueueWait compares it on a
	// timer expiry so progress made while the producer goroutine was descheduled
	// still counts, instead of racing the wake channel against the timer.
	progress uint64
}

type outboundTarget struct {
	conn  *websocket.Conn
	ch    chan protocol.Envelope
	state *outboundQueueState
	// keyID is the signing key id of the session that owns this target,
	// captured with it so audit records for a request that outlives a
	// reconnect keep the dispatching session's key.
	keyID string
}

func (t outboundTarget) auditKeyID() audit.Option {
	return audit.WithKeyID(t.keyID)
}

type outboundEnqueueResult uint8

const (
	outboundEnqueued outboundEnqueueResult = iota
	outboundQueueClosed
	outboundByteLimitExceeded
	outboundFrameLimitExceeded
	outboundStalled
	outboundCanceled
)

func (s *outboundQueueState) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *outboundQueueState) enqueue(ch chan protocol.Envelope, env protocol.Envelope) outboundEnqueueResult {
	size := outboundEnvelopeBytes(env)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return outboundQueueClosed
	}
	if size > maxOutboundQueuedBytes-s.bytes {
		return outboundByteLimitExceeded
	}

	s.bytes += size
	select {
	case ch <- env:
		return outboundEnqueued
	default:
		s.bytes -= size
		return outboundFrameLimitExceeded
	}
}

// enqueueBelowBulkMark is the non-blocking enqueue for lossy messages. It only
// queues env while both the frame and byte bulk high-water marks leave room, so
// best-effort traffic never consumes the headroom reserved for control frames.
// The check and the send happen under one lock hold.
func (s *outboundQueueState) enqueueBelowBulkMark(ch chan protocol.Envelope, env protocol.Envelope) outboundEnqueueResult {
	size := outboundEnvelopeBytes(env)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return outboundQueueClosed
	}
	if size > bulkQueuedBytesLimit-s.bytes {
		return outboundByteLimitExceeded
	}
	if len(ch) >= bulkFrameLimit(ch) {
		return outboundFrameLimitExceeded
	}

	s.bytes += size
	select {
	case ch <- env:
		return outboundEnqueued
	default:
		s.bytes -= size
		return outboundFrameLimitExceeded
	}
}

// bulkFrameLimit is the queue depth at which bulk producers block: 75% of the
// channel capacity (192 of 256). The remaining frames are headroom that only
// control frames use, so pings, pongs, responses and stream_end are never
// starved behind a saturated bulk stream.
func bulkFrameLimit(ch chan protocol.Envelope) int {
	return cap(ch) - cap(ch)/4
}

// enqueueWait is enqueue for bulk frames. It queues env once both the frame
// and byte high-water marks leave room, and otherwise waits for the sendPump to
// release a frame. It returns outboundCanceled when ctx ends, outboundStalled
// when stall passes without any release (a consumer making progress keeps
// restarting the window), and outboundByteLimitExceeded for a frame that can
// never fit under the bulk byte limit.
func (s *outboundQueueState) enqueueWait(ctx context.Context, ch chan protocol.Envelope, env protocol.Envelope, stall time.Duration) outboundEnqueueResult {
	size := outboundEnvelopeBytes(env)
	if size > bulkQueuedBytesLimit {
		return outboundByteLimitExceeded
	}
	frameLimit := bulkFrameLimit(ch)

	timer := time.NewTimer(stall)
	defer timer.Stop()
	s.mu.Lock()
	seen := s.progress
	s.mu.Unlock()
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return outboundQueueClosed
		}
		if len(ch) < frameLimit && size <= bulkQueuedBytesLimit-s.bytes {
			s.bytes += size
			select {
			case ch <- env:
				s.mu.Unlock()
				return outboundEnqueued
			default:
				s.bytes -= size
			}
		}
		if s.wake == nil {
			s.wake = make(chan struct{})
		}
		wake := s.wake
		s.mu.Unlock()

		select {
		case <-wake:
			// The pump made progress; restart the stall window.
			// Reset discards a fire nobody received (timer channels are
			// synchronous since Go 1.23), so no drain is needed first.
			timer.Reset(stall)
			s.mu.Lock()
			seen = s.progress
			s.mu.Unlock()
		case <-ctx.Done():
			return outboundCanceled
		case <-timer.C:
			// wake and the timer can both be ready when this goroutine was
			// descheduled, and select picks one at random. Only evict when the
			// pump really made no progress since the window started.
			s.mu.Lock()
			moved := s.progress != seen
			seen = s.progress
			s.mu.Unlock()
			if !moved {
				return outboundStalled
			}
			timer.Reset(stall)
		}
	}
}

// signalLocked wakes every bulk producer waiting in enqueueWait. s.mu must be
// held.
func (s *outboundQueueState) signalLocked() {
	s.progress++
	if s.wake != nil {
		close(s.wake)
		s.wake = nil
	}
}

func (s *outboundQueueState) release(env protocol.Envelope) {
	s.mu.Lock()
	// Tests and the handshake may inject unreserved envelopes directly, which
	// would take the count below zero. The production queue path always
	// reserves through enqueue.
	s.bytes = max(s.bytes-outboundEnvelopeBytes(env), 0)
	s.signalLocked()
	s.mu.Unlock()
}

func (s *outboundQueueState) closeAndDiscard(ch chan protocol.Envelope) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.signalLocked()
	for {
		select {
		case env := <-ch:
			s.bytes = max(s.bytes-outboundEnvelopeBytes(env), 0)
		default:
			return
		}
	}
}

func outboundEnvelopeBytes(env protocol.Envelope) int64 {
	return int64(len(env.Type) + len(env.Data))
}
