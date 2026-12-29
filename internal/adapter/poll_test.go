// SPDX-License-Identifier: MIT

package adapter

import (
	"context"
	"errors"
	"testing"
	"time"
)

// pollHarness drives an InventoryPoller on a fake clock. Every channel it
// reads from the poller is unbuffered, so a send that returns has been taken.
type pollHarness struct {
	hints     chan struct{}
	tick      chan time.Time
	due       chan time.Time
	waits     chan time.Duration
	refreshed chan struct{}
	results   chan error
	clock     time.Time
	cancel    context.CancelFunc
	done      chan struct{}
}

func startPollHarness(t *testing.T, ready <-chan struct{}) *pollHarness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h := &pollHarness{
		hints:     make(chan struct{}),
		tick:      make(chan time.Time),
		due:       make(chan time.Time),
		waits:     make(chan time.Duration, 16),
		refreshed: make(chan struct{}),
		results:   make(chan error),
		clock:     time.Unix(1000, 0),
		cancel:    cancel,
		done:      make(chan struct{}),
	}
	p := &InventoryPoller{
		Hints: h.hints,
		Ready: ready,
		Refresh: func(ctx context.Context) error {
			select {
			case h.refreshed <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
			return <-h.results
		},
		tick: h.tick,
		now:  func() time.Time { return h.clock },
		after: func(d time.Duration) <-chan time.Time {
			h.waits <- d
			return h.due
		},
	}
	go func() {
		defer close(h.done)
		p.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		h.wait(t, h.done, "poller to stop")
	})
	return h
}

func (h *pollHarness) wait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func (h *pollHarness) send(t *testing.T, ch chan struct{}) {
	t.Helper()
	select {
	case ch <- struct{}{}:
	case <-h.refreshed:
		t.Fatal("unexpected refresh")
	case <-time.After(5 * time.Second):
		t.Fatal("poller did not take a signal")
	}
}

func (h *pollHarness) fire(t *testing.T, ch chan time.Time) {
	t.Helper()
	select {
	case ch <- h.clock:
	case <-time.After(5 * time.Second):
		t.Fatal("poller did not take a timer")
	}
}

func (h *pollHarness) refresh(t *testing.T, err error) {
	t.Helper()
	h.wait(t, h.refreshed, "a refresh")
	h.results <- err
}

func (h *pollHarness) expectWait(t *testing.T, want time.Duration) {
	t.Helper()
	select {
	case got := <-h.waits:
		if got != want {
			t.Fatalf("waited %v, want %v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no wait of %v was armed", want)
	}
}

func (h *pollHarness) expectNoWait(t *testing.T) {
	t.Helper()
	if n := len(h.waits); n != 0 {
		t.Fatalf("%d unexpected waits armed", n)
	}
}

func TestInventoryPollerCoalescesABurstWithATrailingRefresh(t *testing.T) {
	t.Parallel()
	h := startPollHarness(t, nil)

	h.send(t, h.hints)
	h.refresh(t, nil)

	// A burst inside the gap arms one timer and runs nothing.
	h.clock = h.clock.Add(200 * time.Millisecond)
	for range 5 {
		h.send(t, h.hints)
	}
	h.expectWait(t, 800*time.Millisecond)
	h.clock = h.clock.Add(800 * time.Millisecond)
	h.expectNoWait(t)
	h.fire(t, h.due)
	h.refresh(t, nil)

	// Past the gap a hint runs at once again.
	h.clock = h.clock.Add(time.Second)
	h.send(t, h.hints)
	h.refresh(t, nil)
	h.expectNoWait(t)
}

func TestInventoryPollerRetriesAFailedHintedRefreshThenGivesUp(t *testing.T) {
	t.Parallel()
	h := startPollHarness(t, nil)
	boom := errors.New("boom")

	h.send(t, h.hints)
	h.refresh(t, boom)
	for _, wait := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		h.expectWait(t, wait)
		h.fire(t, h.due)
		h.refresh(t, boom)
	}

	// The regular poll still runs, and a new hint gets a fresh retry budget.
	h.fire(t, h.tick)
	h.refresh(t, boom)
	h.expectNoWait(t)
	h.clock = h.clock.Add(time.Minute)
	h.send(t, h.hints)
	h.refresh(t, boom)
	h.expectWait(t, time.Second)
}

func TestInventoryPollerSuccessfulPollCoversAPendingHint(t *testing.T) {
	t.Parallel()
	h := startPollHarness(t, nil)

	h.send(t, h.hints)
	h.refresh(t, nil)
	h.send(t, h.hints)
	h.expectWait(t, time.Second)
	h.fire(t, h.tick)
	h.refresh(t, nil)

	// The dropped timer no longer runs anything; the next hint arms its own.
	h.send(t, h.hints)
	h.expectWait(t, time.Second)
}

func TestInventoryPollerHoldsHintsUntilReady(t *testing.T) {
	t.Parallel()
	ready := make(chan struct{})
	h := startPollHarness(t, ready)

	select {
	case h.hints <- struct{}{}:
		t.Fatal("a hint was taken before the initial sync finished")
	case <-time.After(20 * time.Millisecond):
	}
	// The regular poll is not held back.
	h.fire(t, h.tick)
	h.refresh(t, nil)

	close(ready)
	h.send(t, h.hints)
	h.refresh(t, nil)
}

func TestInventoryPollerStopsWithAHintPending(t *testing.T) {
	t.Parallel()
	h := startPollHarness(t, nil)

	h.send(t, h.hints)
	h.refresh(t, nil)
	h.send(t, h.hints)
	h.expectWait(t, time.Second)
	h.cancel()
	h.wait(t, h.done, "poller to stop")
}

func TestHealthHintsSignalNeverBlocks(t *testing.T) {
	t.Parallel()
	var hints HealthHints
	for range 3 {
		hints.Signal()
	}
	if n := len(hints.C()); n != 1 {
		t.Fatalf("%d hints pending, want 1", n)
	}
	hints.Drain()
	hints.Drain()
	if n := len(hints.C()); n != 0 {
		t.Fatalf("%d hints pending after Drain, want 0", n)
	}
}
