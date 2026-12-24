// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"encoding/json"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

// Bounds on the in-memory ring of dd:container-event payloads kept for replay.
// Eviction is oldest first and fires when any one bound is exceeded. They are
// internal, not operator knobs.
const (
	defaultReplayMaxEvents = 512
	defaultReplayMaxBytes  = 1 << 20
	defaultReplayMaxAge    = 15 * time.Minute
)

// replayEntry is one produced dd:container-event payload. seq orders entries by
// arrival and is unique within the process, so two events sharing a timeNano
// are still told apart.
type replayEntry struct {
	seq  uint64
	at   time.Time
	size int
	msg  protocol.DDContainerEventMessage
}

// eventRing holds the dd:container-event payloads the agent produced, bounded
// by count, total encoded bytes and age. It also holds the delivery watermark:
// the seq of the newest event confirmed written to a controller session.
type eventRing struct {
	mu        sync.Mutex
	maxEvents int
	maxBytes  int
	maxAge    time.Duration
	now       func() time.Time

	entries   []replayEntry
	bytes     int
	nextSeq   uint64
	delivered uint64
}

func newEventRing() *eventRing {
	return &eventRing{
		maxEvents: defaultReplayMaxEvents,
		maxBytes:  defaultReplayMaxBytes,
		maxAge:    defaultReplayMaxAge,
		now:       time.Now,
	}
}

// evictLocked drops entries older than maxAge, then the oldest ones until the
// count and byte bounds hold.
func (r *eventRing) evictLocked() {
	cutoff := r.now().Add(-r.maxAge)
	drop := 0
	for drop < len(r.entries) {
		e := r.entries[drop]
		if e.at.After(cutoff) && len(r.entries)-drop <= r.maxEvents && r.bytes <= r.maxBytes {
			break
		}
		r.bytes -= e.size
		drop++
	}
	if drop > 0 {
		// Reslice instead of copying the survivors on every eviction: with a
		// full ring that copy ran on every add. Clearing the dropped slots lets
		// their strings go, and append reclaims the front when it regrows.
		clear(r.entries[:drop])
		r.entries = r.entries[drop:]
	}
}

// add appends msg and returns its entry. With dedupe set it returns false,
// leaving the ring untouched, when an entry with the same dedupeKey is already
// held. Callers pass dedupe=false for an event with only second resolution,
// whose key doesn't identify one occurrence.
func (r *eventRing) add(msg protocol.DDContainerEventMessage, dedupe bool) (replayEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if dedupe && msg.DedupeKey != "" {
		for i := len(r.entries) - 1; i >= 0; i-- {
			if r.entries[i].msg.DedupeKey == msg.DedupeKey {
				return replayEntry{}, false
			}
		}
	}
	e := r.appendLocked(msg)
	r.evictLocked()
	return e, true
}

// appendLocked stores msg as the newest entry. The caller holds r.mu.
func (r *eventRing) appendLocked(msg protocol.DDContainerEventMessage) replayEntry {
	// The payload holds only strings, ints and pointers, so Marshal can't fail.
	encoded, _ := json.Marshal(msg)
	r.nextSeq++
	e := replayEntry{seq: r.nextSeq, at: r.now(), size: len(encoded), msg: msg}
	r.entries = append(r.entries, e)
	r.bytes += e.size
	return e
}

// after returns the held entries with seq greater than seq, oldest first, after
// evicting the aged-out ones.
func (r *eventRing) after(seq uint64) []replayEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evictLocked()
	// seq is strictly increasing along entries, so the first one past it is
	// found by search and the result is sized exactly.
	i := sort.Search(len(r.entries), func(i int) bool { return r.entries[i].seq > seq })
	if i == len(r.entries) {
		return nil
	}
	return append([]replayEntry(nil), r.entries[i:]...)
}

// markDelivered advances the watermark to seq.
func (r *eventRing) markDelivered(seq uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if seq > r.delivered {
		r.delivered = seq
	}
}

// markDeliveredKey advances the watermark to the entry with that dedupeKey. An
// entry already evicted leaves it unchanged.
func (r *eventRing) markDeliveredKey(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.entries) - 1; i >= 0; i-- {
		if r.entries[i].msg.DedupeKey == key {
			if r.entries[i].seq > r.delivered {
				r.delivered = r.entries[i].seq
			}
			return
		}
	}
}

func (r *eventRing) deliveredSeq() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.delivered
}

// replaySession is the replay state of one authenticated edge controller
// session. cursor is the newest seq handed to the session's sender. live
// reports whether new events go straight out; until the replay loop has caught
// up they are only recorded in the ring, which the loop drains in order.
// running reports whether a replay loop owns the session. All fields except the
// immutable ctx and sender are guarded by Adapter.sessMu.
type replaySession struct {
	ctx     context.Context
	sender  adapter.MessageSender
	cursor  uint64
	live    bool
	running bool
}

func (a *Adapter) eventRing() *eventRing {
	a.ringOnce.Do(func() {
		if a.ring == nil {
			a.ring = newEventRing()
		}
	})
	return a.ring
}

// recordEvent maps a Docker event and stores it in the ring, waiting for a die
// event's inspect. It returns false for an event Drydock doesn't consume and for
// one already held. The event loop uses dispatchEvent instead, which does not
// wait.
func (a *Adapter) recordEvent(ctx context.Context, event docker.DockerEvent) (replayEntry, bool) {
	msg, ok := ContainerEventFromDocker(event)
	if !ok {
		return replayEntry{}, false
	}
	if a.needsInspect(msg, event) {
		msg.ExitCode = pickExitCode(msg.ExitCode, a.inspectedExitCode(ctx, event))
	}
	return a.eventRing().add(msg, event.TimeNano != 0)
}

// dieInspectTimeout bounds the inspect behind one die event, so a slow daemon
// can't hold one event's slot for long.
const dieInspectTimeout = 3 * time.Second

// inspectedExitCode returns the container's State.ExitCode, to replace a die
// event's exit code. The event attributes aren't reliable: Docker copies
// container labels into them after exitCode, so a label named exitCode wins, and
// Podman's compat stream overwrites the attribute. It returns nil, keeping the
// attribute, when inspect fails (an auto-removed container is already gone),
// the container is running again, or its latest run started after the event.
func (a *Adapter) inspectedExitCode(ctx context.Context, event docker.DockerEvent) *int {
	if a.dockerClient == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, dieInspectTimeout)
	defer cancel()
	info, err := a.dockerClient.InspectContainer(ctx, event.ContainerID())
	if err != nil || (info.State.Running && !info.State.Restarting) {
		return nil
	}
	if startedAt, err := time.Parse(time.RFC3339Nano, info.State.StartedAt); err == nil {
		// Older daemons may only report the event's whole second. A start
		// in that same second could belong to the event's run.
		if event.TimeNano != 0 {
			if startedAt.After(time.Unix(0, event.TimeNano)) {
				return nil
			}
		} else if event.Time != 0 && startedAt.Unix() > event.Time {
			return nil
		}
	}
	code := info.State.ExitCode
	return &code
}

// RecordDockerEvent holds an event that fired while no controller was connected,
// to be replayed (adapter.ContainerEventRecorder). The edge client decides "not
// connected" a moment before this runs, so a session may have gone live in
// between. It is then put back into catch-up so the replay loop sends this event
// before any newer live one, and the delivery watermark can't pass it.
func (a *Adapter) RecordDockerEvent(event docker.DockerEvent) {
	a.dispatchEvent(context.Background(), event, func(replayEntry) {
		a.sessMu.Lock()
		defer a.sessMu.Unlock()
		if s := a.sess; s != nil && s.ctx.Err() == nil && s.live {
			s.live = false
			a.kickReplayLocked(s)
		}
	})
}

// ContainerEventDelivered advances the replay watermark once the edge send pump
// has written a dd:container_event frame (adapter.ContainerEventDeliveryObserver).
func (a *Adapter) ContainerEventDelivered(data json.RawMessage) {
	var frame struct {
		DedupeKey string `json:"dedupeKey"`
	}
	if json.Unmarshal(data, &frame) != nil || frame.DedupeKey == "" {
		return
	}
	a.eventRing().markDeliveredKey(frame.DedupeKey)
}

// beginReplaySession starts the replay state for a newly authenticated edge
// session. Its cursor starts at the delivery watermark, so everything produced
// after the last event a controller was sent is replayed, except what was sent
// directly on this very connection before the session began (the first
// connection's queue is published a moment before OnConnect), which would
// otherwise go out twice. That exemption is consumed here: if the connection
// dies before the frame is written, the watermark never reached it, so the next
// session replays it.
func (a *Adapter) beginReplaySession(ctx context.Context, sender adapter.MessageSender) *replaySession {
	s := &replaySession{
		ctx:     ctx,
		sender:  sender,
		running: true,
	}
	a.sessMu.Lock()
	defer a.sessMu.Unlock()
	s.cursor = max(a.eventRing().deliveredSeq(), a.directSeq)
	a.directSeq = 0
	a.sess = s
	return s
}

// sendLiveEvent sends one freshly recorded event on the current session. An
// event with no live session stays in the ring for the next replay; a session
// that is still catching up, or whose send fails, falls back to the replay loop
// so the event is neither skipped nor sent twice.
func (a *Adapter) sendLiveEvent(sender adapter.MessageSender, entry replayEntry) {
	a.sessMu.Lock()
	defer a.sessMu.Unlock()
	s := a.sess
	if s == nil {
		// No OnConnect has run yet (the first connection's queue is published a
		// moment before it, or a caller never starts a session). Send straight
		// away unless an older event is still waiting, which must go first. This
		// does not move the delivery watermark: only a confirmed write does, so
		// an event lost with the socket is replayed by the session that follows.
		pending := a.eventRing().after(max(a.eventRing().deliveredSeq(), a.directSeq))
		if len(pending) > 1 {
			return
		}
		if err := sender.SendTypedMessage(protocol.TypeDDContainerEvent, entry.msg); err != nil {
			slog.Warn("failed to send typed message", "type", protocol.TypeDDContainerEvent, "error", err)
			return
		}
		a.directSeq = entry.seq
		return
	}
	if s.ctx.Err() != nil {
		return
	}
	if entry.seq <= s.cursor {
		// The replay loop already sent it, between its being recorded and now.
		return
	}
	if !s.live {
		a.kickReplayLocked(s)
		return
	}
	if err := sender.SendTypedMessage(protocol.TypeDDContainerEvent, entry.msg); err != nil {
		slog.Debug("live container event not sent, replaying it", "action", entry.msg.Action, "error", err)
		s.live = false
		a.kickReplayLocked(s)
		return
	}
	s.cursor = entry.seq
}

func (a *Adapter) kickReplayLocked(s *replaySession) {
	if s.running {
		return
	}
	s.running = true
	go a.runReplay(s)
}

// runReplay sends every ring entry past the session cursor, in order, flagged
// replayed, then flips the session live. Sends happen outside sessMu; the final
// emptiness check and the flip happen under it, so an event recorded meanwhile
// is either sent here or sent live, never both.
func (a *Adapter) runReplay(s *replaySession) {
	ring := a.eventRing()
	stop := func() {
		a.sessMu.Lock()
		s.running = false
		a.sessMu.Unlock()
	}
	for {
		a.sessMu.Lock()
		cursor := s.cursor
		a.sessMu.Unlock()

		entries := ring.after(cursor)
		if len(entries) == 0 {
			a.sessMu.Lock()
			if len(ring.after(s.cursor)) == 0 {
				s.live = true
				s.running = false
				a.sessMu.Unlock()
				return
			}
			a.sessMu.Unlock()
			continue
		}
		for _, e := range entries {
			if s.ctx.Err() != nil {
				stop()
				return
			}
			msg := e.msg
			msg.Replayed = true
			if err := sendReplayed(s.ctx, s.sender, msg); err != nil {
				if s.ctx.Err() == nil {
					slog.Warn("container event replay interrupted", "error", err)
				}
				stop()
				return
			}
			a.sessMu.Lock()
			s.cursor = e.seq
			a.sessMu.Unlock()
		}
	}
}

// sendReplayed sends one catch-up event, with backpressure when the sender
// supports it so a replay of a full ring can't evict the connection.
func sendReplayed(ctx context.Context, sender adapter.MessageSender, msg protocol.DDContainerEventMessage) error {
	if bulk, ok := sender.(adapter.BulkMessageSender); ok {
		return bulk.SendBulkTypedMessage(ctx, protocol.TypeDDContainerEvent, msg)
	}
	return sender.SendTypedMessage(protocol.TypeDDContainerEvent, msg)
}
