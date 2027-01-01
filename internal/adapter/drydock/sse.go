// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/metrics"
	"github.com/codeswhat/portwing/internal/protocol"
)

// sseHeartbeatInterval is how often ServeHTTP writes a `: heartbeat` comment.
// Drydock arms its 45 s stalled-stream watchdog only after the first
// heartbeat (AgentClient.ts), so 15 s gives it three chances before it
// declares the stream dead, and keeps idle-timeout proxies from cutting a
// quiet stream.
const sseHeartbeatInterval = 15 * time.Second

// Limit each SSE write and the final HTTP flush within the server's 10-second
// shutdown grace period. Idle streams have no write deadline.
const sseWriteTimeout = 4 * time.Second

const maxSSEMissedRemovals = 512

type SSEClient struct {
	id     string
	events chan sseFrame

	// Protected by the broadcaster's mu, together with queue admission.
	needsResync    bool
	missedRemovals []sseFrame

	// replaying is true from registration until the catch-up of missed
	// container events has drained the ring; live container events skip a
	// replaying client because that catch-up sends them. cursor is the newest
	// container-event seq handed to the client.
	replaying atomic.Bool
	cursor    atomic.Uint64
}

// containerEventFrame is the SSE envelope of a dd:container-event. Fields are in
// the alphabetical order json.Marshal gave the map it replaces.
type containerEventFrame struct {
	Data protocol.DDContainerEventMessage `json:"data"`
	Type string                           `json:"type"`
}

// sseFrame is one queued SSE payload. seq is the replay seq of a container
// event, or 0 for any other frame; it lets ServeHTTP advance the replay
// watermark once the frame is actually written.
type sseFrame struct {
	data    []byte
	seq     uint64
	removal *protocol.DDContainerRemovedMessage
}

// ContainerProvider supplies the current container inventory for SSE payloads.
type ContainerProvider interface {
	GetContainers() []adapter.Container
}

// AgentInfo carries the static agent runtime details reported in the dd:ack
// event alongside the values derived at runtime.
type AgentInfo struct {
	LogLevel     string
	PollInterval string
	// DisabledCapabilities names standard capabilities (exec, compose) the
	// operator switched off, left out of the dd:ack capability list.
	DisabledCapabilities []string
}

type SSEBroadcaster struct {
	mu           sync.RWMutex
	clients      map[string]*SSEClient
	manager      ContainerProvider
	agentVersion string
	agentInfo    AgentInfo
	memoryGB     float64
	startTime    time.Time

	// heartbeatInterval controls how often ServeHTTP writes the keepalive
	// comment. Overridable per-instance in tests.
	heartbeatInterval time.Duration

	// replay holds the container events kept for catch-up; nil disables it.
	replay *eventRing
}

func NewSSEBroadcaster(manager ContainerProvider, agentVersion string, info AgentInfo) *SSEBroadcaster {
	return &SSEBroadcaster{
		clients:      make(map[string]*SSEClient),
		manager:      manager,
		agentVersion: agentVersion,
		agentInfo:    info,
		memoryGB:     metrics.MemoryTotalGB(),
		startTime:    time.Now(),

		heartbeatInterval: sseHeartbeatInterval,
	}
}

// ServeHTTP implements http.Handler for SSE connections. It sets the
// appropriate headers, registers the client, sends an initial dd:ack
// event, and then streams events until the client disconnects.
func (b *SSEBroadcaster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if _, ok := w.(http.Flusher); !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	ctx := r.Context()
	stream := &sseWriter{ctx: ctx, w: w, rc: http.NewResponseController(w)}
	defer stream.finish()
	if !stream.send(func() error {
		w.WriteHeader(http.StatusOK)
		return nil
	}) {
		return
	}

	client := &SSEClient{
		id:     uuid.New().String(),
		events: make(chan sseFrame, 64),
	}
	if b.replay != nil {
		// Everything after the last event any controller was sent is replayed
		// to this one, so live container events wait for that catch-up.
		client.cursor.Store(b.replay.deliveredSeq())
		client.replaying.Store(true)
	}

	b.mu.Lock()
	b.clients[client.id] = client
	b.mu.Unlock()
	defer b.removeClient(client.id)

	slog.Info("SSE client connected", "clientId", client.id)

	// Send initial dd:ack event.
	ackPayload := b.buildAckPayload()
	if !stream.write("data: %s\n\n", ackPayload) {
		return
	}

	// Follow with the current watcher snapshot so the client immediately
	// has the authoritative inventory without waiting for a poll cycle.
	if snap, err := b.buildWatcherSnapshotPayload(); err == nil {
		if !stream.write("data: %s\n\n", snap) {
			return
		}
	}

	if b.replay != nil && !b.replayMissedEvents(stream, client) {
		return
	}

	heartbeat := time.NewTicker(b.heartbeatInterval)
	defer heartbeat.Stop()

	for {
		if !b.resyncClient(stream, client) {
			return
		}
		select {
		case <-ctx.Done():
			slog.Info("SSE client disconnected", "clientId", client.id)
			return
		case <-heartbeat.C:
			if !stream.write(": heartbeat\n\n") {
				return
			}
		case frame, ok := <-client.events:
			if !ok {
				return
			}
			if !stream.write("data: %s\n\n", frame.data) {
				return
			}
			if frame.seq != 0 && b.replay != nil {
				b.replay.markDelivered(frame.seq)
			}
		}
	}
}

type sseWriter struct {
	ctx   context.Context
	w     http.ResponseWriter
	rc    *http.ResponseController
	armed bool
}

func (s *sseWriter) write(format string, args ...any) bool {
	return s.send(func() error {
		_, err := fmt.Fprintf(s.w, format, args...)
		return err
	})
}

func (s *sseWriter) send(write func() error) bool {
	if s.ctx.Err() != nil {
		return false
	}
	err := s.rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		return false
	}
	s.armed = err == nil
	if write() != nil || s.rc.Flush() != nil {
		return false
	}
	if s.armed && s.rc.SetWriteDeadline(time.Time{}) != nil {
		return false
	}
	s.armed = false
	return true
}

func (s *sseWriter) finish() {
	// net/http can write the final chunk after the handler returns. Preserve
	// the existing deadline after a failed send, or bound that final write.
	if !s.armed {
		_ = s.rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	}
}

func (b *SSEBroadcaster) resyncClient(stream *sseWriter, client *SSEClient) bool {
	if len(client.events) != 0 {
		return true
	}
	// Check under the same lock that records drops. If a broadcast finds
	// the buffer full just as this reader drains it, either this check sees
	// the drop or there is still a frame to receive before checking again.
	b.mu.RLock()
	ready := client.needsResync && len(client.events) == 0
	b.mu.RUnlock()
	if !ready {
		return true
	}

	containers := b.manager.GetContainers()
	b.mu.Lock()
	// Broadcast can refill the queue during the inventory read. Those frames
	// must flush before the snapshot. Never hold mu while reading or writing.
	if !client.needsResync || len(client.events) != 0 {
		b.mu.Unlock()
		return true
	}
	removals := client.missedRemovals
	client.missedRemovals = nil
	client.needsResync = false
	b.mu.Unlock()

	present := make(map[string]struct{}, len(containers))
	for _, c := range containers {
		present[c.ID] = struct{}{}
	}
	for _, frame := range removals {
		if _, ok := present[frame.removal.ID]; ok {
			continue
		}
		if !stream.write("data: %s\n\n", frame.data) {
			return false
		}
	}
	snapshot, err := marshalWatcherSnapshot(containers)
	return err == nil && stream.write("data: %s\n\n", snapshot)
}

// replayMissedEvents writes every held container event past the client's cursor,
// oldest first and flagged replayed, then clears the client's replaying flag so
// live events flow. The final emptiness check and the flip happen under b.mu,
// which broadcast also holds while it decides to skip a replaying client, so an
// event recorded meanwhile is sent here or live, never both. It returns false
// when a write fails.
func (b *SSEBroadcaster) replayMissedEvents(stream *sseWriter, client *SSEClient) bool {
	for {
		entries := b.replay.after(client.cursor.Load())
		if len(entries) == 0 {
			b.mu.Lock()
			entries = b.replay.after(client.cursor.Load())
			if len(entries) == 0 {
				client.replaying.Store(false)
				b.mu.Unlock()
				return true
			}
			b.mu.Unlock()
		}
		for _, e := range entries {
			msg := e.msg
			msg.Replayed = true
			// The payload holds only strings, ints and pointers, so Marshal can't fail.
			data, _ := json.Marshal(map[string]any{"type": "dd:container-event", "data": msg})
			if !stream.write("data: %s\n\n", data) {
				return false
			}
			client.cursor.Store(e.seq)
			b.replay.markDelivered(e.seq)
		}
	}
}

// ackPayload represents the dd:ack SSE event structure.
type ackPayload struct {
	Type string      `json:"type"`
	Data ackDataBody `json:"data"`
}

type ackDataBody struct {
	Version       string        `json:"version"`
	OS            string        `json:"os"`
	Arch          string        `json:"arch"`
	CPUs          int           `json:"cpus"`
	MemoryGB      float64       `json:"memoryGb"`
	UptimeSeconds int64         `json:"uptimeSeconds"`
	LastSeen      string        `json:"lastSeen"`
	LogLevel      string        `json:"logLevel,omitempty"`
	PollInterval  string        `json:"pollInterval,omitempty"`
	Containers    ackContainers `json:"containers"`
	Images        int           `json:"images"`
	// Capabilities repeats /_portwing/info capabilities so the controller
	// needs no extra authenticated call to discover dd:request-timeout.
	Capabilities []string `json:"capabilities,omitempty"`
}

type ackContainers struct {
	Total   int `json:"total"`
	Running int `json:"running"`
	Stopped int `json:"stopped"`
}

// buildAckPayload builds the dd:ack JSON payload per spec 10.3.
func (b *SSEBroadcaster) buildAckPayload() []byte {
	containers := b.manager.GetContainers()

	var running, stopped int
	imageSet := make(map[string]struct{})
	for _, c := range containers {
		switch c.Status {
		case "running":
			running++
		default:
			stopped++
		}
		imageSet[c.Image.ID] = struct{}{}
	}

	uptimeSeconds := int64(time.Since(b.startTime).Seconds())

	payload := ackPayload{
		Type: "dd:ack",
		Data: ackDataBody{
			Version:       b.agentVersion,
			OS:            runtime.GOOS,
			Arch:          runtime.GOARCH,
			CPUs:          runtime.NumCPU(),
			MemoryGB:      b.memoryGB,
			UptimeSeconds: uptimeSeconds,
			LastSeen:      time.Now().UTC().Format(time.RFC3339),
			LogLevel:      b.agentInfo.LogLevel,
			PollInterval:  b.agentInfo.PollInterval,
			Containers: ackContainers{
				Total:   len(containers),
				Running: running,
				Stopped: stopped,
			},
			Images: len(imageSet),
			Capabilities: protocol.WithoutCapabilities(
				protocol.MergeCapabilities(protocol.StandardCapabilities(), capabilities()),
				b.agentInfo.DisabledCapabilities...),
		},
	}

	data, err := json.Marshal(payload)
	if err != nil {
		slog.Error("failed to marshal ack payload", "error", err)
		return []byte(`{"type":"dd:ack","data":{}}`)
	}
	return data
}

// buildWatcherSnapshotPayload builds the dd:watcher-snapshot event carrying
// the watcher descriptor and the full authoritative container inventory.
// Drydock prunes containers absent from a nonempty snapshot (AgentClient.ts
// handleWatcherSnapshotEvent).
func (b *SSEBroadcaster) buildWatcherSnapshotPayload() ([]byte, error) {
	return marshalWatcherSnapshot(b.manager.GetContainers())
}

func marshalWatcherSnapshot(containers []adapter.Container) ([]byte, error) {
	event := map[string]any{
		"type": "dd:watcher-snapshot",
		"data": map[string]any{
			"watcher":    GetWatcherComponents()[0],
			"containers": toDrydockContainers(containers),
		},
	}
	return json.Marshal(event)
}

// BroadcastWatcherSnapshot sends a dd:watcher-snapshot event to all clients.
// Called after each container poll cycle.
func (b *SSEBroadcaster) BroadcastWatcherSnapshot() {
	data, err := b.buildWatcherSnapshotPayload()
	if err != nil {
		slog.Error("failed to marshal watcher-snapshot event", "error", err)
		return
	}
	b.broadcastFrame(data, 0)
}

// BroadcastContainerAdded sends a dd:container-added event to all clients.
func (b *SSEBroadcaster) BroadcastContainerAdded(c adapter.Container) {
	event := map[string]any{
		"type": "dd:container-added",
		"data": toDrydockContainer(c),
	}
	data, err := json.Marshal(event)
	if err != nil {
		slog.Error("failed to marshal container-added event", "error", err)
		return
	}
	b.broadcastFrame(data, 0)
}

// BroadcastContainerUpdated sends a dd:container-updated event to all clients.
func (b *SSEBroadcaster) BroadcastContainerUpdated(c adapter.Container) {
	event := map[string]any{
		"type": "dd:container-updated",
		"data": toDrydockContainer(c),
	}
	data, err := json.Marshal(event)
	if err != nil {
		slog.Error("failed to marshal container-updated event", "error", err)
		return
	}
	b.broadcastFrame(data, 0)
}

// BroadcastContainerRemoved sends a dd:container-removed event to all clients.
func (b *SSEBroadcaster) BroadcastContainerRemoved(id, name string) {
	removal := &protocol.DDContainerRemovedMessage{ID: id, Name: name}
	event := map[string]any{
		"type": "dd:container-removed",
		"data": removal,
	}
	// The payload holds only strings, so Marshal can't fail.
	data, _ := json.Marshal(event)
	b.broadcast(sseFrame{data: data, removal: removal})
}

// BroadcastContainerEvent sends a dd:container-event event to all clients. With
// no connected client the event is dropped with a debug log; a client whose
// buffer is full drops it and schedules an inventory snapshot. The Docker
// event reader never waits for clients.
func (b *SSEBroadcaster) BroadcastContainerEvent(msg protocol.DDContainerEventMessage) {
	b.broadcastContainerEvent(0, msg)
}

// broadcastContainerEvent is BroadcastContainerEvent for an event held in the
// replay ring under seq (0 for none). A client that is still catching up skips
// it, because the catch-up reads it from the ring.
func (b *SSEBroadcaster) broadcastContainerEvent(seq uint64, msg protocol.DDContainerEventMessage) {
	b.mu.RLock()
	n := len(b.clients)
	b.mu.RUnlock()
	if n == 0 {
		slog.Debug("no SSE client connected, dropping container event", "action", msg.Action, "containerId", msg.ContainerID)
		return
	}
	// A struct rather than a map: same bytes (data sorts before type), without
	// the reflective key sort. The payload holds only strings, ints and
	// pointers, so Marshal can't fail.
	data, _ := json.Marshal(containerEventFrame{Data: msg, Type: "dd:container-event"})
	b.broadcastFrame(data, seq)
}

func (b *SSEBroadcaster) broadcastFrame(data []byte, seq uint64) {
	b.broadcast(sseFrame{data: data, seq: seq})
}

// broadcast sends a frame to all connected clients. A
// replaying client, or one whose cursor is already at or past seq, skips a
// sequenced frame. A client whose buffer is full is dropped for a sequenced
// frame instead of skipping it: a later event that flushed would move the
// delivery watermark past the one it missed, so the client is closed and
// reconnects, and the replay resends from the watermark.
func (b *SSEBroadcaster) broadcast(frame sseFrame) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, client := range b.clients {
		if frame.seq != 0 && (client.replaying.Load() || frame.seq <= client.cursor.Load()) {
			continue
		}
		select {
		case client.events <- frame:
			if frame.seq != 0 {
				client.cursor.Store(frame.seq)
			}
		default:
			if frame.seq != 0 {
				slog.Warn("SSE client buffer full, closing it so it replays on reconnect", "clientId", client.id)
				b.removeClientLocked(client)
				continue
			}
			if !client.needsResync {
				slog.Warn("SSE client buffer full, will resync inventory", "clientId", client.id)
				client.needsResync = true
			}
			if frame.removal != nil {
				client.missedRemovals = append(client.missedRemovals, frame)
				if len(client.missedRemovals) == maxSSEMissedRemovals {
					// Bound the memory a stalled client can hold. The reconnect
					// sends a full inventory, which prunes what was missed
					// unless it is empty: Drydock ignores an empty one.
					slog.Warn("SSE missed removal limit reached, closing client", "clientId", client.id)
					b.removeClientLocked(client)
				}
			}
		}
	}
}

// removeClient removes a disconnected client and closes its channels.
func (b *SSEBroadcaster) removeClient(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	client, ok := b.clients[id]
	if !ok {
		return
	}
	b.removeClientLocked(client)
}

func (b *SSEBroadcaster) removeClientLocked(client *SSEClient) {
	client.needsResync = false
	client.missedRemovals = nil
	close(client.events)
	delete(b.clients, client.id)
	slog.Info("SSE client removed", "clientId", client.id)
}
