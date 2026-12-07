// SPDX-License-Identifier: MIT

package adapter

import (
	"context"
	"testing"
)

// TestRefreshKeepsProcessingAfterAFailedInspect pins the `continue` that ends
// the failed-inspect branch of refreshLocked, killing the INVERT_LOOPCTRL
// mutant at containers.go:213:4. As a `break`, the first still-listed
// container whose inspect fails ends the loop, so every container listed after
// it is dropped from the inventory and reported removed.
func TestRefreshKeepsProcessingAfterAFailedInspect(t *testing.T) {
	t.Parallel()

	client, fixture, shutdown := newDynamicDockerClient(t)
	defer shutdown()

	healthy := []fixtureContainer{
		{id: "c1", image: "nginx:1.0", state: "running"},
		{id: "c2", image: "redis:7", state: "running"},
	}
	fixture.Set(buildInventorySnapshot(healthy))

	manager := NewContainerManager(client, "test-agent", nil)
	if _, err := manager.BuildInventory(context.Background()); err != nil {
		t.Fatalf("build inventory: %v", err)
	}
	if _, _, _, err := manager.Refresh(context.Background()); err != nil {
		t.Fatalf("first refresh: %v", err)
	}

	// c1 (listed first) changes and fails to inspect; c2 (listed after it)
	// changes and inspects fine.
	next := buildInventorySnapshot([]fixtureContainer{
		{id: "c1", image: "nginx:1.0", state: "running"},
		{id: "c2", image: "redis:7", state: "exited"},
	})
	next.listed[0].Status = "Up 10 minutes"
	next.listed[1].Status = "Exited (0) 1 minute ago"
	delete(next.inspected, "c1")
	fixture.Set(next)

	_, updated, removed, err := manager.Refresh(context.Background())
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if len(removed) != 0 {
		t.Fatalf("removed = %d containers, want 0: the loop stopped at the failed inspect", len(removed))
	}
	assertContainerIDs(t, manager.GetContainers(), []string{"c1", "c2"})
	if len(updated) != 1 || updated[0].ID != "c2" {
		t.Fatalf("updated = %+v, want only c2, which is listed after the failed inspect", updated)
	}
}
