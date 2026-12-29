// SPDX-License-Identifier: MIT

package adapter

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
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

func TestHealthHintsZeroValueDrainsAndSignalsAgain(t *testing.T) {
	t.Parallel()
	var hints HealthHints

	// Draining an untouched or empty value returns at once.
	hints.Drain()

	hints.Signal()
	hints.Signal()
	select {
	case <-hints.C():
	default:
		t.Fatal("no hint after Signal")
	}
	select {
	case <-hints.C():
		t.Fatal("two signals did not collapse into one hint")
	default:
	}

	hints.Signal()
	hints.Drain()
	select {
	case <-hints.C():
		t.Fatal("Drain kept the hint")
	default:
	}
}

type healthNoter struct{ report bool }

func (n healthNoter) NoteHealthEvent(docker.DockerEvent) bool { return n.report }

func TestHealthHintsWatch(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		adapter any
		want    int
	}{
		{"no health support", struct{}{}, 0},
		{"nothing to refresh", healthNoter{report: false}, 0},
		{"worth a refresh", healthNoter{report: true}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var hints HealthHints
			var handled []string
			watched := hints.Watch(tc.adapter, func(ev docker.DockerEvent) {
				handled = append(handled, ev.ID)
			})

			watched(docker.DockerEvent{ID: "c1"})

			if len(handled) != 1 || handled[0] != "c1" {
				t.Fatalf("handled = %v, want [c1]", handled)
			}
			if got := len(hints.C()); got != tc.want {
				t.Fatalf("%d hints pending, want %d", got, tc.want)
			}
		})
	}
}

// refreshStub is an adapter without an inventory slot. It records what it was
// asked to notify.
type refreshStub struct {
	ContainerSyncAdapter

	refreshErr error
	notifyErr  error
	onRefresh  func()
	onNotify   func()
	notified   [][3][]Container
}

func (s *refreshStub) RefreshContainers(context.Context) (added, updated, removed []Container, err error) {
	if s.onRefresh != nil {
		s.onRefresh()
	}
	if s.refreshErr != nil {
		return nil, nil, nil, s.refreshErr
	}
	return []Container{{ID: "added"}}, []Container{{ID: "updated"}}, []Container{{ID: "removed"}}, nil
}

func (s *refreshStub) OnContainerRefresh(_ context.Context, _ MessageSender, added, updated, removed []Container) error {
	s.notified = append(s.notified, [3][]Container{added, updated, removed})
	if s.onNotify != nil {
		s.onNotify()
	}
	return s.notifyErr
}

// slotRefreshStub also refreshes under an inventory slot.
type slotRefreshStub struct{ refreshStub }

func (s *slotRefreshStub) RefreshContainers(context.Context) (added, updated, removed []Container, err error) {
	return nil, nil, nil, errors.New("refreshed outside the inventory slot")
}

func (s *slotRefreshStub) RefreshContainersThen(ctx context.Context, notify func(added, updated, removed []Container)) error {
	added, updated, removed, err := s.refreshStub.RefreshContainers(ctx)
	if err != nil {
		return err
	}
	notify(added, updated, removed)
	return nil
}

func TestRefreshAndNotify(t *testing.T) {
	t.Parallel()
	refreshFailed := errors.New("refresh failed")
	notifyBroke := errors.New("notify failed")

	for _, path := range []struct {
		name string
		make func() (ContainerSyncAdapter, *refreshStub)
	}{
		{"plain", func() (ContainerSyncAdapter, *refreshStub) {
			s := &refreshStub{}
			return s, s
		}},
		{"slot", func() (ContainerSyncAdapter, *refreshStub) {
			s := &slotRefreshStub{}
			return s, &s.refreshStub
		}},
	} {
		for _, tc := range []struct {
			name          string
			refreshErr    error
			notifyErr     error
			cancelRefresh bool
			cancelNotify  bool
			wantErr       error
			wantNotified  int
			wantFailed    error
		}{
			{name: "delivers the diff", wantNotified: 1},
			{name: "refresh error", refreshErr: refreshFailed, wantErr: refreshFailed},
			{name: "notify error", notifyErr: notifyBroke, wantNotified: 1, wantFailed: notifyBroke},
			{name: "cancelled during refresh", notifyErr: notifyBroke, cancelRefresh: true},
			{name: "cancelled during notify", notifyErr: notifyBroke, cancelNotify: true, wantNotified: 1},
		} {
			t.Run(path.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				a, stub := path.make()
				stub.refreshErr, stub.notifyErr = tc.refreshErr, tc.notifyErr
				if tc.cancelRefresh {
					stub.onRefresh = cancel
				}
				if tc.cancelNotify {
					stub.onNotify = cancel
				}
				var failed []error

				err := RefreshAndNotify(ctx, a, nil, func(err error) { failed = append(failed, err) })

				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if len(stub.notified) != tc.wantNotified {
					t.Fatalf("notified %d times, want %d", len(stub.notified), tc.wantNotified)
				}
				for _, diff := range stub.notified {
					for i, want := range []string{"added", "updated", "removed"} {
						if len(diff[i]) != 1 || diff[i][0].ID != want {
							t.Fatalf("diff[%d] = %v, want %s", i, diff[i], want)
						}
					}
				}
				switch {
				case tc.wantFailed == nil && len(failed) != 0:
					t.Fatalf("notifyFailed got %v, want nothing", failed)
				case tc.wantFailed != nil && (len(failed) != 1 || !errors.Is(failed[0], tc.wantFailed)):
					t.Fatalf("notifyFailed got %v, want %v", failed, tc.wantFailed)
				}
			})
		}
	}
}

func TestInventoryPollerRunsOnTheRealClock(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	refreshed := make(chan struct{})
	p := &InventoryPoller{
		Interval: time.Millisecond,
		Refresh: func(ctx context.Context) error {
			select {
			case refreshed <- struct{}{}:
			case <-ctx.Done():
			}
			return ctx.Err()
		},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()

	for range 2 {
		select {
		case <-refreshed:
		case <-time.After(5 * time.Second):
			t.Fatal("the interval did not start a refresh")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("poller did not stop after cancellation")
	}
}
