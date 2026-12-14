// SPDX-License-Identifier: MIT

package edge

import (
	"bytes"
	"context"
	"crypto/ed25519"
	crand "crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/auth"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
	applog "github.com/codeswhat/portwing/internal/log"
	"github.com/codeswhat/portwing/internal/metrics"
	"github.com/codeswhat/portwing/internal/pool"
	"github.com/codeswhat/portwing/internal/protocol"
)

// errFatal is returned by connect when the connection fails in a way that
// cannot be recovered by retrying (e.g. a 404 on the WebSocket upgrade, or an
// Ed25519 hello-signing failure). Run propagates it as a fatal error instead of
// entering the reconnect loop.
var errFatal = errors.New("fatal connection error")

const (
	maxReadSize = 16 * 1024 * 1024 // 16 MB — WebSocket read limit
	// maxResponseBody caps a buffered (non-stream) proxied response. It is
	// base64'd into one envelope that has to fit the outbound byte budget and
	// finish writing within writeWait: 16 MiB becomes ~21.4 MiB on the wire,
	// which a 20 Mbps uplink clears in under 10 s and which leaves the budget
	// room for concurrent control frames. Larger bodies are not truncated; the
	// request fails with a TypeError telling the controller to stream instead.
	maxResponseBody        = 16 * 1024 * 1024
	maxExecSessions        = 100       // concurrent exec sessions
	maxStreams             = 100       // concurrent in-flight tunneled requests
	maxOutboundQueuedBytes = 128 << 20 // aggregate queued and in-flight WebSocket bytes

	// sendQueueSize bounds outbound frames buffered for the sendPump. A full
	// queue means the controller can't keep up, so the connection is evicted
	// (slow-consumer backpressure) rather than letting the backlog grow.
	sendQueueSize = 256
	// writeWait bounds a single WebSocket write. A controller that can't accept
	// a frame within this window is treated as wedged and the connection is
	// evicted, instead of blocking the writer forever.
	writeWait = 10 * time.Second

	// bulkQueuedBytesLimit is the byte high-water mark for bulk producers
	// (stream data, exec output, log chunks): 75% of maxOutboundQueuedBytes.
	// Bulk producers block above it; control frames may still use the rest up
	// to the hard maxOutboundQueuedBytes limit. The matching frame high-water
	// mark is bulkFrameLimit (75% of the queue capacity, 192 of 256).
	bulkQueuedBytesLimit = 96 << 20
)

// streamStallTimeout is how long a bulk producer waits without the sendPump
// making any progress before the connection is evicted as stalled. Backpressure
// itself never evicts: a slow-but-moving controller just slows the producer. A
// var, not a const, so tests can shrink it instead of waiting 30 s.
var streamStallTimeout = 30 * time.Second

// minStableConnection is how long a connection must stay up after the welcome
// before Run resets the reconnect backoff. Resetting on welcome alone let a
// trigger that reliably killed the tunnel right after the handshake flap about
// once a second. A var so tests can shrink it.
var minStableConnection = 30 * time.Second

// maxRequestBodyStream caps the in-memory reassembly buffer for a
// request.bodyStream=true request (CapRequestBodyStream). This is a simple
// bounded-buffer design, not a true streaming pipe into dockerd: the whole
// point of the capability is to get past a real build context's size and
// non-JSON bytes, and it can only raise the ceiling, not remove it, without
// also risking a stalled dockerd write blocking the single shared readPump
// goroutine (and therefore every other multiplexed message type, exec I/O,
// pings, other requests) on this connection. Larger than maxResponseBody
// because request bodies in this path are dominated by build contexts. A
// var, not a const, so tests can shrink it instead of sending 512 MB of
// filler to exercise the overflow path.
var maxRequestBodyStream int64 = 512 * 1024 * 1024 // 512 MB

// maxPendingRequestBodies caps how many request.bodyStream=true requests may
// be reassembling at once. maxRequestBodyStream bounds one buffer; without
// this the number of buffers is bounded only by how many RequestIDs the
// controller opens, because registration deliberately defers the streamSem
// slot until stream_end. Pinned to maxStreams: every pending body is a
// request that will claim one of those slots the moment its stream_end
// lands, so the two stages stay symmetric. A var, not a const, so tests can
// shrink it.
var maxPendingRequestBodies = maxStreams

// maxStreamedRequestBodyBytes caps the sum of every streamed request body
// the agent is holding in memory, which is what actually bounds agent memory
// on this path — a count cap alone would still permit maxStreams *
// maxRequestBodyStream. It spans both stages: the reassembly buffers still
// filling, and the reassembled bodies already handed to handleRequestTo,
// which keep their bytes for the whole Docker round trip. Charging only the
// first stage would let a controller finish every pending body to zero the
// count and immediately refill it, so the effective ceiling would be
// maxStreams * maxRequestBodyStream again. Twice maxRequestBodyStream, so a
// single largest-allowed body is still reachable and a second one can
// overlap it. A var, not a const, so tests can shrink it.
var maxStreamedRequestBodyBytes int64 = 1024 * 1024 * 1024 // 1 GB

// requestBodyStreamIdleTimeout bounds how long a pending BodyStream
// reassembly waits for the next stream frame (or stream_end) before it is
// abandoned. Reset on every chunk received, so it only fires against a
// controller that stalls mid-upload, not a slow-but-steady one. A var, not a
// const, so tests can shrink it instead of running the idle-timeout path at
// the real 30s.
var requestBodyStreamIdleTimeout = 30 * time.Second

// reconnectWait is the timer the reconnect-retry loop waits on between
// attempts. A var, not a direct time.After call, so tests can observe the
// exact backoff delay sequence deterministically instead of inferring it
// from how many reconnects fit in a wall-clock window.
var reconnectWait = time.After

type outboundQueueState struct {
	mu     sync.Mutex
	bytes  int64
	closed bool
	// wake is closed (and cleared) whenever the sendPump finishes a frame or
	// the queue closes, so blocked bulk producers re-check capacity without
	// polling. Created lazily by the first waiter.
	wake chan struct{}
	// progress counts pump releases and closes. enqueueWait compares it on a
	// timer expiry so progress made while the producer goroutine was descheduled
	// still counts, instead of racing the wake channel against the timer.
	progress uint64
}

// composeExecutor runs compose requests; *docker.ComposeManager in production.
type composeExecutor interface {
	Execute(ctx context.Context, req docker.ComposeRequest) (*docker.ComposeResponse, error)
}

type outboundTarget struct {
	conn  *websocket.Conn
	ch    chan protocol.Envelope
	state *outboundQueueState
	// keyID is the signing key id of the session that owns this target,
	// captured with it so audit records for a request that outlives a
	// reconnect keep the dispatching session's key.
	keyID string
}

func (t outboundTarget) auditKeyID() audit.Option {
	return audit.WithKeyID(t.keyID)
}

type outboundEnqueueResult uint8

const (
	outboundEnqueued outboundEnqueueResult = iota
	outboundQueueClosed
	outboundByteLimitExceeded
	outboundFrameLimitExceeded
	outboundStalled
	outboundCanceled
)

// dockerAPI is the subset of *docker.Client the edge Client depends on. It is
// defined on the consumer side so the tunnel's exec sessions and the request
// fan-out can be exercised against a fake Docker daemon without a live socket.
// *docker.Client satisfies it structurally.
type dockerAPI interface {
	GetVersion(ctx context.Context) (string, error)
	Ping(ctx context.Context) error
	Do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error)
	DoWithHeaders(ctx context.Context, method, path string, headers http.Header, body io.Reader) (*http.Response, error)
	DoWithDeadline(ctx context.Context, method, path string, headers http.Header, body io.Reader, d time.Duration) (*http.Response, error)
	DefaultTimeout() time.Duration
	DoStream(ctx context.Context, method, path string, body io.Reader) (*http.Response, error)
	DoStreamWithHeaders(ctx context.Context, method, path string, headers http.Header, body io.Reader) (*http.Response, error)
	CreateExec(ctx context.Context, containerID string, cmd []string, user string, tty bool) (string, error)
	StartExec(ctx context.Context, execID string, tty bool) (net.Conn, error)
	ResizeExec(ctx context.Context, execID string, cols, rows int) error
}

// hostCollector is the *metrics.Collector subset sendMetrics depends on,
// defined on the consumer side like dockerAPI above. *metrics.Collector
// satisfies it structurally.
//
// The seam is what makes the failed-collection branch testable at all:
// Collect's only error is a missing /proc, which cannot be arranged on the
// Linux hosts that run CI, and the field's concrete type meant the branch had
// no unit coverage anywhere.
type hostCollector interface {
	Collect() (*metrics.HostMetrics, error)
}

// edgeMessageSender wraps the edge Client to implement adapter.MessageSender.
type edgeMessageSender struct {
	client *Client
	target *outboundTarget
	// lossy drops the message when the target queue is full or closed instead
	// of evicting the connection. Only best-effort lifecycle events set it.
	lossy bool
}

func (s *edgeMessageSender) SendTypedMessage(msgType string, data any) error {
	if s.lossy && s.target != nil {
		return s.client.sendLossyTypedMessageTo(*s.target, msgType, data)
	}
	if s.target != nil {
		return s.client.sendTypedMessageTo(*s.target, msgType, data)
	}
	return s.client.sendTypedMessage(msgType, data)
}

// SendBulkTypedMessage is the blocking, backpressured send for bulk frames
// (adapter.BulkMessageSender). It waits for queue capacity instead of evicting
// the connection, and returns an error once ctx ends or the queue stalls.
func (s *edgeMessageSender) SendBulkTypedMessage(ctx context.Context, msgType string, data any) error {
	target := s.client.currentOutboundTarget()
	if s.target != nil {
		target = *s.target
	}
	return s.client.sendBulkTypedMessageTo(ctx, target, msgType, data)
}

func (c *Client) currentMessageSender() *edgeMessageSender {
	target := c.currentOutboundTarget()
	return &edgeMessageSender{client: c, target: &target}
}

// Client is the edge-mode WebSocket client that connects to a controller
// and tunnels Docker API requests over the WebSocket.
type Client struct {
	// now is the clock for the stable-connection window; nil means time.Now.
	now func() time.Time
	// welcomedAt is when the current connection's welcome was accepted. It is
	// written by connect and read by Run on the same goroutine.
	welcomedAt       time.Time
	keyRotationOnce  sync.Once
	keyRotation      *auth.EdgeKeyRotation
	keyRotationErr   error
	signedHelloKeyID string
	keyIDMu          sync.RWMutex // guards signedHelloKeyID for audit reads that must not take connMu
	cfg              *config.Config
	dockerClient     dockerAPI
	// eventSubscribe opens the Docker event subscription for dd:container_event
	// forwarding; tests replace it. Nil falls back to the real event stream.
	eventSubscribe adapter.EventSubscribe
	// rawDockerClient is the concrete client behind dockerClient, kept for the
	// event stream, which dockerAPI does not cover.
	rawDockerClient *docker.Client
	readiness       docker.HealthProbe
	adapter         adapter.EdgeAdapter
	compose         composeExecutor
	collector       hostCollector
	metrics         *metrics.Registry
	auditor         *audit.Logger
	startTime       time.Time

	conn   *websocket.Conn
	connMu sync.Mutex

	// proxy picks the HTTP proxy for the controller dial. Nil means
	// http.ProxyFromEnvironment (HTTPS_PROXY, HTTP_PROXY, NO_PROXY); tests
	// inject their own because the environment lookup is cached per process.
	proxy func(*http.Request) (*url.URL, error)

	// proxyRootCAs is the trust pool for an https:// proxy's certificate. Nil
	// means the system roots; tests inject a pool for their throwaway CA.
	proxyRootCAs *x509.CertPool

	// sendCh fronts all post-handshake writes with a single sendPump goroutine,
	// so a slow controller backs up here instead of head-of-line-blocking every
	// sender or stalling the read pump. It is nil outside an active connection;
	// the hello/welcome handshake writes the conn directly (no concurrent
	// writer exists yet). Guarded by connMu alongside conn.
	sendCh    chan protocol.Envelope
	sendState *outboundQueueState

	execSessions    sync.Map
	execAdmissionMu sync.Mutex
	// rawExecStarts counts raw HTTP-style exec starts (POST /exec/{id}/start
	// sent as a request message) in flight. They share maxExecSessions with
	// execSessions. Guarded by execAdmissionMu.
	rawExecStarts int

	// streamSem bounds concurrent in-flight request handlers (maxStreams).
	streamSem chan struct{}

	// inflight maps RequestID to the tracked request goroutine, so a dd:cancel
	// frame (CapCancel) can cancel it. Filled by serveRegistered inside an
	// admitted streamSem slot, so it never exceeds maxStreams. Guarded by
	// inflightMu.
	inflightMu sync.Mutex
	inflight   map[string]*inflightRequest

	// containerMetricsOnce guards containerCollector, the one collector every
	// scrape of the health server's /metrics shares so overlapping scrapes
	// cost Docker a single stats pool.
	containerMetricsOnce sync.Once
	containerCollector   *metrics.ContainerCollector

	// welcomePollInterval is the poll interval (seconds) received from the
	// controller's welcome frame. Zero means the controller did not supply one,
	// so writePump falls back to DDPollInterval from config. Set once per
	// connection before writePump starts; writePump reads it without a lock.
	welcomePollInterval int

	// controllerCaps holds the capability tokens the controller advertised in
	// its welcome frame (nil/empty for a controller that predates
	// capabilities, or one with none to advertise). Set once per connection
	// in connect() before the read pump starts dispatching handleRequest
	// goroutines. Guarded by connMu because old-generation request workers
	// may finish while a replacement connection negotiates its capabilities.
	controllerCaps []string

	// pendingBodies tracks in-flight request.bodyStream=true requests
	// (CapRequestBodyStream) awaiting reassembly, keyed by RequestID. An
	// entry is created when such a request arrives in readPump and removed
	// exactly once, by whichever of stream_end, the maxRequestBodyStream
	// or maxStreamedRequestBodyBytes caps, or requestBodyStreamIdleTimeout
	// fires first, so a given RequestID is dispatched or errored exactly
	// once. Entry count is capped by maxPendingRequestBodies. Guarded by
	// pendingBodiesMu; nil until the first BodyStream request arrives.
	pendingBodiesMu sync.Mutex
	pendingBodies   map[string]*pendingRequestBody

	// dispatchingBodies is the second half of the maxStreamedRequestBodyBytes
	// budget: the reassembled size of every streamed body that has left
	// pendingBodies for handleRequestTo but is still held in memory as
	// req.Body until the Docker round trip finishes. Keyed by a monotonic
	// sequence from nextDispatchSeq rather than by RequestID, so a controller
	// that reuses a RequestID while the first dispatch is still running
	// cannot overwrite a live reservation. Guarded by pendingBodiesMu, the
	// same lock as pendingBodies, so finishPendingBody's handoff between the
	// two is atomic and the sum never dips between stages. Nil until the
	// first streamed body is dispatched.
	dispatchingBodies map[uint64]int64
	nextDispatchSeq   uint64

	// metricsCollectFailing records whether the last host-metrics collection
	// failed, so sendMetrics can log the transitions instead of repeating one
	// warning every heartbeat forever on a host that can never report them.
	// It tracks the collection, not the connection, so a reconnect does not
	// re-announce a condition that never changed. Atomic because Swap is what
	// makes the transition log fire exactly once, which holds even if a caller
	// is ever added off the write pump.
	metricsCollectFailing atomic.Bool

	// Health server for Docker HEALTHCHECK.
	healthServer *http.Server
	// healthServerDone is closed by the ListenAndServe goroutine started in
	// startHealthServer once it has returned and performed its post-Shutdown
	// error check (and logged, if warranted). It gives callers — chiefly
	// tests asserting on that log — a happens-before point instead of
	// racing the goroutine with a poll loop. Each startHealthServer call
	// creates its own channel and hands it to its own goroutine, so a
	// second start cannot double-close or leave an earlier channel
	// unclosed.
	healthServerDone chan struct{}
	// healthListenAddr holds the net.Addr the health server's BaseContext
	// hook captured once its listener bound. It lets callers — chiefly
	// tests using an OS-assigned port ("0") — discover the real bound
	// address instead of racing a separate allocate/close/rebind, the same
	// pattern internal/server.Server.Addr uses for the main HTTP server.
	//
	// A pointer, not an atomic.Value, because startHealthServer has to be
	// able to reset it: BaseContext only runs on a successful listen, so a
	// restart that fails to bind would otherwise leave the previous server's
	// address readable and break HealthAddr's nil-until-bound contract.
	// atomic.Value cannot store a nil interface, which is what that reset
	// needs to write.
	healthListenAddr atomic.Pointer[net.Addr]
}

// pendingRequestBody accumulates the stream/stream_end frames that follow a
// request.bodyStream=true request until it can be dispatched to
// handleRequestTo with a fully reassembled Body.
type pendingRequestBody struct {
	req    protocol.RequestMessage
	target outboundTarget
	// buf is the reassembly buffer. Its len is the bytes received and its cap
	// is what the aggregate budget charges, because cap is the memory actually
	// held. It is grown only by growPendingBodyLocked, which prices the growth
	// against the budget before it allocates.
	buf []byte
	// declared is the Content-Length the request announced, or 0 when it gave
	// none. It sizes the first allocation so a declared upload is assembled in
	// one backing array instead of being doubled up to size.
	declared int64
	timer    *time.Timer
	// gen counts how many times the idle timer has been armed for this
	// entry. time.Timer.Reset does not cancel an AfterFunc whose deadline
	// already elapsed, so a timeout callback can still be in flight when a
	// chunk re-arms the timer; each callback carries the gen it was armed
	// with and no-ops when it no longer matches. Guarded by pendingBodiesMu.
	//
	// It separates armings of this entry and nothing more. Every entry
	// starts at 0, so it cannot separate this entry from a later one
	// registered under the same RequestID; that is the entry-pointer half of
	// failPendingBody's match.
	gen uint64
}

// NewClient creates a new edge-mode Client.
func NewClient(cfg *config.Config, dockerClient *docker.Client, a adapter.EdgeAdapter, auditor *audit.Logger) *Client {
	if cfg.TLSSkipVerify {
		slog.Warn("TLS certificate verification disabled (TLS_SKIP_VERIFY=true): the outbound controller connection is vulnerable to man-in-the-middle interception; use only for testing")
	}
	registry := metrics.NewRegistry()
	registry.SetEdgeMode(true)
	c := &Client{
		cfg:             cfg,
		dockerClient:    dockerClient,
		rawDockerClient: dockerClient,
		adapter:         a,
		compose:         docker.NewComposeManagerWithLister(cfg.StacksDir, dockerClient.GetAPIVersion(), cfg.DockerSocket, dockerClient),
		collector:       metrics.NewDaemonCollector(dockerClient, cfg.SkipDFCollection),
		metrics:         registry,
		auditor:         auditor,
		startTime:       time.Now(),
		streamSem:       make(chan struct{}, maxStreams),
	}
	// Typed adapter frames (container delete and log requests) bypass the
	// tunneled request path, so the adapter reports them for audit here.
	if h, ok := a.(interface {
		SetAuditHook(func(msgType, containerID, outcome, keyID string, durationMs float64))
	}); ok && auditor != nil {
		h.SetAuditHook(func(msgType, containerID, outcome, keyID string, durationMs float64) {
			// keyID was captured when the frame arrived. Reading the
			// current key here would misattribute a handler that finishes
			// after a key-rotation reconnect.
			c.auditor.APIRequest(c.redactedControllerURL(), msgType, containerID, outcome, 0, durationMs, audit.WithKeyID(keyID))
		})
	}
	return c
}

// newControllerDialer is the WebSocket dialer for the controller connection.
// The 10s handshake bound is what keeps a controller that accepts the TCP
// connection and then never answers from parking the reconnect loop.
func newControllerDialer(tlsConfig *tls.Config) websocket.Dialer {
	return websocket.Dialer{
		TLSClientConfig:  tlsConfig,
		HandshakeTimeout: 10 * time.Second,
	}
}

// applyControllerProxy points dialer at proxyURL. An http or https proxy is
// reached through our own CONNECT exchange, so a refusal is a retryable dial
// error and its reply is size-bounded; any other scheme (socks5) is left to
// gorilla's proxy support. A nil proxyURL dials direct.
func (c *Client) applyControllerProxy(dialer *websocket.Dialer, proxyURL *url.URL) {
	if proxyURL == nil {
		return
	}
	if proxyURL.Scheme == "http" || proxyURL.Scheme == "https" {
		dialer.NetDialContext = dialHTTPConnect(proxyURL, (&net.Dialer{}).DialContext, c.proxyRootCAs)
		return
	}
	dialer.Proxy = func(*http.Request) (*url.URL, error) { return proxyURL, nil }
}

// shutdownCloseWriteTimeout bounds the close frame written on context cancel.
const shutdownCloseWriteTimeout = time.Second

// Run is the main loop. It starts a minimal health server and then enters a
// connect-retry loop with exponential backoff and jitter.
func (c *Client) Run(ctx context.Context) error {
	c.ensureOperationalState()
	if err := c.initKeyRotation(); err != nil {
		return fmt.Errorf("configuring key rotation: %w", err)
	}
	// Start minimal health HTTP server for Docker HEALTHCHECK.
	c.startHealthServer()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.healthServer.Shutdown(shutdownCtx); err != nil {
			slog.Warn("health server shutdown error", "error", err)
		}
	}()

	// One Docker event subscription per Run, outside the reconnect loop. It
	// outlives controller reconnects. Events that fire while the tunnel is down
	// are held by the adapter and replayed on the next session, and the stream
	// itself backfills across a Docker socket gap.
	go c.forwardContainerEvents(ctx)

	delay := time.Duration(c.cfg.ReconnectDelay) * time.Second
	maxDelay := time.Duration(c.cfg.MaxReconnectDelay) * time.Second

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		c.welcomedAt = time.Time{}
		established, err := c.connect(ctx)
		if ctx.Err() != nil {
			// Shutting down - send close frame if we still have a connection.
			c.connMu.Lock()
			if c.conn != nil {
				// Best-effort close frame on shutdown; ignore send errors.
				_ = c.conn.WriteMessage(
					websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseNormalClosure, "shutdown"),
				)
				closeWebSocket(c.conn, "shutdown")
				c.conn = nil
			}
			c.connMu.Unlock()
			return ctx.Err()
		}

		if err != nil {
			if errors.Is(err, errFatal) {
				slog.Error("fatal connection error, not retrying", "error", applog.SanitizeURLError(err))
				return err
			}
			slog.Warn("connection lost", "error", applog.SanitizeURLError(err))
		}

		// Reset backoff after a connection that was established and stayed up
		// for minStableConnection after the welcome (a slow handshake doesn't
		// count toward it), so a long-lived session that later drops
		// reconnects from RECONNECT_DELAY instead of inheriting stale backoff
		// from earlier failures (SPEC §13.1). A connection that drops right
		// after the welcome keeps backing off, or a repeating trigger flaps
		// about once a second.
		if established && !c.welcomedAt.IsZero() && c.clock().Sub(c.welcomedAt) >= minStableConnection {
			delay = time.Duration(c.cfg.ReconnectDelay) * time.Second
		}

		waitDuration := jitteredDuration(delay)

		c.metrics.IncReconnect()
		slog.Info("reconnecting", "delay", waitDuration.Round(time.Millisecond))

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-reconnectWait(waitDuration):
		}

		// Exponential backoff.
		delay = min(delay*2, maxDelay)
	}
}

// forwardContainerEvents streams raw Docker container events to the adapter
// while the tunnel is up. An adapter that doesn't forward events still gets a
// counting-only consumer, so portwing_container_events_total moves whether or
// not a controller is connected. RunContainerEvents does the counting, once per
// event, for both kinds of adapter.
func (c *Client) forwardContainerEvents(ctx context.Context) {
	subscribe := c.eventSubscribe
	if subscribe == nil {
		if c.rawDockerClient == nil {
			return
		}
		subscribe = adapter.DockerEventSubscriber(c.rawDockerClient)
	}
	handle := func(docker.DockerEvent) {}
	if fw, ok := c.adapter.(adapter.ContainerEventAdapter); ok {
		handle = func(ev docker.DockerEvent) {
			sender, connected := c.connectedMessageSender()
			if !connected {
				if rec, ok := c.adapter.(adapter.ContainerEventRecorder); ok {
					rec.RecordDockerEvent(ev)
					return
				}
				slog.Debug("controller not connected, dropping container event", "action", ev.Action)
				return
			}
			fw.OnDockerEvent(ctx, sender, ev)
		}
	}
	adapter.RunContainerEvents(ctx, subscribe, handle)
}

// connectedMessageSender returns a lossy sender bound to one captured outbound
// target, only once that target's send pump is up. Capturing the target once
// means an event can't be written directly during a later connection's
// handshake, and a queue that has since closed just drops the event.
func (c *Client) connectedMessageSender() (adapter.MessageSender, bool) {
	target := c.currentOutboundTarget()
	if target.ch == nil {
		return nil, false
	}
	return &edgeMessageSender{client: c, target: &target, lossy: true}, true
}

// proxyFunc returns the proxy selector for the controller dial: the injected
// hook when set, otherwise the standard environment lookup so hosts behind an
// egress proxy can reach the controller.
func (c *Client) proxyFunc() func(*http.Request) (*url.URL, error) {
	selector := c.proxySelector()
	return func(req *http.Request) (*url.URL, error) {
		proxyURL, err := selector(req)
		if err != nil || proxyURL == nil {
			return proxyURL, err
		}
		if err := checkProxyScheme(proxyURL); err != nil {
			return proxyURL, err
		}
		return proxyURL, c.checkProxyAuth(proxyURL)
	}
}

// controllerWebSocketURL builds the controller's WebSocket endpoint from the
// configured base URL. RFC 3986 schemes are case-insensitive, so HTTPS://,
// Wss:// and the like are treated exactly like their lowercase forms: http(s)
// maps to ws(s) and the scheme comes out lowercase. Anything else is left
// as-is for the dialer to reject. Trailing slashes on the base are dropped so
// https://host/ does not dial //api/portwing/ws, which the controller's exact
// path match does not answer.
func controllerWebSocketURL(base string) string {
	wsURL := strings.TrimRight(base, "/") + "/api/portwing/ws"
	i := strings.Index(wsURL, "://")
	if i < 0 {
		return wsURL
	}
	scheme := strings.ToLower(wsURL[:i])
	switch scheme {
	case "https":
		scheme = "wss"
	case "http":
		scheme = "ws"
	case "wss", "ws":
	default:
		return wsURL
	}
	return scheme + wsURL[i:]
}

// controllerProxy resolves the proxy for the controller dial, or nil for a
// direct connection. The selector sees the same request shape gorilla would
// give it, so NO_PROXY and the scheme check behave as they always have.
func (c *Client) controllerProxy(wsURL string) (*url.URL, error) {
	u, err := url.Parse(wsURL)
	if err != nil {
		// Leave the malformed URL for the dialer to report.
		return nil, nil
	}
	switch u.Scheme {
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	}
	return c.proxyFunc()(&http.Request{URL: u})
}

// proxySelector is the injected hook when set, otherwise the standard
// environment lookup.
func (c *Client) proxySelector() func(*http.Request) (*url.URL, error) {
	if c.proxy != nil {
		return c.proxy
	}
	return http.ProxyFromEnvironment
}

// checkProxyScheme rejects proxy URLs the controller dial can't use. It
// tunnels through https:// and http:// proxies with its own CONNECT exchange
// and through socks5:// proxies with gorilla's dialer; anything else would
// otherwise fail every reconnect with "proxy: unknown scheme", which doesn't
// say what to change.
func checkProxyScheme(proxyURL *url.URL) error {
	switch proxyURL.Scheme {
	case "http", "https", "socks5":
		return nil
	}
	return fmt.Errorf("unsupported proxy scheme %q for the controller connection: use an https://, http:// or socks5:// proxy URL in HTTPS_PROXY or HTTP_PROXY", proxyURL.Scheme)
}

// proxyAuthIsPlaintext reports whether dialing proxyURL would send its
// userinfo across the first hop unencrypted. An http:// proxy is sent
// credentials only when the URL carries a password; a socks5:// proxy is sent
// any userinfo. An https:// proxy protects the hop with TLS.
func proxyAuthIsPlaintext(proxyURL *url.URL) bool {
	if proxyURL.User == nil {
		return false
	}
	switch proxyURL.Scheme {
	case "http":
		_, ok := proxyURL.User.Password()
		return ok
	case "socks5":
		return true
	}
	return false
}

// checkProxyAuth refuses to send proxy credentials over a plaintext first hop
// unless ALLOW_INSECURE_PROXY_AUTH is set, because anyone on the agent-to-proxy
// path could recover a reusable credential. Credential-free proxies and https://
// proxies are unaffected.
func (c *Client) checkProxyAuth(proxyURL *url.URL) error {
	if !proxyAuthIsPlaintext(proxyURL) {
		return nil
	}
	if c.cfg != nil && c.cfg.AllowInsecureProxyAuth {
		slog.Warn("sending proxy credentials over a plaintext first hop: they travel in clear between the agent and the proxy, so use ALLOW_INSECURE_PROXY_AUTH=true only when that hop is protected another way", "proxy", applog.RedactURL(proxyURL.String()))
		return nil
	}
	return fmt.Errorf("refusing to send proxy credentials over a plaintext %s:// proxy connection to %s: use an https:// proxy URL, drop the credentials, or set ALLOW_INSECURE_PROXY_AUTH=true if the hop to the proxy is protected another way", proxyURL.Scheme, proxyURL.Host)
}

// connect dials the WebSocket, performs the hello/welcome handshake, syncs
// state, and runs the read and write pumps.
func (c *Client) connect(ctx context.Context) (bool, error) {
	c.ensureOperationalState()
	if err := c.initKeyRotation(); err != nil {
		return false, fmt.Errorf("%w: configuring key rotation: %w", errFatal, err)
	}
	// Build TLS config. Pin a TLS 1.2 floor to match the server's inbound
	// posture; the controller dial relies on Go defaults otherwise.
	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
		// #nosec G402 -- TLS_SKIP_VERIFY is an explicit test-only escape hatch documented as unsafe.
		InsecureSkipVerify: c.cfg.TLSSkipVerify,
	}

	if c.cfg.CACert != "" {
		caCert, err := os.ReadFile(c.cfg.CACert)
		if err != nil {
			return false, fmt.Errorf("reading CA cert: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caCert) {
			return false, fmt.Errorf("failed to parse CA cert")
		}
		tlsConfig.RootCAs = pool
	}

	// Build WebSocket URL.
	wsURL := controllerWebSocketURL(c.cfg.DrydockURL)

	dialer := newControllerDialer(tlsConfig)
	proxyURL, err := c.controllerProxy(wsURL)
	if err != nil {
		return false, fmt.Errorf("websocket dial: %w", err)
	}
	c.applyControllerProxy(&dialer, proxyURL)

	slog.Info("connecting to controller", "url", applog.RedactURL(wsURL))

	conn, resp, err := dialer.DialContext(ctx, wsURL, nil)
	if resp != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		if errors.Is(err, websocket.ErrBadHandshake) && resp != nil && resp.StatusCode == http.StatusNotFound {
			return false, fmt.Errorf("%w: controller returned 404 on WebSocket upgrade — the /api/portwing/ws route is absent or has been disabled", errFatal)
		}
		return false, fmt.Errorf("websocket dial: %w", err)
	}
	conn.SetReadLimit(maxReadSize)

	c.connMu.Lock()
	c.conn = conn
	c.connMu.Unlock()

	// Cancelling ctx has to reach the socket, not only the loops that poll it.
	// readPump checks ctx once per iteration, at the top; once it is inside
	// conn.ReadMessage the cancel is invisible to it until the controller
	// closes the socket or the steady-state read deadline expires — and that
	// deadline floors at 60 seconds (readDeadline), which outlives both
	// Docker's and Kubernetes' default SIGKILL grace. A healthy controller
	// with nothing to say is exactly the case that hits it. Closing the conn
	// is what makes the blocked read fail, so SIGTERM unwinds in milliseconds
	// instead of up to a minute.
	//
	// The read error that close produces is not a reconnect signal: Run tests
	// ctx.Err() before it looks at connect's error, so it returns ctx.Err()
	// without reaching IncReconnect.
	//
	// The closure captures this conn, not c.conn, so even a callback that ran
	// late could only close the generation it was registered for and never a
	// replacement the reconnect loop has since installed. stopOnCancel is
	// still deferred, because an AfterFunc that is never stopped stays
	// registered on ctx for as long as the agent runs and the reconnect loop
	// would add one per attempt. Nothing is logged here: the close is expected
	// and gorilla's Close only forwards the net.Conn's error, which the
	// teardown path below reports already.
	//
	// The close frame goes out first. Closing the socket alone is a bare TCP
	// drop, which the controller reads as 1006; SPEC and the docs promise
	// close 1000 "shutdown". WriteControl is the one gorilla write that is
	// safe alongside the sendPump writer, and the short deadline keeps a stuck
	// peer from delaying the close that unblocks the read.
	//
	// The pumps can also see the cancel first and return, so teardown below may
	// reach the socket before this callback runs. Both paths share one
	// OnceFunc, so whichever runs first sends the close frame before the drop.
	closeForShutdown := sync.OnceFunc(func() {
		_ = conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, "shutdown"),
			time.Now().Add(shutdownCloseWriteTimeout),
		)
		_ = conn.Close()
	})
	stopOnCancel := context.AfterFunc(ctx, closeForShutdown)
	defer stopOnCancel()

	// Send hello.
	if err := c.sendHello(ctx); err != nil {
		closeWebSocket(conn, "send hello failure")
		return false, fmt.Errorf("sending hello: %w", err)
	}

	// Wait for welcome.
	welcomeTimeout := time.Duration(c.cfg.WelcomeTimeout) * time.Second
	if err := conn.SetReadDeadline(time.Now().Add(welcomeTimeout)); err != nil {
		closeWebSocket(conn, "set welcome deadline failure")
		return false, fmt.Errorf("setting welcome deadline: %w", err)
	}

	_, msg, err := conn.ReadMessage()
	if err != nil {
		closeWebSocket(conn, "read welcome failure")
		return false, c.controllerReadError("reading welcome", err)
	}

	var env protocol.Envelope
	if err := json.Unmarshal(msg, &env); err != nil {
		closeWebSocket(conn, "parse welcome failure")
		return false, fmt.Errorf("parsing welcome envelope: %w", err)
	}
	if env.Type == protocol.TypeError {
		var errMsg protocol.ErrorMessage
		parsed := json.Unmarshal(env.Data, &errMsg) == nil
		closeWebSocket(conn, "controller rejected hello")
		// Controller-supplied text could echo the single-use enrollment code.
		errMsg.Message = c.logControllerText(errMsg.Message)
		// Classification stays on the raw code; only the logged copy is sanitized.
		loggedCode := c.logControllerText(errMsg.Code)
		rejErr := fmt.Errorf("controller rejected hello: %s (%s)", errMsg.Message, loggedCode)
		if parsed && isTerminalHelloRejection(errMsg.Code) && c.keyRotation != nil {
			if rolledBack, err := c.keyRotation.RejectTrial(); err != nil {
				return false, fmt.Errorf("rolling back rejected key trial: %w", err)
			} else if rolledBack {
				return false, rejErr
			}
		}

		switch {
		case !parsed:
			// No reliable code to classify on — treat as retryable.
			slog.Warn("controller rejected hello with an unparseable error payload", "raw", c.logControllerText(string(env.Data)))
		case isTerminalHelloRejection(errMsg.Code):
			// Retrying the same configuration cannot change the outcome, so fail
			// fast (wrap errFatal) instead of reconnecting forever.
			slog.Error("controller rejected hello with a terminal code, not retrying",
				"code", loggedCode, "message", errMsg.Message)
			if hint := c.enrollRejectionHint(errMsg.Code); hint != "" {
				slog.Error(hint)
				rejErr = fmt.Errorf("%w: %s", rejErr, hint)
			}
			return false, fmt.Errorf("%w: %w", errFatal, rejErr)
		case !isKnownHelloRejection(errMsg.Code):
			// Unrecognized code: default to retry (no regression vs. before this
			// classifier), but log distinctly so a permanent-but-unknown code
			// doesn't loop silently.
			slog.Warn("controller rejected hello with an unrecognized code, retrying",
				"code", loggedCode, "message", errMsg.Message)
		default:
			slog.Warn("controller rejected hello, retrying", "code", loggedCode, "message", errMsg.Message)
		}
		return false, rejErr
	}
	if env.Type != protocol.TypeWelcome {
		closeWebSocket(conn, "unexpected welcome type")
		return false, fmt.Errorf("expected welcome, got %q", c.logControllerText(env.Type))
	}

	// Reset per-connection negotiated state so a reconnect to an older
	// controller (or one with a parse failure below) doesn't inherit
	// capabilities advertised by a previous connection.
	c.connMu.Lock()
	c.controllerCaps = nil
	c.connMu.Unlock()
	c.welcomePollInterval = 0

	var welcome protocol.WelcomeMessage
	welcomeParsed := false
	if err := json.Unmarshal(env.Data, &welcome); err != nil {
		slog.Warn("could not parse welcome payload", "error", c.logControllerText(err.Error()))
	} else {
		welcomeParsed = true
		c.connMu.Lock()
		c.controllerCaps = welcome.Capabilities
		c.connMu.Unlock()
		// A zero pollInterval means the controller did not supply one, so the
		// configured default stands. A supplied value still has to be usable:
		// writePump converts it to a time.Duration and hands it to
		// time.NewTicker, which panics on a non-positive interval and on one
		// large enough that the seconds-to-nanoseconds multiply wraps
		// negative — a controller could otherwise crash the agent with a
		// number. Falling back to the configured default matches how the rest
		// of this welcome parse treats an unusable payload: warn and keep the
		// connection. Closing instead would reconnect-loop against a
		// controller the agent can serve perfectly well on its own default.
		if welcome.PollInterval != 0 {
			if err := config.ValidateIntervalSeconds("controller welcome pollInterval", welcome.PollInterval); err != nil {
				slog.Warn("ignoring unusable poll interval from the controller, keeping the configured default",
					"error", err, "configuredPollInterval", c.cfg.DDPollInterval)
			} else {
				c.welcomePollInterval = welcome.PollInterval
			}
		}
		if compat, ok := welcome.Config["serverCompatLevel"]; ok {
			// Compare major version only so patch-level bumps on either side
			// do not trigger spurious warnings. This matches the drydock
			// controller's comparison semantics (major-version-only check).
			// Any major-version mismatch (either direction) is diagnostic-only —
			// the wire connection is still accepted; this warns operators to
			// check the compat matrix.
			serverMajor := strings.SplitN(compat, ".", 2)[0]
			agentMajor := strings.SplitN(protocol.DrydockCompat, ".", 2)[0]
			if serverMajor != agentMajor {
				slog.Warn("controller compat level mismatch",
					"serverCompatLevel", c.logControllerText(compat),
					"agentExpects", protocol.DrydockCompat,
				)
			}
		}
	}

	if welcomeParsed && c.welcomeAcksEnrollment(welcome) {
		c.confirmEnrollment()
	} else if c.cfg.EnrollMarkerPath != "" {
		slog.Warn("welcome did not acknowledge enrollment; keeping the enrollment pending")
	}

	if c.keyRotation != nil {
		if changed, err := c.keyRotation.Confirm(); err != nil {
			slog.Warn("controller accepted replacement but local confirmation is pending", "error", err)
		} else if changed && c.auditor != nil {
			c.auditor.KeyRotation(c.redactedControllerURL(), "confirm", c.keyRotation.Status().CurrentKeyID, audit.OutcomeAllowed)
		}
	}

	// Switch from the one-shot welcome deadline to the steady-state read
	// deadline (SPEC §13.2). readPump re-arms it after every message; if the
	// controller stops answering pings the read times out and we reconnect.
	if err := conn.SetReadDeadline(time.Now().Add(readDeadline(c.cfg.HeartbeatInterval))); err != nil {
		closeWebSocket(conn, "set read deadline failure")
		return false, fmt.Errorf("setting read deadline: %w", err)
	}

	slog.Info("connected to controller")
	c.welcomedAt = c.clock()
	c.metrics.SetControllerConnected(true)
	defer c.metrics.SetControllerConnected(false)

	pumpCtx, pumpCancel := context.WithCancel(ctx)
	defer pumpCancel()

	var wg sync.WaitGroup

	// Bring the outbound send path up before any post-handshake send, so the
	// adapter sync, metrics, and every pump funnel through the single sendPump
	// (the only writer) instead of writing the conn concurrently.
	sendCh := make(chan protocol.Envelope, sendQueueSize)
	sendState := &outboundQueueState{}
	c.connMu.Lock()
	c.sendCh = sendCh
	c.sendState = sendState
	c.connMu.Unlock()

	wg.Add(1)
	go func() {
		defer wg.Done()
		c.sendPump(pumpCtx, ctx, conn, sendCh)
	}()

	// Let the adapter run its initial sync (container sync, component sync,
	// etc.) as a task owned by this connection. The full container inspect
	// behind it can take a long while on a large host, and running it inline
	// kept the read pump from answering pings and requests until it finished.
	// The sender is bound to this connection's outbound target, so a task that
	// outlives the connection can only write to a queue that is already closed,
	// never to the next connection's. The task runs on pumpCtx and is joined
	// after the pumps stop, so teardown cancels it and waits for it.
	sender := c.currentMessageSender()
	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		if err := c.adapter.OnConnect(pumpCtx, sender); err != nil {
			slog.Warn("adapter OnConnect failed", "error", err)
		}
	}()

	// Send initial metrics.
	c.sendMetrics()

	// Run pumps.
	wg.Add(2)

	var readErr error
	go func() {
		defer wg.Done()
		readErr = c.readPump(pumpCtx)
		pumpCancel()
	}()

	go func() {
		defer wg.Done()
		c.writePump(pumpCtx)
	}()

	wg.Wait()

	// Cancel and join the initial sync. wg.Wait returning means every pump has
	// stopped, but a sync still blocked on Docker would otherwise run on into
	// the next connection's lifetime.
	pumpCancel()
	<-syncDone

	// Tear down any exec sessions that outlived this connection so they (and
	// their Docker exec conns) don't leak across reconnects; the next
	// connection starts with a clean exec table.
	c.closeAllExecSessions()
	// Same for the streamed request bodies still reassembling: their
	// stream_end died with the connection, so the next one starts with a
	// clean pending table instead of rejecting the controller's retries.
	c.failAllPendingBodies()
	// And the in-flight registry: a handler still draining its shutdown grace
	// must not hold its id against the controller's retry on the next
	// connection.
	c.clearInflight()

	// Close connection.
	c.connMu.Lock()
	if c.conn != nil {
		if ctx.Err() != nil {
			closeForShutdown()
		} else {
			closeWebSocket(c.conn, "connection loop end")
		}
		c.conn = nil
	}
	c.sendCh = nil
	c.sendState = nil
	c.connMu.Unlock()

	// Reaching here means the welcome handshake succeeded, so the connection
	// counts as established even if the read pump later returned an error.
	return true, readErr
}

// clock returns the current time from the injectable clock.
func (c *Client) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// sendHello sends the hello handshake message. When PRIVATE_KEY_FILE is
// configured, the hello is signed with Ed25519 and the signature fields are
// populated (tokenHash is left empty). Otherwise, tokenHash is set as before.
func (c *Client) sendHello(ctx context.Context) error {
	dockerVersion, err := c.dockerClient.GetVersion(ctx)
	if err != nil {
		dockerVersion = "unknown"
	}

	hostname, _ := os.Hostname()

	capabilities := []string{
		"compose",
		"exec",
		"metrics",
		"events",
		// Symmetric advertisement only — the controller does not gate on
		// anything in hello.capabilities today. The load-bearing negotiation
		// direction is welcome.capabilities -> controllerCaps, checked in
		// handleRequest via hasControllerCap.
		protocol.CapResponseBodyBase64,
		// Load-bearing here, unlike CapResponseBodyBase64 above: this tells
		// the controller the agent can reassemble a request.bodyStream=true
		// request (see readPump's TypeStream/TypeStreamEnd cases and
		// pendingRequestBody), so it is safe to send one. A controller that
		// doesn't recognize this token simply never sends bodyStream=true
		// and nothing changes for it.
		protocol.CapRequestBodyStream,
		// Both Docker proxy paths honor the hint whatever adapter is loaded.
		protocol.CapRequestTimeout,
		// dd:cancel: the controller may abandon one in-flight request by id
		// (see handleCancelFrame). A controller that doesn't know the token
		// never sends the frame.
		protocol.CapCancel,
	}
	capabilities = append(capabilities, c.adapter.Capabilities()...)
	if c.cfg.EnrollCode != "" {
		capabilities = append(capabilities, protocol.CapEnroll)
	}
	if err := c.initKeyRotation(); err != nil {
		return fmt.Errorf("configuring key rotation: %w", err)
	}
	if c.keyRotation != nil {
		capabilities = append(capabilities, protocol.CapKeyRotation)
	}
	capabilities = protocol.MergeCapabilities(capabilities)
	if c.cfg != nil {
		capabilities = protocol.WithoutCapabilities(capabilities, c.cfg.DisabledCapabilities()...)
	}

	hello := protocol.HelloMessage{
		Version:       protocol.AgentVersion,
		Protocol:      protocol.ProtocolString,
		AgentID:       c.cfg.AgentID,
		AgentName:     c.cfg.AgentName,
		DockerVersion: dockerVersion,
		Hostname:      hostname,
		Capabilities:  capabilities,
	}

	// Sign the hello with Ed25519. If signing fails, this is fatal — drydock
	// rejects token-only agents, so falling back to a token hash (or retrying a
	// key the agent can't read/parse) would just loop forever against a
	// controller that always responds with ed25519-required. errFatal stops Run
	// rather than entering the reconnect loop.
	if c.cfg.PrivateKeyFile != "" {
		if err := c.signHello(ctx, &hello); err != nil {
			return fmt.Errorf("%w: ed25519 hello signing failed (check PRIVATE_KEY_FILE path, permissions, and format): %w", errFatal, err)
		}
	} else {
		c.setTokenHash(&hello)
	}

	// Merge adapter-specific hello extension fields.
	if ext := c.adapter.HelloExtension(); ext != nil {
		hello.DrydockCompat = ext.DrydockCompat
		hello.WatcherTypes = ext.WatcherTypes
		hello.TriggerTypes = ext.TriggerTypes
	}

	return c.sendTypedMessage(protocol.TypeHello, hello)
}

// hasControllerCap reports whether the controller advertised the given
// capability token in its welcome frame for the current connection. An older
// controller's welcome omits the capabilities field entirely, which parses
// as a nil slice, so this reports false for it — the correct legacy-path
// answer — rather than erroring.
func (c *Client) hasControllerCap(token string) bool {
	c.connMu.Lock()
	defer c.connMu.Unlock()
	return slices.Contains(c.controllerCaps, token)
}

// setTokenHash sets the TokenHash field from cfg.Token.
func (c *Client) setTokenHash(hello *protocol.HelloMessage) {
	if c.cfg.Token != "" {
		hash := sha256.Sum256([]byte(c.cfg.Token))
		hello.TokenHash = fmt.Sprintf("%x", hash)
	}
}

// signHello signs the hello message with the configured Ed25519 private key.
// The WebSocket upgrade path is used as the "path" in the canonical string,
// with the empty-body hash.
func (c *Client) signHello(_ context.Context, hello *protocol.HelloMessage) error {
	if err := c.initKeyRotation(); err != nil {
		return err
	}
	var priv ed25519.PrivateKey
	if c.keyRotation != nil {
		priv = c.keyRotation.SigningKey()
	} else {
		var err error
		priv, err = auth.LoadPrivateKey(c.cfg.PrivateKeyFile)
		if err != nil {
			return fmt.Errorf("loading private key: %w", err)
		}
	}

	pub := priv.Public().(ed25519.PublicKey)
	c.connMu.Lock()
	c.keyIDMu.Lock()
	c.signedHelloKeyID = auth.KeyIDForPublicKey(pub)
	c.keyIDMu.Unlock()
	c.connMu.Unlock()
	keyID := auth.KeyIDForPublicKey(pub)

	nonce, err := auth.NewNonce()
	if err != nil {
		return fmt.Errorf("generating nonce: %w", err)
	}

	tsUnix := time.Now().Unix()

	// The canonical path is the WebSocket upgrade URL path.
	wsPath := "/api/portwing/ws"
	msg := auth.CanonicalMessage("GET", wsPath, auth.BodyHashHex(nil), tsUnix, nonce)
	sig := ed25519.Sign(priv, msg)

	hello.PubKeyID = keyID
	hello.Timestamp = tsUnix
	hello.Nonce = nonce
	hello.Signature = base64.RawURLEncoding.EncodeToString(sig)
	if c.cfg.EnrollCode != "" {
		hello.Enroll = &protocol.EnrollBlock{
			Code:      c.cfg.EnrollCode,
			PublicKey: base64.StdEncoding.EncodeToString(pub),
		}
	}
	// Do not set TokenHash when using Ed25519 auth.
	hello.TokenHash = ""

	return nil
}

// readPump reads messages from the WebSocket and dispatches them.
func (c *Client) readPump(ctx context.Context) error {
	sender := c.currentMessageSender()

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		_, msg, err := c.conn.ReadMessage()
		if err != nil {
			return c.controllerReadError("read message", err)
		}

		// Re-arm the read deadline on every received message, including pings
		// (SPEC §13.2). A read that blocks past the deadline means the
		// controller has gone silent and the connection is dead.
		if err := c.conn.SetReadDeadline(time.Now().Add(readDeadline(c.cfg.HeartbeatInterval))); err != nil {
			return fmt.Errorf("resetting read deadline: %w", err)
		}

		var env protocol.Envelope
		if err := json.Unmarshal(msg, &env); err != nil {
			slog.Warn("invalid message envelope", "error", err)
			continue
		}

		switch env.Type {
		case protocol.TypeRequest:
			var req protocol.RequestMessage
			if err := json.Unmarshal(env.Data, &req); err != nil {
				slog.Warn("invalid request message", "error", err)
				continue
			}
			// A request for a switched-off capability is refused before it
			// takes a handler slot or registers a streamed body, so a
			// refused upload reserves nothing. Its later stream frames find
			// no pending body and fall through as unhandled.
			if capability := c.disabledCapabilityFor(req.Path); capability != "" {
				c.refuseDisabledRequest(req, c.currentOutboundTarget(), capability)
				continue
			}
			if req.BodyStream {
				// The body isn't inline: it arrives as follow-up
				// TypeStream/TypeStreamEnd frames below, keyed by
				// RequestID. Defer dispatch (and the streamSem slot it
				// would consume) until reassembly completes.
				c.registerPendingBody(req, c.currentOutboundTarget())
				continue
			}
			// Bound concurrent request handlers (maxStreams). Reject rather than
			// block the read loop, which must keep servicing pings and exec I/O.
			select {
			case c.streamSem <- struct{}{}:
				target := c.currentOutboundTarget()
				release := sync.OnceFunc(func() { <-c.streamSem })
				// Register before spawning so a dd:cancel right behind this
				// request on the wire can't beat the goroutine to the registry.
				tr := c.registerRequest(ctx, req.RequestID)
				go func() {
					defer release()
					c.serveRegistered(tr, req, target, release)
				}()
			default:
				slog.Warn("concurrent request limit reached, rejecting", "max", maxStreams, "request_id", c.logControllerText(req.RequestID))
				c.auditRefusedRawExecStart(req.Method, req.Path, c.auditKeyID())
				_ = c.sendTypedMessage(protocol.TypeError, protocol.ErrorMessage{
					Message:   "agent busy: too many concurrent requests",
					RequestID: req.RequestID,
				})
			}

		case protocol.TypeExecStart:
			var msg protocol.ExecStartMessage
			if err := json.Unmarshal(env.Data, &msg); err != nil {
				slog.Warn("invalid exec_start message", "error", err)
				continue
			}
			// Synchronous: StartExec only registers the session and spawns the
			// Docker bring-up, so it returns immediately. Registering before the
			// next message is dispatched is what keeps a following exec_input
			// from racing the bring-up and being dropped (ordered exec I/O).
			c.StartExec(ctx, msg)

		case protocol.TypeExecInput:
			var msg protocol.ExecInputMessage
			if err := json.Unmarshal(env.Data, &msg); err != nil {
				slog.Warn("invalid exec_input message", "error", err)
				continue
			}
			c.HandleInput(msg)

		case protocol.TypeExecResize:
			var msg protocol.ExecResizeMessage
			if err := json.Unmarshal(env.Data, &msg); err != nil {
				slog.Warn("invalid exec_resize message", "error", err)
				continue
			}
			c.HandleResize(ctx, msg)

		case protocol.TypeExecEnd:
			var msg protocol.ExecEndMessage
			if err := json.Unmarshal(env.Data, &msg); err != nil {
				slog.Warn("invalid exec_end message", "error", err)
				continue
			}
			c.EndExec(msg)

		case protocol.TypeStream:
			var sm protocol.StreamMessage
			if err := json.Unmarshal(env.Data, &sm); err != nil {
				slog.Warn("invalid stream message", "error", err)
				continue
			}
			// A chunk for a registered BodyStream request is consumed here;
			// anything else (an adapter-owned stream, or a chunk with no
			// matching pending body) falls through unchanged, preserving
			// existing behavior for any future adapter use of TypeStream.
			if c.appendPendingBody(sm.RequestID, sm.Data) {
				continue
			}
			if !c.adapter.HandleMessage(ctx, sender, env.Type, env.Data) {
				slog.Debug("unhandled message type", "type", c.logControllerText(env.Type))
			}

		case protocol.TypeStreamEnd:
			var se protocol.StreamEndMessage
			if err := json.Unmarshal(env.Data, &se); err != nil {
				slog.Warn("invalid stream_end message", "error", err)
				continue
			}
			if req, target, reservation, ok := c.finishPendingBody(se.RequestID); ok {
				// Everything past this point, including the streamSem
				// admission check an inline-body request does inline above,
				// belongs to dispatchStreamedBody, which owns the byte
				// reservation finishPendingBody just made and releases it on
				// every exit. Doing the admission check here instead would
				// need a second release site on the rejection branch.
				// Register on the pump, before the body leaves pendingBodies'
				// cancel window, so a dd:cancel right after stream_end finds it.
				tr := c.registerRequest(ctx, req.RequestID)
				go c.dispatchRegisteredBody(ctx, tr, req, target, reservation)
				continue
			}
			if !c.adapter.HandleMessage(ctx, sender, env.Type, env.Data) {
				slog.Debug("unhandled message type", "type", c.logControllerText(env.Type))
			}

		case protocol.TypeDDCancel:
			c.handleCancelFrame(ctx, sender, env)

		case protocol.TypePing:
			var ping protocol.PingMessage
			if err := json.Unmarshal(env.Data, &ping); err != nil {
				slog.Debug("invalid ping message", "error", err)
				continue
			}
			// Best-effort pong reply; connection loss will surface on next read.
			_ = c.sendTypedMessage(protocol.TypePong, protocol.PongMessage(ping))

		case protocol.TypeError:
			var errMsg protocol.ErrorMessage
			if err := json.Unmarshal(env.Data, &errMsg); err != nil {
				slog.Warn("invalid error message", "error", err)
				continue
			}
			if errMsg.Code == "request-cancelled" {
				c.cancelPendingBody(errMsg.RequestID)
			}
			slog.Warn("received error from controller",
				"code", c.logControllerText(errMsg.Code),
				"message", c.logControllerText(errMsg.Message),
				"requestId", c.logControllerText(errMsg.RequestID),
			)

		default:
			// Delegate to adapter for unrecognized message types. The
			// dispatch-time key rides on the context for the adapter's audit.
			if !c.adapter.HandleMessage(adapter.WithAuditKeyID(ctx, c.currentOutboundTarget().keyID), sender, env.Type, env.Data) {
				slog.Debug("unhandled message type", "type", c.logControllerText(env.Type))
			}
		}
	}
}

// registerPendingBody records a request.bodyStream=true request and starts
// its idle timeout, deferring dispatch until finishPendingBody sees the
// matching stream_end. A duplicate RequestID (a second bodyStream=true
// request arriving before the first finished), or a request that would push
// the agent past maxPendingRequestBodies concurrent reassemblies, is
// rejected with a TypeError instead of silently clobbering the in-flight
// reassembly or growing the map without bound.
func (c *Client) registerPendingBody(req protocol.RequestMessage, target outboundTarget) {
	if req.RequestID == "" {
		slog.Warn("streamed request body missing requestId, rejecting")
		_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
			Message: "streamed request body requires requestId",
		})
		return
	}

	c.pendingBodiesMu.Lock()
	if c.pendingBodies == nil {
		c.pendingBodies = make(map[string]*pendingRequestBody)
	}
	if _, exists := c.pendingBodies[req.RequestID]; exists {
		c.pendingBodiesMu.Unlock()
		slog.Warn("duplicate requestId for streamed request body, rejecting", "request_id", c.logControllerText(req.RequestID))
		_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
			Message:   "duplicate requestId for streamed request body",
			RequestID: req.RequestID,
		})
		return
	}
	if len(c.pendingBodies) >= maxPendingRequestBodies {
		c.pendingBodiesMu.Unlock()
		slog.Warn("concurrent streamed request body limit reached, rejecting", "max", maxPendingRequestBodies, "request_id", c.logControllerText(req.RequestID))
		c.auditRefusedRawExecStart(req.Method, req.Path, target.auditKeyID())
		_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
			Message:   "agent busy: too many concurrent streamed request bodies",
			RequestID: req.RequestID,
		})
		return
	}
	pb := &pendingRequestBody{req: req, target: target, declared: declaredBodySize(req.Headers)}
	// The callback names the entry it was armed for, not just the RequestID
	// it is filed under: the ID is freed and re-registered while a callback
	// for it may already be running (the teardown drain then the controller's
	// retry, or stream_end then a second request under the same ID), and the
	// successor starts at gen 0 exactly like this one. gen 0 is this first
	// timer's arming generation; appendPendingBody bumps it on every re-arm
	// so a callback that already fired can tell it lost the race and must not
	// fail a live upload.
	pb.timer = time.AfterFunc(requestBodyStreamIdleTimeout, func() {
		c.failPendingBody(req.RequestID, pb, 0)
	})
	c.pendingBodies[req.RequestID] = pb
	c.pendingBodiesMu.Unlock()
}

// cancelPendingBody abandons an upload without ever dispatching a partial body.
// Older agents ignore the cancellation frame and expire the upload normally.
// It reports whether a pending upload was registered under requestID.
func (c *Client) cancelPendingBody(requestID string) bool {
	c.pendingBodiesMu.Lock()
	pb := c.pendingBodies[requestID]
	delete(c.pendingBodies, requestID)
	c.pendingBodiesMu.Unlock()
	if pb == nil {
		return false
	}
	pb.timer.Stop()
	return true
}

// appendPendingBody decodes and appends one stream chunk to the pending body
// registered under requestID. It reports false when requestID has no
// registered pending body (an adapter-owned stream, or a chunk that lost its
// race with an already-finished/failed/timed-out one), leaving env.Data
// untouched so the caller can fall through to adapter.HandleMessage. It
// reports true for everything else, including a decode failure or a
// per-request/aggregate size overflow — all of those fail the request
// (TypeError) and clean up, but the chunk was still consumed as belonging to
// this path.
func (c *Client) appendPendingBody(requestID, encodedChunk string) bool {
	c.pendingBodiesMu.Lock()
	pb, ok := c.pendingBodies[requestID]
	if !ok {
		c.pendingBodiesMu.Unlock()
		return false
	}

	decoded, err := base64.StdEncoding.DecodeString(encodedChunk)
	if err != nil {
		delete(c.pendingBodies, requestID)
		timer, target := pb.timer, pb.target
		c.pendingBodiesMu.Unlock()
		timer.Stop()
		_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
			Message:   "invalid base64 in streamed request body chunk",
			RequestID: requestID,
		})
		return true
	}

	// Two ceilings: this body on its own, and every streamed body the agent
	// is holding added together. The aggregate one is what bounds agent
	// memory, since the per-request cap multiplies by however many requests
	// are open, and it counts dispatched bodies too — those bytes are still
	// resident for the whole Docker round trip. The aggregate is charged by
	// backing capacity, so growth is priced and admitted before it allocates.
	overflow := c.growPendingBodyLocked(pb, len(decoded))
	if overflow != "" {
		delete(c.pendingBodies, requestID)
		timer, target := pb.timer, pb.target
		c.pendingBodiesMu.Unlock()
		timer.Stop()
		_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
			Message:   overflow,
			RequestID: requestID,
		})
		return true
	}

	pb.buf = append(pb.buf, decoded...)
	// Re-arm on forward progress, so a slow-but-steady multi-chunk upload
	// isn't held to the same deadline as a stalled one. Reset alone is not
	// enough: it cannot recall an AfterFunc whose deadline already elapsed,
	// so a callback queued while this chunk held the lock would still find
	// the entry and fail an upload that was making progress. Bump gen and
	// arm a fresh timer, which leaves any in-flight callback stale.
	pb.gen++
	gen := pb.gen
	pb.timer.Stop()
	pb.timer = time.AfterFunc(requestBodyStreamIdleTimeout, func() {
		c.failPendingBody(requestID, pb, gen)
	})
	c.pendingBodiesMu.Unlock()
	return true
}

// streamedBodyBytesLocked sums every streamed request body the agent is
// currently holding: the reassembly buffers still filling in pendingBodies,
// plus the reassembled bodies dispatchingBodies is holding open across their
// Docker round trip. The caller must hold pendingBodiesMu, which is also what
// makes the sum safe to read: every removal path deletes its entry before
// releasing the lock, so an entry visible here is one nobody else is writing
// to.
//
// Summing two maps instead of maintaining one int64 counter is deliberate,
// and the reason survived adding the dispatch stage. pendingBodies has four
// removal sites (stream_end, a base64 decode failure, either size cap, and
// the idle timeout) and every one of them already deletes its entry, so no
// bookkeeping can drift there however many more get added. Only the dispatch
// stage needs an explicit reservation, and it has exactly one insert
// (finishPendingBody, under this lock) and one release (the sole defer in
// dispatchStreamedBody). Don't "simplify" this back into a counter: that puts
// a decrement on all five paths, and delete is idempotent where a subtraction
// is not, so a double release here is a no-op instead of silent negative
// drift. O(len(pendingBodies) + len(dispatchingBodies)); the first is capped
// by maxPendingRequestBodies and the second by the streamed requests in
// flight to Docker (streamSem) plus the short-lived rejections readPump has
// just spawned.
func (c *Client) streamedBodyBytesLocked() int64 {
	var total int64
	for _, pb := range c.pendingBodies {
		total += int64(cap(pb.buf))
	}
	for _, n := range c.dispatchingBodies {
		total += n
	}
	return total
}

// declaredBodySize returns the Content-Length a streamed request announced in
// its headers, or 0 when it gave none or an unusable one. It is only a sizing
// hint: the real limits are enforced on the bytes that arrive.
func declaredBodySize(headers map[string]string) int64 {
	for k, v := range headers {
		if !strings.EqualFold(k, "Content-Length") {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return 0
		}
		// A negative length is unusable and reads as none, the same as zero.
		return max(n, 0)
	}
	return 0
}

// nextBodyCap picks the backing capacity for a buffer that has to hold need
// bytes and currently has oldCap. A declared size sets the first allocation
// outright, so an upload that tells the truth is assembled in one array with
// no regrowth. Otherwise small buffers double and large ones grow by a
// quarter: append's doubling would leave up to half of a large buffer unused
// while the budget charged for all of it.
func nextBodyCap(oldCap, need int, declared int64) int {
	// Plain ifs, not a switch: Go's coverage profile has no block for a case
	// expression, so the mutation tool reads those as uncovered.
	if oldCap == 0 && declared > 0 && declared <= maxRequestBodyStream {
		return max(need, int(declared))
	}
	if oldCap < 1<<20 {
		return max(need, 2*oldCap, 4096)
	}
	return max(need, oldCap+oldCap/4)
}

// growPendingBodyLocked makes room in pb.buf for extra more bytes and returns
// the rejection message when the upload may not grow, leaving pb.buf as it
// was. The caller must hold pendingBodiesMu.
//
// The budget is charged for what is allocated. Growing copies, so the old and
// the new array are both resident until the copy finishes: the check prices
// that peak (everything already charged, which includes the old array, plus
// the new one) and drops to an exact fit when the preferred headroom does not
// fit, rather than allocating past the limit. A buffer that already has room takes the bytes
// with no allocation.
func (c *Client) growPendingBodyLocked(pb *pendingRequestBody, extra int) string {
	need := int64(len(pb.buf)) + int64(extra)
	if need > maxRequestBodyStream {
		return fmt.Sprintf("streamed request body exceeds %d byte limit", maxRequestBodyStream)
	}
	if need <= int64(cap(pb.buf)) {
		return ""
	}
	newCap := int64(nextBodyCap(cap(pb.buf), int(need), pb.declared))
	newCap = min(newCap, maxRequestBodyStream)
	allowed := maxStreamedRequestBodyBytes - c.streamedBodyBytesLocked()
	if allowed < need {
		return fmt.Sprintf("streamed request bodies exceed the %d byte aggregate in-memory limit", maxStreamedRequestBodyBytes)
	}
	if newCap > allowed {
		// The preferred headroom does not fit beside what is already held.
		// Take exactly what the bytes need instead of the whole remainder, so
		// one upload under pressure cannot starve the rest of the budget.
		newCap = need
	}
	grown := make([]byte, len(pb.buf), newCap)
	copy(grown, pb.buf)
	pb.buf = grown
	return ""
}

// finishPendingBody removes and returns the reassembled request for
// requestID, ready for handleRequestTo, when stream_end names a registered
// pending body. It reports false for an unregistered requestID, so the
// caller can fall through to adapter.HandleMessage unchanged.
//
// The returned reservation is the dispatchingBodies key holding this body's
// bytes against maxStreamedRequestBodyBytes for as long as the caller keeps
// req.Body alive. Only dispatchStreamedBody may release it; a caller that
// takes a reservation and drops it on the floor leaks that many bytes of
// budget for the life of the process.
func (c *Client) finishPendingBody(requestID string) (protocol.RequestMessage, outboundTarget, uint64, bool) {
	c.pendingBodiesMu.Lock()
	pb, ok := c.pendingBodies[requestID]
	if !ok {
		c.pendingBodiesMu.Unlock()
		return protocol.RequestMessage{}, outboundTarget{}, 0, false
	}
	delete(c.pendingBodies, requestID)
	// Move the reservation from the reassembly stage to the dispatch stage
	// under the same lock as the delete above, so the aggregate sum never
	// dips between the two and no concurrent chunk can be admitted into a
	// gap. The charge is the buffer's capacity, the memory it really holds,
	// and the body below is that same array rather than a copy, so the
	// reservation stays accurate for as long as the request is in flight.
	if c.dispatchingBodies == nil {
		c.dispatchingBodies = make(map[uint64]int64)
	}
	c.nextDispatchSeq++
	reservation := c.nextDispatchSeq
	c.dispatchingBodies[reservation] = int64(cap(pb.buf))
	timer := pb.timer
	c.pendingBodiesMu.Unlock()
	timer.Stop()

	req := pb.req
	// Hand the assembled array over instead of copying it: pb is discarded
	// here and nothing else writes to pb.buf once it has left pendingBodies.
	req.Body = json.RawMessage(pb.buf)
	req.BodyStream = false
	return req, pb.target, reservation, true
}

// releaseDispatchingBody drops the reservation finishPendingBody made for one
// dispatched body, once the bytes are no longer held. Deleting a map key is
// idempotent, so a double release is a no-op rather than the negative drift a
// counter decrement would leave behind.
func (c *Client) releaseDispatchingBody(reservation uint64) {
	c.pendingBodiesMu.Lock()
	delete(c.dispatchingBodies, reservation)
	c.pendingBodiesMu.Unlock()
}

// dispatchStreamedBody runs the whole post-reassembly path for one streamed
// request body and owns the maxStreamedRequestBodyBytes reservation
// finishPendingBody handed over. The release is a single defer on this
// function, which is what makes it unleakable: a streamSem rejection, a panic
// inside handleRequestTo, and a normal return all run it exactly once. That
// is why the streamSem admission check lives here rather than beside the
// inline-body one in readPump — there, the rejection branch would need its
// own release call, which is exactly the drift this shape avoids.
//
// Run it in its own goroutine: it must not run on the read pump, which has to
// keep servicing pings and exec I/O while a body is in Docker. One goroutine
// per stream_end is cheap even on the rejection branch, because the
// production send path enqueues without blocking.
func (c *Client) dispatchStreamedBody(ctx context.Context, req protocol.RequestMessage, target outboundTarget, reservation uint64) {
	c.dispatchRegisteredBody(ctx, c.registerRequest(ctx, req.RequestID), req, target, reservation)
}

// dispatchRegisteredBody is dispatchStreamedBody for a request the read pump
// already registered, which closes the cancel gap between stream_end and the
// goroutine start. It owns tr: every exit untracks it.
func (c *Client) dispatchRegisteredBody(ctx context.Context, tr *trackedRequest, req protocol.RequestMessage, target outboundTarget, reservation uint64) {
	defer c.releaseDispatchingBody(reservation)
	defer tr.untrack()

	// Bound concurrent request handlers (maxStreams), the same admission
	// check an inline-body request gets in readPump. Reject rather than wait:
	// the reassembled body is already in memory, so queueing here would hold
	// it against the aggregate budget for as long as the agent stayed busy.
	select {
	case c.streamSem <- struct{}{}:
		// The slot and the byte reservation are both freed before a
		// cancelled terminal frame goes out, so that frame means capacity.
		release := sync.OnceFunc(func() {
			<-c.streamSem
			c.releaseDispatchingBody(reservation)
		})
		defer release()
		c.serveRegistered(tr, req, target, release)
	default:
		slog.Warn("concurrent request limit reached, rejecting", "max", maxStreams, "request_id", requestLogID(tr.ctx, req.RequestID))
		c.auditRefusedRawExecStart(req.Method, req.Path, target.auditKeyID())
		_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
			Message:   "agent busy: too many concurrent requests",
			RequestID: req.RequestID,
		})
	}
}

// failPendingBody is the idle-timeout callback for a pending body: it
// removes the entry and reports the timeout to the controller as a
// TypeError, but only when the entry filed under requestID is still the one
// this callback was armed for (want), at the generation it was armed with
// (gen).
//
// Both halves of that match are needed, and they cover different races.
//
// The entry pointer is what stops a fired callback from killing a successor.
// time.Timer.Stop does not wait for a callback that has already started, so
// one can be parked on this mutex while its entry is removed and the same
// RequestID is registered again: failAllPendingBodies then the controller's
// retry on the new connection is the reachable case, and finishPendingBody or
// appendPendingBody's cleanup paths followed by a re-use of the ID is the
// same shape within one connection. The successor is a fresh entry at gen 0,
// so requestID and gen alone match it and this callback would delete a live
// upload and time it out on the wire. Comparing the entry instead cannot
// match a successor: a successor is always a different allocation, and the
// closure holds want alive, so its address is not recycled underneath the
// comparison.
//
// The generation covers what identity cannot: the same entry re-arming its
// timer on every chunk. Reset cannot recall an AfterFunc whose deadline
// already elapsed, so a callback queued before the chunk landed still points
// at the live entry and must drop its firing.
//
// (The size-cap and decode-failure paths clean up inline in
// appendPendingBody.)
func (c *Client) failPendingBody(requestID string, want *pendingRequestBody, gen uint64) {
	c.pendingBodiesMu.Lock()
	pb, ok := c.pendingBodies[requestID]
	if !ok || pb != want || pb.gen != gen {
		c.pendingBodiesMu.Unlock()
		return
	}
	delete(c.pendingBodies, requestID)
	timer, target := pb.timer, pb.target
	c.pendingBodiesMu.Unlock()
	timer.Stop()
	_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
		Message:   fmt.Sprintf("streamed request body timed out after %s waiting for stream_end", requestBodyStreamIdleTimeout),
		RequestID: requestID,
	})
}

// composeRequestPrefix is the path standard mode's handleCompose (see
// internal/server/http.go) serves on, and the one edge mode must detect and
// route to c.compose instead of forwarding to dockerd — dockerd has no such
// route and would otherwise 404 every compose deploy (see handleComposeRequest).
const composeRequestPrefix = "/_portwing/compose"

// handleRequest executes a Docker API request locally and sends the response
// back over the WebSocket.
func (c *Client) handleRequest(ctx context.Context, req protocol.RequestMessage) {
	c.handleRequestTo(ctx, req, c.currentOutboundTarget())
}

// handleRequestTo runs a request and records exactly one audit entry for it.
// The body reports its outcome through the requestAudit; paths that audit
// through their own mechanism (key rotation, a disabled capability, raw exec
// start admission, compose) leave it unset, so the deferred emit writes
// nothing for them.
func (c *Client) handleRequestTo(ctx context.Context, req protocol.RequestMessage, target outboundTarget) {
	var rec requestAudit
	defer c.emitRequestAudit(req, target, &rec)
	c.dispatchRequest(ctx, req, target, &rec)
}

func (c *Client) dispatchRequest(ctx context.Context, req protocol.RequestMessage, target outboundTarget, rec *requestAudit) {
	if c.handleKeyRotationRequest(ctx, req, target) {
		return
	}
	composePath, _, _ := strings.Cut(req.Path, "?")
	if composePath == composeRequestPrefix {
		if c.composeDisabled() {
			c.refuseDisabledRequest(req, target, protocol.CapCompose)
			return
		}
		c.handleComposeRequestTo(ctx, req, target)
		return
	}

	// A path with no leading slash would be glued to the API version prefix
	// and routed by the daemon differently than it was classified here.
	if err := docker.ValidateAPIPath(req.Path); err != nil {
		rec.api(audit.OutcomeError, 0, 0, "")
		_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
			Message:   err.Error(),
			RequestID: req.RequestID,
		})
		return
	}

	if c.execDisabled() && isExecRequestPath(req.Path) {
		c.refuseDisabledRequest(req, target, protocol.CapExec)
		return
	}

	isExec, admitted := c.admitRawExecStartAs(req.Method, req.Path, target.auditKeyID())
	if !admitted {
		slog.Warn("exec session limit reached, rejecting", "max", maxExecSessions, "request_id", requestLogID(ctx, req.RequestID))
		_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
			Message:   "agent busy: exec session limit reached",
			RequestID: req.RequestID,
		})
		return
	}
	if isExec {
		defer c.releaseRawExecSlot()
	}

	start := time.Now()
	isStream := docker.IsStreamingRequest(req.Method, req.Path)

	var bodyReader io.Reader
	if req.Body != nil {
		bodyReader = bytes.NewReader(req.Body)
	}

	var resp *http.Response
	var err error
	requestHeaders := allowedDockerRequestHeaders(req.Headers)

	if isStream {
		resp, err = c.dockerClient.DoStreamWithHeaders(ctx, req.Method, req.Path, requestHeaders, bodyReader)
	} else {
		// The deadline starts here, at dispatch, so for a bodyStream request
		// it begins after stream_end and never eats the upload stage.
		var hintMs int64
		haveHint := req.TimeoutMs != nil && req.TimeoutMs.Valid
		if haveHint {
			hintMs = req.TimeoutMs.Ms
		}
		deadline, _ := docker.RequestDeadline(req.Method, req.Path, hintMs, haveHint, c.dockerClient.DefaultTimeout())
		resp, err = c.dockerClient.DoWithDeadline(ctx, req.Method, req.Path, requestHeaders, bodyReader, deadline)
	}

	if err != nil {
		if reason, ok := cancelledByController(ctx); ok {
			rec.api(audit.OutcomeCancelled, 0, msEdge(start), reason)
			return
		}
		rec.api(audit.OutcomeError, 0, msEdge(start), "")
		// Best-effort error reply; connection loss will surface on the read pump.
		_ = c.sendTypedMessageTo(target, protocol.TypeError, dockerErrorMessage(req.RequestID, err))
		return
	}
	defer resp.Body.Close()

	// Build response headers.
	headers := make(map[string]string)
	for key := range resp.Header {
		headers[key] = resp.Header.Get(key)
	}

	if isStream {
		if e := inflightFrom(ctx); e != nil {
			e.headerSent.Store(true)
		}
		// Send initial response header; best-effort — connection loss surfaces on the read pump.
		_ = c.sendTypedMessageTo(target, protocol.TypeResponse, protocol.ResponseMessage{
			RequestID:   req.RequestID,
			StatusCode:  resp.StatusCode,
			Headers:     headers,
			IsStream:    true,
			ContentType: resp.Header.Get("Content-Type"),
		})

		// Stream body in chunks using a pooled 32 KiB buffer so the per-request
		// stream buffer is reused instead of freshly allocated each time.
		//
		// Each chunk goes through the blocking bulk path, so a controller that
		// reads slower than dockerd writes throttles this loop (and therefore
		// dockerd) instead of overflowing the send queue. If the send fails the
		// connection is gone or stalled: stop reading upstream, let the deferred
		// Body.Close release dockerd, and exit without a stream_end that has no
		// connection left to carry it.
		buf := pool.GetStreamBuffer()
		var streamErr error
		for {
			// A dd:cancel ends the stream here, with no further chunk; the
			// terminal stream_end is sent by serveRegistered after release.
			if reason, ok := cancelledByController(ctx); ok {
				pool.PutStreamBuffer(buf)
				rec.api(audit.OutcomeCancelled, resp.StatusCode, msEdge(start), reason)
				return
			}
			n, readErr := resp.Body.Read(buf)
			if n > 0 {
				if sendErr := c.sendStreamChunkTo(ctx, target, req.RequestID, "", buf[:n]); sendErr != nil {
					pool.PutStreamBuffer(buf)
					if reason, ok := cancelledByController(ctx); ok {
						rec.api(audit.OutcomeCancelled, resp.StatusCode, msEdge(start), reason)
						return
					}
					slog.Warn("abandoning docker response stream: send failed",
						"requestId", requestLogID(ctx, req.RequestID),
						"path", applog.Sanitize(auditPath(req.Path)),
						"error", applog.Sanitize(sendErr.Error()))
					rec.api(audit.OutcomeError, resp.StatusCode, msEdge(start), "")
					return
				}
			}
			if readErr != nil {
				if !errors.Is(readErr, io.EOF) {
					if reason, ok := cancelledByController(ctx); ok {
						pool.PutStreamBuffer(buf)
						rec.api(audit.OutcomeCancelled, resp.StatusCode, msEdge(start), reason)
						return
					}
					streamErr = readErr
				}
				break
			}
		}
		pool.PutStreamBuffer(buf)

		// io.EOF is the only clean end of a Docker response body. Everything
		// else — dockerd dying mid-pull, a declared Content-Length the body
		// never reaches (io.ErrUnexpectedEOF), a read error partway through a
		// build, export or event stream — used to end the stream with the same
		// "complete" the clean path sends, so the controller could not tell a
		// finished stream from a truncated one and would treat a half-written
		// image or tar as the whole thing.
		reason := "complete"
		outcome := audit.OutcomeAllowed
		if streamErr != nil {
			reason = "error"
			outcome = audit.OutcomeError
			slog.Warn("docker response stream ended early",
				"requestId", requestLogID(ctx, req.RequestID),
				"path", applog.Sanitize(auditPath(req.Path)),
				"error", applog.Sanitize(streamErr.Error()))
		}

		rec.api(outcome, resp.StatusCode, msEdge(start), "")
		_ = c.sendTypedMessageTo(target, protocol.TypeStreamEnd, protocol.StreamEndMessage{
			RequestID: req.RequestID,
			Reason:    reason,
		})
	} else {
		// Read body (capped). One byte past the cap is read so an oversized
		// body is detected and rejected instead of silently truncated and sent
		// as a successful response.
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody+1))
		if err != nil {
			if reason, ok := cancelledByController(ctx); ok {
				rec.api(audit.OutcomeCancelled, resp.StatusCode, msEdge(start), reason)
				return
			}
			rec.api(audit.OutcomeError, resp.StatusCode, msEdge(start), "")
			msg := dockerErrorMessage(req.RequestID, err)
			if msg.Code == "" {
				msg.Message = fmt.Sprintf("reading Docker response: %v", err)
			}
			_ = c.sendTypedMessageTo(target, protocol.TypeError, msg)
			return
		}
		if int64(len(body)) > maxResponseBody {
			rec.api(audit.OutcomeError, resp.StatusCode, msEdge(start), "")
			_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
				Message:   fmt.Sprintf("response exceeds %d bytes; use a streaming request", int64(maxResponseBody)),
				Code:      protocol.ErrorCodeResponseTooLarge,
				RequestID: req.RequestID,
			})
			return
		}
		rec.api(audit.OutcomeAllowed, resp.StatusCode, msEdge(start), "")

		respMsg := protocol.ResponseMessage{
			RequestID:   req.RequestID,
			StatusCode:  resp.StatusCode,
			Headers:     headers,
			ContentType: resp.Header.Get("Content-Type"),
		}

		// Negotiated via welcome.capabilities (see connect/hasControllerCap),
		// not a ProtocolVersion bump: bumping the version is a terminal,
		// hard mismatch that permanently breaks any agent/controller pairing
		// that disagrees on it, whereas this capability token degrades
		// gracefully — an old controller's welcome simply lacks the token,
		// and we fall through to the legacy path unchanged.
		if c.hasControllerCap(protocol.CapResponseBodyBase64) {
			// The controller understands bodyBase64, so send the raw response
			// bytes as standard base64 regardless of whether they're valid
			// JSON. This is what lets a non-JSON body (e.g. the plain-text
			// "OK" from GET /_ping) cross the wire at all — leave legacy Body
			// nil so the drydock decoder's bodyBase64-first check picks this
			// branch instead of the legacy json.RawMessage one.
			respMsg.BodyBase64 = base64.StdEncoding.EncodeToString(body)
		} else {
			// Legacy path, unchanged: ResponseMessage.Body is a
			// json.RawMessage, so a body that isn't valid JSON (e.g. the
			// plain-text "OK" from GET /_ping) fails this marshal. Dropping
			// that error, as this used to, left the controller waiting
			// forever for a response envelope that would never arrive.
			// Surface the failure as an error envelope (PR #201) so the
			// controller gets a definitive (if unhelpful) response instead
			// of hanging, since an unnegotiated connection has no other way
			// to carry a non-JSON body.
			respMsg.Body = json.RawMessage(body)
		}

		if err := c.sendTypedMessageTo(target, protocol.TypeResponse, respMsg); err != nil {
			slog.Warn("failed to encode Docker response envelope", "requestId", requestLogID(ctx, req.RequestID), "path", applog.Sanitize(auditPath(req.Path)), "error", err)
			// Best-effort error reply; connection loss will surface on the read pump.
			_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
				Message:   fmt.Sprintf("encoding response: %v", err),
				RequestID: req.RequestID,
			})
		}
	}
}

// requestAudit is the one audit record an edge request owes. A handler fills
// it in where it used to write the record, and the wrapper emits it once on
// the way out, so a new exit path cannot skip the record or write a second.
// The zero value means the request audits through its own mechanism.
type requestAudit struct {
	set        bool
	isCompose  bool
	outcome    string
	status     int
	durationMs float64
	reason     string
	operation  string
	stack      string
	stackDir   string
}

// api records the api_request entry for this request. The last call wins.
func (a *requestAudit) api(outcome string, status int, durationMs float64, reason string) {
	*a = requestAudit{set: true, outcome: outcome, status: status, durationMs: durationMs, reason: reason}
}

// compose records the compose_op entry for this request. The last call wins.
func (a *requestAudit) compose(outcome, operation, stack, stackDir, reason string) {
	*a = requestAudit{set: true, isCompose: true, outcome: outcome, reason: reason, operation: operation, stack: stack, stackDir: stackDir}
}

// emitRequestAudit writes the record a handler left in a. It is deferred, so
// it runs on every return.
func (c *Client) emitRequestAudit(req protocol.RequestMessage, target outboundTarget, a *requestAudit) {
	if !a.set {
		return
	}
	opts := []audit.Option{target.auditKeyID()}
	if a.reason != "" {
		opts = append(opts, audit.WithReason(a.reason))
	}
	if a.isCompose {
		if a.stackDir != "" {
			opts = append(opts, audit.WithStackDir(a.stackDir))
		}
		c.auditor.ComposeOp(c.redactedControllerURL(), a.operation, a.stack, a.outcome, opts...)
		return
	}
	c.auditor.APIRequest(c.redactedControllerURL(), req.Method, auditPath(req.Path), a.outcome, a.status, a.durationMs, opts...)
}

// dockerErrorMessage builds the error frame for a failed non-stream Docker
// call. A deadline overrun gets the stable request_timeout code; anything else
// keeps the uncoded message it always had.
func dockerErrorMessage(requestID string, err error) protocol.ErrorMessage {
	if te, ok := docker.AsTimeout(err); ok {
		return protocol.ErrorMessage{
			Message:   fmt.Sprintf("docker request exceeded %s", te.After),
			Code:      protocol.ErrorCodeRequestTimeout,
			RequestID: requestID,
		}
	}
	return protocol.ErrorMessage{Message: err.Error(), RequestID: requestID}
}

// handleComposeRequest decodes and executes a compose request against the
// ComposeManager the client already holds, mirroring standard mode's
// handleCompose (internal/server/http.go). Edge mode advertises the
// "compose" capability, so a request on composeRequestPrefix must reach the
// compose manager rather than fall through to the dockerd proxy above, which
// has no such route and would 404.
func (c *Client) handleComposeRequest(ctx context.Context, req protocol.RequestMessage) {
	c.handleComposeRequestTo(ctx, req, c.currentOutboundTarget())
}

// handleComposeRequestTo runs a compose request and records exactly one
// compose_op entry for it, whichever way it ends.
func (c *Client) handleComposeRequestTo(ctx context.Context, req protocol.RequestMessage, target outboundTarget) {
	var rec requestAudit
	defer c.emitRequestAudit(req, target, &rec)
	c.runComposeRequest(ctx, req, target, &rec)
}

func (c *Client) runComposeRequest(ctx context.Context, req protocol.RequestMessage, target outboundTarget, rec *requestAudit) {
	var composeReq docker.ComposeRequest
	if err := json.Unmarshal(req.Body, &composeReq); err != nil {
		// No operation or stack to name: the body could not be decoded.
		rec.compose(audit.OutcomeError, "", "", "", "")
		_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
			Message:   fmt.Sprintf("invalid compose request: %v", err),
			RequestID: req.RequestID,
		})
		return
	}

	resp, err := c.compose.Execute(ctx, composeReq)
	// Decide first, mark second: cancelledByController makes serveRegistered emit
	// the terminal frame, so it may only run on the path that returns without
	// sending one. A controller cancel that lands while the request waits on the
	// stack lock returns Success:false, Cancelled:false, nil error, and still
	// counts as cancelled.
	if reason, ok := controllerCancelReason(ctx); ok && (err != nil || resp == nil || resp.Cancelled || !resp.Success) {
		cancelledByController(ctx)
		rec.compose(audit.OutcomeCancelled, composeReq.Operation, composeReq.StackName, composeReq.EffectiveStackDir(), reason)
		return
	}
	if err != nil {
		rec.compose(audit.OutcomeError, composeReq.Operation, composeReq.StackName, composeReq.EffectiveStackDir(), "")
		_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
			Message:   err.Error(),
			RequestID: req.RequestID,
		})
		return
	}

	outcome := audit.OutcomeAllowed
	if resp.Cancelled {
		outcome = audit.OutcomeCancelled
	} else if !resp.Success {
		outcome = audit.OutcomeError
	}
	rec.compose(outcome, composeReq.Operation, composeReq.StackName, composeReq.EffectiveStackDir(), "")

	// ComposeResponse is a plain struct of strings and bools, so Marshal
	// cannot fail.
	body, _ := json.Marshal(resp)

	_ = c.sendTypedMessageTo(target, protocol.TypeResponse, protocol.ResponseMessage{
		RequestID:   req.RequestID,
		StatusCode:  http.StatusOK,
		Body:        json.RawMessage(body),
		ContentType: "application/json",
	})
}

// allowedDockerRequestHeaders forwards only Docker API metadata needed by the
// controller-owned transport. Controller/session authentication and hop-by-hop
// headers must never cross the Portwing-to-dockerd trust boundary.
func allowedDockerRequestHeaders(headers map[string]string) http.Header {
	allowed := http.Header{}
	for name, value := range headers {
		if strings.ContainsAny(value, "\r\n") || len(value) > 64*1024 {
			continue
		}
		switch strings.ToLower(name) {
		case "accept":
			allowed.Set("Accept", value)
		case "content-type":
			allowed.Set("Content-Type", value)
		case "x-registry-auth":
			allowed.Set("X-Registry-Auth", value)
		case "x-registry-config":
			allowed.Set("X-Registry-Config", value)
		}
	}
	return allowed
}

// writePump handles periodic outgoing messages: metrics, container refreshes,
// and keepalive pings.
func (c *Client) writePump(ctx context.Context) {
	heartbeat := time.Duration(c.cfg.HeartbeatInterval) * time.Second

	pollInterval := c.adapter.PollInterval()
	if pollInterval <= 0 {
		pollInterval = c.cfg.DDPollInterval
	}
	// Override with the poll interval from the welcome frame when the controller
	// supplies one; it takes precedence over both the adapter and config defaults.
	if c.welcomePollInterval > 0 {
		pollInterval = c.welcomePollInterval
	}
	pollDuration := time.Duration(pollInterval) * time.Second

	heartbeatTicker := time.NewTicker(heartbeat)
	defer heartbeatTicker.Stop()

	sender := c.currentMessageSender()
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		pollTicker := time.NewTicker(pollDuration)
		defer pollTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-pollTicker.C:
				if ctx.Err() != nil {
					return
				}
				notify := func(added, updated, removed []adapter.Container) {
					if ctx.Err() != nil {
						return
					}
					if err := c.adapter.OnContainerRefresh(ctx, sender, added, updated, removed); err != nil {
						slog.Warn("container refresh notify failed", "error", err)
					}
				}
				// An adapter that can notify under its inventory slot does,
				// so the diff is enqueued before a waiting initial build
				// can send its newer sync.
				if r, ok := c.adapter.(adapter.SlotRefresher); ok {
					err := r.RefreshContainersThen(ctx, notify)
					if ctx.Err() != nil {
						return
					}
					if err != nil {
						slog.Warn("container refresh failed", "error", err)
					}
					continue
				}
				added, updated, removed, err := c.adapter.RefreshContainers(ctx)
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					slog.Warn("container refresh failed", "error", err)
					continue
				}
				notify(added, updated, removed)
			}
		}
	}()
	defer func() { <-pollDone }()

	for {
		select {
		case <-ctx.Done():
			return

		case <-heartbeatTicker.C:
			// Send metrics.
			c.sendMetrics()

			// Send keepalive ping; best-effort — connection loss surfaces on the read pump.
			_ = c.sendTypedMessage(protocol.TypePing, protocol.PingMessage{
				Timestamp: time.Now().UnixMilli(),
			})
		}
	}
}

// metricsUnavailableCode is the error frame's `code` when host metrics could
// not be collected — the wire's marker for "this agent is alive and cannot
// report these numbers", as distinct from an agent that has gone quiet.
const metricsUnavailableCode = "host-metrics-unavailable"

// sendMetrics collects and sends host metrics, and reports a failed collection
// instead of swallowing it.
//
// Collect hands back a partially populated snapshot alongside its error, and
// forwarding that is exactly what ErrHostMetricsUnsupported exists to prevent:
// a zero-filled metrics frame is indistinguishable from a real reading of a
// completely idle host. The other two surfaces both answer a failed collection
// with an explicit marker rather than zeros — Prometheus omits the host series
// behind `portwing_host_metrics_supported 0`, and the MCP host_metrics tool
// returns an error naming the missing procfs — so this one answers with the
// wire's own error frame (SPEC 3.3, 8), carrying metricsUnavailableCode.
// Staying silent, which is what it used to do, left the controller unable to
// tell an unsupported host from a dead agent.
//
// The frame keeps the metrics cadence: one per heartbeat, same as the metrics
// frame it stands in for, so the signal is periodic rather than one-shot. The
// log does not: the level marks the transition, because the failure is
// permanent on a host with no procfs and warning every 30 seconds forever
// would bury the tick that actually changed something. First failure (at
// startup, or the first after a recovery) warns, repeats while failed drop to
// debug, and a recovery says so once at info. Swap reports the previous state,
// so exactly one call logs each transition.
func (c *Client) sendMetrics() {
	m, err := c.collector.Collect()
	if err != nil {
		if c.metricsCollectFailing.Swap(true) {
			slog.Debug("metrics collection failed", "error", err)
		} else {
			slog.Warn("metrics collection failed", "error", err)
		}
		// Best-effort, like the metrics send below. Sent on every failed tick
		// whatever the log level, so the controller's signal stays periodic.
		_ = c.sendTypedMessage(protocol.TypeError, protocol.ErrorMessage{
			Message: err.Error(),
			Code:    metricsUnavailableCode,
		})
		return
	}
	if c.metricsCollectFailing.Swap(false) {
		slog.Info("metrics collection recovered")
	}
	// Best-effort metrics send; connection loss surfaces on the read pump.
	_ = c.sendTypedMessage(protocol.TypeMetrics, m)
}

// sendTypedMessage wraps data in an Envelope and sends it over the WebSocket.
func (c *Client) sendTypedMessage(msgType string, data any) error {
	return c.sendTypedMessageTo(c.currentOutboundTarget(), msgType, data)
}

func (c *Client) sendTypedMessageTo(target outboundTarget, msgType string, data any) error {
	rawData, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("marshaling %s: %w", msgType, err)
	}

	env := protocol.Envelope{
		Type: msgType,
		Data: json.RawMessage(rawData),
	}

	c.sendMessageTo(target, env)
	return nil
}

// sendMessage hands an envelope to the sendPump. The enqueue is non-blocking:
// sendMessage runs on the read-pump goroutine for pongs and rejections, so it
// must never block. A full queue means the controller can't keep up — the
// connection is evicted (and Run reconnects) rather than dropping frames, which
// would hang a request or corrupt a stream.
//
// Before the send path is up (the hello/welcome handshake), sendCh is nil and
// the frame is written directly — no concurrent writer exists yet.
func (c *Client) sendMessage(env protocol.Envelope) {
	c.sendMessageTo(c.currentOutboundTarget(), env)
}

func (c *Client) currentOutboundTarget() outboundTarget {
	c.connMu.Lock()
	ch := c.sendCh
	conn := c.conn
	state := c.sendState
	if ch != nil && state == nil {
		// Tests and zero-value clients may install a queue directly. Production
		// connections publish the queue and its state together in connect.
		state = &outboundQueueState{}
		c.sendState = state
	}
	c.keyIDMu.RLock()
	keyID := c.signedHelloKeyID
	c.keyIDMu.RUnlock()
	c.connMu.Unlock()
	return outboundTarget{conn: conn, ch: ch, state: state, keyID: keyID}
}

func (c *Client) sendMessageTo(target outboundTarget, env protocol.Envelope) {
	if target.ch == nil {
		c.writeDirect(target, env)
		return
	}

	switch target.state.enqueue(target.ch, env) {
	case outboundEnqueued:
		return
	case outboundQueueClosed:
		c.failConn(target.conn, "send queue closed")
	case outboundByteLimitExceeded:
		if c.metrics != nil {
			c.metrics.IncBackpressure()
		}
		c.failConn(target.conn, "send queue byte limit exceeded")
	case outboundFrameLimitExceeded:
		if c.metrics != nil {
			c.metrics.IncBackpressure()
		}
		c.failConn(target.conn, "send queue full")
	}
}

// writeDirect is the handshake-phase write: synchronous and provably
// single-writer because no send queue exists yet.
func (c *Client) writeDirect(target outboundTarget, env protocol.Envelope) {
	if target.conn == nil {
		return
	}
	_ = target.conn.SetWriteDeadline(time.Now().Add(writeWait))
	if err := target.conn.WriteJSON(env); err != nil {
		slog.Warn("websocket write failed", "type", applog.Sanitize(env.Type), "error", applog.Sanitize(err.Error()))
	}
}

var (
	errSendQueueStalled = errors.New("send queue stalled")
	errSendQueueClosed  = errors.New("send queue closed")
	errSendFrameTooBig  = errors.New("bulk frame exceeds send queue byte budget")
)

// sendBulkTypedMessageTo is sendTypedMessageTo for bulk frames (stream data,
// exec output, log chunks). Unlike the control path it blocks until the queue
// has room, so a slow controller throttles the producer instead of evicting
// the tunnel. A non-nil return means the frame was not queued and the producer
// should stop reading upstream.
func (c *Client) sendBulkTypedMessageTo(ctx context.Context, target outboundTarget, msgType string, data any) error {
	rawData, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("marshaling %s: %w", msgType, err)
	}
	return c.sendBulkMessageTo(ctx, target, protocol.Envelope{Type: msgType, Data: json.RawMessage(rawData)})
}

// sendStreamChunkTo sends one protocol.TypeStream frame carrying chunk. It is
// sendBulkTypedMessageTo with a protocol.StreamMessage, minus the intermediate
// base64 string and the second marshal copy.
func (c *Client) sendStreamChunkTo(ctx context.Context, target outboundTarget, requestID, sessionID string, chunk []byte) error {
	return c.sendBulkMessageTo(ctx, target, protocol.Envelope{
		Type: protocol.TypeStream,
		Data: json.RawMessage(appendStreamMessage(nil, requestID, sessionID, chunk)),
	})
}

// sendBulkMessageTo queues env once the bulk high-water marks leave room for
// it, waiting until ctx ends, the queue closes, or streamStallTimeout passes
// with no sendPump progress. Only a stall evicts the connection.
func (c *Client) sendBulkMessageTo(ctx context.Context, target outboundTarget, env protocol.Envelope) error {
	if target.ch == nil {
		c.writeDirect(target, env)
		return nil
	}

	switch target.state.enqueueWait(ctx, target.ch, env, streamStallTimeout) {
	case outboundEnqueued:
		return nil
	case outboundCanceled:
		return ctx.Err()
	case outboundStalled:
		if c.metrics != nil {
			c.metrics.IncBackpressure()
		}
		c.failConn(target.conn, "send queue stalled")
		return errSendQueueStalled
	case outboundByteLimitExceeded:
		if c.metrics != nil {
			c.metrics.IncBackpressure()
		}
		c.failConn(target.conn, "send queue byte limit exceeded")
		return errSendFrameTooBig
	default:
		c.failConn(target.conn, "send queue closed")
		return errSendQueueClosed
	}
}

func (s *outboundQueueState) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// sendLossyTypedMessageTo enqueues a best-effort message on target without
// blocking. A queue at or above the bulk high-water marks (the control-frame
// reserve), byte-limited or closed drops the message; it never
// evicts the connection, unlike sendMessageTo. A target with no queue (the
// handshake phase) is dropped too, never written directly.
func (c *Client) sendLossyTypedMessageTo(target outboundTarget, msgType string, data any) error {
	rawData, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("marshaling %s: %w", msgType, err)
	}
	env := protocol.Envelope{Type: msgType, Data: json.RawMessage(rawData)}

	if target.ch == nil || target.state == nil {
		slog.Debug("dropping best-effort message, no send queue", "type", msgType)
		return adapter.ErrMessageDropped
	}
	var reason string
	switch target.state.enqueueBelowBulkMark(target.ch, env) {
	case outboundEnqueued:
		return nil
	case outboundQueueClosed:
		reason = "send queue closed"
	case outboundByteLimitExceeded:
		reason = "send queue byte limit exceeded"
	case outboundFrameLimitExceeded:
		reason = "send queue full"
	}
	if c.metrics != nil {
		c.metrics.IncDroppedEvent()
	}
	slog.Debug("dropping best-effort message", "type", msgType, "reason", reason)
	return adapter.ErrMessageDropped
}

func (s *outboundQueueState) enqueue(ch chan protocol.Envelope, env protocol.Envelope) outboundEnqueueResult {
	size := outboundEnvelopeBytes(env)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return outboundQueueClosed
	}
	if size > maxOutboundQueuedBytes-s.bytes {
		return outboundByteLimitExceeded
	}

	s.bytes += size
	select {
	case ch <- env:
		return outboundEnqueued
	default:
		s.bytes -= size
		return outboundFrameLimitExceeded
	}
}

// enqueueBelowBulkMark is the non-blocking enqueue for lossy messages. It only
// queues env while both the frame and byte bulk high-water marks leave room, so
// best-effort traffic never consumes the headroom reserved for control frames.
// The check and the send happen under one lock hold.
func (s *outboundQueueState) enqueueBelowBulkMark(ch chan protocol.Envelope, env protocol.Envelope) outboundEnqueueResult {
	size := outboundEnvelopeBytes(env)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return outboundQueueClosed
	}
	if size > bulkQueuedBytesLimit-s.bytes {
		return outboundByteLimitExceeded
	}
	if len(ch) >= bulkFrameLimit(ch) {
		return outboundFrameLimitExceeded
	}

	s.bytes += size
	select {
	case ch <- env:
		return outboundEnqueued
	default:
		s.bytes -= size
		return outboundFrameLimitExceeded
	}
}

// bulkFrameLimit is the queue depth at which bulk producers block: 75% of the
// channel capacity (192 of 256). The remaining frames are headroom that only
// control frames use, so pings, pongs, responses and stream_end are never
// starved behind a saturated bulk stream.
func bulkFrameLimit(ch chan protocol.Envelope) int {
	return cap(ch) - cap(ch)/4
}

// enqueueWait is enqueue for bulk frames. It queues env once both the frame
// and byte high-water marks leave room, and otherwise waits for the sendPump to
// release a frame. It returns outboundCanceled when ctx ends, outboundStalled
// when stall passes without any release (a consumer making progress keeps
// restarting the window), and outboundByteLimitExceeded for a frame that can
// never fit under the bulk byte limit.
func (s *outboundQueueState) enqueueWait(ctx context.Context, ch chan protocol.Envelope, env protocol.Envelope, stall time.Duration) outboundEnqueueResult {
	size := outboundEnvelopeBytes(env)
	if size > bulkQueuedBytesLimit {
		return outboundByteLimitExceeded
	}
	frameLimit := bulkFrameLimit(ch)

	timer := time.NewTimer(stall)
	defer timer.Stop()
	s.mu.Lock()
	seen := s.progress
	s.mu.Unlock()
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return outboundQueueClosed
		}
		if len(ch) < frameLimit && size <= bulkQueuedBytesLimit-s.bytes {
			s.bytes += size
			select {
			case ch <- env:
				s.mu.Unlock()
				return outboundEnqueued
			default:
				s.bytes -= size
			}
		}
		if s.wake == nil {
			s.wake = make(chan struct{})
		}
		wake := s.wake
		s.mu.Unlock()

		select {
		case <-wake:
			// The pump made progress; restart the stall window.
			// Reset discards a fire nobody received (timer channels are
			// synchronous since Go 1.23), so no drain is needed first.
			timer.Reset(stall)
			s.mu.Lock()
			seen = s.progress
			s.mu.Unlock()
		case <-ctx.Done():
			return outboundCanceled
		case <-timer.C:
			// wake and the timer can both be ready when this goroutine was
			// descheduled, and select picks one at random. Only evict when the
			// pump really made no progress since the window started.
			s.mu.Lock()
			moved := s.progress != seen
			seen = s.progress
			s.mu.Unlock()
			if !moved {
				return outboundStalled
			}
			timer.Reset(stall)
		}
	}
}

// signalLocked wakes every bulk producer waiting in enqueueWait. s.mu must be
// held.
func (s *outboundQueueState) signalLocked() {
	s.progress++
	if s.wake != nil {
		close(s.wake)
		s.wake = nil
	}
}

func (s *outboundQueueState) release(env protocol.Envelope) {
	s.mu.Lock()
	// Tests and the handshake may inject unreserved envelopes directly, which
	// would take the count below zero. The production queue path always
	// reserves through enqueue.
	s.bytes = max(s.bytes-outboundEnvelopeBytes(env), 0)
	s.signalLocked()
	s.mu.Unlock()
}

func (s *outboundQueueState) closeAndDiscard(ch chan protocol.Envelope) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.signalLocked()
	for {
		select {
		case env := <-ch:
			s.bytes = max(s.bytes-outboundEnvelopeBytes(env), 0)
		default:
			return
		}
	}
}

func outboundEnvelopeBytes(env protocol.Envelope) int64 {
	return int64(len(env.Type) + len(env.Data))
}

// sendPump is the sole writer to the WebSocket once a connection is up.
// Fronting every send with one goroutine and a bounded queue is the tunnel's
// outbound backpressure: a slow controller backs up sendCh instead of
// head-of-line-blocking every sender or stalling the read pump, and a write
// that can't complete within writeWait evicts the connection rather than
// blocking forever.
//
// It takes two contexts because they answer different questions. ctx is the
// per-connection pump context, and cancelling it is how a dropped tunnel
// stops this pump. shutdownCtx is Run's own context, and its cancellation is
// the agent exiting. Only the outer one can classify a write failure, and it
// has to be the outer one: connect closes the conn from a context.AfterFunc
// on cancel, and that callback runs on its own goroutine, so a write can fail
// against the closed conn before the pump context has been cancelled. The
// outer context's error is already set before any child cancellation starts,
// which makes the check below race-free where a check on ctx would not be.
func (c *Client) sendPump(ctx, shutdownCtx context.Context, conn *websocket.Conn, sendCh chan protocol.Envelope) {
	c.connMu.Lock()
	state := c.sendState
	if c.sendCh != sendCh {
		state = &outboundQueueState{closed: true}
	} else if state == nil {
		// Tests may install sendCh directly instead of going through connect.
		state = &outboundQueueState{}
		c.sendState = state
	}
	c.connMu.Unlock()
	defer state.closeAndDiscard(sendCh)

	for {
		select {
		case <-ctx.Done():
			return
		case env := <-sendCh:
			// gorilla's SetWriteDeadline only stores the time and always
			// returns nil.
			_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := conn.WriteJSON(env); err != nil {
				state.release(env)
				if shutdownCtx.Err() != nil {
					// Shutdown closed the conn out from under this write.
					// Nothing is wrong and there is no generation left to
					// evict, so this neither warns nor calls failConn.
					slog.Debug("websocket write abandoned, shutting down", "type", env.Type, "error", err)
					return
				}
				slog.Warn("websocket write failed", "type", env.Type, "error", err)
				c.failConn(conn, "write failed")
				return
			}
			state.release(env)
			if env.Type == protocol.TypeDDContainerEvent {
				c.noteContainerEventWritten(env.Data)
			}
		}
	}
}

// noteContainerEventWritten tells an adapter that replays container events that
// one reached the controller socket, so its replay watermark only moves past
// events that really left the agent.
func (c *Client) noteContainerEventWritten(data json.RawMessage) {
	if obs, ok := c.adapter.(adapter.ContainerEventDeliveryObserver); ok {
		obs.ContainerEventDelivered(data)
	}
}

// failConn evicts the WebSocket generation that encountered backpressure or a
// write failure. Closing that exact connection avoids a delayed sender from an
// old queue evicting a replacement connection after reconnect.
func (c *Client) failConn(conn *websocket.Conn, reason string) {
	if conn != nil {
		slog.Warn("evicting controller connection", "reason", reason)
		closeWebSocket(conn, reason)
	}
}

// closeAllExecSessions tears down every live exec session. Called when a
// controller connection ends so sessions don't leak across reconnects: each
// Close() also deregisters the session from execSessions, which is safe to do
// while ranging a sync.Map.
func (c *Client) closeAllExecSessions() {
	c.execSessions.Range(func(_, v any) bool {
		if s, ok := v.(*ExecSession); ok {
			s.endByPeer()
		}
		return true
	})
}

// failAllPendingBodies drops every streamed request body still reassembling
// and releases its RequestID. It is closeAllExecSessions' sibling on the same
// teardown path: both own per-connection state that the next connection must
// not inherit.
//
// Without it a dropped tunnel leaves the entries registered with their idle
// timers running, so the controller's retry of the same RequestID after
// reconnect is answered with a duplicate-requestId rejection until
// requestBodyStreamIdleTimeout expires — up to 30 seconds of a request that
// can never succeed, on a connection that is otherwise healthy.
//
// Nothing goes on the wire. sendPump has already returned by the time teardown
// runs, so its queue reports closed and every send would take the eviction
// branch instead: a spurious "evicting controller connection" warning and a
// second Close on the conn that connect is about to close anyway, per pending
// body. closeAllExecSessions is silent for the same reason.
//
// Swapping the map out under the lock before touching any timer is what makes
// this safe against a timeout callback racing it: failPendingBody looks the
// entry up under the same lock, finds nothing, and returns without sending.
// Stopping an already-fired timer is a no-op, so the two cannot double-fail
// one request.
//
// The swap is not enough on its own once the controller reconnects, because
// by then the table is not empty: the retry has registered a fresh entry
// under the same RequestID, at the same gen 0 the drained one was armed at.
// What keeps a callback parked since the old connection from deleting it is
// that failPendingBody matches on the entry it was armed for, not on the
// RequestID.
func (c *Client) failAllPendingBodies() {
	c.pendingBodiesMu.Lock()
	dropped := c.pendingBodies
	c.pendingBodies = nil
	c.pendingBodiesMu.Unlock()

	if len(dropped) == 0 {
		return
	}
	for requestID, pb := range dropped {
		pb.timer.Stop()
		slog.Debug("dropping streamed request body: controller connection lost",
			"request_id", c.logControllerText(requestID))
	}
	slog.Warn("controller connection lost with streamed request bodies in flight",
		"count", len(dropped))
}

// msEdge returns elapsed milliseconds since start as a float64.
func msEdge(start time.Time) float64 {
	return float64(time.Since(start).Nanoseconds()) / 1e6
}

// readDeadline returns the steady-state WebSocket read deadline:
// max(2 * HEARTBEAT_INTERVAL, 60s). Exceeding it means pings have gone
// unanswered, so the connection is treated as dead (SPEC §13.2).
func readDeadline(heartbeatSeconds int) time.Duration {
	return max(2*time.Duration(heartbeatSeconds)*time.Second, 60*time.Second)
}

func jitteredDuration(delay time.Duration) time.Duration {
	const (
		minMillis = 750
		span      = 500
	)
	n, err := crand.Int(crand.Reader, big.NewInt(span+1))
	if err != nil {
		slog.Warn("generating reconnect jitter", "error", err)
		return delay
	}
	factorMillis := minMillis + n.Int64()
	return time.Duration((int64(delay) * factorMillis) / 1000)
}

func closeWebSocket(conn *websocket.Conn, context string) {
	if err := conn.Close(); err != nil {
		slog.Debug("closing websocket", "context", context, "error", err)
	}
}

// containerMetrics returns the collector every /metrics scrape shares, built
// on first use because tests inject their Docker client after NewClient. It
// stays nil for a client that cannot serve container stats, which leaves those
// series out exactly as the failed type assertion did before.
func (c *Client) containerMetrics() *metrics.ContainerCollector {
	c.containerMetricsOnce.Do(func() {
		if dockerMetrics, ok := c.dockerClient.(metrics.DockerMetricsClient); ok {
			c.containerCollector = metrics.NewContainerCollector(dockerMetrics)
		}
	})
	return c.containerCollector
}

// startHealthServer starts the local liveness, readiness, and operational
// metrics server used by Docker, Kubernetes, and Prometheus.
func (c *Client) startHealthServer() {
	c.ensureOperationalState()
	// Every call starts unbound. BaseContext below only fires once the
	// listener is up, so without this a restart that cannot bind (the port
	// taken in the gap, say) would leave the previous server's address in
	// place and HealthAddr would hand out an address nothing is serving.
	c.healthListenAddr.Store(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(protocol.HealthResponse{
			Status:        "ok",
			Live:          true,
			Ready:         false,
			Mode:          "edge",
			Version:       protocol.AgentVersion,
			UptimeSeconds: time.Since(c.startTime).Seconds(),
			Docker:        "unknown",
			Controller:    connectionState(c.metrics.ControllerConnected()),
		})
	})
	readiness := func(w http.ResponseWriter, r *http.Request) {
		dockerConnected := c.dockerReady(r.Context())
		controllerConnected := c.metrics.ControllerConnected()
		status := "healthy"
		httpStatus := http.StatusOK
		if !dockerConnected || !controllerConnected {
			status = "unhealthy"
			httpStatus = http.StatusServiceUnavailable
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(httpStatus)
		_ = json.NewEncoder(w).Encode(protocol.HealthResponse{
			Status:        status,
			Live:          true,
			Ready:         dockerConnected && controllerConnected,
			Mode:          "edge",
			Version:       protocol.AgentVersion,
			UptimeSeconds: time.Since(c.startTime).Seconds(),
			Docker:        connectionState(dockerConnected),
			Controller:    connectionState(controllerConnected),
		})
	}
	mux.HandleFunc("GET /ready", readiness)
	mux.HandleFunc("GET /_portwing/health", readiness)
	mux.HandleFunc("GET /_portwing/audit/export", func(w http.ResponseWriter, r *http.Request) {
		audit.ServeExportHTTP(w, r, c.auditor, c.metrics)
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		if c.auditor != nil {
			stats := c.auditor.Stats()
			c.metrics.SetAuditState(stats.Records, stats.Capacity, stats.SinkEnabled)
		}
		var b strings.Builder
		metrics.WriteProcessPrometheus(&b, protocol.AgentVersion, c.startTime)
		// The host series need the real collector's concrete type, which
		// production always holds. A test-injected fake leaves them out, the
		// same absence a nil collector produced before.
		if hostCol, ok := c.collector.(*metrics.Collector); ok {
			metrics.WriteHostPrometheus(&b, hostCol)
		}
		metrics.WriteContainerPrometheus(r.Context(), &b, c.containerMetrics(), metrics.EscapeLabelValue)
		c.metrics.WritePrometheus(&b, metrics.EscapeLabelValue)
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = io.WriteString(w, b.String())
	})
	c.healthServer = &http.Server{
		Addr:              config.ListenAddress(c.cfg.BindAddress, c.cfg.Port),
		Handler:           renewWriteDeadline(c.originGuard().Wrap(mux), func() time.Duration { return opsWriteIdleTimeout }),
		ReadHeaderTimeout: 5 * time.Second,
		// Every route here is a bounded GET, so the whole request must arrive
		// promptly and an idle keep-alive connection is dropped instead of
		// held open by a peer that goes quiet. WriteTimeout stays unset so a
		// slow reader of the audit export isn't cut at a fixed point; instead
		// renewWriteDeadline cuts a peer that stops reading, and a reader that
		// keeps draining keeps extending its deadline.
		ReadTimeout: opsReadTimeout,
		IdleTimeout: opsIdleTimeout,
		// net/http answers OPTIONS * itself and drains its body before any
		// handler or timeout of ours is involved. Let it reach the mux, which
		// replies 400 and closes.
		DisableGeneralOptionsHandler: true,
		// BaseContext runs once, right after the listener binds, which is
		// the only hook stdlib gives us to learn the bound address without
		// owning the listener ourselves.
		BaseContext: func(ln net.Listener) context.Context {
			addr := ln.Addr()
			c.healthListenAddr.Store(&addr)
			return context.Background()
		},
	}

	done := make(chan struct{})
	c.healthServerDone = done
	go func() {
		if err := c.healthServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Warn("health server error", "error", err)
		}
		close(done)
	}()
}

// Read and idle limits for the operations listener. Package vars so tests can
// shrink them.
var (
	opsReadTimeout = 10 * time.Second
	opsIdleTimeout = 120 * time.Second
	// opsWriteIdleTimeout is how long one response write may block before the
	// connection is cut.
	opsWriteIdleTimeout = 30 * time.Second
)

// renewWriteDeadline arms a write deadline of idle() before every write to the
// response, so it measures write inactivity rather than total response time.
// A client that stops reading a large audit export otherwise keeps its socket,
// handler goroutine and record snapshot indefinitely: ReadTimeout covers only
// incoming bytes and IdleTimeout only the gap between requests.
func renewWriteDeadline(next http.Handler, idle func() time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dw := &deadlineResponseWriter{
			ResponseWriter: w,
			rc:             http.NewResponseController(w),
			idle:           idle(),
		}
		// With WriteTimeout unset net/http never resets the write deadline, so
		// the one left by the previous request on this keep-alive connection
		// would already have expired. Arming here replaces it and also bounds
		// the final flush net/http performs after the handler returns.
		dw.arm()
		next.ServeHTTP(dw, r)
	})
}

type deadlineResponseWriter struct {
	http.ResponseWriter
	rc   *http.ResponseController
	idle time.Duration
}

func (d *deadlineResponseWriter) arm() {
	// Best effort: a writer with no connection to bound reports
	// ErrNotSupported and has nothing to cut.
	_ = d.rc.SetWriteDeadline(time.Now().Add(d.idle))
}

func (d *deadlineResponseWriter) WriteHeader(code int) {
	d.arm()
	d.ResponseWriter.WriteHeader(code)
}

// opsWriteChunk bounds one write on the operations listener. A response handed
// over in a single Write (a large /metrics scrape, say) would otherwise have
// one deadline for the whole body, so a reader that keeps making progress could
// still be cut. Each chunk gets a fresh deadline instead.
const opsWriteChunk = 16 << 10

func (d *deadlineResponseWriter) Write(p []byte) (int, error) {
	written := 0
	for {
		d.arm()
		chunk := p[written:][:min(len(p)-written, opsWriteChunk)]
		n, err := d.ResponseWriter.Write(chunk)
		written += n
		if err != nil || written >= len(p) {
			return written, err
		}
	}
}

func (d *deadlineResponseWriter) Flush() {
	d.arm()
	_ = d.rc.Flush()
}

// FlushError is Flush that reports the failure, for http.ResponseController.
func (d *deadlineResponseWriter) FlushError() error {
	d.arm()
	return d.rc.Flush()
}

// Unwrap supports http.ResponseController.
func (d *deadlineResponseWriter) Unwrap() http.ResponseWriter { return d.ResponseWriter }

// originGuard builds the Origin and Host checks for the operations listener.
// The listener has no authentication, so the Host check is always on, and every
// request is a same-origin-capable GET that a rebound page could read. config.Load
// has already validated ALLOWED_ORIGINS and ALLOWED_HOSTS, so a parse failure
// here can only come from a hand-built config; each falls back to its empty
// list, which rejects every Origin and admits only the built-in hosts.
//
// No Auditor is set: nothing else writes the audit ring from this listener, and
// a page can fire rejected GETs fast enough to evict real records from it. The
// rejection is still counted in the request metrics and logged, sampled.
func (c *Client) originGuard() audit.OriginGuard {
	allow, err := config.ParseOriginAllowlist(c.cfg.AllowedOrigins)
	if err != nil {
		slog.Error("invalid ALLOWED_ORIGINS, allowing no origins", "error", err)
		allow = &config.OriginAllowlist{}
	}
	hosts, err := config.ParseHostAllowlist(c.cfg.AllowedHosts)
	if err != nil {
		slog.Error("invalid ALLOWED_HOSTS, allowing only built-in hosts", "error", err)
		hosts = &config.HostAllowlist{}
	}
	guard := audit.OriginGuard{Allow: allow, CheckHost: true, Hosts: hosts}
	// A nil *Registry stored in the interface would not compare equal to nil.
	if c.metrics != nil {
		guard.Requests = c.metrics
		guard.Denials = c.metrics
	}
	return guard
}

// HealthAddr returns the address the health server bound, or nil if it
// hasn't bound one yet (or startHealthServer hasn't been called). It lets
// callers — chiefly tests using an OS-assigned port ("0") — discover the
// real bound address instead of racing a separate allocate/close/rebind.
func (c *Client) HealthAddr() net.Addr {
	if addr := c.healthListenAddr.Load(); addr != nil {
		return *addr
	}
	return nil
}

func (c *Client) ensureOperationalState() {
	if c.metrics == nil {
		c.metrics = metrics.NewRegistry()
		c.metrics.SetEdgeMode(true)
	}
	if c.startTime.IsZero() {
		c.startTime = time.Now()
	}
	if c.streamSem == nil {
		c.streamSem = make(chan struct{}, maxStreams)
	}
}

func (c *Client) dockerReady(ctx context.Context) bool {
	if c.dockerClient == nil {
		return false
	}
	// Same probe and same ping as Standard mode: the unversioned /_ping, 200 only.
	return c.readiness.Check(ctx, c.dockerClient.Ping) == nil
}

func connectionState(connected bool) string {
	if connected {
		return "connected"
	}
	return "disconnected"
}

// auditKeyID attributes an audit record to the Ed25519 key this session signed
// its hello with. It is empty (no attribution) for token-authenticated sessions.
func (c *Client) auditKeyID() audit.Option {
	c.keyIDMu.RLock()
	defer c.keyIDMu.RUnlock()
	return audit.WithKeyID(c.signedHelloKeyID)
}

func (c *Client) redactedControllerURL() string {
	return applog.RedactURL(c.cfg.DrydockURL)
}

// auditPath drops the query string from a request path before it reaches an
// audit record or a log line. Queries can carry secrets (build args, remote=
// URLs with credentials); Standard mode records r.URL.Path, which has none.
func auditPath(path string) string {
	pathOnly, _, _ := strings.Cut(path, "?")
	return pathOnly
}

// confirmEnrollment makes an enrolled key permanent once the controller
// welcomed it: the pending marker goes away and the single-use code is dropped
// from memory. A welcome for a pending key without a code also confirms it,
// since a controller only welcomes a registered key. Nothing here logs the code.
func (c *Client) confirmEnrollment() {
	if c.cfg.EnrollMarkerPath == "" {
		return
	}
	if err := auth.ConfirmEnrolledKey(c.cfg.EnrollMarkerPath); err != nil {
		slog.Warn("controller accepted the enrolled key but the local confirmation failed; the next start will reuse it", "error", err)
		return
	}
	c.cfg.EnrollMarkerPath = ""
	c.cfg.EnrollCode = ""
	slog.Info("enrollment confirmed: the controller registered this agent's key; ENROLL_CODE is no longer needed")
}

// maxLoggedControllerText bounds controller-supplied text written to logs.
const maxLoggedControllerText = 512

// logControllerText prepares controller-supplied text for logs: control
// characters go first so a line break can't split the enrollment code past the
// redaction, then the code is redacted, then the length is bounded.
func (c *Client) logControllerText(s string) string {
	return applog.SanitizeField(c.redactEnrollCode(applog.StripControl(s)), maxLoggedControllerText)
}

// controllerReadError wraps a failed read from the controller socket. A close
// frame carries controller-chosen text that can echo the in-flight enrollment
// code, and the websocket error prints it, so the text is dropped and only the
// close code is kept. Any other error is wrapped unchanged.
func (c *Client) controllerReadError(prefix string, err error) error {
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		return fmt.Errorf("%s: controller closed the connection (code %d)", prefix, ce.Code)
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

// redactEnrollCode strips the in-flight enrollment code from controller text.
func (c *Client) redactEnrollCode(s string) string {
	if c.cfg.EnrollCode == "" {
		return s
	}
	return strings.ReplaceAll(s, c.cfg.EnrollCode, "[redacted]")
}

// welcomeAcksEnrollment reports whether a parsed welcome confirms the pending
// key. While a code is in flight the controller must advertise dd:enroll and
// set config.enrolled="true". A pending key with no code (a retry after the
// controller already registered it) is confirmed by any parsed welcome.
func (c *Client) welcomeAcksEnrollment(w protocol.WelcomeMessage) bool {
	if c.cfg.EnrollCode == "" {
		return true
	}
	return w.Config["enrolled"] == "true" && slices.Contains(w.Capabilities, protocol.CapEnroll)
}

// enrollRejectionHint explains a terminal rejection to an operator who is
// mid-enrollment. The generated key stays on disk, so a fresh code reuses it.
func (c *Client) enrollRejectionHint(code string) string {
	if c.cfg.EnrollMarkerPath == "" {
		return ""
	}
	if code == "unknown-key" {
		if c.cfg.EnrollCode == "" {
			return "the controller does not know the enrolled key and no ENROLL_CODE is set; supply a fresh code or register the key"
		}
		return "the controller did not accept enrollment (it may not support it, or the code is unknown); the generated key is kept, so retry with a fresh ENROLL_CODE"
	}
	if strings.HasPrefix(code, "enroll-") {
		return "enrollment was not accepted; the generated key is kept, so retry with a fresh ENROLL_CODE"
	}
	return ""
}
