// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"testing"

	"github.com/codeswhat/portwing/internal/docker"
)

func TestNoteHealthEventReportsOnlyHealthChanges(t *testing.T) {
	t.Parallel()

	client, _, shutdown := newRouteTestDockerClient(t)
	defer shutdown()
	a := NewAdapter(client, "test-agent", AgentInfo{})
	if _, err := a.containers.BuildInventory(context.Background()); err != nil {
		t.Fatalf("build inventory: %v", err)
	}

	// The daemon reports no health for this container, so "unhealthy" is news.
	changed := docker.DockerEvent{Action: "health_status: unhealthy", Actor: docker.Actor{ID: "container-1"}}
	if !a.NoteHealthEvent(changed) {
		t.Error("a health change asked for no refresh")
	}
	started := docker.DockerEvent{Action: "start", Actor: docker.Actor{ID: "container-1"}}
	if a.NoteHealthEvent(started) {
		t.Error("a start event asked for a health refresh")
	}
}
