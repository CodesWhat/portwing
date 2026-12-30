// SPDX-License-Identifier: MIT

package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/metrics"
)

// MessageSender allows adapters to send typed messages over the active
// transport (WebSocket in edge mode, SSE in standard mode, etc.).
type MessageSender interface {
	SendTypedMessage(msgType string, data any) error
}

// ErrMessageDropped is returned by a best-effort sender when it discarded the
// message (queue full or closed, or no live transport) instead of queueing it.
// A caller that must know whether a message was handed to the transport checks
// for it; one that doesn't care can ignore the error.
var ErrMessageDropped = errors.New("message dropped")

// BulkMessageSender is implemented by senders that can apply backpressure to
// high-volume frames. SendBulkTypedMessage blocks until the transport has room
// (or ctx ends, or the transport stalls) instead of failing the whole
// connection when it is momentarily full. Producers that loop over a source
// (inventory diffs, log lines, stream chunks) use it when available and stop on error.
type BulkMessageSender interface {
	MessageSender
	SendBulkTypedMessage(ctx context.Context, msgType string, data any) error
}

// LabelParser extracts adapter-specific metadata from container labels.
type LabelParser func(labels map[string]string) LabelResult

// LabelResult holds the parsed label values used by the container manager.
type LabelResult struct {
	DisplayName   string
	DisplayIcon   string
	IncludeTags   string
	ExcludeTags   string
	TransformTags string
	Watcher       string
}

// HelloExtension carries adapter-specific fields merged into the hello
// handshake message during edge-mode connection.
type HelloExtension struct {
	DrydockCompat string   `json:"drydockCompat,omitempty"`
	WatcherTypes  []string `json:"watcherTypes,omitempty"`
	TriggerTypes  []string `json:"triggerTypes,omitempty"`
}

// SlotRefresher is implemented by adapters that can run a container refresh
// and hand its diff to notify while still holding the inventory operation
// slot, so the diff can't be delivered after a newer initial sync. Any wait
// in notify must end when ctx is cancelled and must not depend on the slot.
type SlotRefresher interface {
	RefreshContainersThen(ctx context.Context, notify func(added, updated, removed []Container)) error
}

// MetadataAdapter exposes adapter identity and capability metadata.
type MetadataAdapter interface {
	// Name returns a short identifier for the adapter (e.g. "drydock", "generic").
	Name() string

	// Capabilities returns the list of capability strings advertised by this
	// adapter (merged into the info endpoint and hello message).
	Capabilities() []string

	// HelloExtension returns adapter-specific fields for the hello handshake.
	// Return nil if the adapter has nothing to add.
	HelloExtension() *HelloExtension
}

// ContainerSyncAdapter exposes container inventory sync behavior.
type ContainerSyncAdapter interface {
	// OnConnect is called after a successful edge-mode connection (hello/welcome
	// handshake complete). The adapter can send initial sync messages here.
	OnConnect(ctx context.Context, sender MessageSender) error

	// RefreshContainers rebuilds the container inventory and returns the diff.
	RefreshContainers(ctx context.Context) (added, updated, removed []Container, err error)

	// OnContainerRefresh is called after RefreshContainers with the diff.
	// In edge mode, sender is non-nil and can be used for outbound typed
	// messages. In standard/server mode, sender is nil and adapters should use
	// in-process transports (for example SSE broadcasters) instead.
	OnContainerRefresh(ctx context.Context, sender MessageSender, added, updated, removed []Container) error

	// PollInterval returns the container poll interval in seconds.
	// Return 0 to use the default from config.
	PollInterval() int
}

// MessageHandlingAdapter handles adapter-specific incoming messages.
type MessageHandlingAdapter interface {
	// HandleMessage is called for message types not handled by the core.
	// Return true if the adapter handled the message, false to ignore it.
	HandleMessage(ctx context.Context, sender MessageSender, msgType string, data json.RawMessage) bool
}

// StreamAdmitter reports whether a slot is free in the same bound that gates
// Docker-proxy streaming responses (SPEC 7.3). An adapter must call Admit()
// once, immediately before starting a long-lived stream, and call the
// returned release func exactly once when that stream ends. Never wrap the
// same request in more than one admission check.
type StreamAdmitter func() (release func(), ok bool)

// Admit calls the underlying admitter, or always admits if it is nil. A nil
// StreamAdmitter is what every test and caller that doesn't care about the
// stream limit passes, so treating it as always-admit keeps those callers
// working without a sentinel value.
func (f StreamAdmitter) Admit() (func(), bool) {
	if f == nil {
		return func() {}, true
	}
	return f()
}

// RouteAdapter registers adapter-specific HTTP routes.
type RouteAdapter interface {
	// RegisterRoutes registers adapter-specific HTTP routes on the given mux.
	// admitStream gates long-lived streaming routes (SSE, follow-mode log
	// streams) against the same concurrency bound as Docker-proxy streaming
	// responses; see StreamAdmitter.
	RegisterRoutes(mux *http.ServeMux, authMiddleware func(http.HandlerFunc) http.Handler, admitStream StreamAdmitter)
}

// EdgeAdapter is the adapter contract required by edge mode.
type EdgeAdapter interface {
	MetadataAdapter
	ContainerSyncAdapter
	MessageHandlingAdapter
}

// ServerAdapter is the adapter contract required by standard/server mode.
type ServerAdapter interface {
	MetadataAdapter
	ContainerSyncAdapter
	RouteAdapter
}

// Adapter is the complete adapter contract implemented by concrete adapters.
type Adapter interface {
	EdgeAdapter
	ServerAdapter
}

// ContainerEventAdapter is an optional capability for adapters that forward raw
// Docker container events. The server and edge client check for it with a type
// assertion, so adapters that don't forward events need no change.
type ContainerEventAdapter interface {
	// OnDockerEvent maps and forwards one Docker event. In edge mode sender is
	// the live tunnel sender; in standard mode it is nil and the adapter uses
	// its in-process transport. A full queue may block the shared reader
	// until space opens or ctx ends, delaying metrics for later events.
	OnDockerEvent(ctx context.Context, sender MessageSender, event docker.DockerEvent)
}

// ContainerEventRecorder is an optional capability for adapters that keep
// forwarded container events for replay. The edge client calls it for an event
// that fires while no controller is connected, so the event is held until the
// next session instead of dropped.
type ContainerEventRecorder interface {
	// RecordDockerEvent records one Docker event without sending it anywhere.
	RecordDockerEvent(event docker.DockerEvent)
}

// ContainerEventDeliveryObserver is an optional capability for adapters that
// replay container events. The edge client calls it after the send pump has
// written a dd:container_event frame to the controller socket, so the adapter
// advances its replay watermark only for events that really left the agent.
type ContainerEventDeliveryObserver interface {
	// ContainerEventDelivered receives the written frame's data payload.
	ContainerEventDelivered(data json.RawMessage)
}

// EventSubscribe opens a Docker event subscription that ends with ctx.
type EventSubscribe func(ctx context.Context) (<-chan docker.DockerEvent, error)

// DockerEventSubscriber returns an EventSubscribe backed by the reconnecting
// docker.EventStream.
func DockerEventSubscriber(client *docker.Client) EventSubscribe {
	return func(ctx context.Context) (<-chan docker.DockerEvent, error) {
		return docker.NewEventStream(client).Subscribe(ctx)
	}
}

// RunContainerEvents subscribes once and calls handle for every event until ctx
// is cancelled or the stream closes. It blocks; callers run it in a goroutine,
// once per process. Both modes count events here, so handler backpressure
// also delays the next counter update.
func RunContainerEvents(ctx context.Context, subscribe EventSubscribe, handle func(docker.DockerEvent)) {
	if subscribe == nil || ctx.Err() != nil {
		return
	}
	events, err := subscribe(ctx)
	if err != nil {
		slog.Warn("docker container event subscription failed", "error", err)
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			metrics.RecordContainerEvent(ev.Action)
			handle(ev)
		}
	}
}

type auditKeyIDCtxKey struct{}

// WithAuditKeyID returns ctx carrying the signing key ID of the session that
// delivered a frame. The dispatcher sets it when the frame is received so an
// adapter's audit records name that key even if the handler outlives the
// session.
func WithAuditKeyID(ctx context.Context, keyID string) context.Context {
	return context.WithValue(ctx, auditKeyIDCtxKey{}, keyID)
}

// AuditKeyID returns the key ID set by WithAuditKeyID, or "" when none is set.
func AuditKeyID(ctx context.Context) string {
	id, _ := ctx.Value(auditKeyIDCtxKey{}).(string)
	return id
}
