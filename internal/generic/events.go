// SPDX-License-Identifier: MIT

package generic

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/codeswhat/portwing/internal/docker"
)

// genericEvent is the stable envelope written on the SSE stream.
type genericEvent struct {
	TS          string            `json:"ts"`
	Type        string            `json:"type"`
	Action      string            `json:"action"`
	ContainerID string            `json:"containerId"`
	Name        string            `json:"name"`
	Image       string            `json:"image"`
	Labels      map[string]string `json:"labels,omitempty"`
}

type sseClient struct {
	id     string
	events chan []byte
}

// EventBroadcaster fans Docker container events out to connected SSE clients.
// It opens no Docker subscription of its own: Adapter.OnDockerEvent feeds it
// from the one process-lifetime stream (server.forwardContainerEvents or
// edge.Client.forwardContainerEvents), so N dashboards watching the same
// agent add no daemon connections.
type EventBroadcaster struct {
	mu      sync.RWMutex
	clients map[string]*sseClient

	// marshalEvent serializes a genericEvent for the SSE wire. Defaults to
	// json.Marshal; overridable per-instance in tests to reach the marshal-
	// error branch in Publish, which genericEvent's plain string/map
	// fields can't trigger in practice.
	marshalEvent func(v any) ([]byte, error)

	// heartbeatInterval controls how often ServeHTTP writes the SSE
	// keepalive comment. Defaults to 30s; overridable per-instance in tests
	// so a heartbeat test can observe one firing without waiting out the
	// production interval.
	heartbeatInterval time.Duration
}

// NewEventBroadcaster creates an EventBroadcaster.
func NewEventBroadcaster() *EventBroadcaster {
	return &EventBroadcaster{
		clients:           make(map[string]*sseClient),
		marshalEvent:      json.Marshal,
		heartbeatInterval: 30 * time.Second,
	}
}

// ServeHTTP implements http.Handler for SSE connections.
func (b *EventBroadcaster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	client := &sseClient{
		id:     uuid.New().String(),
		events: make(chan []byte, 64),
	}

	b.registerClient(client)

	slog.Info("generic SSE client connected", "clientId", client.id)

	ctx := r.Context()
	heartbeat := time.NewTicker(b.heartbeatInterval)
	defer heartbeat.Stop()

	for {
		select {
		case <-ctx.Done():
			slog.Info("generic SSE client disconnected", "clientId", client.id)
			b.removeClient(client.id)
			return

		case <-heartbeat.C:
			if _, err := fmt.Fprintf(w, ": heartbeat\n\n"); err != nil {
				b.removeClient(client.id)
				return
			}
			flusher.Flush()

		case data, ok := <-client.events:
			if !ok {
				return
			}

			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				b.removeClient(client.id)
				return
			}
			flusher.Flush()
		}
	}
}

// registerClient adds a client to the fan-out set.
func (b *EventBroadcaster) registerClient(client *sseClient) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.clients[client.id] = client
}

// removeClient cleans up a disconnected client.
func (b *EventBroadcaster) removeClient(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	client, ok := b.clients[id]
	if !ok {
		return
	}

	close(client.events)
	delete(b.clients, id)
	slog.Info("generic SSE client removed", "clientId", id)
}

// Publish serializes one Docker event and fans it out to every connected
// client. It never blocks: a client with a full buffer drops the event. With
// no clients connected it returns before marshaling.
func (b *EventBroadcaster) Publish(de docker.DockerEvent) {
	b.mu.RLock()
	idle := len(b.clients) == 0
	b.mu.RUnlock()
	if idle {
		return
	}

	ge := genericEvent{
		TS:          time.Unix(de.Time, 0).UTC().Format(time.RFC3339),
		Type:        de.Type,
		Action:      de.Action,
		ContainerID: de.Actor.ID,
		Name:        de.Actor.Attributes["name"],
		Image:       de.Actor.Attributes["image"],
		Labels:      filterLabels(de.Actor.Attributes),
	}

	data, err := b.marshalEvent(ge)
	if err != nil {
		slog.Error("failed to marshal generic event", "error", err)
		return
	}

	b.broadcast(data)
}

// broadcast sends raw event data to every connected SSE client. A client
// whose buffer is full is slow or stuck; drop the event for that client
// rather than block the shared event stream on it.
func (b *EventBroadcaster) broadcast(data []byte) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	for _, client := range b.clients {
		select {
		case client.events <- data:
		default:
			slog.Warn("generic SSE client buffer full, dropping event", "clientId", client.id)
		}
	}
}

// filterLabels strips the synthetic Docker attributes (name, image, etc.)
// that are not real container labels, leaving only the label key/value pairs.
var syntheticKeys = map[string]bool{
	"name":                              true,
	"image":                             true,
	"exitCode":                          true,
	"containerExitCode":                 true,
	"signal":                            true,
	"restarting":                        true,
	"execID":                            true,
	"maintainer":                        true,
	"org.opencontainers.image.created":  true,
	"org.opencontainers.image.revision": true,
	"org.opencontainers.image.source":   true,
	"org.opencontainers.image.title":    true,
	"org.opencontainers.image.url":      true,
	"org.opencontainers.image.version":  true,
}

func filterLabels(attrs map[string]string) map[string]string {
	if len(attrs) == 0 {
		return nil
	}
	out := make(map[string]string)
	for k, v := range attrs {
		if !syntheticKeys[k] {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
