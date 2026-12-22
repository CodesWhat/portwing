// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"sync"

	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

// A die event needs an inspect (applyInspectedExitCode) before it is recorded,
// and the event loop that calls OnDockerEvent is one goroutine for every
// event. Inspecting inline made a burst of N dies cost N times the daemon's
// latency (up to dieInspectTimeout each) with the loop blocked, so every event
// behind them waited. The pipeline below takes the inspect off the loop and
// keeps order: every event queues behind the ones before it, the dies among the
// first dieInspectConcurrency queued ones that need an inspect have theirs
// running, and one worker records the queue head first, so ring order and
// sequence numbers are still the daemon's arrival order. With nothing queued,
// an event that needs no inspect is recorded inline.
//
// The queue is bounded. When it is full OnDockerEvent waits for room, so a daemon
// that hangs inspects backs up into the Docker event stream instead of growing
// memory. Nothing is dropped, and no die is recorded un-inspected because of the
// bound.
const (
	// dieInspectConcurrency is the lookahead window: the most inspects started
	// and not yet recorded. The next die's inspect starts when the head is
	// recorded, so an inspect runs about one round after its event, not after the
	// whole backlog.
	dieInspectConcurrency = 8
	// maxQueuedEvents bounds the events held in the pipeline, the head included.
	maxQueuedEvents = 1024
)

// pipedEvent is one event in the ordered queue.
type pipedEvent struct {
	event docker.DockerEvent
	msg   protocol.DDContainerEventMessage
	after func(replayEntry)
	// ctx runs the inspect. It outlives the caller's ctx on purpose (see
	// startInspectsLocked); nil for an event with no inspect.
	ctx context.Context
	// done is closed once the inspect finished; nil for an event with none.
	done chan struct{}
	// code is the inspected exit code, nil to keep the attribute. Written
	// before done closes.
	code *int
}

type eventPipeline struct {
	mu    sync.Mutex
	queue []*pipedEvent
	// started counts the queued events whose inspect was started and whose event
	// is not recorded yet; nextStart is the queue index of the first event the
	// lookahead has not looked at.
	started   int
	nextStart int
	// room is closed, and replaced on demand, when the queue shrinks, to wake a
	// caller waiting for space.
	room    chan struct{}
	running bool
	stopped chan struct{}
	// inline makes dispatchEvent record each event before it returns, waiting
	// for a die's inspect. Tests that assert on one event at a time set it; the
	// agent never does.
	inline bool
}

// needsInspect reports whether msg is a die event whose exit code inspect
// replaces. A replayed die is skipped, since inspect describes the container
// now, not then.
func (a *Adapter) needsInspect(msg protocol.DDContainerEventMessage, event docker.DockerEvent) bool {
	return a.dockerClient != nil && msg.Action == "die" && !event.Replayed
}

// dispatchEvent maps event, records it in the ring in arrival order and calls
// after with the entry. It does not wait for a die's inspect: it returns at
// once and after runs from the pipeline's worker, in order with every other
// event. An event Drydock doesn't consume, or one already held, never calls
// after.
//
// It does wait while the queue is full, without holding the pipeline lock, and
// the worker never needs anything the waiting caller holds, so the queue
// always drains. A cancelled ctx ends the wait: the event is queued past the
// bound, by one event per caller, rather than dropped.
func (a *Adapter) dispatchEvent(ctx context.Context, event docker.DockerEvent, after func(replayEntry)) {
	msg, ok := ContainerEventFromDocker(event)
	if !ok {
		return
	}
	p := &a.pipe
	if p.inline {
		if entry, ok := a.recordEvent(ctx, event); ok {
			after(entry)
		}
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.stopped == nil && len(p.queue) >= maxQueuedEvents {
		if p.room == nil {
			p.room = make(chan struct{})
		}
		room := p.room
		p.mu.Unlock()
		select {
		case <-room:
			p.mu.Lock()
			continue
		case <-ctx.Done():
			p.mu.Lock()
		}
		break
	}
	if p.stopped != nil {
		return
	}
	inspect := a.needsInspect(msg, event)
	if !inspect && !p.running && len(p.queue) == 0 {
		if entry, ok := a.eventRing().add(msg, event.TimeNano != 0); ok {
			after(entry)
		}
		return
	}
	item := &pipedEvent{event: event, msg: msg, after: after}
	if inspect {
		// The inspect reads the container's state, which does not depend on the
		// caller. The per-event ctx is the tunnel's, and it ends when the tunnel
		// drops, which would fail every queued inspect and leave the spoofable
		// event attribute in the events replay keeps.
		item.ctx = context.WithoutCancel(ctx)
		item.done = make(chan struct{})
	}
	p.queue = append(p.queue, item)
	a.startInspectsLocked()
	if !p.running {
		p.running = true
		go a.drainEvents()
	}
}

// startInspectsLocked starts the inspects of the dies in the lookahead window.
// The caller holds pipe.mu.
func (a *Adapter) startInspectsLocked() {
	p := &a.pipe
	for p.started < dieInspectConcurrency && p.nextStart < len(p.queue) {
		item := p.queue[p.nextStart]
		p.nextStart++
		if item.done == nil {
			continue
		}
		p.started++
		go a.inspectQueued(item)
	}
}

func (a *Adapter) inspectQueued(item *pipedEvent) {
	defer close(item.done)
	item.code = a.inspectedExitCode(item.ctx, item.event)
}

// drainEvents records the queue head first until the queue is empty. The head
// leaves the queue only once it is recorded, so room opens, and the next
// inspect starts, after the event they follow.
func (a *Adapter) drainEvents() {
	p := &a.pipe
	for {
		p.mu.Lock()
		if len(p.queue) == 0 {
			p.running = false
			if p.stopped != nil {
				close(p.stopped)
			}
			p.mu.Unlock()
			return
		}
		item := p.queue[0]
		p.mu.Unlock()

		if item.done != nil {
			<-item.done
			item.msg.ExitCode = pickExitCode(item.msg.ExitCode, item.code)
		}
		if entry, ok := a.eventRing().add(item.msg, item.event.TimeNano != 0); ok {
			item.after(entry)
		}

		p.mu.Lock()
		p.queue[0] = nil
		p.queue = p.queue[1:]
		p.nextStart--
		if item.done != nil {
			p.started--
		}
		if p.room != nil {
			close(p.room)
			p.room = nil
		}
		a.startInspectsLocked()
		p.mu.Unlock()
	}
}

// eventsIdle reports whether no event is waiting in the pipeline.
func (a *Adapter) eventsIdle() bool {
	a.pipe.mu.Lock()
	defer a.pipe.mu.Unlock()
	return !a.pipe.running && len(a.pipe.queue) == 0
}

func pickExitCode(attr, inspected *int) *int {
	if inspected != nil {
		return inspected
	}
	return attr
}

// DrainEvents stops admission and waits for accepted events to reach their
// delivery callbacks while the transport is still available.
func (a *Adapter) DrainEvents(ctx context.Context) error {
	p := &a.pipe
	p.mu.Lock()
	if p.stopped == nil {
		p.stopped = make(chan struct{})
		if !p.running {
			close(p.stopped)
		}
		if p.room != nil {
			close(p.room)
			p.room = nil
		}
	}
	stopped := p.stopped
	p.mu.Unlock()
	select {
	case <-stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
