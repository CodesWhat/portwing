// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/docker"
	applog "github.com/codeswhat/portwing/internal/log"
	"github.com/codeswhat/portwing/internal/protocol"
)

// Label constants for Drydock container configuration.
const (
	LabelWatch        = "dd.watch"
	LabelTagInclude   = "dd.tag.include"
	LabelTagExclude   = "dd.tag.exclude"
	LabelTagTransform = "dd.tag.transform"
	LabelDisplayName  = "dd.display.name"
	LabelDisplayIcon  = "dd.display.icon"
	LabelGroup        = "dd.group"
	LabelLinkTemplate = "dd.link.template"

	defaultMessageHandlerConcurrency = 32
	maxContainerLogStreams           = 128

	// logChunkCoalesceMax is how many bytes of consecutive same-stream log
	// frames go into one dd:container_log_chunk message.
	logChunkCoalesceMax = 32 << 10

	// logChunkFlushInterval bounds how long a follow stream holds a coalesced
	// line when the container goes quiet.
	logChunkFlushInterval = 25 * time.Millisecond

	// maxContainerLogBytes caps a single dd:container_log_response payload.
	// It travels as one JSON envelope that must fit the edge outbound byte
	// budget and finish writing within the per-frame write deadline, so it
	// matches the edge's buffered-response cap. Over the cap the request errors
	// out; streaming dd:container_log_chunk requests have no such limit.
	maxContainerLogBytes = 16 * 1024 * 1024 // 16 MiB
)

// followLogWindow and followLogGrace bound a dd:container_log_request with
// follow=true. The response is a single buffered string and cannot stream, so a
// follow request is served as a bounded live window: the daemon is asked to end
// the log stream at now+followLogWindow (a clean server-side EOF), and
// followLogGrace pads the handler's context deadline past that so the daemon's
// EOF wins in the normal case — the deadline only fires if an old daemon ignores
// `until`, preventing an indefinitely held handler semaphore slot. They are vars
// (not consts) only so tests can shrink the window; treat them as constants.
var (
	followLogWindow      = 5 * time.Second
	followLogGrace       = 2 * time.Second
	errFollowLogDeadline = errors.New("buffered log follow window expired")
)

// Adapter is the Drydock adapter for Portwing. It provides container sync,
// component sync, watcher/trigger stubs, and SSE broadcasting.
type Adapter struct {
	containers   *adapter.ContainerManager
	sse          *SSEBroadcaster
	dockerClient *docker.Client

	// admit gates long-lived HTTP streams (SSE, follow-mode log tails)
	// against the server's shared stream concurrency limit. Set by
	// RegisterRoutes; the nil zero value is legal and always admits, which
	// keeps every test that builds an Adapter directly (without going
	// through RegisterRoutes) working unchanged.
	admit adapter.StreamAdmitter

	messageSem       chan struct{}
	semInit          sync.Once
	legacyLogSem     chan struct{}
	legacyLogSemInit sync.Once

	logStreamsMu sync.Mutex
	logStreams   map[string]activeContainerLogStream

	// ring keeps produced dd:container-event payloads for replay after a
	// controller or Docker socket gap; sess is the current edge session's
	// replay state, guarded by sessMu. See replay.go.
	ring     *eventRing
	ringOnce sync.Once
	// pipe takes a die event's inspect off the event loop and keeps order.
	pipe   eventPipeline
	sessMu sync.Mutex
	sess   *replaySession
	// directSeq is the newest seq sent while no session existed; sessMu guards it.
	directSeq uint64

	// auditHook records typed edge frames that name a container (delete and
	// log requests). Set by the edge client; the nil zero value is legal, which
	// keeps standard mode (audited by the server middleware) and every test
	// that builds an Adapter directly unchanged.
	auditMu   sync.RWMutex
	auditHook func(msgType, containerID, outcome, keyID string, durationMs float64)
}

// Audit outcomes passed to the audit hook. They match the audit package's
// OutcomeAllowed, OutcomeDenied and OutcomeError values.
const (
	auditAllowed = "allowed"
	auditDenied  = "denied"
	auditError   = "error"
)

// SetAuditHook installs the hook that receives one call per typed
// dd:container_delete_request and dd:container_log_request frame handled. The
// key ID is the one the dispatcher put on the request context when the frame
// arrived (see adapter.WithAuditKeyID), so a handler that finishes after a
// reconnect still reports the key that signed its request.
func (a *Adapter) SetAuditHook(h func(msgType, containerID, outcome, keyID string, durationMs float64)) {
	a.auditMu.Lock()
	a.auditHook = h
	a.auditMu.Unlock()
}

func (a *Adapter) audit(ctx context.Context, msgType, containerID, outcome string, start time.Time) {
	a.auditMu.RLock()
	h := a.auditHook
	a.auditMu.RUnlock()
	if h == nil {
		return
	}
	h(msgType, containerID, outcome, adapter.AuditKeyID(ctx), float64(time.Since(start).Microseconds())/1000)
}

type activeContainerLogStream struct {
	containerID string
	cancel      context.CancelFunc
}

// NewAdapter creates a Drydock adapter. info carries the static agent
// runtime details reported to the controller in the dd:ack event.
func NewAdapter(dockerClient *docker.Client, agentName string, info AgentInfo) *Adapter {
	cm := adapter.NewContainerManager(dockerClient, agentName, ParseLabels)
	ring := newEventRing()
	sse := NewSSEBroadcaster(cm, protocol.AgentVersion, info)
	sse.replay = ring
	return &Adapter{
		containers:   cm,
		sse:          sse,
		ring:         ring,
		dockerClient: dockerClient,
		messageSem:   make(chan struct{}, defaultMessageHandlerConcurrency),
		legacyLogSem: make(chan struct{}, 1),
		logStreams:   make(map[string]activeContainerLogStream),
	}
}

func (a *Adapter) Name() string { return "drydock" }

func (a *Adapter) Capabilities() []string { return capabilities() }

func capabilities() []string {
	return []string{
		"dd:container-sync",
		"dd:container-event",
		"dd:logs",
		protocol.CapRequestTimeout,
		protocol.CapEventReplay,
	}
}

func (a *Adapter) HelloExtension() *adapter.HelloExtension {
	return &adapter.HelloExtension{
		DrydockCompat: protocol.DrydockCompat,
		WatcherTypes:  []string{"docker"},
		TriggerTypes:  []string{},
	}
}

func (a *Adapter) PollInterval() int { return 0 }

// OnConnect sends the component contract before the initial inventory after
// an edge-mode connection is established. Controllers must know which fields
// they own before ingesting Portwing's raw container state.
func (a *Adapter) OnConnect(ctx context.Context, sender adapter.MessageSender) error {
	if sender == nil {
		return errors.New("initial inventory sender is nil")
	}
	// The session is authenticated by now. Live container events are held back
	// until the replay of the ones missed since the last delivery has caught up,
	// which runs after the inventory sync so the controller knows the containers
	// first.
	session := a.beginReplaySession(ctx, sender)

	if err := a.sendComponentSync(ctx, sender); err != nil {
		return fmt.Errorf("sending component sync: %w", err)
	}

	// The sync is sent while the inventory operation is still held, so a
	// periodic refresh can neither commit before this build nor emit its diff
	// ahead of the sync.
	var sendErr error
	_, err := a.containers.BuildInventoryThen(ctx, func(containers []adapter.Container) {
		sendErr = a.sendContainerSync(ctx, sender, containers)
	})
	if err != nil {
		return fmt.Errorf("building initial container sync: %w", err)
	}
	if sendErr != nil {
		return fmt.Errorf("sending initial container sync: %w", sendErr)
	}
	a.runReplay(session)
	return nil
}

// RefreshContainers delegates to the container manager.
func (a *Adapter) RefreshContainers(ctx context.Context) (added, updated, removed []adapter.Container, err error) {
	return a.containers.Refresh(ctx)
}

// NoteHealthEvent marks the container's inventory entry stale and reports
// whether it is worth refreshing early.
func (a *Adapter) NoteHealthEvent(event docker.DockerEvent) bool {
	return a.containers.NoteHealthEvent(event)
}

// RefreshContainersThen refreshes the inventory and calls notify with the diff
// while the inventory operation slot is still held.
func (a *Adapter) RefreshContainersThen(ctx context.Context, notify func(added, updated, removed []adapter.Container)) error {
	return a.containers.RefreshForPoll(ctx, notify)
}

// OnContainerRefresh sends container events over the edge WebSocket when
// sender is non-nil (edge mode) and always broadcasts over SSE (standard mode).
func (a *Adapter) OnContainerRefresh(ctx context.Context, sender adapter.MessageSender, added, updated, removed []adapter.Container) error {
	// Edge-mode events (sender may be nil in standard mode).
	if sender != nil {
		bulk, supportsBulk := sender.(adapter.BulkMessageSender)
		sendContainer := func(msgType string, c adapter.Container) error {
			if !supportsBulk {
				a.sendContainerEvent(sender, msgType, c)
				return nil
			}
			return sendBulkInventory(ctx, bulk, msgType, inventoryContainerEvent{Container: toDrydockContainer(c)})
		}
		for _, c := range added {
			if err := sendContainer(protocol.TypeDDContainerAdded, c); err != nil {
				return fmt.Errorf("sending added container: %w", err)
			}
		}
		for _, c := range updated {
			if err := sendContainer(protocol.TypeDDContainerUpdated, c); err != nil {
				return fmt.Errorf("sending updated container: %w", err)
			}
		}
		for _, c := range removed {
			data := protocol.DDContainerRemovedMessage{ID: c.ID, Name: c.Name}
			if !supportsBulk {
				a.sendTypedMessage(sender, protocol.TypeDDContainerRemoved, data)
				continue
			}
			if err := sendBulkInventory(ctx, bulk, protocol.TypeDDContainerRemoved, data); err != nil {
				return fmt.Errorf("sending removed container: %w", err)
			}
		}
	}

	// SSE broadcasts (standard mode).
	for _, c := range added {
		a.sse.BroadcastContainerAdded(c)
	}
	for _, c := range updated {
		a.sse.BroadcastContainerUpdated(c)
	}
	for _, c := range removed {
		a.sse.BroadcastContainerRemoved(c.ID, c.Name)
	}

	// Full authoritative snapshot every poll cycle. Drydock relies on this
	// to prune containers that disappeared without a removal event.
	a.sse.BroadcastWatcherSnapshot()
	return nil
}

// OnDockerEvent forwards one raw Docker container event as dd:container_event.
// Edge mode (sender non-nil) sends it over the tunnel; standard mode broadcasts
// it over SSE. Both paths wait for space when the event queue fills.
// The forwarded set matches the inventory:
// BuildInventory and Refresh apply no filter, so neither does this. Every
// forwarded event is also kept in the replay ring (see replay.go).
func (a *Adapter) OnDockerEvent(ctx context.Context, sender adapter.MessageSender, event docker.DockerEvent) {
	a.dispatchEvent(ctx, event, func(entry replayEntry) {
		if sender != nil {
			a.sendLiveEvent(sender, entry)
			return
		}
		a.sse.broadcastContainerEvent(entry.seq, entry.msg)
	})
}

// HandleMessage handles Drydock-specific WebSocket message types.
func (a *Adapter) HandleMessage(ctx context.Context, sender adapter.MessageSender, msgType string, data json.RawMessage) bool {
	switch msgType {
	case protocol.TypeDDWatchRequest:
		var msg protocol.DDWatchRequestMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			slog.Warn("invalid watch_request message", "error", err)
			return true
		}
		if ctx.Err() == nil {
			a.handleWatchRequest(sender, msg)
		}
		return true

	case protocol.TypeDDWatchContainerRequest:
		var msg protocol.DDWatchContainerRequestMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			slog.Warn("invalid watch_container_request message", "error", err)
			return true
		}
		if ctx.Err() == nil {
			a.handleWatchContainerRequest(sender, msg)
		}
		return true

	case protocol.TypeDDTriggerRequest:
		var msg protocol.DDTriggerRequestMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			slog.Warn("invalid trigger_request message", "error", err)
			return true
		}
		if ctx.Err() == nil {
			a.handleTriggerRequest(sender, msg)
		}
		return true

	case protocol.TypeDDContainerLogRequest:
		var msg protocol.DDContainerLogRequestMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			slog.Warn("invalid container_log_request message", "error", err)
			return true
		}
		if msg.Stream {
			a.startContainerLogStream(ctx, sender, msg)
			return true
		}
		if ctx.Err() != nil {
			return true
		}
		legacyLogSem := a.getLegacyLogSemaphore()
		select {
		case legacyLogSem <- struct{}{}:
		case <-ctx.Done():
			return true
		default:
			a.audit(ctx, protocol.TypeDDContainerLogRequest, msg.ContainerID, auditDenied, time.Now())
			a.sendTypedMessage(sender, protocol.TypeDDContainerLogResponse, protocol.DDContainerLogResponseMessage{
				RequestID:   msg.RequestID,
				ContainerID: msg.ContainerID,
				Logs:        "error: another buffered log request is active",
			})
			return true
		}
		if !a.spawnMessageHandlerWithCancelCleanup(ctx, msgType, func() {
			defer func() { <-legacyLogSem }()
			a.handleContainerLogRequest(ctx, sender, msg)
		}, func() { <-legacyLogSem }) {
			<-legacyLogSem
			if ctx.Err() == nil {
				a.audit(ctx, protocol.TypeDDContainerLogRequest, msg.ContainerID, auditDenied, time.Now())
				a.sendTypedMessage(sender, protocol.TypeDDContainerLogResponse, protocol.DDContainerLogResponseMessage{
					RequestID:   msg.RequestID,
					ContainerID: msg.ContainerID,
					Logs:        "error: agent busy: too many active requests",
				})
			}
		}
		return true

	case protocol.TypeDDContainerLogCancel:
		var msg protocol.DDContainerLogCancelMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			slog.Warn("invalid container_log_cancel message", "error", err)
			return true
		}
		a.cancelContainerLogStream(msg)
		return true

	case protocol.TypeDDCancel:
		// The edge client claims its own request ids first; what reaches
		// here is either a container log stream id or an unknown id, and
		// an unknown id is a silent no-op. The stream's terminal frame is
		// the existing dd:container_log_end.
		var msg protocol.DDCancelMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			slog.Debug("invalid dd:cancel message", "error", err)
			return true
		}
		a.cancelContainerLogStream(protocol.DDContainerLogCancelMessage{RequestID: msg.RequestID})
		return true

	case protocol.TypeDDContainerDeleteRequest:
		var msg protocol.DDContainerDeleteRequestMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			slog.Warn("invalid container_delete_request message", "error", err)
			return true
		}
		// The result is named rather than tested inline: the cover tool ends
		// a statement's block at its function literal, which would leave the
		// rest of an inline condition in no block and unseen by mutation
		// testing.
		spawned := a.spawnMessageHandler(ctx, msgType, func() {
			a.handleContainerDeleteRequest(ctx, sender, msg)
		})
		if !spawned && ctx.Err() == nil {
			a.audit(ctx, protocol.TypeDDContainerDeleteRequest, msg.ContainerID, auditDenied, time.Now())
			a.sendTypedMessage(sender, protocol.TypeDDContainerDeleteResponse, protocol.DDContainerDeleteResponseMessage{
				RequestID:   msg.RequestID,
				ContainerID: msg.ContainerID,
				Success:     false,
				Error:       "agent busy: too many active requests",
			})
		}
		return true
	}

	return false
}

// Containers returns the underlying container manager for use by routes.
func (a *Adapter) Containers() *adapter.ContainerManager { return a.containers }

// SSE returns the SSE broadcaster for use by routes.
func (a *Adapter) SSE() *SSEBroadcaster { return a.sse }

// DockerClient returns the docker client for use by routes.
func (a *Adapter) DockerClient() *docker.Client { return a.dockerClient }

// ParseLabels extracts Drydock-specific labels from a container's label map.
func ParseLabels(labels map[string]string) adapter.LabelResult {
	return adapter.LabelResult{
		DisplayName:   labels[LabelDisplayName],
		DisplayIcon:   labels[LabelDisplayIcon],
		IncludeTags:   labels[LabelTagInclude],
		ExcludeTags:   labels[LabelTagExclude],
		TransformTags: labels[LabelTagTransform],
	}
}

// GetWatcherComponents returns the registered watcher component descriptors.
func GetWatcherComponents() []protocol.ComponentDescriptor {
	return []protocol.ComponentDescriptor{
		{
			Type: "docker",
			Name: "docker",
			Configuration: map[string]any{
				"description":  "Watches Docker containers for updates via Docker Engine API",
				"capabilities": []string{"container-sync", "labels"},
				"transport":    "docker-api",
				"execution":    "controller",
				"events":       "portwing",
			},
		},
	}
}

// GetTriggerComponents returns the registered trigger component descriptors.
func GetTriggerComponents() []protocol.ComponentDescriptor {
	// No triggers in v1.0 - agent-side triggering deferred to v2.0
	return []protocol.ComponentDescriptor{}
}

// --- internal handlers ---

func (a *Adapter) handleWatchRequest(sender adapter.MessageSender, msg protocol.DDWatchRequestMessage) {
	a.sendTypedMessage(sender, protocol.TypeDDWatchResponse, protocol.DDWatchResponseMessage{
		WatcherType: msg.WatcherType,
		WatcherName: msg.WatcherName,
		Results:     []json.RawMessage{},
	})
}

func (a *Adapter) handleWatchContainerRequest(sender adapter.MessageSender, msg protocol.DDWatchContainerRequestMessage) {
	a.sendTypedMessage(sender, protocol.TypeDDWatchContainerResponse, protocol.DDWatchContainerResponseMessage{
		WatcherType: msg.WatcherType,
		WatcherName: msg.WatcherName,
		ContainerID: msg.ContainerID,
		Result:      nil,
	})
}

func (a *Adapter) handleTriggerRequest(sender adapter.MessageSender, msg protocol.DDTriggerRequestMessage) {
	a.sendTypedMessage(sender, protocol.TypeDDTriggerResponse, protocol.DDTriggerResponseMessage{
		TriggerType: msg.TriggerType,
		TriggerName: msg.TriggerName,
		Success:     false,
		Message:     "triggers not implemented in v1.0",
	})
}

// maxLoggedFieldRunes bounds an untrusted wire value written to a log line.
const maxLoggedFieldRunes = 256

// logLogDecodeError records a failed container log decode. The container ID
// came off the wire, so control characters are stripped and the length capped
// before it reaches the log.
func logLogDecodeError(containerID string, err error) {
	slog.Debug("decoding container logs",
		"container", applog.SanitizeField(containerID, maxLoggedFieldRunes),
		"error", applog.SanitizeField(err.Error(), maxLoggedFieldRunes))
}

// noLogStreamError answers a log request that turns both streams off.
const noLogStreamError = "stdout and stderr cannot both be false"

// streamLeftOut reports whether a log request turns a stream off. Nil keeps it.
func streamLeftOut(want *bool) bool {
	return want != nil && !*want
}

func (a *Adapter) handleContainerLogRequest(ctx context.Context, sender adapter.MessageSender, msg protocol.DDContainerLogRequestMessage) {
	omitStdout, omitStderr := streamLeftOut(msg.Stdout), streamLeftOut(msg.Stderr)
	if omitStdout && omitStderr {
		a.audit(ctx, protocol.TypeDDContainerLogRequest, msg.ContainerID, auditError, time.Now())
		a.sendTypedMessage(sender, protocol.TypeDDContainerLogResponse, protocol.DDContainerLogResponseMessage{
			RequestID:   msg.RequestID,
			ContainerID: msg.ContainerID,
			Logs:        "error: " + noLogStreamError,
		})
		return
	}

	tail := ""
	if msg.Tail > 0 {
		tail = fmt.Sprintf("%d", msg.Tail)
	}

	until := msg.Until
	if msg.Follow {
		// A dd:container_log_response carries a single buffered Logs string, so
		// it cannot stream a live tail. Honor Follow as a bounded live window:
		// portwing owns the end time so the handler always returns promptly and
		// never holds a message-handler semaphore slot indefinitely. Override
		// `until` with now+followLogWindow as Unix seconds — the grammar the
		// Docker daemon parses for `until` (RFC3339 is rejected). A
		// caller-supplied `until` is intentionally ignored on a follow request
		// so the daemon's EOF and the context deadline below always agree;
		// continuous tailing belongs on the stream=true dd:container_log_chunk
		// path, not on this legacy response pair. The context deadline is a
		// backstop in case an old daemon ignores `until`.
		until = strconv.FormatInt(time.Now().Add(followLogWindow).Unix(), 10)
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, followLogWindow+followLogGrace, errFollowLogDeadline)
		defer cancel()
	}

	start := time.Now()
	body, err := a.dockerClient.GetContainerLogs(ctx, msg.ContainerID, docker.LogOptions{
		Tail:       tail,
		Since:      msg.Since,
		Until:      until,
		Follow:     msg.Follow,
		Timestamps: msg.Timestamps,
		OmitStdout: omitStdout,
		OmitStderr: omitStderr,
	})
	if err != nil {
		a.audit(ctx, protocol.TypeDDContainerLogRequest, msg.ContainerID, auditError, start)
		slog.Warn("failed to get container logs", "container", applog.Sanitize(msg.ContainerID), "error", applog.Sanitize(err.Error()))
		a.sendTypedMessage(sender, protocol.TypeDDContainerLogResponse, protocol.DDContainerLogResponseMessage{
			RequestID:   msg.RequestID,
			ContainerID: msg.ContainerID,
			Logs:        fmt.Sprintf("error: %v", err),
		})
		return
	}
	a.audit(ctx, protocol.TypeDDContainerLogRequest, msg.ContainerID, auditAllowed, start)
	defer body.Close()

	// Decode to plain text: strip Docker's 8-byte multiplex frame headers for a
	// non-TTY container, or pass a TTY container's raw stream through unchanged
	// (demuxing raw output would corrupt it). Matches what the HTTP /logs route
	// returns for the same container.
	data, err := docker.DecodeContainerLogs(docker.LimitContainerLogStream(body, maxContainerLogBytes))
	if err != nil {
		logLogDecodeError(msg.ContainerID, err)
	}
	if errors.Is(err, docker.ErrContainerLogLimitExceeded) {
		a.sendTypedMessage(sender, protocol.TypeDDContainerLogResponse, protocol.DDContainerLogResponseMessage{
			RequestID:   msg.RequestID,
			ContainerID: msg.ContainerID,
			Logs:        fmt.Sprintf("error: logs exceed %d bytes; use a streaming log request", maxContainerLogBytes),
			Code:        protocol.ErrorCodeResponseTooLarge,
		})
		return
	}

	// Only the adapter's own deadline can successfully end a partial read.
	if err != nil && !errors.Is(err, errFollowLogDeadline) {
		a.sendTypedMessage(sender, protocol.TypeDDContainerLogResponse, protocol.DDContainerLogResponseMessage{
			RequestID:   msg.RequestID,
			ContainerID: msg.ContainerID,
			Logs:        fmt.Sprintf("error: reading container logs: %v", err),
		})
		return
	}

	a.sendTypedMessage(sender, protocol.TypeDDContainerLogResponse, protocol.DDContainerLogResponseMessage{
		RequestID:   msg.RequestID,
		ContainerID: msg.ContainerID,
		Logs:        string(data),
	})
}

func (a *Adapter) startContainerLogStream(ctx context.Context, sender adapter.MessageSender, msg protocol.DDContainerLogRequestMessage) {
	if msg.RequestID == "" || msg.ContainerID == "" {
		a.audit(ctx, protocol.TypeDDContainerLogRequest, msg.ContainerID, auditDenied, time.Now())
		a.sendContainerLogStreamError(sender, msg, "requestId and containerId are required")
		return
	}
	if streamLeftOut(msg.Stdout) && streamLeftOut(msg.Stderr) {
		a.audit(ctx, protocol.TypeDDContainerLogRequest, msg.ContainerID, auditError, time.Now())
		a.sendContainerLogStreamError(sender, msg, noLogStreamError)
		return
	}

	streamCtx, cancel := context.WithCancel(ctx)
	active := activeContainerLogStream{
		containerID: msg.ContainerID,
		cancel:      cancel,
	}

	a.logStreamsMu.Lock()
	if a.logStreams == nil {
		a.logStreams = make(map[string]activeContainerLogStream)
	}
	// Guard clauses rather than a tagless switch: a case expression is in no
	// coverage block, so mutation testing can't see either check there.
	if len(a.logStreams) >= maxContainerLogStreams {
		a.logStreamsMu.Unlock()
		cancel()
		a.audit(ctx, protocol.TypeDDContainerLogRequest, msg.ContainerID, auditDenied, time.Now())
		a.sendContainerLogStreamError(sender, msg, "too many active container log streams")
		return
	}
	if a.logStreams[msg.RequestID].cancel != nil {
		a.logStreamsMu.Unlock()
		cancel()
		a.audit(ctx, protocol.TypeDDContainerLogRequest, msg.ContainerID, auditDenied, time.Now())
		a.sendContainerLogStreamError(sender, msg, "duplicate requestId")
		return
	}
	a.logStreams[msg.RequestID] = active
	a.logStreamsMu.Unlock()

	go a.runContainerLogStream(streamCtx, cancel, sender, msg)
}

func (a *Adapter) cancelContainerLogStream(msg protocol.DDContainerLogCancelMessage) {
	a.logStreamsMu.Lock()
	active, ok := a.logStreams[msg.RequestID]
	a.logStreamsMu.Unlock()
	if !ok || (msg.ContainerID != "" && active.containerID != msg.ContainerID) {
		return
	}
	active.cancel()
}

func (a *Adapter) runContainerLogStream(ctx context.Context, cancel context.CancelFunc, sender adapter.MessageSender, msg protocol.DDContainerLogRequestMessage) {
	defer func() {
		a.logStreamsMu.Lock()
		delete(a.logStreams, msg.RequestID)
		a.logStreamsMu.Unlock()
		// streamCtx is a context.WithCancel child of the connection-lifetime
		// pumpCtx: the child only unregisters itself from the parent's
		// cancelCtx.children map when its own CancelFunc runs (context
		// package internals), so a stream that ends on its own — EOF, a
		// daemon error, a failed send — must still call cancel here or its
		// child registration leaks on pumpCtx for the rest of the WebSocket
		// connection. Safe to call unconditionally: cancel is idempotent, so
		// this is a no-op on the already-canceled path.
		cancel()
	}()

	tail := ""
	if msg.Tail > 0 {
		tail = strconv.Itoa(msg.Tail)
	}
	start := time.Now()
	body, err := a.dockerClient.GetContainerLogs(ctx, msg.ContainerID, docker.LogOptions{
		Tail:       tail,
		Since:      msg.Since,
		Until:      msg.Until,
		Follow:     msg.Follow,
		Timestamps: msg.Timestamps,
		OmitStdout: streamLeftOut(msg.Stdout),
		OmitStderr: streamLeftOut(msg.Stderr),
	})
	if err != nil {
		a.audit(ctx, protocol.TypeDDContainerLogRequest, msg.ContainerID, auditError, start)
		if ctx.Err() != nil {
			a.sendContainerLogStreamEnd(sender, msg, "canceled")
			return
		}
		slog.Warn(
			"failed to open container log stream",
			"container", applog.Sanitize(msg.ContainerID),
			"error", applog.Sanitize(err.Error()),
		)
		a.sendContainerLogStreamError(sender, msg, err.Error())
		return
	}
	a.audit(ctx, protocol.TypeDDContainerLogRequest, msg.ContainerID, auditAllowed, start)
	defer body.Close()

	if err := a.forwardContainerLogStream(ctx, sender, msg, body); err != nil {
		if ctx.Err() != nil {
			a.sendContainerLogStreamEnd(sender, msg, "canceled")
			return
		}
		a.sendContainerLogStreamError(sender, msg, err.Error())
		return
	}
	a.sendContainerLogStreamEnd(sender, msg, "eof")
}

// forwardContainerLogStream pumps a container log response into
// dd:container_log_chunk messages. Decoding is the shared
// docker.DecodeContainerLogStream, which is what the HTTP log routes and the
// MCP tool already use: it tells a multiplexed stream from a raw TTY one the
// same way, and — the reason this stopped being a local copy — it emits the
// bytes it did read from a truncated final frame before reporting the read
// error, where the copy here dropped them.
func (a *Adapter) forwardContainerLogStream(
	ctx context.Context,
	sender adapter.MessageSender,
	msg protocol.DDContainerLogRequestMessage,
	body io.Reader,
) error {
	// Each stream carries its own pending bytes: a multi-byte character can be
	// split across Docker frames or read boundaries, and JSON-encoding the
	// halves separately turns each into U+FFFD. Stdout and stderr interleave,
	// so a split on one must never be completed with the other's bytes.
	var pending [2][]byte
	var sendFailed bool

	// Consecutive frames from one stream are coalesced into a single chunk
	// message, up to logChunkCoalesceMax bytes. The chunk keeps its shape (one
	// stream, complete UTF-8) and ordering across streams holds because a
	// change of stream flushes first. A follow stream also flushes on a short
	// ticker, so a quiet container's line is not held back. mu guards the
	// coalescing state and serialises sends with that ticker.
	var (
		mu       sync.Mutex
		acc      []byte
		accName  string
		accStamp time.Time
	)
	send := func(name string, logs []byte) error {
		if err := a.sendContainerLogStreamChunk(ctx, sender, msg, name, logs); err != nil {
			sendFailed = true
			return err
		}
		return nil
	}
	// flushAcc sends the coalesced bytes. The send copies them into a string,
	// so acc is free to be refilled afterwards. mu must be held.
	flushAcc := func() error {
		if len(acc) == 0 {
			return nil
		}
		err := send(accName, acc)
		acc = acc[:0]
		return err
	}
	var tickDone chan struct{}
	var tickStop chan struct{}
	var tickErr error
	if msg.Follow {
		tickStop = make(chan struct{})
		tickDone = make(chan struct{})
		go func() {
			defer close(tickDone)
			t := time.NewTicker(logChunkFlushInterval)
			defer t.Stop()
			for {
				select {
				case <-tickStop:
					return
				case <-t.C:
					mu.Lock()
					if len(acc) > 0 && time.Since(accStamp) >= logChunkFlushInterval/2 {
						if err := flushAcc(); err != nil && tickErr == nil {
							tickErr = err
						}
					}
					mu.Unlock()
				}
			}
		}()
	}
	err := docker.DecodeContainerLogStream(body, func(stream docker.ContainerLogStream, payload []byte) error {
		name, idx := "stdout", 0
		if stream == docker.ContainerLogStderr {
			name, idx = "stderr", 1
		}
		data := payload
		if len(pending[idx]) > 0 {
			// A fresh slice: appending to pending could share its backing
			// array, and the suffix copy below would overwrite data.
			data = make([]byte, 0, len(pending[idx])+len(payload))
			data = append(data, pending[idx]...)
			data = append(data, payload...)
		}
		keep := incompleteUTF8Suffix(data)
		// Copy the suffix into its own array: payload aliases the decoder's
		// reusable buffer, and data must never share storage with pending.
		pending[idx] = append(pending[idx][:0:0], data[len(data)-keep:]...)
		data = data[:len(data)-keep]
		if len(data) == 0 {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		if tickErr != nil {
			return tickErr
		}
		if len(acc) > 0 && (accName != name || len(acc)+len(data) > logChunkCoalesceMax) {
			if err := flushAcc(); err != nil {
				return err
			}
		}
		if len(data) >= logChunkCoalesceMax {
			// Already a full chunk: send it directly rather than copying.
			return send(name, data)
		}
		if len(acc) == 0 {
			accName, accStamp = name, time.Now()
		}
		// Copy: payload aliases the decoder's reusable buffer.
		acc = append(acc, data...)
		return nil
	})
	if tickDone != nil {
		close(tickStop)
		<-tickDone
	}
	mu.Lock()
	if !sendFailed {
		if flushErr := flushAcc(); flushErr != nil && err == nil {
			err = flushErr
		}
	}
	if err == nil && tickErr != nil {
		err = tickErr
	}
	mu.Unlock()
	// Stream end, clean or not: an incomplete final character is emitted as-is
	// (it decodes to U+FFFD) rather than dropped. Skipped once a send failed,
	// since the transport is already refusing chunks.
	if !sendFailed {
		for idx, name := range [2]string{"stdout", "stderr"} {
			if len(pending[idx]) == 0 {
				continue
			}
			if flushErr := send(name, pending[idx]); flushErr != nil && err == nil {
				err = flushErr
			}
		}
	}
	if err != nil {
		return fmt.Errorf("forwarding container log stream: %w", err)
	}
	return nil
}

// incompleteUTF8Suffix returns how many trailing bytes of b begin a multi-byte
// UTF-8 character that b ends in the middle of. Zero when b ends on a complete
// character, or in bytes that can never form one.
func incompleteUTF8Suffix(b []byte) int {
	for i := 1; i < utf8.UTFMax && i <= len(b); i++ {
		tail := b[len(b)-i:]
		if !utf8.RuneStart(tail[0]) {
			continue
		}
		if utf8.FullRune(tail) {
			return 0
		}
		return i
	}
	return 0
}

func (a *Adapter) sendContainerLogStreamChunk(
	ctx context.Context,
	sender adapter.MessageSender,
	msg protocol.DDContainerLogRequestMessage,
	stream string,
	logs []byte,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sender == nil {
		return errors.New("container log stream sender is nil")
	}
	chunk := protocol.DDContainerLogChunkMessage{
		RequestID:   msg.RequestID,
		ContainerID: msg.ContainerID,
		Stream:      stream,
		Logs:        string(logs),
	}
	// Chunks are bulk traffic: a sender that supports backpressure blocks here
	// until the transport has room, which stops this stream reading Docker.
	var err error
	if bulk, ok := sender.(adapter.BulkMessageSender); ok {
		err = bulk.SendBulkTypedMessage(ctx, protocol.TypeDDContainerLogChunk, chunk)
	} else {
		err = sender.SendTypedMessage(protocol.TypeDDContainerLogChunk, chunk)
	}
	if err != nil {
		return fmt.Errorf("sending container log chunk: %w", err)
	}
	return nil
}

func (a *Adapter) sendContainerLogStreamEnd(sender adapter.MessageSender, msg protocol.DDContainerLogRequestMessage, reason string) {
	a.sendTypedMessage(sender, protocol.TypeDDContainerLogEnd, protocol.DDContainerLogEndMessage{
		RequestID:   msg.RequestID,
		ContainerID: msg.ContainerID,
		Reason:      reason,
	})
}

func (a *Adapter) sendContainerLogStreamError(sender adapter.MessageSender, msg protocol.DDContainerLogRequestMessage, streamError string) {
	a.sendTypedMessage(sender, protocol.TypeDDContainerLogError, protocol.DDContainerLogErrorMessage{
		RequestID:   msg.RequestID,
		ContainerID: msg.ContainerID,
		Error:       streamError,
	})
}

// handleContainerDeleteRequest doesn't remove anything. Drydock's Delete means
// "stop tracking until rediscovered", and this agent's inventory mirrors
// Docker, so there's no tracking to turn off.
func (a *Adapter) handleContainerDeleteRequest(ctx context.Context, sender adapter.MessageSender, msg protocol.DDContainerDeleteRequestMessage) {
	start := time.Now()
	if err := docker.ValidateContainerRef(msg.ContainerID); err != nil {
		a.audit(ctx, protocol.TypeDDContainerDeleteRequest, msg.ContainerID, auditError, start)
		slog.Warn("rejected container delete request", "container", applog.Sanitize(msg.ContainerID), "error", applog.Sanitize(err.Error()))
		a.sendTypedMessage(sender, protocol.TypeDDContainerDeleteResponse, protocol.DDContainerDeleteResponseMessage{
			RequestID:   msg.RequestID,
			ContainerID: msg.ContainerID,
			Success:     false,
			Error:       err.Error(),
		})
		return
	}

	a.audit(ctx, protocol.TypeDDContainerDeleteRequest, msg.ContainerID, auditAllowed, start)
	a.sendTypedMessage(sender, protocol.TypeDDContainerDeleteResponse, protocol.DDContainerDeleteResponseMessage{
		RequestID:   msg.RequestID,
		ContainerID: msg.ContainerID,
		Success:     true,
	})
}

func (a *Adapter) sendContainerSync(ctx context.Context, sender adapter.MessageSender, containers []adapter.Container) error {
	return sendInitialInventoryMessage(ctx, sender, protocol.TypeDDContainerSync, struct {
		Containers []drydockContainer `json:"containers"`
	}{
		Containers: toDrydockContainers(containers),
	})
}

func (a *Adapter) sendComponentSync(ctx context.Context, sender adapter.MessageSender) error {
	watchers := GetWatcherComponents()
	triggers := GetTriggerComponents()

	protoWatchers := make([]protocol.ComponentDescriptor, len(watchers))
	for i, w := range watchers {
		protoWatchers[i] = protocol.ComponentDescriptor{
			Type:          w.Type,
			Name:          w.Name,
			Configuration: w.Configuration,
		}
	}
	protoTriggers := make([]protocol.ComponentDescriptor, len(triggers))
	for i, t := range triggers {
		protoTriggers[i] = protocol.ComponentDescriptor{
			Type:          t.Type,
			Name:          t.Name,
			Configuration: t.Configuration,
		}
	}

	return sendInitialInventoryMessage(ctx, sender, protocol.TypeDDComponentSync, protocol.DDComponentSyncMessage{
		Watchers: protoWatchers,
		Triggers: protoTriggers,
	})
}

func sendInitialInventoryMessage(ctx context.Context, sender adapter.MessageSender, msgType string, data any) error {
	if bulk, ok := sender.(adapter.BulkMessageSender); ok {
		return sendBulkInventory(ctx, bulk, msgType, data)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return sender.SendTypedMessage(msgType, data)
}

type inventoryContainerEvent struct {
	Container drydockContainer `json:"container"`
}

func sendBulkInventory(ctx context.Context, bulk adapter.BulkMessageSender, msgType string, data any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return bulk.SendBulkTypedMessage(ctx, msgType, data)
}

func (a *Adapter) sendContainerEvent(sender adapter.MessageSender, msgType string, container adapter.Container) {
	switch msgType {
	case protocol.TypeDDContainerAdded, protocol.TypeDDContainerUpdated:
		a.sendTypedMessage(sender, msgType, inventoryContainerEvent{Container: toDrydockContainer(container)})
	}
}

func (a *Adapter) sendTypedMessage(sender adapter.MessageSender, msgType string, data any) {
	if sender == nil {
		slog.Warn("failed to send typed message: sender is nil", "type", msgType)
		return
	}

	if err := sender.SendTypedMessage(msgType, data); err != nil {
		slog.Warn("failed to send typed message", "type", msgType, "error", err)
	}
}

func (a *Adapter) spawnMessageHandler(ctx context.Context, msgType string, fn func()) bool {
	return a.spawnMessageHandlerWithCancelCleanup(ctx, msgType, fn, nil)
}

func (a *Adapter) spawnMessageHandlerWithCancelCleanup(ctx context.Context, msgType string, fn, cancelCleanup func()) bool {
	sem := a.getMessageSemaphore()

	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		slog.Debug("skipping message handler due to canceled context", "type", applog.Sanitize(msgType), "error", applog.Sanitize(ctx.Err().Error()))
		return false
	default:
		return false
	}

	go func() {
		defer func() { <-sem }()

		if ctx.Err() != nil {
			if cancelCleanup != nil {
				cancelCleanup()
			}
			return
		}

		fn()
	}()
	return true
}

func (a *Adapter) getMessageSemaphore() chan struct{} {
	a.semInit.Do(func() {
		if a.messageSem == nil {
			a.messageSem = make(chan struct{}, defaultMessageHandlerConcurrency)
		}
	})
	return a.messageSem
}

func (a *Adapter) getLegacyLogSemaphore() chan struct{} {
	a.legacyLogSemInit.Do(func() {
		if a.legacyLogSem == nil {
			a.legacyLogSem = make(chan struct{}, 1)
		}
	})
	return a.legacyLogSem
}
