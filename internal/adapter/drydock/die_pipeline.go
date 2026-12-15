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
// keeps order: events that need one are queued, their inspects run
// dieInspectConcurrency at a time, and one worker records the queue head first,
// so ring order and sequence numbers are still the daemon's arrival order.
// With nothing queued, an event that needs no inspect is recorded inline.
const (
	// dieInspectConcurrency bounds the inspects in flight at once.
	dieInspectConcurrency = 8
	// maxQueuedInspects bounds the queued dies that still wait for an inspect.
	// Past it a die keeps its event attribute, as it does when inspect fails.
	maxQueuedInspects = 256
)

// pipedEvent is one event in the ordered queue.
type pipedEvent struct {
	event docker.DockerEvent
	msg   protocol.DDContainerEventMessage
	after func(replayEntry)
	// done is closed once the inspect finished; nil for an event with none.
	done chan struct{}
	// code is the inspected exit code, nil to keep the attribute. Written
	// before done closes.
	code *int
}

type eventPipeline struct {
	mu       sync.Mutex
	queue    []*pipedEvent
	inspects int
	running  bool
	sem      chan struct{}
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
	inspect := a.needsInspect(msg, event)
	if !inspect && !p.running && len(p.queue) == 0 {
		if entry, ok := a.eventRing().add(msg, event.TimeNano != 0); ok {
			after(entry)
		}
		return
	}
	item := &pipedEvent{event: event, msg: msg, after: after}
	if inspect && p.inspects < maxQueuedInspects {
		if p.sem == nil {
			p.sem = make(chan struct{}, dieInspectConcurrency)
		}
		p.inspects++
		item.done = make(chan struct{})
		go a.inspectQueued(ctx, item)
	}
	p.queue = append(p.queue, item)
	if !p.running {
		p.running = true
		go a.drainEvents()
	}
}

// inspectQueued runs the inspect behind one queued die once a slot is free.
func (a *Adapter) inspectQueued(ctx context.Context, item *pipedEvent) {
	defer close(item.done)
	sem := a.pipe.sem
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return
	}
	defer func() { <-sem }()
	item.code = a.inspectedExitCode(ctx, item.msg.ContainerID)
}

// drainEvents records the queue head first until the queue is empty.
func (a *Adapter) drainEvents() {
	p := &a.pipe
	for {
		p.mu.Lock()
		if len(p.queue) == 0 {
			p.running = false
			p.mu.Unlock()
			return
		}
		item := p.queue[0]
		p.queue[0] = nil
		p.queue = p.queue[1:]
		p.mu.Unlock()

		if item.done != nil {
			<-item.done
			p.mu.Lock()
			p.inspects--
			p.mu.Unlock()
			item.msg.ExitCode = pickExitCode(item.msg.ExitCode, item.code)
		}
		if entry, ok := a.eventRing().add(item.msg, item.event.TimeNano != 0); ok {
			item.after(entry)
		}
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
