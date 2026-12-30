// SPDX-License-Identifier: MIT

package protocol

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Core message types.
const (
	TypeHello          = "hello"
	TypeWelcome        = "welcome"
	TypeRequest        = "request"
	TypeResponse       = "response"
	TypeStream         = "stream"
	TypeStreamEnd      = "stream_end"
	TypeMetrics        = "metrics"
	TypeContainerEvent = "container_event"
	TypePing           = "ping"
	TypePong           = "pong"
	TypeError          = "error"
	TypeExecStart      = "exec_start"
	TypeExecReady      = "exec_ready"
	TypeExecInput      = "exec_input"
	TypeExecOutput     = "exec_output"
	TypeExecResize     = "exec_resize"
	TypeExecEnd        = "exec_end"
)

// Drydock-specific message types.
const (
	TypeDDContainerSync           = "dd:container_sync"
	TypeDDContainerAdded          = "dd:container_added"
	TypeDDContainerUpdated        = "dd:container_updated"
	TypeDDContainerRemoved        = "dd:container_removed"
	TypeDDContainerEvent          = "dd:container_event"
	TypeDDComponentSync           = "dd:component_sync"
	TypeDDWatchRequest            = "dd:watch_request"
	TypeDDWatchResponse           = "dd:watch_response"
	TypeDDWatchContainerRequest   = "dd:watch_container_request"
	TypeDDWatchContainerResponse  = "dd:watch_container_response"
	TypeDDTriggerRequest          = "dd:trigger_request"
	TypeDDTriggerResponse         = "dd:trigger_response"
	TypeDDContainerLogRequest     = "dd:container_log_request"
	TypeDDContainerLogResponse    = "dd:container_log_response"
	TypeDDContainerLogChunk       = "dd:container_log_chunk"
	TypeDDContainerLogEnd         = "dd:container_log_end"
	TypeDDContainerLogError       = "dd:container_log_error"
	TypeDDContainerLogCancel      = "dd:container_log_cancel"
	TypeDDContainerDeleteRequest  = "dd:container_delete_request"
	TypeDDContainerDeleteResponse = "dd:container_delete_response"
	TypeDDCancel                  = "dd:cancel"
)

type Envelope struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data,omitempty"`
}

type HelloMessage struct {
	Version       string   `json:"version"`
	Protocol      string   `json:"protocol"`
	AgentID       string   `json:"agentId"`
	AgentName     string   `json:"agentName"`
	TokenHash     string   `json:"tokenHash,omitempty"`
	DockerVersion string   `json:"dockerVersion"`
	Hostname      string   `json:"hostname"`
	Capabilities  []string `json:"capabilities"`
	DrydockCompat string   `json:"drydockCompat,omitempty"`
	WatcherTypes  []string `json:"watcherTypes,omitempty"`
	TriggerTypes  []string `json:"triggerTypes,omitempty"`

	// Ed25519 signed-hello fields (omitempty — absent when token auth is used).
	PubKeyID  string `json:"pubKeyId,omitempty"`
	Timestamp int64  `json:"timestamp,omitempty"`
	Nonce     string `json:"nonce,omitempty"`
	Signature string `json:"signature,omitempty"`

	// Enroll is present only on a first-start enrollment hello (CapEnroll).
	Enroll *EnrollBlock `json:"enroll,omitempty"`
}

// EnrollBlock carries the single-use enrollment code and the public key the
// controller should register. The hello signature, made with the matching
// private key, is the proof of possession. Code is a credential and must never
// be logged or audited.
type EnrollBlock struct {
	Code      string `json:"code"`
	PublicKey string `json:"publicKey"`
}

// String and GoString keep the code out of accidental %v and %#v output.
func (e EnrollBlock) String() string   { return "enroll{redacted}" }
func (e EnrollBlock) GoString() string { return "enroll{redacted}" }

type WelcomeMessage struct {
	PollInterval int               `json:"pollInterval"`
	Config       map[string]string `json:"config,omitempty"`

	// Capabilities lists optional wire-protocol extensions the controller
	// supports, gating features that must not fire against an older
	// controller that doesn't understand them (e.g. CapResponseBodyBase64).
	// Additive and omitted by older controllers, so an absent field parses
	// as a nil/empty slice rather than an error — see version.go.
	Capabilities []string `json:"capabilities,omitempty"`
}

// UnmarshalJSON tolerates pollInterval arriving as either a JSON number (the
// shape Drydock's Edge Mode welcome frame actually sends) or a numeric
// string (a shape seen elsewhere in the ecosystem, e.g. Drydock's REST
// AgentInfo surface). Without this, a numeric-string welcome frame would
// fail to unmarshal entirely, silently dropping the serverCompatLevel
// mismatch warning along with the poll interval.
func (w *WelcomeMessage) UnmarshalJSON(data []byte) error {
	type alias WelcomeMessage
	aux := struct {
		PollInterval json.RawMessage `json:"pollInterval"`
		*alias
	}{
		alias: (*alias)(w),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if len(aux.PollInterval) == 0 {
		return nil
	}

	var n int
	if err := json.Unmarshal(aux.PollInterval, &n); err == nil {
		w.PollInterval = n
		return nil
	}

	var s string
	if err := json.Unmarshal(aux.PollInterval, &s); err != nil {
		return fmt.Errorf("pollInterval: neither a number nor a string: %w", err)
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return fmt.Errorf("pollInterval: %q is not a valid integer: %w", s, err)
	}
	w.PollInterval = n
	return nil
}

type RequestMessage struct {
	RequestID string            `json:"requestId"`
	Method    string            `json:"method"`
	Path      string            `json:"path"`
	Headers   map[string]string `json:"headers,omitempty"`
	Body      json.RawMessage   `json:"body,omitempty"`
	// BodyStream, when true, means the request body is not carried inline in
	// Body but instead follows as one or more StreamMessage frames and a
	// terminal StreamEndMessage, all keyed by this message's RequestID. It
	// is set only on a connection that negotiated CapRequestBodyStream (see
	// version.go) and exists because Body is a json.RawMessage: it must be
	// valid JSON to marshal, which a binary or non-JSON request body (e.g. a
	// tar build context, or any payload too large for a single 16 MB
	// WebSocket frame) is not. When true, Body is left empty.
	BodyStream bool `json:"bodyStream,omitempty"`
	// TimeoutMs is the controller's advisory deadline hint for a non-stream
	// Docker round trip, honored only when the agent advertised
	// CapRequestTimeout. It decodes leniently: a malformed value is "no hint",
	// never a rejected request.
	TimeoutMs *TimeoutHint `json:"timeoutMs,omitempty"`
}

// TimeoutHint is an advisory millisecond count. UnmarshalJSON never fails, so
// a string, float, null-ish or out-of-range value leaves Valid false instead of
// making the whole request undecodable.
type TimeoutHint struct {
	Ms    int64
	Valid bool
}

func (h *TimeoutHint) UnmarshalJSON(b []byte) error {
	*h = TimeoutHint{}
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil
	}
	h.Ms, h.Valid = n, true
	return nil
}

func (h TimeoutHint) MarshalJSON() ([]byte, error) {
	return []byte(strconv.FormatInt(h.Ms, 10)), nil
}

type ResponseMessage struct {
	RequestID  string            `json:"requestId"`
	StatusCode int               `json:"statusCode"`
	Headers    map[string]string `json:"headers,omitempty"`
	Body       json.RawMessage   `json:"body,omitempty"`
	// BodyBase64 carries the raw response body, standard-base64-encoded, when
	// the connection negotiated CapResponseBodyBase64 (see version.go). It
	// lets a non-JSON body (e.g. the literal "OK" from GET /_ping) cross the
	// wire without requiring it to also be valid JSON, which Body as a
	// json.RawMessage cannot represent. Set XOR Body, never both: a
	// negotiated connection sends BodyBase64 and leaves Body nil; an
	// unnegotiated one sends legacy Body and leaves this empty.
	BodyBase64  string `json:"bodyBase64,omitempty"`
	IsStream    bool   `json:"isStream,omitempty"`
	ContentType string `json:"contentType,omitempty"`
}

type StreamMessage struct {
	RequestID string `json:"requestId,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
	Data      string `json:"data"` // base64
}

type StreamEndMessage struct {
	RequestID string `json:"requestId,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type ExecStartMessage struct {
	ExecID      string   `json:"execId"`
	ContainerID string   `json:"containerId"`
	Cmd         []string `json:"cmd"`
	User        string   `json:"user,omitempty"`
	Cols        int      `json:"cols"`
	Rows        int      `json:"rows"`
	Tty         *bool    `json:"tty,omitempty"`
}

type ExecReadyMessage struct {
	ExecID string `json:"execId"`
}

type ExecInputMessage struct {
	ExecID string `json:"execId"`
	Data   string `json:"data"` // base64
}

type ExecOutputMessage struct {
	ExecID string `json:"execId"`
	Data   string `json:"data"` // base64
}

type ExecResizeMessage struct {
	ExecID string `json:"execId"`
	Cols   int    `json:"cols"`
	Rows   int    `json:"rows"`
}

type ExecEndMessage struct {
	ExecID string `json:"execId"`
	Reason string `json:"reason,omitempty"`
}

type MetricsMessage struct {
	CPUUsage             float64 `json:"cpuUsage"`
	CPUCores             int     `json:"cpuCores"`
	MemoryTotal          uint64  `json:"memoryTotal"`
	MemoryUsed           uint64  `json:"memoryUsed"`
	MemoryFree           uint64  `json:"memoryFree"`
	DiskTotal            uint64  `json:"diskTotal"`
	DiskUsed             uint64  `json:"diskUsed"`
	DiskFree             uint64  `json:"diskFree"`
	DiskMetricsAvailable bool    `json:"diskMetricsAvailable"`
	DiskError            string  `json:"diskError,omitempty"`
	NetworkRxBytes       uint64  `json:"networkRxBytes"`
	NetworkTxBytes       uint64  `json:"networkTxBytes"`
	Uptime               uint64  `json:"uptime"`
}

type ContainerEventMessage struct {
	ContainerID     string            `json:"containerId"`
	ContainerName   string            `json:"containerName"`
	Image           string            `json:"image"`
	Action          string            `json:"action"`
	ActorAttributes map[string]string `json:"actorAttributes,omitempty"`
	Timestamp       string            `json:"timestamp"`
}

type ErrorMessage struct {
	Message   string `json:"message"`
	Code      string `json:"code,omitempty"`
	RequestID string `json:"requestId,omitempty"`
}

type PingMessage struct {
	Timestamp int64 `json:"timestamp"`
}

type PongMessage struct {
	Timestamp int64 `json:"timestamp"`
}

// Drydock-specific messages.
// Container and ContainerResult types are defined in internal/adapter/model.go.
// We use json.RawMessage here to avoid circular dependencies.

type DDContainerSyncMessage struct {
	Containers []json.RawMessage `json:"containers"`
}

type DDContainerAddedMessage struct {
	Container json.RawMessage `json:"container"`
}

type DDContainerUpdatedMessage struct {
	Container json.RawMessage `json:"container"`
}

type DDContainerRemovedMessage struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// DDContainerEventMessage is a raw Docker container lifecycle event (die, oom,
// stop, start, restart) forwarded one-to-one for controller-side state alerts.
// ExitCode is set only on die and OOMKilled only on oom. ActorAttributes
// carries the daemon's restarting attribute (Docker API 1.57+) unchanged on
// die, and is omitted when the daemon doesn't send it. Time is Unix
// milliseconds.
//
// TimeNano is Docker's timeNano as a decimal string (a JSON number would lose
// precision past 2^53) and DedupeKey is "<containerId>:<timeNano>:<action>",
// the key a controller uses to drop an event it already has. Replayed is true
// only on a catch-up event: one re-sent after a controller or Docker socket
// gap. It is omitted on a live event.
type DDContainerEventMessage struct {
	ContainerID     string            `json:"containerId"`
	Name            string            `json:"name"`
	Action          string            `json:"action"`
	ExitCode        *int              `json:"exitCode,omitempty"`
	OOMKilled       *bool             `json:"oomKilled,omitempty"`
	ActorAttributes map[string]string `json:"actorAttributes,omitempty"`
	Time            int64             `json:"time"`
	TimeNano        string            `json:"timeNano,omitempty"`
	DedupeKey       string            `json:"dedupeKey,omitempty"`
	Replayed        bool              `json:"replayed,omitempty"`
}

type DDComponentSyncMessage struct {
	Watchers []ComponentDescriptor `json:"watchers"`
	Triggers []ComponentDescriptor `json:"triggers"`
}

type ComponentDescriptor struct {
	Type          string         `json:"type"`
	Name          string         `json:"name"`
	Configuration map[string]any `json:"configuration,omitempty"`
}

type DDWatchRequestMessage struct {
	WatcherType string `json:"watcherType"`
	WatcherName string `json:"watcherName"`
}

type DDWatchResponseMessage struct {
	WatcherType string            `json:"watcherType"`
	WatcherName string            `json:"watcherName"`
	Results     []json.RawMessage `json:"results"` // ContainerResult; see internal/adapter/model.go
}

type DDWatchContainerRequestMessage struct {
	WatcherType string `json:"watcherType"`
	WatcherName string `json:"watcherName"`
	ContainerID string `json:"containerId"`
}

type DDWatchContainerResponseMessage struct {
	WatcherType string           `json:"watcherType"`
	WatcherName string           `json:"watcherName"`
	ContainerID string           `json:"containerId"`
	Result      *json.RawMessage `json:"result,omitempty"` // ContainerResult; see internal/adapter/model.go
}

type DDTriggerRequestMessage struct {
	TriggerType string   `json:"triggerType"`
	TriggerName string   `json:"triggerName"`
	ContainerID string   `json:"containerId,omitempty"`
	Containers  []string `json:"containers,omitempty"`
	Batch       bool     `json:"batch,omitempty"`
}

type DDTriggerResponseMessage struct {
	TriggerType string `json:"triggerType"`
	TriggerName string `json:"triggerName"`
	Success     bool   `json:"success"`
	Message     string `json:"message,omitempty"`
}

type DDContainerLogRequestMessage struct {
	RequestID   string `json:"requestId,omitempty"`
	ContainerID string `json:"containerId"`
	Tail        int    `json:"tail,omitempty"`
	Since       string `json:"since,omitempty"`
	Until       string `json:"until,omitempty"`
	Follow      bool   `json:"follow,omitempty"`
	Timestamps  bool   `json:"timestamps,omitempty"`
	Stream      bool   `json:"stream,omitempty"`
	// Stdout and Stderr select the container's output streams. Nil keeps the
	// stream, so a controller that sends neither gets both.
	Stdout *bool `json:"stdout,omitempty"`
	Stderr *bool `json:"stderr,omitempty"`
}

type DDContainerLogResponseMessage struct {
	RequestID   string `json:"requestId,omitempty"`
	ContainerID string `json:"containerId"`
	Logs        string `json:"logs"`
	// Code is set only on an error response (currently
	// protocol.ErrorCodeResponseTooLarge); absent on success.
	Code string `json:"code,omitempty"`
}

type DDContainerLogChunkMessage struct {
	RequestID   string `json:"requestId"`
	ContainerID string `json:"containerId"`
	Stream      string `json:"stream"`
	Logs        string `json:"logs"`
}

type DDContainerLogEndMessage struct {
	RequestID   string `json:"requestId"`
	ContainerID string `json:"containerId"`
	Reason      string `json:"reason,omitempty"`
}

type DDContainerLogErrorMessage struct {
	RequestID   string `json:"requestId"`
	ContainerID string `json:"containerId"`
	Error       string `json:"error"`
}

// DDCancelMessage is the controller's request to abandon one in-flight
// request on this connection (CapCancel). Reason is advisory, at most 32
// bytes, and is only logged and audited, never branched on.
type DDCancelMessage struct {
	RequestID string `json:"requestId"`
	Reason    string `json:"reason,omitempty"`
}

// MaxCancelRequestIDLen and MaxCancelReasonLen bound the dd:cancel fields.
const (
	MaxCancelRequestIDLen = 128
	MaxCancelReasonLen    = 32
)

type DDContainerLogCancelMessage struct {
	RequestID   string `json:"requestId"`
	ContainerID string `json:"containerId"`
}

// DDContainerDeleteRequestMessage is Drydock's Delete. The agent checks the ID
// and answers; it doesn't remove the container.
type DDContainerDeleteRequestMessage struct {
	RequestID   string `json:"requestId,omitempty"`
	ContainerID string `json:"containerId"`
}

type DDContainerDeleteResponseMessage struct {
	RequestID   string `json:"requestId,omitempty"`
	ContainerID string `json:"containerId"`
	Success     bool   `json:"success"`
	Error       string `json:"error,omitempty"`
}
