// SPDX-License-Identifier: MIT

package adapter

import (
	"context"
	"sync"
	"testing"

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
