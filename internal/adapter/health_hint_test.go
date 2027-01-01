// SPDX-License-Identifier: MIT

package adapter

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
)

func healthEvent(id, health string) docker.DockerEvent {
	return docker.DockerEvent{Action: "health_status: " + health, Actor: docker.Actor{ID: id}}
}

// healthSnapshot is one running container whose list entry, Status text
// included, is the same whatever its health. That is the Podman case.
func healthSnapshot(health string) dockerInventorySnapshot {
	snapshot := buildInventorySnapshot([]fixtureContainer{{id: "c1", image: "nginx:1.0", state: "running"}})
	inspect := snapshot.inspected["c1"]
	inspect.State.Health = &docker.HealthState{Status: health}
	snapshot.inspected["c1"] = inspect
	return snapshot
}

func refreshedHealth(t *testing.T, manager *ContainerManager) []string {
	t.Helper()
	_, updated, _, err := manager.Refresh(context.Background())
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	var out []string
	for _, c := range updated {
		out = append(out, containerHealth(c))
	}
	return out
}

func healthManager(t *testing.T) (*ContainerManager, *dynamicDockerFixture) {
	t.Helper()
	client, fixture, shutdown := newDynamicDockerClient(t)
	t.Cleanup(shutdown)
	fixture.Set(healthSnapshot("healthy"))
	manager := NewContainerManager(client, "test-agent", nil)
	// The first refresh fills the inspect cache.
	refreshedHealth(t, manager)
	return manager, fixture
}

func TestNoteHealthEventReinspectsWhenListStatusIsUnchanged(t *testing.T) {
	t.Parallel()
	manager, fixture := healthManager(t)

	fixture.Set(healthSnapshot("unhealthy"))
	if got := refreshedHealth(t, manager); len(got) != 0 {
		t.Fatalf("updated %v without a health event, want the cached inspect", got)
	}
	if !manager.NoteHealthEvent(healthEvent("c1", "unhealthy")) {
		t.Fatal("a health change asked for no refresh")
	}
	if got := refreshedHealth(t, manager); len(got) != 1 || got[0] != "unhealthy" {
		t.Fatalf("updated = %v, want one unhealthy", got)
	}
}

func TestNoteHealthEventSkipsOnlyAKnownUnchangedHealth(t *testing.T) {
	t.Parallel()
	manager, _ := healthManager(t)

	tests := []struct {
		name  string
		event docker.DockerEvent
		want  bool
	}{
		{"unchanged", healthEvent("c1", "healthy"), false},
		{"unchanged podman", docker.DockerEvent{Action: "health_status", HealthStatus: "healthy", ID: "c1"}, false},
		{"changed", healthEvent("c1", "unhealthy"), true},
		{"unreadable", docker.DockerEvent{Action: "health_status", ID: "c1"}, true},
		{"not in inventory", healthEvent("gone", "healthy"), true},
		{"no container", docker.DockerEvent{Action: "health_status: healthy"}, false},
		{"not a health event", docker.DockerEvent{Action: "start", ID: "c1"}, false},
	}
	for _, tc := range tests {
		if got := manager.NoteHealthEvent(tc.event); got != tc.want {
			t.Errorf("%s: NoteHealthEvent = %v, want %v", tc.name, got, tc.want)
		}
	}

	// Marks for containers the daemon doesn't list are dropped.
	refreshedHealth(t, manager)
	manager.hintMu.Lock()
	defer manager.hintMu.Unlock()
	if _, ok := manager.healthMarks["gone"]; ok {
		t.Fatal("mark for an unlisted container was kept")
	}
}

// An inspect that read the old health before the event must not satisfy it, and
// the second half of a flap must not be skipped while that refresh is still
// uncommitted.
func TestNoteHealthEventDuringAnInFlightRefresh(t *testing.T) {
	t.Parallel()
	manager, fixture := healthManager(t)

	fixture.Set(healthSnapshot("unhealthy"))
	manager.NoteHealthEvent(healthEvent("c1", "unhealthy"))

	inspected := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	fixture.SetOnInspect(func() {
		once.Do(func() {
			close(inspected)
			<-release
		})
	})
	first := make(chan []string, 1)
	go func() {
		_, updated, _, err := manager.Refresh(context.Background())
		if err != nil {
			t.Errorf("Refresh: %v", err)
		}
		var out []string
		for _, c := range updated {
			out = append(out, containerHealth(c))
		}
		first <- out
	}()
	<-inspected

	// The daemon has answered "unhealthy" but nothing is committed: the
	// inventory still says healthy.
	fixture.Set(healthSnapshot("healthy"))
	if !manager.NoteHealthEvent(healthEvent("c1", "healthy")) {
		t.Error("recovery was skipped against an uncommitted inventory")
	}
	close(release)

	if got := <-first; len(got) != 1 || got[0] != "unhealthy" {
		t.Fatalf("first refresh updated %v, want one unhealthy", got)
	}
	if got := refreshedHealth(t, manager); len(got) != 1 || got[0] != "healthy" {
		t.Fatalf("second refresh updated %v, want one healthy", got)
	}
}

func TestHealthMarkOverflowInvalidatesCachedInspects(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		cachedMark bool
	}{
		{name: "cached before any event"},
		{name: "cached after a prior event", cachedMark: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, fixture := healthManager(t)
			if tc.cachedMark {
				manager.NoteHealthEvent(healthEvent("c1", "healthy"))
				refreshedHealth(t, manager)
			}

			fixture.Set(healthSnapshot("unhealthy"))
			manager.NoteHealthEvent(healthEvent("c1", "unhealthy"))
			before := manager.healthSeq
			for i := range maxHealthMarks {
				manager.NoteHealthEvent(healthEvent(strconv.Itoa(i), "healthy"))
			}
			if n := len(manager.healthMarks); n != 1 || manager.healthMarks["c1"] != 0 {
				t.Fatalf("overflow retained %d marks including c1=%d", n, manager.healthMarks["c1"])
			}
			if got := manager.healthSeq; got != before+maxHealthMarks {
				t.Fatalf("health sequence after reset = %d, want %d", got, before+maxHealthMarks)
			}
			if got := refreshedHealth(t, manager); len(got) != 1 || got[0] != "unhealthy" {
				t.Fatalf("updated after overflow = %v, want one unhealthy", got)
			}
		})
	}
}

type managerPollAdapter struct {
	refreshStub
	manager *ContainerManager
}

func (a *managerPollAdapter) RefreshContainersThen(ctx context.Context, notify func(added, updated, removed []Container)) error {
	return a.manager.RefreshForPoll(ctx, notify)
}

func TestHintedRefreshRetriesFailedHealthInspects(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		marked     bool
		overflow   bool
		uncached   bool
		recovers   bool
		wantPasses int
	}{
		{name: "transient marked failure", marked: true, recovers: true, wantPasses: 2},
		{name: "transient failure after mark overflow", marked: true, overflow: true, recovers: true, wantPasses: 2},
		{name: "persistent marked failure", marked: true, uncached: true, wantPasses: 1 + healthRefreshRetries},
		{name: "persistent uncached failure after mark overflow", marked: true, overflow: true, uncached: true, wantPasses: 1 + healthRefreshRetries},
		{name: "persistent unmarked failure", wantPasses: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, fixture := healthManager(t)
			if tc.uncached {
				manager = NewContainerManager(manager.dockerClient, "test-agent", nil)
			}
			snapshot := healthSnapshot("unhealthy")
			extra := buildInventorySnapshot([]fixtureContainer{{id: "c2", state: "running"}})
			snapshot.listed = append(snapshot.listed, extra.listed...)
			snapshot.inspected["c2"] = extra.inspected["c2"]
			if !tc.marked {
				snapshot.listed[0].Status = "Up longer"
			}
			updatedInspect := snapshot.inspected["c1"]
			delete(snapshot.inspected, "c1")
			fixture.Set(snapshot)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var firstInspect sync.Once
			if tc.recovers {
				recovered := fixture.Snapshot()
				recovered.inspected["c1"] = updatedInspect
				fixture.SetOnInspect(func() {
					firstInspect.Do(func() { fixture.Set(recovered) })
				})
			}

			hints := make(chan struct{})
			if tc.marked {
				manager.NoteHealthEvent(healthEvent("c1", "unhealthy"))
			}
			if tc.overflow {
				for i := range maxHealthMarks {
					manager.NoteHealthEvent(healthEvent(strconv.Itoa(i), "healthy"))
				}
			}
			a := &managerPollAdapter{manager: manager}
			tick, due := make(chan time.Time), make(chan time.Time)
			waits := make(chan time.Duration, healthRefreshRetries+1)
			p := InventoryPoller{
				Hints: hints,
				tick:  tick,
				after: func(delay time.Duration) <-chan time.Time {
					waits <- delay
					return due
				},
				Refresh: func(ctx context.Context) error {
					if len(a.notified) == tc.wantPasses {
						return nil // the final synchronization tick
					}
					return RefreshAndNotify(ctx, a, nil, func(err error) { t.Error(err) })
				},
			}
			done := make(chan struct{})
			go func() { defer close(done); p.Run(ctx) }()
			defer func() { cancel(); <-done }()
			select {
			case hints <- struct{}{}:
			case <-ctx.Done():
				t.Fatal("poller did not take the health hint")
			}

			for i := range tc.wantPasses - 1 {
				select {
				case delay := <-waits:
					if want := healthRefreshGap << i; delay != want {
						t.Fatalf("retry delay = %v, want %v", delay, want)
					}
				case <-ctx.Done():
					t.Fatal("poller did not schedule the health inspect retry")
				}
				select {
				case due <- time.Now():
				case <-ctx.Done():
					t.Fatal("poller did not take the retry timer")
				}
			}

			// A regular tick synchronizes with the end of the last hinted pass.
			select {
			case tick <- time.Now():
			case <-ctx.Done():
				t.Fatal("poller did not finish the last hinted pass")
			}
			cancel()
			<-done
			if len(waits) != 0 {
				t.Fatal("poller scheduled an extra retry")
			}
			if len(a.notified) != tc.wantPasses {
				t.Fatalf("notified %d times, want %d hinted passes", len(a.notified), tc.wantPasses)
			}
			assertContainerIDs(t, a.notified[0][0], []string{"c2"})
			if _, ok := manager.GetContainer("c2"); !ok {
				t.Fatal("successful part of the diff was not committed")
			}
			if len(a.notified[0][1])+len(a.notified[0][2]) != 0 {
				t.Fatalf("first partial diff = %v", a.notified[0])
			}
			if tc.recovers {
				update := a.notified[1][1]
				if len(update) != 1 || update[0].ID != "c1" || containerHealth(update[0]) != "unhealthy" {
					t.Fatalf("retry update = %v, want unhealthy c1", update)
				}
			}
		})
	}
}

func TestBuildInventoryKeepsConcurrentHealthHint(t *testing.T) {
	t.Parallel()
	client, fixture, shutdown := newDynamicDockerClient(t)
	defer shutdown()
	manager := NewContainerManager(client, "test-agent", nil)
	fixture.Set(healthSnapshot("healthy"))
	fixture.SetOnInspect(func() { manager.NoteHealthEvent(healthEvent("c1", "unhealthy")) })
	if _, err := manager.BuildInventory(t.Context()); err != nil {
		t.Fatal(err)
	}
	fixture.SetOnInspect(nil)
	fixture.Set(healthSnapshot("unhealthy"))
	if got := refreshedHealth(t, manager); len(got) != 1 || got[0] != "unhealthy" {
		t.Fatalf("updated health = %v", got)
	}
}
