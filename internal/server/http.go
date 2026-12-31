// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/auth"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/mcp"
	"github.com/codeswhat/portwing/internal/metrics"
	"github.com/codeswhat/portwing/internal/ops"
	"github.com/codeswhat/portwing/internal/pool"
	"github.com/codeswhat/portwing/internal/protocol"
)

// hopByHopHeaders are headers that must not be forwarded by proxies.
// nonceCacheStart is when the nonce cache's startup floor begins. A test that
// signs requests older than the server's start overrides it to return the zero
// time, which turns the floor off; the floor itself is covered in internal/auth.
var nonceCacheStart = time.Now

var hopByHopHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Transfer-Encoding":   true,
	"Te":                  true,
	"Trailer":             true,
	"Upgrade":             true,
	"Proxy-Authorization": true,
	"Proxy-Authenticate":  true,
}

// portwingAuthHeaders authenticate the client to Portwing itself. They must never
// be forwarded to the Docker daemon (or the sockguard proxy sitting in front of
// it) — doing so leaks Portwing's own credentials downstream. http.Header.Del
// canonicalises the key, so current and legacy auth headers match correctly.
var portwingAuthHeaders = []string{
	"Authorization",
	"X-Portwing-Token",
	protocol.RequestTimeoutHeader,
	"X-Dd-Agent-Secret",
	auth.HeaderKeyID,
	auth.HeaderTimestamp,
	auth.HeaderNonce,
	auth.HeaderSignature,
	auth.HeaderSignatureVersion,
	auth.HeaderAudience,
}

// stripPortwingAuthHeaders removes Portwing's own auth headers from a request
// bound for the Docker daemon.
func stripPortwingAuthHeaders(h http.Header) {
	for _, name := range portwingAuthHeaders {
		h.Del(name)
	}
}

// maxHijackBodyBytes caps the exec-start or attach request body read during a
// hijack so a hostile client can't force an unbounded in-memory read. Matches
// the "exec body (10 MB)" limit documented in SECURITY.md.
const maxHijackBodyBytes = 10 * 1024 * 1024 // 10 MB

// concurrencyLimiter admits a bounded number of concurrent sessions, mirroring
// edge mode's maxStreams/maxExecSessions semaphores (internal/edge/client.go).
//
// A nil limiter is unbounded. Servers assembled as struct literals rather than
// through NewServer never allocate one, so failing closed on nil would reject
// every stream those servers proxy.
type concurrencyLimiter struct {
	slots chan struct{}
}

// readonlyStreamShare is how many of limit stream slots role=readonly keys may
// hold together: half, so full-role callers always keep the other half. A limit
// of 1 leaves nothing to split and gives readonly that one slot. A non-positive
// limit is unbounded, so readonly is unbounded too and only the global bound
// applies.
func readonlyStreamShare(limit int) int {
	switch {
	case limit <= 0:
		return 0
	case limit == 1:
		return 1
	default:
		return limit / 2
	}
}

// newConcurrencyLimiter returns nil for a non-positive limit: an operator whose
// controller legitimately runs more concurrent streams than the default needs a
// way to turn the bound off.
func newConcurrencyLimiter(limit int) *concurrencyLimiter {
	if limit <= 0 {
		return nil
	}
	return &concurrencyLimiter{slots: make(chan struct{}, limit)}
}

// acquire takes a slot without blocking and reports whether one was free. The
// caller rejects rather than queues, so a saturated agent answers immediately
// instead of holding the connection open.
func (l *concurrencyLimiter) acquire() bool {
	if l == nil {
		return true
	}
	select {
	case l.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

// release returns a slot taken by a successful acquire. Calls are paired with a
// defer at every acquire site.
func (l *concurrencyLimiter) release() {
	if l == nil {
		return
	}
	<-l.slots
}

func (l *concurrencyLimiter) limit() int {
	if l == nil {
		return 0
	}
	return cap(l.slots)
}

// readinessPingTimeout bounds one Docker ping made on behalf of a readiness
// request, and readinessPingTTL is how long that ping's result is reused.
// /ready and /_portwing/health are unauthenticated, so without both bounds a
// slow daemon lets remote callers pile up handlers and Docker connections at
// whatever rate they can open them.
//
// Server is the standard-mode HTTP server that exposes Docker API proxy
// endpoints, adapter-specific routes, and health checks.
type Server struct {
	cfg          *config.Config
	dockerClient *docker.Client
	dockerDialer func(network, address string) (net.Conn, error)
	adapter      adapter.ServerAdapter
	compose      composeExecutor
	collector    *metrics.Collector
	metrics      *metrics.Registry
	rateLimiter  *RateLimiter
	verifier     tokenVerifier
	ed25519      Ed25519Config
	enroller     *auth.Enroller
	auditor      *audit.Logger
	httpServer   *http.Server
	startTime    time.Time

	// metricsVerifier guards GET and HEAD /metrics only: it adds the optional
	// read-only metrics credential to what the standard verifier accepts. Nil
	// means the route uses verifier like every other.
	metricsVerifier tokenVerifier

	// readiness bounds the Docker ping the unauthenticated readiness routes
	// perform. Its zero value is a working, empty cache, so Servers built as
	// struct literals rather than through NewServer get the bound too.
	readiness docker.HealthProbe

	// listenAddr holds the net.Addr ListenAndServe bound, set once the
	// listener is up and before Serve/ServeTLS starts blocking. It lets
	// callers — chiefly tests using an OS-assigned port ("0") — discover
	// the real bound address instead of guessing or racing a separate bind.
	listenAddr atomic.Value

	// streamSem bounds concurrent streaming proxy responses; execSem bounds
	// concurrent hijacked exec/attach sessions. Both are nil when unbounded.
	streamSem *concurrencyLimiter
	execSem   *concurrencyLimiter
	// readonlyStreamSem caps the share of streamSem that role=readonly keys may
	// hold between them, so a stolen readonly key can't take every slot and
	// starve the controller's streams. A readonly stream takes a slot here and
	// one in streamSem. Nil when unbounded.
	readonlyStreamSem *concurrencyLimiter

	// healthHints wakes pollContainers early.
	healthHints adapter.HealthHints
	// pollCtx bounds the pollContainers goroutine started by ListenAndServe;
	// pollCancel stops it on Shutdown. Both are set at construction so a
	// Shutdown racing server startup never sees a half-written field.
	pollCtx context.Context
	// eventSubscribe opens the Docker event subscription for dd:container_event
	// forwarding; tests replace it.
	eventSubscribe adapter.EventSubscribe
	pollCancel     context.CancelFunc

	// baseCtx is the base context of every request the HTTP server accepts, so
	// long-lived handlers (SSE, follow-mode logs, proxied streams) that derive
	// from r.Context() end when Shutdown cancels baseCancel. Without it an open
	// stream holds graceful shutdown to its deadline.
	baseCtx    context.Context
	baseCancel context.CancelFunc

	// hijackIdle is hijackHalfCloseIdle captured at construction, so a handler
	// never reads the package variable while a test is restoring it.
	hijackIdle time.Duration
	// hupDone is closed by Shutdown to stop the SIGHUP goroutine.
	hupDone chan struct{}
	// hupCh is the signal channel registered for SIGHUP; kept so Shutdown
	// can call signal.Stop on it.
	hupCh chan os.Signal
	// tlsReload serves the listener certificate and client CA and reloads
	// them on SIGHUP. Nil unless native TLS is configured.
	tlsReload *tlsReloader

	// containerMetrics is the one collector every scrape shares so overlapping
	// scrapes cost Docker a single stats pool.
	containerMetrics ops.ContainerMetrics
	diskMetrics      *metrics.DiskUsageCollector

	shutdownOnce   sync.Once
	auditCloseOnce sync.Once
	handlerWG      sync.WaitGroup
	handlerWait    sync.Once
	handlerDone    chan struct{}
	hijackMu       sync.Mutex
	hijackConns    map[net.Conn]struct{}
	shuttingDown   bool
}

// NewServer creates and configures a new standard-mode Server.
// It returns an error if the TokenHash is set but cannot be parsed; the PHC
// string is validated at startup so malformed configuration is caught early.
func NewServer(cfg *config.Config, dockerClient *docker.Client, a adapter.ServerAdapter) (*Server, error) {
	var clientCAs *x509.CertPool
	if cfg.TLSClientCA != "" {
		if cfg.DrydockURL != "" || cfg.TLSCert == "" || cfg.TLSKey == "" {
			return nil, fmt.Errorf("TLS_CLIENT_CA requires standard mode with native TLS_CERT and TLS_KEY")
		}
		// #nosec G304 G703 -- TLS_CLIENT_CA is operator configuration, never request input.
		trust, err := os.ReadFile(cfg.TLSClientCA)
		if err != nil {
			return nil, fmt.Errorf("reading TLS_CLIENT_CA: %w", err)
		}
		clientCAs = x509.NewCertPool()
		if !clientCAs.AppendCertsFromPEM(trust) {
			return nil, fmt.Errorf("TLS_CLIENT_CA must contain a PEM certificate")
		}
	}

	var verifier tokenVerifier
	// Plain ifs, not a switch: Go's coverage profile has no block for a case
	// expression, so the mutation tool reads those as uncovered.
	if cfg.Token != "" {
		verifier = newRawTokenVerifier(cfg.Token)
	} else if cfg.TokenHash != "" {
		params, err := ParsePHC(cfg.TokenHash)
		if err != nil {
			return nil, fmt.Errorf("parsing TOKEN_HASH: %w", err)
		}
		// The read-only metrics credential must not also be the bearer behind
		// TOKEN_HASH: a scraper holding it would control Docker. This is the
		// one derivation the check costs, run once at startup; it leaves the
		// verifier's cache cold either way.
		if cfg.MetricsAuth != "" && params.Verify(cfg.MetricsAuth) {
			return nil, fmt.Errorf("PORTWING_METRICS_AUTH_FILE must hold a different credential than TOKEN_HASH: a shared value would give the scraper full Docker access")
		}
		verifier = newArgon2Verifier(params)
	}
	// verifier == nil means no auth configured.

	auditor, _, err := audit.New(cfg.AuditLog, cfg.AuditBufferSize)
	if err != nil {
		return nil, fmt.Errorf("opening audit log: %w", err)
	}

	// Set up Ed25519 key registry if configured.
	var ed25519Cfg Ed25519Config
	if cfg.AuthorizedKeysFile != "" {
		reg := auth.NewKeyRegistry(cfg.AuthorizedKeysFile)
		if cfg.KeyRotationDir != "" {
			if err := reg.EnableRotation(cfg.KeyRotationDir); err != nil {
				return nil, fmt.Errorf("configuring key rotation: %w", err)
			}
		}
		if err := reg.Load(); err != nil {
			return nil, fmt.Errorf("loading authorized_keys: %w", err)
		}
		locks := auth.NewMemorySignatureLocks()
		if cfg.StateDir != "" {
			locks, err = auth.OpenSignatureLocks(cfg.StateDir)
			if err != nil {
				return nil, fmt.Errorf("loading signature locks: %w", err)
			}
		} else if cfg.SignatureV3Unavailable == "" {
			// Locks that cannot survive a restart would reopen the downgrade,
			// so v3 is not offered without a state directory. /_portwing/info
			// reads the same field.
			cfg.SignatureV3Unavailable = "state-not-writable"
		}
		reg.SetSignaturePolicy(auth.SignaturePolicy{
			AgentID:       cfg.AgentID,
			MinVersion:    cfg.SignatureMinVersion,
			V3Unavailable: cfg.SignatureV3Unavailable,
			Locks:         locks,
		})
		// The locks stay enforced for v2 and legacy even while v3 is refused,
		// so a key locked to v3 has no working signature version until v3 is
		// restored or its lock is cleared.
		if cfg.SignatureV3Unavailable != "" {
			if held := locks.List(); len(held) > 0 {
				slog.Warn(fmt.Sprintf("signature version 3 is unavailable but %d key(s) are locked to it and cannot authenticate: %s, or accept the downgrade for those keys with `portwing signature-lock clear` (needs a writable state directory; clearing a lock reopens the downgrade for that key)", len(held), signatureV3Remedy(cfg.SignatureV3Unavailable)),
					"reason", cfg.SignatureV3Unavailable, "locked_keys", len(held))
			}
		}
		start := nonceCacheStart()
		nonces := auth.NewNonceLRUStartedAt(cfg.NonceLRUSize, cfg.MaxClockSkewSeconds, start)
		// Replay marks refuse a signed request the previous process already
		// accepted, which the nonce cache and the startup floor cannot do for a
		// forward-dated one. A zero start means a test turned the floor off.
		if !start.IsZero() {
			if cfg.StateDir == "" {
				slog.Info("replay marks are off without a state directory: a forward-dated signed request can be replayed once after a restart; set STATE_DIR or mount a writable volume at /data/credentials")
			} else if err := nonces.EnableReplayMarks(cfg.StateDir); err != nil {
				slog.Warn("replay marks are not fully active; falling back to the start-time check where they are off",
					"state_dir", cfg.StateDir, "error", err)
			}
		}
		ed25519Cfg = Ed25519Config{
			Registry:       reg,
			Nonces:         nonces,
			MaxSkewSeconds: cfg.MaxClockSkewSeconds,
		}
	}

	if cfg.KeyRotationDir != "" && ed25519Cfg.Registry == nil {
		return nil, fmt.Errorf("KEY_ROTATION_DIR requires AUTHORIZED_KEYS")
	}

	// Missing authentication fails closed because the catch-all route proxies
	// the full Docker API. Local development requires an explicit opt-in.
	if authDisabled(verifier, ed25519Cfg) {
		if !cfg.AllowUnauthenticated {
			return nil, fmt.Errorf("no authentication configured: set TOKEN, TOKEN_HASH, or AUTHORIZED_KEYS; for local development only, set ALLOW_UNAUTHENTICATED=true")
		}
		if !config.IsLoopbackBind(cfg.BindAddress) && !cfg.AllowUnauthenticatedRemote {
			return nil, fmt.Errorf("refusing unauthenticated non-loopback bind %q: set authentication, bind to loopback, or additionally set ALLOW_UNAUTHENTICATED_REMOTE=true", cfg.BindAddress)
		}
		slog.Warn("no authentication configured: all requests will be accepted without credentials — set TOKEN, TOKEN_HASH, or AUTHORIZED_KEYS")
	}

	var metricsVerifier tokenVerifier
	if cfg.MetricsAuth != "" {
		if authDisabled(verifier, ed25519Cfg) {
			slog.Warn("PORTWING_METRICS_AUTH_FILE is set but authentication is off: every route is open, so the metrics credential is ignored")
		} else {
			metricsVerifier = newMetricsCredentialVerifier(cfg.MetricsAuth, verifier)
		}
	}

	// A shared secret on a plaintext listener that isn't loopback travels in the
	// clear, and Drydock refuses that pairing without DD_AGENT_ALLOW_INSECURE_SECRET.
	if verifier != nil && (cfg.TLSCert == "" || cfg.TLSKey == "") && !config.IsLoopbackBind(cfg.BindAddress) {
		slog.Warn("token authentication is enabled without TLS on a non-loopback address: the shared secret is sent in plaintext — set TLS_CERT and TLS_KEY, bind to loopback, or use AUTHORIZED_KEYS signing", "bindAddress", cfg.BindAddress)
	}

	// Set up enrollment handler if ENROLLMENT_TOKEN is configured.
	var enroller *auth.Enroller
	if cfg.EnrollmentToken != "" {
		if ed25519Cfg.Registry == nil {
			return nil, fmt.Errorf("ENROLLMENT_TOKEN requires AUTHORIZED_KEYS to be set")
		}
		enroller = auth.NewEnroller(cfg.EnrollmentToken, cfg.AuthorizedKeysFile, ed25519Cfg.Registry)
		enroller.OnResult = auditor.Enrollment
		if enroller.Armed() && (cfg.TLSCert == "" || cfg.TLSKey == "") {
			if cfg.AllowInsecureEnrollment {
				slog.Warn("enrollment is armed without TLS and ALLOW_INSECURE_ENROLLMENT=true: plaintext HTTP can expose the enrollment credential; use only for trusted local testing")
			} else {
				slog.Warn("enrollment is armed without TLS: plaintext enrollment will be refused; configure TLS_CERT and TLS_KEY or a TLS-terminating proxy in TRUSTED_PROXIES that overwrites X-Forwarded-Proto with https")
			}
		}
	}

	s := &Server{
		cfg:          cfg,
		dockerClient: dockerClient,
		adapter:      a,
		compose:      docker.NewComposeManagerWithLister(cfg.StacksDir, dockerClient.GetAPIVersion(), cfg.DockerSocket, dockerClient).WithVersionCheck(cfg.ComposeVersionCheck).WithSandbox(cfg.ComposeSandbox).WithSSHAgent(cfg.ComposeSSHAgent).WithTxnDir(docker.TxnStateDir(cfg.StateDir, cfg.StateDirExplicit)),
		collector:    metrics.NewDaemonCollector(dockerClient, cfg.SkipDFCollection),
		metrics:      metrics.NewRegistry(),
		rateLimiter:  NewRateLimiter(),
		verifier:     verifier,
		ed25519:      ed25519Cfg,
		enroller:     enroller,
		auditor:      auditor,
		startTime:    time.Now(),
		hupDone:      make(chan struct{}),
		handlerDone:  make(chan struct{}),
		hijackConns:  make(map[net.Conn]struct{}),
		streamSem:    newConcurrencyLimiter(cfg.MaxStreamSessions),
		execSem:      newConcurrencyLimiter(cfg.MaxExecSessions),
	}
	if dockerClient != nil && !cfg.SkipDFCollection {
		s.diskMetrics = metrics.NewDiskUsageCollector(dockerClient)
	}
	s.readonlyStreamSem = newConcurrencyLimiter(readonlyStreamShare(cfg.MaxStreamSessions))
	s.metricsVerifier = metricsVerifier
	s.pollCtx, s.pollCancel = context.WithCancel(context.Background())
	s.baseCtx, s.baseCancel = context.WithCancel(context.Background())
	s.hijackIdle = hijackHalfCloseIdle

	// Configure TLS if certs provided. The certificate and client CA are
	// served through per-handshake callbacks so SIGHUP can swap them.
	var tlsConfig *tls.Config
	if cfg.TLSCert != "" && cfg.TLSKey != "" {
		tlsCfg := &tls.Config{
			MinVersion: tls.VersionTLS12,
			CurvePreferences: []tls.CurveID{
				tls.X25519MLKEM768,
				tls.X25519,
				tls.CurveP256,
			},
			CipherSuites: []uint16{
				tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
				tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
				tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
				tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
				tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305,
				tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305,
			},
			// Spelled out so per-handshake clones keep HTTP/2 negotiation.
			NextProtos: []string{"h2", "http/1.1"},
		}
		s.tlsReload = newTLSReloader(cfg.TLSCert, cfg.TLSKey, cfg.TLSClientCA, tlsCfg, clientCAs)
		tlsCfg.GetCertificate = s.tlsReload.getCertificate
		if clientCAs != nil {
			tlsCfg.ClientCAs = clientCAs
			tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
			tlsCfg.GetConfigForClient = s.tlsReload.getConfigForClient
		}
		tlsConfig = tlsCfg
	}

	// Reload authorized_keys and the TLS certificate and client CA on SIGHUP so
	// they can be rotated without a restart. The nonce LRU is preserved across
	// reloads.
	if ed25519Cfg.Registry != nil || s.tlsReload != nil {
		reg := ed25519Cfg.Registry
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		s.hupCh = hup
		go func() {
			for {
				select {
				case <-s.hupDone:
					return
				case _, ok := <-hup:
					if !ok {
						return
					}
					if reg != nil {
						if err := reg.Load(); errors.Is(err, auth.ErrRotationStatePersist) {
							slog.Error("SIGHUP: authorized_keys reloaded but the rotation state was not saved", "error", err, "keys", reg.Len())
						} else if err != nil {
							slog.Error("SIGHUP: authorized_keys reload failed", "error", err)
						} else {
							slog.Info("SIGHUP: authorized_keys reloaded", "keys", reg.Len())
						}
					}
					s.reloadTLS()
				}
			}
		}()
	}

	// Zero (a Config built without Load) keeps the limiter's default pool;
	// Load turns a non-positive PREAUTH_BODY_BUDGET_BYTES into -1, which
	// disables it.
	s.rateLimiter.SetPreAuthBodyBudget(cfg.PreAuthBodyBudget)
	// An empty list parses to no networks, which trusts no proxy, the same as
	// never calling SetTrustedProxies.
	nets, err := ParseTrustedProxies(cfg.TrustedProxies)
	if err != nil {
		return nil, fmt.Errorf("parsing TRUSTED_PROXIES: %w", err)
	}
	s.rateLimiter.SetTrustedProxies(nets)
	if s.enroller != nil {
		s.enroller.ActorResolver = s.rateLimiter.clientIP
		// Counted before the audit ring sees the denial, which folds or drops
		// these under a flood, so the counter keeps the exact total.
		s.enroller.OnDenied = s.metrics.IncAuthFailure
	}

	allowlists, err := ops.ParseAllowlists(cfg)
	if err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	s.registerRoutes(mux)

	// The guard wraps the whole mux so it runs before authentication and
	// before any handler on every route, including exec/attach upgrades and
	// the MCP endpoint. Only panic recovery sits outside it. The Host check
	// applies only while authentication is off: with auth on, a rebinding page
	// cannot present the credential, so auth is the control.
	guard := ops.OriginGuard{
		Sources:   allowlists.Sources,
		Allow:     allowlists.Origins,
		CheckHost: authDisabled(s.verifier, s.ed25519),
		Hosts:     allowlists.Hosts,
		Auditor:   s.auditor,
		Requests:  s.metrics,
		Actor:     s.rateLimiter.clientIP,
	}
	if s.metrics != nil {
		guard.Denials = s.metrics
	}
	handler := RecoveryMiddleware(guard.Wrap(boundPreAuthBody(mux)))

	s.httpServer = &http.Server{
		Addr:    config.ListenAddress(cfg.BindAddress, cfg.Port),
		Handler: s.trackActiveHandler(handler),
		// Bound the request-header read to mitigate slow-header (Slowloris)
		// attacks. WriteTimeout is deliberately left zero so the streaming
		// endpoints (logs, events, stats, exec) are not cut off;
		// ReadHeaderTimeout covers only the header phase, IdleTimeout reaps
		// idle keep-alive connections.
		//
		// ReadTimeout bounds the whole pre-auth request read. net/http answers
		// an unsupported Expect header with 417 before Handler runs, and
		// boundPreAuthBody never sees it, yet net/http still drains the
		// declared body on close, with no deadline of its own. boundPreAuthBody
		// replaces this deadline for requests that reach it, and the auth
		// middleware clears it once a request is admitted, so authenticated
		// uploads and streams keep their unbounded semantics.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       authBodyReadDeadline,
		IdleTimeout:       120 * time.Second,
		// net/http answers "OPTIONS *" itself, before Handler runs, and reads
		// a declared body for it with no deadline. Route it through
		// boundPreAuthBody instead.
		DisableGeneralOptionsHandler: true,
		// BaseContext runs once, right after the listener binds, which is
		// the only hook stdlib gives us to learn the bound address without
		// owning the listener ourselves (see ListenAndServe below).
		BaseContext: func(ln net.Listener) context.Context {
			s.listenAddr.Store(ln.Addr())
			return s.baseCtx
		},
	}

	s.httpServer.TLSConfig = tlsConfig

	return s, nil
}

// registerRoutes wires up all HTTP endpoints. Routes requiring authentication
// are wrapped with the auth middleware.
func (s *Server) registerRoutes(mux *http.ServeMux) {
	// No auth required.
	mux.HandleFunc("GET /_portwing/health", s.handleHealth)
	mux.HandleFunc("GET /ready", s.handleHealth)
	mux.HandleFunc("GET /health", s.handleSimpleHealth)

	// Enrollment endpoint: reachable WITHOUT auth (it IS the bootstrap), but
	// rate-limited. Registered only when ENROLLMENT_TOKEN is configured.
	//
	// Registered WITHOUT a method prefix so this exact-path pattern also
	// catches non-POST methods: the bare pattern outranks the "/" catch-all
	// in ServeMux precedence (exact path beats subtree wildcard), so a
	// wrong-method request lands here instead of falling through to the
	// Docker proxy. Enroller.ServeHTTP already replies 405 for non-POST.
	if s.enroller != nil {
		enrollHandler := s.rateLimiter.rateLimitOnly(s.enrollmentTransport(s.enroller), s.metrics)
		mux.Handle("/api/portwing/enroll", enrollHandler)
	}

	// Auth required - wrap with audit-aware auth middleware (with Ed25519 support).
	// Every response behind it, denials included, is marked no-store: the
	// credentials travel in custom headers, which a shared cache doesn't treat
	// as making a response private the way it does for Authorization.
	authWrapWith := func(v tokenVerifier, h http.HandlerFunc) http.Handler {
		return noStoreResponses(s.rateLimiter.AuthMiddlewareWithEd25519(v, s.ed25519, s.auditor, s.metrics, http.HandlerFunc(h)))
	}
	authWrap := func(h http.HandlerFunc) http.Handler {
		return authWrapWith(s.verifier, h)
	}
	// The read-only metrics credential is accepted on GET and HEAD /metrics (the
	// "GET /metrics" pattern serves both) and nowhere else, so
	// /_portwing/metrics and every other route stay on authWrap.
	metricsAuthWrap := authWrap
	if s.metricsVerifier != nil {
		metricsAuthWrap = func(h http.HandlerFunc) http.Handler {
			return authWrapWith(s.metricsVerifier, h)
		}
	}

	mux.Handle("GET /_portwing/info", authWrap(s.handleInfo))
	mux.Handle("/_portwing/auth/rotation", authWrap(s.handleKeyRotation))
	mux.Handle("/_portwing/auth/rotation/", authWrap(s.handleKeyRotation))
	mux.Handle("POST /_portwing/compose", authWrap(s.handleCompose))
	mux.Handle("GET /_portwing/metrics", authWrap(s.handleMetrics))
	mux.Handle("GET /metrics", metricsAuthWrap(s.handleMetrics))
	mux.Handle("GET /_portwing/audit", authWrap(s.handleAudit))
	mux.Handle("GET /_portwing/audit/export", authWrap(s.handleAuditExport))
	mcpHandler := authWrap(func(w http.ResponseWriter, r *http.Request) {
		mcp.NewHandler(s.dockerClient, s.collector).ServeHTTP(w, r)
	})
	// Registered WITHOUT a method prefix (see the enroll route above for
	// why): mcp.Handler.ServeHTTP already dispatches POST to the JSON-RPC
	// handler and replies 405 for every other method, but that method
	// switch was dead code while only "POST /_portwing/mcp" was registered,
	// letting the "/" catch-all serve wrong-method requests instead.
	mux.Handle("/_portwing/mcp", mcpHandler)

	// Adapter-specific routes. Long-lived adapter streams (SSE, follow-mode
	// log tails) share s.streamSem with the Docker-proxy streaming path
	// (SPEC 7.3) rather than getting their own limiter: Go 1.22+ ServeMux
	// dispatches each request to exactly one handler, so an adapter route
	// never also reaches handleDockerProxy and a single request can never be
	// admitted twice.
	admitStream := adapter.StreamAdmitter(func() (func(), bool) {
		if !s.streamSem.acquire() {
			return nil, false
		}
		return s.streamSem.release, true
	})
	s.adapter.RegisterRoutes(mux, authWrap, admitStream)

	// Docker API proxy - catch-all (must be last).
	mux.Handle("/", authWrap(s.handleDockerProxy))
}

// noStoreResponses sets Cache-Control: no-store before the wrapped handler
// runs, so authentication denials and handler output both carry it.
func noStoreResponses(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// handleHealth returns readiness including Docker connectivity. It is exposed
// at both the compatibility path /_portwing/health and the explicit /ready.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength != 0 {
		rejectUnadmitted(w, r, "health requests must not have a body", http.StatusBadRequest)
		return
	}
	err := s.readiness.Check(r.Context(), s.dockerClient.Ping)

	status := "healthy"
	dockerStatus := "connected"
	httpStatus := http.StatusOK
	if err != nil {
		status = "unhealthy"
		dockerStatus = "disconnected"
		httpStatus = http.StatusServiceUnavailable
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	_ = json.NewEncoder(w).Encode(protocol.HealthResponse{
		Status:        status,
		Live:          true,
		Ready:         err == nil,
		Mode:          "standard",
		Version:       protocol.AgentVersion,
		UptimeSeconds: elapsedSeconds(s.startTime),
		Docker:        dockerStatus,
		Controller:    "not_applicable",
	})
}

// handleSimpleHealth reports process liveness without probing dependencies.
func (s *Server) handleSimpleHealth(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength != 0 {
		rejectUnadmitted(w, r, "health requests must not have a body", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(protocol.HealthResponse{
		Status:        "ok",
		Live:          true,
		Ready:         false,
		Mode:          "standard",
		Version:       protocol.AgentVersion,
		UptimeSeconds: elapsedSeconds(s.startTime),
		Docker:        "unknown",
		Controller:    "not_applicable",
	})
}

func elapsedSeconds(start time.Time) float64 {
	if start.IsZero() {
		return 0
	}
	return time.Since(start).Seconds()
}

// handleInfo returns agent metadata.
func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	dockerVersion, err := s.dockerClient.GetVersion(ctx)
	if err != nil {
		dockerVersion = "unknown"
	}

	hostname, _ := os.Hostname()

	capabilities := protocol.WithoutCapabilities(
		protocol.MergeCapabilities(protocol.StandardCapabilities(), s.adapter.Capabilities()),
		s.cfg.DisabledCapabilities()...)

	info := map[string]any{
		"version":       protocol.AgentVersion,
		"dockerVersion": dockerVersion,
		"mode":          "standard",
		"uptime":        time.Since(s.startTime).String(),
		"hostname":      hostname,
		"agentId":       s.cfg.AgentID,
		"agentName":     s.cfg.AgentName,
		"capabilities":  capabilities,
		"v3":            s.cfg.SignatureV3Unavailable == "",
	}
	if hr, ok := s.compose.(interface{ HostInfo() docker.ComposeHost }); ok && !s.cfg.DisableCompose {
		info["compose"] = hr.HostInfo()
	}
	if s.cfg.SignatureV3Unavailable != "" {
		info["v3Reason"] = s.cfg.SignatureV3Unavailable
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(info)
}

// composeExecutor runs compose requests; *docker.ComposeManager in production.
type composeExecutor interface {
	Execute(ctx context.Context, req docker.ComposeRequest) (*docker.ComposeResponse, error)
}

// handleCompose dispatches Docker Compose operations.
func (s *Server) handleCompose(w http.ResponseWriter, r *http.Request) {
	actor := s.rateLimiter.clientIP(r)

	if s.cfg != nil && s.cfg.DisableCompose {
		s.auditor.ComposeOp(actor, "", "", audit.OutcomeDenied, auditKeyID(r), audit.WithReason(audit.ReasonCapabilityDisabled))
		markDenied(w, audit.ReasonCapabilityDisabled)
		writeCapabilityDisabled(w, protocol.CapCompose)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
	var req docker.ComposeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid request: %v", err), http.StatusBadRequest)
		return
	}

	resp, err := s.compose.Execute(r.Context(), req)
	if err != nil {
		s.auditor.ComposeOp(actor, req.Operation, req.StackName, audit.OutcomeError, auditKeyID(r), audit.WithStackDir(req.EffectiveStackDir()))
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	outcome := audit.OutcomeAllowed
	if resp.Cancelled {
		outcome = audit.OutcomeCancelled
	} else if !resp.Success {
		outcome = audit.OutcomeError
	}
	opts := []audit.Option{auditKeyID(r), audit.WithStackDir(req.EffectiveStackDir())}
	if resp.LabelMode {
		opts = append(opts, audit.WithReason(audit.ReasonLabelMode))
	}
	s.auditor.ComposeOp(actor, req.Operation, req.StackName, outcome, opts...)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleDockerProxy is the transparent Docker API proxy. It forwards requests
// to the local Docker daemon, handling both regular and streaming responses.
func (s *Server) handleDockerProxy(w http.ResponseWriter, r *http.Request) {
	// Portwing serves the Docker-compatible API only. Podman's native libpod
	// routes (exec, attach, events, logs) would bypass the exec and stream
	// gates below, which recognise Docker-shaped paths, so they are refused
	// before any of them runs. A readonly key never gets this far: its
	// allowlist in authMiddleware has no libpod route.
	if docker.IsLibpodRoute(r.URL.Path) {
		s.refuseLibpod(w, r)
		return
	}

	// DISABLE_EXEC refuses every exec and attach route before the hijack,
	// slot and forwarding logic below sees it. The path is the decoded
	// URL.Path with the daemon's optional version prefix handled, the same
	// form the exec classifiers use.
	if s.cfg != nil && s.cfg.DisableExec && docker.IsExecRoute(r.URL.Path) {
		s.refuseExec(w, r)
		return
	}

	// Determine if this is a streaming endpoint.
	isStream := docker.IsStreamingRequest(r.Method, r.URL.RequestURI())

	// Docker exec and attach upgrade requests need a bidirectional raw
	// connection. The regular HTTP transport cannot proxy the upgraded stream.
	if isDockerHijackPath(r.URL.Path) && isWebSocketUpgrade(r) {
		s.handleDockerHijack(w, r)
		return
	}

	// An exec start (the daemon routes only POST there) that carries no upgrade (docker exec -d sends {"Detach":true},
	// and an attached start without Upgrade is still hijacked by the daemon) is
	// audited and bounded exactly like an upgraded one. The decision uses only
	// the route, never the body: the slot is held until the daemon's response
	// has been forwarded, which for a detached start is immediate and for an
	// attached one is the life of the stream.
	if r.Method == http.MethodPost && isExecStartPath(r.URL.Path) {
		if !s.acquireExecSlot(w, r) {
			return
		}
		defer s.execSem.release()
	} else if isStream {
		// Bound concurrent streams (SPEC 7.3). Checked after the hijack branch so
		// an upgraded exec takes an exec slot rather than one of each, and only
		// for streaming paths so a short proxied request is never turned away.
		// A readonly key is bounded by its own share first, so it is refused
		// before it can take a slot a full-role caller needs.
		if isReadonly(r) {
			if !s.readonlyStreamSem.acquire() {
				slog.Warn("readonly concurrent stream limit reached, rejecting", "max", s.readonlyStreamSem.limit())
				http.Error(w, "agent busy: too many concurrent streams", http.StatusServiceUnavailable)
				return
			}
			defer s.readonlyStreamSem.release()
		}
		if !s.streamSem.acquire() {
			slog.Warn("concurrent stream limit reached, rejecting", "max", s.streamSem.limit())
			http.Error(w, "agent busy: too many concurrent streams", http.StatusServiceUnavailable)
			return
		}
		defer s.streamSem.release()
	}

	// Build Docker API request.
	proxyReq, err := newDockerProxyRequest(r, r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Copy headers (strip hop-by-hop), then strip Portwing's own auth headers
	// so they are never forwarded to the Docker socket.
	copyHeaders(proxyReq.Header, r.Header)
	stripPortwingAuthHeaders(proxyReq.Header)

	// A readonly key never sees Config.Env. The document is rewritten below, so
	// the daemon is asked for an uncompressed body to rewrite.
	redact := isReadonly(r) && bearsEnv(r.Method, r.URL.Path)
	if redact {
		proxyReq.Header.Del("Accept-Encoding")
	}

	var resp *http.Response
	deadlineExplicit := false
	if isStream {
		resp, err = s.dockerClient.DoStreamRaw(proxyReq)
	} else {
		var deadline time.Duration
		deadline, deadlineExplicit = s.dockerDeadline(r)
		resp, err = s.dockerClient.DoRawWithDeadline(proxyReq, deadline)
	}
	if err != nil {
		writeProxyError(w, err, deadlineExplicit)
		return
	}
	defer resp.Body.Close()

	if redact && resp.StatusCode == http.StatusOK {
		s.writeRedactedInspect(w, resp, deadlineExplicit)
		return
	}

	// A non-stream response is held back until its first body byte arrives, so
	// a daemon that sends headers and then stalls past the deadline can still be
	// answered with the coded 504 instead of a committed 200.
	var first []byte
	buf := pool.GetStreamBuffer()
	defer pool.PutStreamBuffer(buf)
	if !isStream {
		first, err = readFirstChunk(resp.Body, buf)
		if err != nil {
			writeProxyError(w, err, deadlineExplicit)
			return
		}
	}

	// Copy response headers.
	copyHeaders(w.Header(), resp.Header)
	// Docker's own cache directives never apply to a protected response.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)

	// Stream or copy body.
	if isStream {
		if err := s.streamResponse(w, resp.Body, buf); err != nil {
			panic(http.ErrAbortHandler)
		}
	} else {
		if !copyProxyBody(w, resp.Body, first, buf) {
			// The status is already committed, so a failed or timed-out daemon
			// read can't become a coded error. Abort the connection so the caller
			// sees a failure rather than a truncated success.
			panic(http.ErrAbortHandler)
		}
	}
}

// writeRedactedInspect forwards a 200 inspect response with its env stripped.
// It fails closed with a 502 when the body can't be rewritten, never forwarding
// the original.
func (s *Server) writeRedactedInspect(w http.ResponseWriter, resp *http.Response, deadlineExplicit bool) {
	var body []byte
	var err error
	if resp.Header.Get("Content-Encoding") != "" {
		err = fmt.Errorf("%w: unexpected Content-Encoding", errRedactBody)
	} else {
		body, err = redactEnvSized(resp.Body, resp.ContentLength)
	}
	if err != nil {
		slog.Warn("readonly inspect response not forwarded", "error", err)
		// A daemon that stalls after its headers is the same timeout a full
		// key gets, with the same code. Anything else stays a plain 502.
		if _, timedOut := docker.AsTimeout(err); timedOut {
			writeProxyError(w, err, deadlineExplicit)
			return
		}
		http.Error(w, "inspect response could not be redacted", http.StatusBadGateway)
		return
	}
	copyHeaders(w.Header(), resp.Header)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(resp.StatusCode)
	// #nosec G705 -- body is the Docker daemon's JSON inspect response with Env redacted, served with the daemon's own Content-Type to an authenticated API client, the same bytes the plain proxy path streams.
	_, _ = w.Write(body)
}

// dockerDeadline resolves the deadline for a non-stream proxied request from
// the Standard-mode hint header and the auto-deadline rules.
func (s *Server) dockerDeadline(r *http.Request) (time.Duration, bool) {
	hintMs, haveHint := docker.ParseTimeoutHeader(r.Header.Get(protocol.RequestTimeoutHeader))
	return docker.RequestDeadline(r.Method, r.URL.RequestURI(), hintMs, haveHint, s.dockerClient.DefaultTimeout())
}

// writeProxyError answers a failed Docker round trip. A coded 504 goes only to
// a caller that sent the hint or hit an auto-deadline route; a plain
// default-timeout request keeps its 502.
func writeProxyError(w http.ResponseWriter, err error, deadlineExplicit bool) {
	if _, timedOut := docker.AsTimeout(err); timedOut && deadlineExplicit {
		w.Header().Set(protocol.CodeHeader, protocol.ErrorCodeRequestTimeout)
		http.Error(w, err.Error(), http.StatusGatewayTimeout)
		return
	}
	http.Error(w, err.Error(), http.StatusBadGateway)
}

// readFirstChunk reads up to len(buf) bytes so the caller can fail cleanly
// before any header is written. A clean EOF with no bytes is an empty body, not
// an error. The returned slice aliases buf.
func readFirstChunk(body io.Reader, buf []byte) ([]byte, error) {
	for {
		n, err := body.Read(buf)
		if n > 0 {
			return buf[:n], nil
		}
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// copyProxyBody writes first and then the rest of body to w. It reports false
// when the daemon side failed mid-body; a failed client write is a dropped
// connection and is not reported. buf is scratch space for the copy loop; first
// may alias it, which is safe because first is written before the first reuse.
func copyProxyBody(w io.Writer, body io.Reader, first, buf []byte) bool {
	if len(first) > 0 {
		if _, err := w.Write(first); err != nil {
			return true
		}
	}
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return true
			}
		}
		if errors.Is(err, io.EOF) {
			return true
		}
		if err != nil {
			return false
		}
	}
}

// newDockerProxyRequest builds the outbound Docker request for r. The URL is
// assembled from r's own parsed parts and assigned directly. Rendering it to a
// string and parsing it again would read a '#' in the query as a fragment and
// drop everything after it, so the daemon would see a different query (for
// example without a "stream=0" that Portwing classified on) than the one
// Portwing acted on.
func newDockerProxyRequest(r *http.Request, body io.Reader) (*http.Request, error) {
	// #nosec G704 -- URL is fixed to localhost for the Docker socket proxy; only the path and query come from the request.
	proxyReq, err := http.NewRequestWithContext(r.Context(), r.Method, "http://localhost", body)
	if err != nil {
		return nil, err
	}
	proxyReq.URL = &url.URL{
		Scheme:     "http",
		Host:       "localhost",
		Path:       r.URL.Path,
		RawPath:    r.URL.RawPath,
		RawQuery:   r.URL.RawQuery,
		ForceQuery: r.URL.ForceQuery,
	}
	return proxyReq, nil
}

// handleExecHijack retains the exec-specific entry point used by focused tests.
// Actual routing for exec and attach upgrades goes through handleDockerHijack.
func (s *Server) handleExecHijack(w http.ResponseWriter, r *http.Request) {
	s.handleDockerHijack(w, r)
}

// handleDockerHijack proxies an upgraded Docker exec or attach request over a
// raw Unix socket connection. Bytes already buffered by net/http after the
// request are relayed through clientBuf once the upgrade succeeds.
func (s *Server) handleDockerHijack(w http.ResponseWriter, r *http.Request) {
	// Bound concurrent exec/attach sessions (SPEC 7.3) before the body read and
	// the hijack, so a rejected session costs nothing and can still be answered
	// with a normal HTTP response. An exec start is audited with the outcome of
	// this decision.
	if !s.acquireExecSlot(w, r) {
		return
	}
	defer s.execSem.release()

	var body []byte
	if r.Body != nil {
		var err error
		body, err = io.ReadAll(io.LimitReader(r.Body, maxHijackBodyBytes+1))
		if err != nil {
			http.Error(w, fmt.Sprintf("reading upgrade request body: %v", err), http.StatusBadRequest)
			return
		}
	}
	if len(body) > maxHijackBodyBytes {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}

	clientConn, clientBuf, err := hj.Hijack()
	if err != nil {
		http.Error(w, fmt.Sprintf("hijack failed: %v", err), http.StatusInternalServerError)
		return
	}
	if !s.trackHijackedConnection(clientConn) {
		return
	}
	defer s.untrackHijackedConnection(clientConn)

	var dockerConn net.Conn
	var closeOnce sync.Once
	closeConnections := func() {
		closeOnce.Do(func() {
			_ = clientConn.Close()
			if dockerConn != nil {
				_ = dockerConn.Close()
			}
		})
	}
	defer closeConnections()

	// Connect to Docker daemon.
	handshakeTimeout := hijackHandshakeTimeout
	dialer := s.dockerDialer
	if dialer == nil {
		dialer = func(network, addr string) (net.Conn, error) {
			return net.DialTimeout(network, addr, handshakeTimeout)
		}
	}
	dockerConn, err = dialer("unix", s.dockerClient.GetSocketPath())
	if err != nil {
		// Best-effort 502 write; client may have already gone.
		failHijack(w, clientConn)
		return
	}
	if !s.trackHijackedConnection(dockerConn) {
		return
	}
	defer s.untrackHijackedConnection(dockerConn)

	// Rebuild the request so Portwing credentials and unrelated hop-by-hop
	// headers cannot reach Docker. Preserve the requested upgrade protocol and
	// end-to-end Docker headers, consume Expect after buffering the body, and
	// derive Content-Length from the bounded body read above.
	proxyReq, err := newDockerProxyRequest(r, bytes.NewReader(body))
	if err != nil {
		failHijack(w, clientConn)
		return
	}
	copyHeaders(proxyReq.Header, r.Header)
	stripPortwingAuthHeaders(proxyReq.Header)
	proxyReq.Header.Del("Content-Length")
	proxyReq.Header.Del("Expect")
	proxyReq.Header.Set("Connection", "Upgrade")
	upgrade := r.Header.Get("Upgrade")
	if upgrade == "" {
		upgrade = "tcp"
	}
	proxyReq.Header.Set("Upgrade", upgrade)

	// Bound the handshake with the same primitive docker.Client.StartExec uses:
	// a daemon that accepts the connection and never answers would otherwise
	// pin the exec slot and both connections until the controller gives up.
	resp, dockerBuf, err := docker.UpgradeHandshake(dockerConn, time.Now().Add(handshakeTimeout), func(w io.Writer) error {
		return proxyReq.Write(w)
	}, proxyReq)
	if err != nil {
		failHijack(w, clientConn)
		return
	}
	// The handshake is done; keep the deadline off a non-101 body and the relay.
	if err := dockerConn.SetDeadline(time.Time{}); err != nil {
		failHijack(w, clientConn)
		return
	}

	// Forward the response status to the client.
	noteHijackStatus(w, resp.StatusCode)
	resp.Header.Set("Cache-Control", "no-store")
	if err := resp.Write(clientConn); err != nil {
		return
	}

	if resp.StatusCode != http.StatusSwitchingProtocols {
		return
	}

	// Bidirectional proxy; io.Copy errors just mean one side closed.
	//
	// A controller FIN reads the same as a stdin half-close, so after it Docker
	// is only CloseWrite'd and its output keeps relaying. To keep a dropped
	// controller from pinning the Docker connection forever, Docker's read side
	// gets an idle deadline from then on: hijackHalfCloseIdle without a byte
	// from Docker closes both ends, and any output resets it. Tradeoff: a client
	// that half-closes stdin and then waits longer than that in silence for
	// output is disconnected.
	var wg sync.WaitGroup
	wg.Add(2)

	var halfClosed atomic.Bool
	idle := s.hijackIdle
	if idle <= 0 {
		idle = defaultHijackHalfCloseIdle
	}

	go func() {
		defer wg.Done()
		if _, err := io.Copy(dockerConn, clientBuf); err != nil {
			closeConnections()
			return
		}
		closeWriter, ok := dockerConn.(interface{ CloseWrite() error })
		if !ok {
			closeConnections()
			return
		}
		if err := closeWriter.CloseWrite(); err != nil {
			closeConnections()
			return
		}
		halfClosed.Store(true)
		_ = dockerConn.SetReadDeadline(time.Now().Add(idle))
	}()

	go func() {
		defer wg.Done()
		_, _ = io.Copy(clientConn, &idleDrainReader{
			r:      dockerBuf,
			conn:   dockerConn,
			idle:   idle,
			active: &halfClosed,
		})
		closeConnections()
	}()

	wg.Wait()
}

// hijackHalfCloseIdle bounds how long a hijacked session stays open with no
// Docker output once the controller has closed its sending side. A package
// variable so tests can shorten it; NewServer reads it once.
var hijackHalfCloseIdle = defaultHijackHalfCloseIdle

const defaultHijackHalfCloseIdle = 30 * time.Second

// hijackHandshakeTimeout bounds the dial and the wait for Docker's response
// to a hijack request. A package variable so tests can shorten it.
var hijackHandshakeTimeout = defaultHijackHandshakeTimeout

const defaultHijackHandshakeTimeout = 30 * time.Second

// idleDrainReader re-arms conn's read deadline after every read that returns
// data, once active is set, so the idle window restarts on each Docker output.
type idleDrainReader struct {
	r      io.Reader
	conn   net.Conn
	idle   time.Duration
	active *atomic.Bool
}

func (d *idleDrainReader) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	if n > 0 && d.active.Load() {
		_ = d.conn.SetReadDeadline(time.Now().Add(d.idle))
	}
	return n, err
}

// failHijack answers a hijacked connection with a 502 and records it as the
// request's status, so the api_request record for the exec reads 502.
func failHijack(w http.ResponseWriter, clientConn net.Conn) {
	noteHijackStatus(w, http.StatusBadGateway)
	// Raw write, so the no-store marking authenticated responses carry has to be
	// repeated here.
	_, _ = clientConn.Write([]byte("HTTP/1.1 502 Bad Gateway\r\nCache-Control: no-store\r\n\r\n"))
}

// noteHijackStatus sets the status the audit middleware records for a hijacked
// request, whose status line is written straight to the connection and so never
// passes through WriteHeader. A successful upgrade (101) keeps the recorded
// default, as it always has.
func noteHijackStatus(w http.ResponseWriter, code int) {
	if code == http.StatusSwitchingProtocols {
		return
	}
	if rec, ok := w.(*statusRecorder); ok {
		rec.code = code
	}
}

// refuseExec answers 403 for a request DISABLE_EXEC turned away and audits it
// with the capability_disabled reason: the request's api_request record says
// denied, and an exec start also gets an exec_start record.
func (s *Server) refuseExec(w http.ResponseWriter, r *http.Request) {
	actor := s.rateLimiter.clientIP(r)
	marked := markDenied(w, audit.ReasonCapabilityDisabled)
	if isExecStartPath(r.URL.Path) {
		execID := strings.TrimSuffix(strings.TrimPrefix(docker.StripAPIVersion(r.URL.Path), "/exec/"), "/start")
		s.auditor.ExecStart(actor, r.URL.Path, execID, audit.OutcomeDenied, auditKeyID(r), audit.WithReason(audit.ReasonCapabilityDisabled))
	} else if !marked {
		s.auditor.APIRequest(actor, r.Method, r.URL.Path, audit.OutcomeDenied, http.StatusForbidden, 0, auditKeyID(r), audit.WithReason(audit.ReasonCapabilityDisabled))
	}
	writeCapabilityDisabled(w, protocol.CapExec)
}

// refuseLibpod answers 403 for a request to Podman's native libpod API and
// audits it as a denied api_request with the unsupported_api reason.
func (s *Server) refuseLibpod(w http.ResponseWriter, r *http.Request) {
	if !markDenied(w, audit.ReasonUnsupportedAPI) {
		actor := s.rateLimiter.clientIP(r)
		s.auditor.APIRequest(actor, r.Method, r.URL.Path, audit.OutcomeDenied, http.StatusForbidden, 0, auditKeyID(r), audit.WithReason(audit.ReasonUnsupportedAPI))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"message": "the libpod API is not served; only the Docker-compatible API is available",
		"code":    protocol.ErrorCodeUnsupportedAPI,
	})
}

// writeCapabilityDisabled writes the 403 JSON body for a switched-off capability.
func writeCapabilityDisabled(w http.ResponseWriter, capability string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"message":    capability + " is disabled on this agent",
		"code":       protocol.ErrorCodeCapabilityDisabled,
		"capability": capability,
	})
}

// auditExecStart records an exec start for r, whose path is an exec start route,
// with the outcome of its admission decision.
func (s *Server) auditExecStart(r *http.Request, admitted bool) {
	execID := strings.TrimSuffix(strings.TrimPrefix(docker.StripAPIVersion(r.URL.Path), "/exec/"), "/start")
	s.auditor.ExecStart(s.rateLimiter.clientIP(r), r.URL.Path, execID, audit.ExecOutcome(admitted), auditKeyID(r))
}

// acquireExecSlot takes an exec session slot, or answers 503 and returns false
// when the limit is reached. The caller releases s.execSem on true. A request
// on an exec start route is audited once, with the admission result, before
// the refusal is written or anything is forwarded.
func (s *Server) acquireExecSlot(w http.ResponseWriter, r *http.Request) bool {
	admitted := s.execSem.acquire()
	if isExecStartPath(r.URL.Path) {
		s.auditExecStart(r, admitted)
	}
	if !admitted {
		slog.Warn("exec session limit reached, rejecting", "max", s.execSem.limit())
		http.Error(w, "agent busy: exec session limit reached", http.StatusServiceUnavailable)
		return false
	}
	return true
}

func isDockerHijackPath(path string) bool {
	return docker.IsHijackRoute(path)
}

func isExecStartPath(path string) bool {
	return isDockerResourceAction(path, "exec", "start")
}

// isDockerResourceAction reports whether path, as the daemon would route it,
// is /{resource}/{name}/{action} under an optional API version prefix. The name
// may contain slashes, as it does in the daemon's route. The path must be the
// decoded URL.Path.
func isDockerResourceAction(path, resource, action string) bool {
	return docker.IsResourceRoute(path, resource, action)
}

// isWebSocketUpgrade checks if the request is a WebSocket upgrade request.
func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		strings.EqualFold(r.Header.Get("Upgrade"), "tcp") ||
		strings.EqualFold(r.Header.Get("Connection"), "Upgrade")
}

// copyHeaders copies headers from src to dst, stripping hop-by-hop headers.
func copyHeaders(dst, src http.Header) {
	connectionHeaders := make(map[string]bool)
	for _, value := range src.Values("Connection") {
		for name := range strings.SplitSeq(value, ",") {
			name = http.CanonicalHeaderKey(strings.TrimSpace(name))
			if name != "" {
				connectionHeaders[name] = true
			}
		}
	}
	for key, values := range src {
		canonicalKey := http.CanonicalHeaderKey(key)
		if hopByHopHeaders[canonicalKey] || connectionHeaders[canonicalKey] {
			continue
		}
		for _, v := range values {
			dst.Add(key, v)
		}
	}
}

// streamResponse copies from body to the ResponseWriter, flushing after each
// read for streaming endpoints.
func (s *Server) streamResponse(w http.ResponseWriter, body io.Reader, buf []byte) error {
	flusher, canFlush := w.(http.Flusher)

	for {
		n, err := body.Read(buf)
		if n > 0 {
			// Write to ResponseWriter: errors indicate a dropped client connection.
			written, writeErr := w.Write(buf[:n])
			if writeErr != nil {
				return writeErr
			}
			if written != n {
				return io.ErrShortWrite
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func (s *Server) trackActiveHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handlerWG.Add(1)
		defer s.handlerWG.Done()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) trackHijackedConnection(conn net.Conn) bool {
	s.hijackMu.Lock()
	defer s.hijackMu.Unlock()
	if s.shuttingDown {
		_ = conn.Close()
		return false
	}
	if s.hijackConns == nil {
		s.hijackConns = make(map[net.Conn]struct{})
	}
	s.hijackConns[conn] = struct{}{}
	return true
}

func (s *Server) untrackHijackedConnection(conn net.Conn) {
	s.hijackMu.Lock()
	delete(s.hijackConns, conn)
	s.hijackMu.Unlock()
}

func (s *Server) closeHijackedConnections() {
	s.hijackMu.Lock()
	s.shuttingDown = true
	connections := make([]net.Conn, 0, len(s.hijackConns))
	for conn := range s.hijackConns {
		connections = append(connections, conn)
	}
	s.hijackMu.Unlock()
	for _, conn := range connections {
		_ = conn.Close()
	}
}

func (s *Server) waitForActiveHandlers(ctx context.Context) error {
	if s.handlerDone == nil {
		return nil
	}
	s.handlerWait.Do(func() {
		go func() {
			s.handlerWG.Wait()
			close(s.handlerDone)
		}()
	})
	select {
	case <-s.handlerDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// reloadTLS re-reads TLS_CERT, TLS_KEY and TLS_CLIENT_CA. Invalid material is
// refused as a whole and the previous material keeps serving.
func (s *Server) reloadTLS() {
	if s.tlsReload == nil {
		return
	}
	if err := s.tlsReload.reload(); err != nil {
		slog.Error("SIGHUP: TLS reload failed, keeping the previous certificate and client CA", "error", err)
		s.auditor.TLSReload(audit.OutcomeError, err.Error())
		return
	}
	slog.Info("SIGHUP: TLS certificate and client CA reloaded")
	s.auditor.TLSReload(audit.OutcomeAllowed, "")
}

// ListenAndServe starts the HTTP server. It launches background container
// polling and uses TLS if certificates are configured.
func (s *Server) ListenAndServe() error {
	if endpoint := s.cfg.OTLPMetricsEndpoint; endpoint != "" {
		stopExport := metrics.StartOTLP(s.pollCtx, endpoint, s.startTime, protocol.AgentVersion, s.metrics)
		defer stopExport()
	}
	go s.pollContainers(s.pollCtx)
	go s.forwardContainerEvents(s.pollCtx)

	if s.cfg.TLSCert != "" && s.cfg.TLSKey != "" {
		// Load the pair now so a bad one fails startup. Certificates come
		// from the TLSConfig callbacks, hence the empty file arguments.
		if err := s.tlsReload.reload(); err != nil {
			return err
		}
		return s.httpServer.ListenAndServeTLS("", "")
	}
	return s.httpServer.ListenAndServe()
}

// Addr returns the address ListenAndServe bound, or nil if it hasn't bound
// one yet. It exists so callers — tests, chiefly, using an OS-assigned port
// ("0") — can discover the real listening address instead of guessing it or
// racing a separate bind/close/rebind.
func (s *Server) Addr() net.Addr {
	addr, _ := s.listenAddr.Load().(net.Addr)
	return addr
}

// Shutdown gracefully shuts down the HTTP server and stops background goroutines.
func (s *Server) Shutdown(ctx context.Context) error {
	s.shutdownOnce.Do(func() {
		// Stop the pollContainers goroutine.
		if s.pollCancel != nil {
			s.pollCancel()
		}

		// End long-lived streams so http.Server.Shutdown isn't held to its
		// deadline by an open SSE, follow-log or event stream.
		if s.baseCancel != nil {
			s.baseCancel()
		}

		// Stop the SIGHUP reload goroutine.
		if s.hupCh != nil {
			signal.Stop(s.hupCh)
		}
		if s.hupDone != nil {
			select {
			case <-s.hupDone:
			default:
				close(s.hupDone)
			}
		}

		// Stop the rate limiter cleanup goroutine.
		s.rateLimiter.Stop()

		// Stop the nonce LRU cleanup goroutine.
		if s.ed25519.Nonces != nil {
			s.ed25519.Nonces.Close()
			// Persist what was accepted up to the signal, even if the drain
			// below times out.
			s.flushReplayMarks()
		}

		// net/http stops tracking a connection once a handler hijacks it, so
		// close Docker exec/attach relays explicitly before waiting for the
		// middleware to emit its final audit record.
		s.closeHijackedConnections()
	})

	// A context-bounded failure means active handlers may still emit their final
	// records. Keep the sink open so a later successful Shutdown can drain those
	// handlers and close it exactly once.
	err := s.httpServer.Shutdown(ctx)
	if err != nil {
		return err
	}
	if err := s.waitForActiveHandlers(ctx); err != nil {
		return err
	}
	// Requests accepted while draining.
	s.flushReplayMarks()
	s.auditCloseOnce.Do(s.auditor.Close)
	return nil
}

// flushReplayMarks persists the replay marks. A failure is logged, never
// returned: shutdown must not fail for it.
func (s *Server) flushReplayMarks() {
	if s.ed25519.Nonces == nil {
		return
	}
	if err := s.ed25519.Nonces.FlushReplayMarks(); err != nil {
		slog.Warn("could not persist replay marks at shutdown", "error", err)
	}
}

// forwardContainerEvents streams raw Docker container events to the adapter for
// the lifetime of ctx. An adapter that doesn't forward events still gets a
// counting-only consumer, so portwing_container_events_total moves from agent
// start whether or not a client is subscribed. RunContainerEvents does the
// counting, once per event, for both kinds of adapter.
func (s *Server) forwardContainerEvents(ctx context.Context) {
	subscribe := s.eventSubscribe
	if subscribe == nil {
		if s.dockerClient == nil {
			return
		}
		subscribe = adapter.DockerEventSubscriber(s.dockerClient)
	}
	handle := func(docker.DockerEvent) {}
	if fw, ok := s.adapter.(adapter.ContainerEventAdapter); ok {
		handle = func(ev docker.DockerEvent) { fw.OnDockerEvent(ctx, nil, ev) }
	}
	adapter.RunContainerEvents(ctx, subscribe, s.healthHints.Watch(s.adapter, handle))
}

// pollContainers periodically refreshes the container inventory via the
// adapter, and early when a container's health changes, and lets the adapter
// broadcast changes. It exits when ctx is cancelled.
func (s *Server) pollContainers(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	// Build the initial inventory and immediately publish its diff. Waiting for
	// the first ticker would leave already-connected standard-mode clients with
	// the empty startup snapshot for an entire poll interval.
	added, updated, removed, err := s.adapter.RefreshContainers(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("initial container inventory failed", "error", err)
		}
	} else if ctx.Err() != nil {
		return
	} else if err := s.adapter.OnContainerRefresh(ctx, nil, added, updated, removed); err != nil {
		if ctx.Err() == nil {
			slog.Error("initial container refresh notify failed", "error", err)
		}
	}

	interval := s.adapter.PollInterval()
	if interval <= 0 {
		interval = s.cfg.DDPollInterval
	}

	poller := adapter.InventoryPoller{
		Interval: time.Duration(interval) * time.Second,
		Hints:    s.healthHints.C(),
		Refresh: func(ctx context.Context) error {
			// In standard mode, sender is nil — adapter handles SSE internally.
			err := adapter.RefreshAndNotify(ctx, s.adapter, nil, func(err error) {
				slog.Error("container refresh notify failed", "error", err)
			})
			if err != nil && !errors.Is(err, adapter.ErrHealthInspectPending) && ctx.Err() == nil {
				slog.Error("container refresh failed", "error", err)
			}
			return err
		},
	}
	poller.Run(ctx)
}

// signatureV3Remedy names the fix that matches why v3 is unavailable, so the
// startup warning does not send the operator to the wrong place.
func signatureV3Remedy(reason string) string {
	switch reason {
	case config.ReasonStateNotWritable:
		return "restore a writable state directory (mount a volume at /data/credentials or fix STATE_DIR)"
	case config.ReasonAgentIDNotV3Compatible:
		return "fix AGENT_ID (1 to 64 characters from a-z, 0-9 and '-') or unset it"
	case config.ReasonAgentIDNotPersistent:
		return "mount a writable persistent state directory at /data/credentials (STATE_DIR) so the agent ID survives restarts"
	default:
		return "resolve the cause named in \"reason\""
	}
}
