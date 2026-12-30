// SPDX-License-Identifier: MIT

package adapter

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
)

// ErrHealthInspectPending asks the poller to retry a failed health inspect.
// The successful part of the diff has already been committed and notified.
var ErrHealthInspectPending = errors.New("container health inspect pending")

const (
	// healthRefreshGap is the least time between two refreshes started by
	// health events.
	healthRefreshGap = time.Second
	// healthRefreshRetries bounds how often a failed event-driven refresh is
	// tried again, after one, two and four gaps. Past that the next poll or
	// the next health event picks the change up.
	healthRefreshRetries = 3
)

// HealthEventAdapter is an optional capability for adapters whose inventory can
// be refreshed early when a container's health changes.
type HealthEventAdapter interface {
	// NoteHealthEvent records one Docker event and reports whether the
	// inventory is worth refreshing now. It must not block.
	NoteHealthEvent(event docker.DockerEvent) bool
}

// HealthHints tells a poll loop that the inventory is worth refreshing. Hints
// that arrive before the loop takes one collapse into it. The zero value is
// ready to use.
type HealthHints struct {
	once sync.Once
	ch   chan struct{}
}

// C is the channel a hint arrives on.
func (h *HealthHints) C() <-chan struct{} { return h.channel() }

func (h *HealthHints) channel() chan struct{} {
	h.once.Do(func() { h.ch = make(chan struct{}, 1) })
	return h.ch
}

// Signal records a hint without blocking.
func (h *HealthHints) Signal() {
	select {
	case h.channel() <- struct{}{}:
	default:
	}
}

// Watch returns handle preceded by the health hint for adapter a, or handle
// unchanged when a doesn't take health events.
func (h *HealthHints) Watch(a any, handle func(docker.DockerEvent)) func(docker.DockerEvent) {
	noter, ok := a.(HealthEventAdapter)
	if !ok {
		return handle
	}
	return func(event docker.DockerEvent) {
		if noter.NoteHealthEvent(event) {
			h.Signal()
		}
		handle(event)
	}
}

// RefreshAndNotify runs one inventory refresh and hands its diff to the
// adapter. An adapter that can notify under its inventory slot does, so the
// diff is delivered before a waiting initial build can send its newer sync.
// It returns the refresh error or ErrHealthInspectPending. A notify error goes
// to notifyFailed, since the refresh has committed by then and running it
// again would find no diff.
func RefreshAndNotify(ctx context.Context, a ContainerSyncAdapter, sender MessageSender, notifyFailed func(error)) error {
	notify := func(added, updated, removed []Container) {
		if ctx.Err() != nil {
			return
		}
		if err := a.OnContainerRefresh(ctx, sender, added, updated, removed); err != nil && ctx.Err() == nil {
			notifyFailed(err)
		}
	}
	if r, ok := a.(SlotRefresher); ok {
		return r.RefreshContainersThen(ctx, notify)
	}
	added, updated, removed, err := a.RefreshContainers(ctx)
	if err != nil {
		return err
	}
	notify(added, updated, removed)
	return nil
}

// InventoryPoller runs inventory refreshes on a fixed cadence and early on a
// health hint. All of them run on the goroutine that calls Run, so two never
// overlap.
type InventoryPoller struct {
	// Interval is the poll cadence. Hinted refreshes don't reset it.
	Interval time.Duration
	// Hints delivers health hints.
	Hints <-chan struct{}
	// Ready, when set, holds hinted refreshes back until it is closed.
	Ready <-chan struct{}
	// Refresh runs one refresh and notify pass. It reports its own errors;
	// the returned one only decides whether to retry.
	Refresh func(context.Context) error

	// tick, now and after replace the clock in tests.
	tick  <-chan time.Time
	now   func() time.Time
	after func(time.Duration) <-chan time.Time
}

// Run blocks until ctx is cancelled.
func (p *InventoryPoller) Run(ctx context.Context) {
	tick := p.tick
	if tick == nil {
		ticker := time.NewTicker(p.Interval)
		defer ticker.Stop()
		tick = ticker.C
	}
	now, after := p.now, p.after
	if now == nil {
		now = time.Now
	}
	if after == nil {
		after = time.After
	}

	hints, ready := p.Hints, p.Ready
	if ready != nil {
		hints = nil
	}

	var (
		due     <-chan time.Time // set while a hinted refresh is waiting
		started time.Time        // start of the last hinted refresh
		retries int
	)
	hinted := func() {
		due = nil
		started = now()
		if err := p.Refresh(ctx); err != nil && ctx.Err() == nil && retries < healthRefreshRetries {
			due = after(healthRefreshGap << retries)
			retries++
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ready:
			ready, hints = nil, p.Hints
		case <-tick:
			// A successful poll started after every hint taken so far.
			if p.Refresh(ctx) == nil {
				due, retries = nil, 0
			}
		case <-hints:
			retries = 0
			if due != nil {
				continue
			}
			if wait := healthRefreshGap - now().Sub(started); wait > 0 {
				due = after(wait)
				continue
			}
			hinted()
		case <-due:
			hinted()
		}
	}
}
