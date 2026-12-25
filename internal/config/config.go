// SPDX-License-Identifier: MIT

package config

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/codeswhat/portwing/internal/auth"
	applog "github.com/codeswhat/portwing/internal/log"
	"github.com/codeswhat/portwing/internal/protocol"
)

type Config struct {
	// Connection
	DrydockURL    string
	Token         string
	TokenHash     string
	CACert        string
	TLSSkipVerify bool
	// AllowInsecureProxyAuth (ALLOW_INSECURE_PROXY_AUTH) lets Edge mode send
	// proxy credentials over a plaintext http:// or socks5:// first hop.
	AllowInsecureProxyAuth bool
	Port                   string
	BindAddress            string
	TLSCert                string
	TLSClientCA            string
	TLSKey                 string
	TrustedProxies         []string
	// AllowedCIDRs lists the client networks Standard mode accepts
	// (ALLOWED_CIDRS), as CIDRs or bare IPs. Empty means no restriction.
	// Loopback is always accepted.
	AllowedCIDRs []string
	// AllowedOrigins lists the browser Origin values the HTTP listeners accept
	// (ALLOWED_ORIGINS). Empty by default: any request carrying an Origin
	// header is rejected with 403, and requests without one are unaffected.
	AllowedOrigins []string
	// AllowedHosts lists extra hostnames the HTTP listeners accept in the Host
	// header while authentication is off (ALLOWED_HOSTS). IP literals,
	// "localhost" and single-label names are always accepted.
	AllowedHosts []string
	// AllowUnauthenticated is an explicit development-only opt-in for standard
	// mode. Non-loopback binds additionally require AllowUnauthenticatedRemote.
	AllowUnauthenticated       bool
	AllowUnauthenticatedRemote bool

	// Docker
	DockerSocket string
	StacksDir    string

	// Identity
	AgentID   string
	AgentName string
	// StateDir holds Portwing's own persistent state: the generated agent ID
	// and the per-key signature version locks (STATE_DIR).
	StateDir string
	// StateDirExplicit is true when STATE_DIR or KEY_ROTATION_DIR chose
	// StateDir, false when it is the DefaultStateDir fallback.
	StateDirExplicit bool
	// SignatureV3Unavailable is empty when signature version 3 is offered, or
	// the reason it is refused: agent-id-not-v3-compatible (AGENT_ID outside
	// ^[a-z0-9-]{1,64}$) or agent-id-not-persistent (no AGENT_ID and no usable
	// state directory). v2 and legacy signatures are unaffected.
	SignatureV3Unavailable string

	// Operational
	HeartbeatInterval int
	RequestTimeout    int
	ReconnectDelay    int
	MaxReconnectDelay int
	WelcomeTimeout    int
	LogLevel          string
	SkipDFCollection  bool
	// MaxStreamSessions and MaxExecSessions bound standard mode's concurrent
	// streaming proxies and hijacked exec/attach sessions (SPEC 7.3). A
	// non-positive value disables the bound, which a controller driving more
	// than the default 100 concurrent streams needs.
	MaxStreamSessions int
	MaxExecSessions   int
	// DisableExec (DISABLE_EXEC) refuses every exec and container-attach path
	// and stops advertising the exec capability. DisableCompose
	// (DISABLE_COMPOSE) does the same for the compose route and capability.
	// For installs without Sockguard; both default to false.
	DisableExec    bool
	DisableCompose bool
	// ComposeVersionCheck (COMPOSE_VERSION_CHECK) is "warn" (default), which
	// logs the host Compose's compose-go version at startup, or "require",
	// which also refuses compose operations when that version is outside the
	// tested range or unknown.
	ComposeVersionCheck string
	// ComposeSandbox (COMPOSE_SANDBOX) is "auto" (default), which runs Compose
	// under a Landlock filesystem sandbox when the host supports it, "required",
	// which refuses compose operations when it can't, or "off".
	ComposeSandbox string
	// ComposeSSHAgent (COMPOSE_SSH_AGENT) is "deny" (default), which removes
	// SSH_AUTH_SOCK from the sandboxed Compose environment so a stack's build
	// SSH forwarding can't reach the agent's SSH agent, or "allow".
	ComposeSSHAgent string
	// PreAuthBodyBudget (PREAUTH_BODY_BUDGET_BYTES) is the agent-wide pool of
	// bytes unauthenticated signed requests may reserve for buffering their
	// bodies before verification; one source may hold at most 1/4 of it. Zero
	// means the 128 MiB default for a Config built without Load; Load turns a
	// non-positive setting into -1, which disables the pool.
	PreAuthBodyBudget int64

	// Adapter
	Adapter string

	// Drydock compat
	DDPollInterval int

	// Audit
	AuditLog        string
	AuditBufferSize int

	// Ed25519 key authentication (Model B: operator-provisioned authorized_keys)
	AuthorizedKeysFile  string // AUTHORIZED_KEYS / AUTHORIZED_KEYS_FILE
	MaxClockSkewSeconds int    // MAX_CLOCK_SKEW_SECONDS (default 60)
	NonceLRUSize        int    // NONCE_LRU_SIZE (default 10000)
	// SignatureMinVersion is the lowest request signature version accepted for
	// every key (SIGNATURE_MIN_VERSION: 1 legacy, 2, or 3; default 1).
	SignatureMinVersion int

	// MetricsAuth is an optional read-only credential for GET and HEAD /metrics
	// (PORTWING_METRICS_AUTH_FILE). Standard mode accepts it on that route only;
	// every other route still needs the standard credential. Never log it.
	MetricsAuth string

	// Model C enrollment token (consumed on first use)
	EnrollmentToken         string // ENROLLMENT_TOKEN / ENROLLMENT_TOKEN_FILE
	AllowInsecureEnrollment bool

	// Edge-mode private key for signed hello (PRIVATE_KEY_FILE)
	PrivateKeyFile string
	KeyRotationDir string

	// First-start Edge enrollment. EnrollMarkerPath is set while an enrolled
	// key is unconfirmed; EnrollCode is the single-use code to send with it
	// (empty when none is configured). Both are cleared once the controller
	// welcomes the key. The code is a credential: never log or audit it.
	EnrollCode       string
	EnrollMarkerPath string
}

func Load() (*Config, error) {
	token := getEnv("TOKEN", "")
	if token == "" {
		token = getEnv("DD_AGENT_SECRET", "")
	}

	// Support TOKEN_FILE / DD_AGENT_SECRET_FILE
	if tokenFile := getEnv("TOKEN_FILE", ""); tokenFile != "" {
		t, err := loadSecretFile("TOKEN_FILE", tokenFile)
		if err != nil {
			return nil, fmt.Errorf("reading TOKEN_FILE: %w", err)
		}
		token = t
	} else if tokenFile := getEnv("DD_AGENT_SECRET_FILE", ""); tokenFile != "" {
		t, err := loadSecretFile("DD_AGENT_SECRET_FILE", tokenFile)
		if err != nil {
			return nil, fmt.Errorf("reading DD_AGENT_SECRET_FILE: %w", err)
		}
		token = t
	}

	// Support TOKEN_HASH / TOKEN_HASH_FILE
	tokenHash := getEnv("TOKEN_HASH", "")
	if tokenHashFile := getEnv("TOKEN_HASH_FILE", ""); tokenHashFile != "" {
		h, err := loadTokenFile(tokenHashFile)
		if err != nil {
			return nil, fmt.Errorf("reading TOKEN_HASH_FILE: %w", err)
		}
		tokenHash = h
	}

	if token != "" && tokenHash != "" {
		return nil, fmt.Errorf("TOKEN and TOKEN_HASH are mutually exclusive: choose one")
	}

	// Support AUTHORIZED_KEYS / AUTHORIZED_KEYS_FILE (aliases).
	authorizedKeysFile := getEnv("AUTHORIZED_KEYS", "")
	if authorizedKeysFile == "" {
		authorizedKeysFile = getEnv("AUTHORIZED_KEYS_FILE", "")
	}

	// Support ENROLLMENT_TOKEN / ENROLLMENT_TOKEN_FILE.
	enrollmentToken := getEnv("ENROLLMENT_TOKEN", "")
	if enrollmentToken == "" {
		if etFile := getEnv("ENROLLMENT_TOKEN_FILE", ""); etFile != "" {
			t, err := loadSecretFile("ENROLLMENT_TOKEN_FILE", etFile)
			if err != nil {
				return nil, fmt.Errorf("reading ENROLLMENT_TOKEN_FILE: %w", err)
			}
			enrollmentToken = t
		}
	}

	drydockURL := getEnv("DRYDOCK_URL", "")
	metricsAuth, err := loadMetricsAuth(token, enrollmentToken, drydockURL != "")
	if err != nil {
		return nil, err
	}
	keyRotationDir := getEnv("KEY_ROTATION_DIR", "")
	privateKeyFile := getEnv("PRIVATE_KEY_FILE", "")
	allowInsecureEnrollment := getEnvBool("ALLOW_INSECURE_ENROLLMENT", false)
	tlsSkipVerify := getEnvBool("TLS_SKIP_VERIFY", false)

	// First-start Edge enrollment (dd:enroll). An explicit PRIVATE_KEY_FILE
	// always wins and ignores the code. Standard mode never reads it.
	var enrollCode string
	var enrolled enrolledKey
	if drydockURL != "" && privateKeyFile == "" {
		dir, explicit := resolveStateDir(keyRotationDir)
		// A confirmed key makes the code (and its file) irrelevant, so probe
		// without creating anything before reading it.
		if !hasConfirmedEnrolledKey(dir) {
			var err error
			enrollCode, err = loadEnrollCode()
			if err != nil {
				return nil, err
			}
		}
		if enrollCode != "" {
			scheme := getURLScheme(drydockURL)
			if (scheme == "http" || scheme == "ws" || tlsSkipVerify) && !allowInsecureEnrollment {
				if tlsSkipVerify && scheme != "http" && scheme != "ws" {
					return nil, fmt.Errorf("refusing to send an enrollment code while certificate verification is disabled (TLS_SKIP_VERIFY=true): enable verification or set ALLOW_INSECURE_ENROLLMENT=true")
				}
				return nil, fmt.Errorf("refusing to send an enrollment code over plaintext controller URL %q: use https:// or wss://, or set ALLOW_INSECURE_ENROLLMENT=true", applog.RedactURL(drydockURL))
			}
		}
		var err error
		enrolled, err = resolveEnrolledKey(dir, explicit, enrollCode)
		if err != nil {
			return nil, err
		}
		privateKeyFile = enrolled.path
		if enrolled.code != "" {
			if scheme := getURLScheme(drydockURL); scheme == "http" || scheme == "ws" {
				slog.Warn("sending the enrollment code over a plaintext scheme: it travels in clear, so use ALLOW_INSECURE_ENROLLMENT=true only for trusted local testing")
			}
			if tlsSkipVerify {
				slog.Warn("sending the enrollment code with certificate verification disabled: anyone on the path can capture it, so use ALLOW_INSECURE_ENROLLMENT=true only for trusted local testing")
			}
		}
	} else if drydockURL == "" && (getEnv("ENROLL_CODE", "") != "" || getEnv("ENROLL_CODE_FILE", "") != "") {
		slog.Warn("ENROLL_CODE is set but DRYDOCK_URL is not: enrollment is an Edge mode feature, ignoring the code")
	}
	if keyRotationDir != "" {
		if drydockURL == "" && authorizedKeysFile == "" {
			return nil, fmt.Errorf("KEY_ROTATION_DIR requires AUTHORIZED_KEYS in standard mode")
		}
		if drydockURL != "" && privateKeyFile == "" {
			return nil, fmt.Errorf("KEY_ROTATION_DIR requires PRIVATE_KEY_FILE in edge mode")
		}
	}
	if drydockURL != "" && token == "" && tokenHash != "" && authorizedKeysFile == "" {
		return nil, fmt.Errorf("edge mode (DRYDOCK_URL) requires TOKEN or AUTHORIZED_KEYS, not TOKEN_HASH alone")
	}
	if drydockURL != "" && token == "" && tokenHash == "" && authorizedKeysFile == "" {
		if privateKeyFile == "" {
			return nil, fmt.Errorf("edge mode (DRYDOCK_URL) requires TOKEN, AUTHORIZED_KEYS, or PRIVATE_KEY_FILE (or ENROLL_CODE for first-start enrollment)")
		}
	}
	// Drydock categorically rejects token-only agents (ed25519-required); a
	// key must always be present in edge mode so startup fails fast with a
	// clear message rather than looping forever on a rejected hello.
	if drydockURL != "" && privateKeyFile == "" {
		return nil, fmt.Errorf("edge mode (DRYDOCK_URL) requires PRIVATE_KEY_FILE for Ed25519 authentication, or ENROLL_CODE to enroll a new key on first start; drydock rejects token-only agents")
	}

	// Edge mode's controller auth is one-directional: portwing signs its hello
	// so the controller can verify the agent, but nothing verifies the
	// controller's identity in return — that trust rests entirely on TLS. A
	// plaintext http(s)/ws(s) scheme lets an on-path attacker who wins the
	// connection race complete the handshake and drive dockerd, so fail closed
	// the same way standard mode's unauthenticated bind does, unless the
	// operator explicitly opts in.
	allowInsecureEdgeURL := getEnvBool("ALLOW_INSECURE_EDGE_URL", false)
	if drydockURL != "" {
		scheme := getURLScheme(drydockURL)
		if scheme == "http" || scheme == "ws" {
			if !allowInsecureEdgeURL {
				return nil, fmt.Errorf("refusing plaintext controller URL %q: use https:// or wss://, or set ALLOW_INSECURE_EDGE_URL=true", applog.RedactURL(drydockURL))
			}
			slog.Warn("connecting to the controller over a plaintext scheme: the controller's identity is unverified and an on-path attacker can drive dockerd — set ALLOW_INSECURE_EDGE_URL=true only for trusted local testing", "drydockURL", applog.RedactURL(drydockURL))
		}
	}

	stateDir, stateDirExplicit := resolveStateDir(keyRotationDir)
	signatureMinVersion, err := parseSignatureMinVersion(getEnv("SIGNATURE_MIN_VERSION", ""))
	if err != nil {
		return nil, err
	}

	agentID, v3Reason, err := resolveAgentID(stateDir, stateDirExplicit, signatureMinVersion)
	if err != nil {
		return nil, err
	}

	agentName := getEnv("AGENT_NAME", "")
	if agentName == "" {
		hostname, err := os.Hostname()
		if err != nil {
			agentName = "portwing"
		} else {
			agentName = hostname
		}
	}

	dockerSocket := getEnv("DOCKER_SOCKET", "")
	if dockerSocket == "" {
		dockerSocket = detectDockerSocket()
	}
	// Compose runs in the stack directory and the sandbox takes absolute paths
	// only, so a relative socket is resolved here, against our own directory.
	// Joined by hand: filepath.Abs drops "link/..", which can name another
	// socket when link is a symlink.
	if !filepath.IsAbs(dockerSocket) {
		wd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("resolving DOCKER_SOCKET: %w", err)
		}
		dockerSocket = strings.TrimSuffix(wd, "/") + "/" + dockerSocket
	}

	tlsCert := getEnv("TLS_CERT", "")
	tlsKey := getEnv("TLS_KEY", "")
	if (tlsCert == "") != (tlsKey == "") {
		return nil, fmt.Errorf("TLS_CERT and TLS_KEY must either both be set or both be empty")
	}

	if drydockURL != "" && (tlsCert != "" || tlsKey != "") {
		slog.Warn("TLS_CERT and TLS_KEY are set but DRYDOCK_URL is also set (edge mode): edge mode's operations listener serves plain HTTP and ignores them")
	}

	tlsClientCA := getEnv("TLS_CLIENT_CA", "")
	if tlsClientCA != "" && (drydockURL != "" || tlsCert == "" || tlsKey == "") {
		return nil, fmt.Errorf("TLS_CLIENT_CA requires standard mode with native TLS_CERT and TLS_KEY")
	}

	// Standard mode must accept inbound controller traffic by default. Edge
	// mode's HTTP listener is operational-only and intentionally unauthenticated,
	// so keep its health, metrics, and audit-export surface on loopback unless an
	// operator explicitly opts into a broader BIND_ADDRESS.
	bindAddressDefault := "0.0.0.0"
	if drydockURL != "" {
		bindAddressDefault = "127.0.0.1"
	}

	disableExec, err := getEnvBoolStrict("DISABLE_EXEC", false)
	if err != nil {
		return nil, err
	}
	disableCompose, err := getEnvBoolStrict("DISABLE_COMPOSE", false)
	if err != nil {
		return nil, err
	}

	composeVersionCheck, err := parseComposeVersionCheck(os.Getenv("COMPOSE_VERSION_CHECK"))
	if err != nil {
		return nil, err
	}

	composeSandbox, err := parseComposeSandbox(os.Getenv("COMPOSE_SANDBOX"))
	if err != nil {
		return nil, err
	}

	composeSSHAgent, err := parseComposeSSHAgent(os.Getenv("COMPOSE_SSH_AGENT"))
	if err != nil {
		return nil, err
	}

	cfg := &Config{
		DrydockURL:                 drydockURL,
		Token:                      token,
		TokenHash:                  tokenHash,
		CACert:                     getEnv("CA_CERT", ""),
		TLSSkipVerify:              tlsSkipVerify,
		AllowInsecureProxyAuth:     getEnvBool("ALLOW_INSECURE_PROXY_AUTH", false),
		Port:                       getEnv("PORT", "3000"),
		BindAddress:                getEnv("BIND_ADDRESS", bindAddressDefault),
		TLSCert:                    tlsCert,
		TLSKey:                     tlsKey,
		TLSClientCA:                tlsClientCA,
		TrustedProxies:             splitCSV(getEnv("TRUSTED_PROXIES", "")),
		AllowedCIDRs:               splitCSV(getEnv("ALLOWED_CIDRS", "")),
		AllowedOrigins:             splitCSV(getEnv("ALLOWED_ORIGINS", "")),
		AllowedHosts:               splitCSV(getEnv("ALLOWED_HOSTS", "")),
		AllowUnauthenticated:       getEnvBool("ALLOW_UNAUTHENTICATED", false),
		AllowUnauthenticatedRemote: getEnvBool("ALLOW_UNAUTHENTICATED_REMOTE", false),

		DockerSocket: dockerSocket,
		StacksDir:    getEnv("STACKS_DIR", "/data/stacks"),

		AgentID:          agentID,
		AgentName:        agentName,
		StateDir:         stateDir,
		StateDirExplicit: stateDirExplicit,

		SignatureV3Unavailable: v3Reason,

		LogLevel:            getEnv("LOG_LEVEL", "info"),
		SkipDFCollection:    getEnvBool("SKIP_DF_COLLECTION", false),
		MaxStreamSessions:   getEnvInt("MAX_STREAM_SESSIONS", 100),
		MaxExecSessions:     getEnvInt("MAX_EXEC_SESSIONS", 100),
		DisableExec:         disableExec,
		DisableCompose:      disableCompose,
		ComposeVersionCheck: composeVersionCheck,
		ComposeSandbox:      composeSandbox,
		ComposeSSHAgent:     composeSSHAgent,
		PreAuthBodyBudget:   getEnvInt64("PREAUTH_BODY_BUDGET_BYTES", 128<<20),

		Adapter: getEnv("ADAPTER", "drydock"),

		AuditLog:        getEnv("AUDIT_LOG", ""),
		AuditBufferSize: getEnvInt("AUDIT_BUFFER_SIZE", 256),

		AuthorizedKeysFile: authorizedKeysFile,
		MetricsAuth:        metricsAuth,
		NonceLRUSize:       getEnvInt("NONCE_LRU_SIZE", 10000),

		SignatureMinVersion: signatureMinVersion,

		EnrollmentToken:         enrollmentToken,
		AllowInsecureEnrollment: allowInsecureEnrollment,

		PrivateKeyFile: privateKeyFile,
		KeyRotationDir: keyRotationDir,

		EnrollCode:       enrolled.code,
		EnrollMarkerPath: enrolled.marker,
	}

	if cfg.PreAuthBodyBudget <= 0 {
		cfg.PreAuthBodyBudget = -1
	}

	// A value of only delimiters ("," or ", ,") splits to no entries and would
	// silently mean no restriction, so it fails closed like any bad entry.
	if raw := getEnv("ALLOWED_CIDRS", ""); strings.TrimSpace(raw) != "" && len(cfg.AllowedCIDRs) == 0 {
		return nil, fmt.Errorf("ALLOWED_CIDRS: no valid entries in %q", raw)
	}
	sources, err := ParseSourceAllowlist(cfg.AllowedCIDRs)
	if err != nil {
		return nil, fmt.Errorf("ALLOWED_CIDRS: %w", err)
	}
	for _, p := range sources.zeroLengthPrefixes() {
		family := "IPv6"
		if p.Addr().Is4() {
			family = "IPv4"
		}
		slog.Warn("ALLOWED_CIDRS entry allows every "+family+" address", "entry", p.String())
	}
	if drydockURL != "" && len(cfg.AllowedCIDRs) > 0 {
		slog.Warn("ALLOWED_CIDRS is set but DRYDOCK_URL is also set (edge mode): edge mode has no inbound API listener to restrict, and its operations listener is not covered")
	}
	if _, err := ParseOriginAllowlist(cfg.AllowedOrigins); err != nil {
		return nil, fmt.Errorf("ALLOWED_ORIGINS: %w", err)
	}
	if _, err := ParseHostAllowlist(cfg.AllowedHosts); err != nil {
		return nil, fmt.Errorf("ALLOWED_HOSTS: %w", err)
	}

	if cfg.AuditBufferSize > MaxAuditBufferSize {
		return nil, fmt.Errorf("AUDIT_BUFFER_SIZE must be at most %d records, got %d", MaxAuditBufferSize, cfg.AuditBufferSize)
	}

	for _, setting := range []struct {
		name      string
		value     *int
		fallback  int
		allowZero bool
	}{
		{"HEARTBEAT_INTERVAL", &cfg.HeartbeatInterval, 30, false},
		{"DD_POLL_INTERVAL", &cfg.DDPollInterval, 300, false},
		{"WELCOME_TIMEOUT", &cfg.WelcomeTimeout, 30, false},
		{"MAX_CLOCK_SKEW_SECONDS", &cfg.MaxClockSkewSeconds, 60, false},
		{"REQUEST_TIMEOUT", &cfg.RequestTimeout, 30, true},
		{"RECONNECT_DELAY", &cfg.ReconnectDelay, 1, true},
		{"MAX_RECONNECT_DELAY", &cfg.MaxReconnectDelay, 60, true},
	} {
		seconds := setting.fallback
		if raw := os.Getenv(setting.name); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil {
				return nil, fmt.Errorf("%s must be an integer number of seconds: %w", setting.name, err)
			}
			seconds = parsed
		}
		if seconds != 0 || !setting.allowZero {
			if err := ValidateIntervalSeconds(setting.name, seconds); err != nil {
				return nil, err
			}
		}
		*setting.value = seconds
	}

	// Edge mode's operations listener (health, metrics, audit export) carries
	// no authentication of its own — see the bindAddressDefault comment above.
	// A non-loopback bind hands the full audit trail and metrics to anyone
	// routable, so fail closed the same way standard mode's unauthenticated
	// Docker proxy does, unless the operator explicitly opts in.
	if drydockURL != "" && !IsLoopbackBind(cfg.BindAddress) {
		if !cfg.AllowUnauthenticatedRemote {
			return nil, fmt.Errorf("refusing unauthenticated non-loopback operations bind %q: bind to loopback or set ALLOW_UNAUTHENTICATED_REMOTE=true", cfg.BindAddress)
		}
		slog.Warn("operations listener (health, metrics, audit export) bound to a non-loopback address with no authentication: reachable by anyone routable — set ALLOW_UNAUTHENTICATED_REMOTE=true only on an isolated monitoring network", "bindAddress", cfg.BindAddress)
	}

	return cfg, nil
}

// MaxAuditBufferSize is the largest AUDIT_BUFFER_SIZE accepted. The ring is
// allocated up front and walked in full by every audit export, so an unbounded
// size is an unbounded allocation and a per-request cost an unauthenticated
// caller can drive. Coalescing pre-auth denials is an O(1) index lookup and does
// not scale with the size. 65536 records is far past any useful pull-based
// retention window.
const MaxAuditBufferSize = 65536

// MaxIntervalSeconds is the largest seconds value that survives every
// time.Duration conversion applied to an interval. The tightest is edge mode's
// read deadline, which doubles the heartbeat before scaling it to nanoseconds
// (readDeadline in internal/edge/client.go), so the bound is math.MaxInt64
// divided by two seconds' worth of nanoseconds. That is roughly 146 years, far
// past any real interval and short of the overflow.
//
// It is written out rather than computed, and TestMaxIntervalSecondsDerivation
// holds it to math.MaxInt64 / (2 * int64(time.Second)). A package-level
// expression is in no coverage block, so mutation testing scores its operators
// as not covered whatever the tests do; as a literal there is nothing to
// mutate and the derivation is checked where a failure is reported.
const MaxIntervalSeconds int64 = 4_611_686_018

// ValidateIntervalSeconds rejects a seconds-valued interval that time.NewTicker
// would panic on: non-positive, or large enough that the conversion to a
// time.Duration overflows and wraps negative. Exported because the same bound
// has to hold for intervals that arrive off the wire rather than from the
// environment — edge mode's welcome frame carries one (internal/edge/client.go).
// name is whatever the caller should tell the operator to fix: an environment
// variable here, a wire field there.
func ValidateIntervalSeconds(name string, seconds int) error {
	if seconds <= 0 {
		return fmt.Errorf("%s must be a positive number of seconds, got %d", name, seconds)
	}
	if int64(seconds) > MaxIntervalSeconds {
		return fmt.Errorf("%s must be at most %d seconds (larger values overflow the conversion to a duration), got %d",
			name, MaxIntervalSeconds, seconds)
	}
	return nil
}

// ListenAddress joins a configured BIND_ADDRESS and PORT into an address
// net.Listen accepts. Concatenating them with a colon is wrong for IPv6: the
// documented unbracketed form ("::1", "::") produces "::1:3000", which
// net.SplitHostPort reads as host "::1:3000" with no port and the listen
// fails. net.JoinHostPort adds the brackets, but it adds them to any host
// containing a colon, so an already-bracketed "[::1]" would come back as
// "[[::1]]:3000" — strip one layer first. Shared by standard mode's
// Docker-proxy listener, edge mode's operations listener, and the startup log
// line, so all three agree on the address that is actually bound.
func ListenAddress(bindAddress, port string) string {
	host := bindAddress
	if len(host) >= 2 && strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return net.JoinHostPort(host, port)
}

// IsLoopbackBind reports whether address is a loopback bind (127.0.0.1,
// ::1, or "localhost"). Shared by standard mode's Docker-proxy listener and
// edge mode's operations listener, both of which fail closed on an
// unauthenticated non-loopback bind unless ALLOW_UNAUTHENTICATED_REMOTE is set.
func IsLoopbackBind(address string) bool {
	if strings.EqualFold(address, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(address, "[]"))
	return ip != nil && ip.IsLoopback()
}

// getURLScheme returns the lowercase scheme of rawURL, or "" if it cannot be
// parsed as a URL. Used to detect a plaintext http/ws controller URL before
// client.connect rewrites it to wss/ws (see internal/edge/client.go).
func getURLScheme(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(parsed.Scheme)
}

func (c *Config) IsEdgeMode() bool {
	if c.DrydockURL == "" {
		return false
	}
	return c.Token != "" || c.AuthorizedKeysFile != "" || c.PrivateKeyFile != ""
}

// dockerSocketCandidates lists the well-known socket paths in probe order.
// The HOME-derived ones are skipped when HOME is unset.
func dockerSocketCandidates(home string) []string {
	candidates := []string{
		"/var/run/docker.sock",
	}

	if home != "" {
		candidates = append(candidates,
			home+"/.docker/run/docker.sock",
			home+"/.orbstack/run/docker.sock",
		)
	}

	return append(candidates, "/run/docker.sock")
}

const rootfulPodmanSocket = "/run/podman/podman.sock"

// podmanSocketCandidates lists the well-known Podman API socket paths. A root
// agent only considers the rootful socket: it must not follow an inherited
// XDG_RUNTIME_DIR into another user's directory. For other users the rootless
// paths are skipped when XDG_RUNTIME_DIR is unset or not absolute, and the
// /run/user/<uid> path systemd's podman.socket also creates is added unless it
// duplicates the XDG one. uid is the process's user id.
func podmanSocketCandidates(xdgRuntimeDir string, uid int) []string {
	candidates := []string{rootfulPodmanSocket}
	if uid == 0 {
		return candidates
	}

	add := func(p string) {
		for _, c := range candidates {
			if c == p {
				return
			}
		}
		candidates = append(candidates, p)
	}

	if xdgRuntimeDir != "" && filepath.IsAbs(xdgRuntimeDir) {
		add(filepath.Join(xdgRuntimeDir, "podman", "podman.sock"))
	}

	// os.Getuid is -1 on Windows, where there is no such path.
	if uid >= 1 {
		add("/run/user/" + strconv.Itoa(uid) + "/podman/podman.sock")
	}

	return candidates
}

// fileOwnership is what trustedPodmanSocket needs from an Lstat, so tests can
// fake it without real files.
type fileOwnership struct {
	IsDir     bool
	IsSocket  bool
	IsSymlink bool
	UID       uint32
	// WritableByOthers is true when the group or world write bit is set.
	WritableByOthers bool
	// Sticky is true when the sticky bit is set, as on /tmp.
	Sticky bool
}

// trustedPodmanSocket reports whether path is a Podman socket this agent may
// talk to. The rootful socket must be a real socket owned by root. A rootless
// one must be a real socket owned by uid, inside a podman/ directory and a
// runtime directory that uid owns and nobody else can write to. Nothing may
// be a symlink. Every ancestor directory up to "/" must also be a real
// directory owned by root or uid that another user can't swap entries in:
// not group/other-writable, or sticky like /tmp.
func trustedPodmanSocket(path string, uid int, lstat func(string) (fileOwnership, bool)) bool {
	sock, ok := lstat(path)
	if !ok || sock.IsSymlink || !sock.IsSocket {
		return false
	}
	if path == rootfulPodmanSocket {
		return sock.UID == 0 && safeAncestors(path, uid, lstat)
	}
	if uid <= 0 || !sameUID(sock.UID, uid) {
		return false
	}
	podmanDir := filepath.Dir(path)
	for _, dir := range []string{podmanDir, filepath.Dir(podmanDir)} {
		info, ok := lstat(dir)
		if !ok || info.IsSymlink || !info.IsDir || !sameUID(info.UID, uid) || info.WritableByOthers {
			return false
		}
	}
	return safeAncestors(path, uid, lstat)
}

// sameUID compares a file's owner with a process uid without narrowing either.
func sameUID(owner uint32, uid int) bool { return int64(owner) == int64(uid) }

// safeAncestors walks every parent directory of path up to "/".
func safeAncestors(path string, uid int, lstat func(string) (fileOwnership, bool)) bool {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, ok := lstat(dir)
		if !ok || info.IsSymlink || !info.IsDir {
			return false
		}
		if info.UID != 0 && (uid < 1 || !sameUID(info.UID, uid)) {
			return false
		}
		if info.WritableByOthers && !info.Sticky {
			return false
		}
		if dir == filepath.Dir(dir) {
			return true
		}
	}
}

// dockerDialTimeout bounds the connect probe used to pick among Podman sockets.
func dockerDialTimeout() time.Duration { return 250 * time.Millisecond }

func dialUnixSocket(path string) bool {
	// #nosec G704 -- candidates are fixed well-known socket paths plus HOME and XDG_RUNTIME_DIR-derived local paths.
	conn, err := net.DialTimeout("unix", path, dockerDialTimeout())
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func statPath(path string) error {
	// #nosec G703 -- candidates are fixed well-known Docker socket paths plus HOME-derived local paths.
	_, err := os.Stat(path)
	return err
}

// systemDockerSocket reports whether path is one of the Docker candidates that
// doesn't depend on HOME.
func systemDockerSocket(path string) bool {
	return path == "/var/run/docker.sock" || path == "/run/docker.sock"
}

// trustedPodmanSockets returns the Podman candidates that pass
// trustedPodmanSocket, in candidate order.
func trustedPodmanSockets(xdgRuntimeDir string, uid int, lstat func(string) (fileOwnership, bool)) []string {
	var trusted []string
	for _, p := range podmanSocketCandidates(xdgRuntimeDir, uid) {
		if trustedPodmanSocket(p, uid, lstat) {
			trusted = append(trusted, p)
		}
	}
	return trusted
}

// hostPodmanSockets is trustedPodmanSockets for this process and filesystem.
func hostPodmanSockets() []string {
	return trustedPodmanSockets(os.Getenv("XDG_RUNTIME_DIR"), os.Getuid(), lstatOwnership)
}

func detectDockerSocket() string {
	return detectDockerSocketWith(os.Getenv("HOME"), hostPodmanSockets(), statPath, dialUnixSocket)
}

// detectDockerSocketWith is detectDockerSocket with the host seams injected.
// podman holds the trusted Podman sockets.
//
// The first Docker candidate that exists wins without a connect probe. A Docker
// that isn't accepting yet must fail the startup so the supervisor restarts the
// agent, not leave it on another engine for its whole lifetime, and a refusing
// system socket must not move a root agent on to a HOME-derived one. Podman is
// considered only when no Docker candidate exists: the first socket that accepts
// a connection, else the first one, so the startup error names a path.
//
// A system path that can't be inspected (permission denied, say) may still be
// Docker's, so with no existing candidate it is returned instead of a Podman
// socket and startup fails on it. Errors on HOME-derived paths count as absent:
// an unreadable HOME, as with ProtectHome=true, says nothing about Docker.
func detectDockerSocketWith(home string, podman []string, stat func(string) error, dial func(string) bool) string {
	var uninspectable string
	for _, p := range dockerSocketCandidates(home) {
		err := stat(p)
		if err == nil {
			return p
		}
		if uninspectable == "" && systemDockerSocket(p) && !errors.Is(err, fs.ErrNotExist) {
			uninspectable = p
		}
	}
	if uninspectable != "" {
		return uninspectable
	}
	for _, p := range podman {
		if dial(p) {
			slog.Info("no Docker socket found, using a Podman socket", "socket", p)
			return p
		}
	}
	if len(podman) > 0 {
		slog.Info("no Docker socket found and no Podman socket accepted a connection, using the first one", "socket", podman[0])
		return podman[0]
	}
	return "/var/run/docker.sock"
}

func getEnv(key, fallback string) string {
	if val, ok := os.LookupEnv(key); ok {
		return val
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	val := os.Getenv(key)
	if val == "" {
		return fallback
	}
	n, err := strconv.Atoi(val)
	if err != nil {
		return fallback
	}
	return n
}

func getEnvInt64(key string, fallback int64) int64 {
	val := os.Getenv(key)
	if val == "" {
		return fallback
	}
	n, err := strconv.ParseInt(val, 10, 64)
	if err != nil {
		return fallback
	}
	return n
}

// parseBool maps 1/true/yes and 0/false/no, in any case, to a bool. ok is false
// for anything else.
func parseBool(val string) (value, ok bool) {
	switch strings.ToLower(val) {
	case "1", "true", "yes":
		return true, true
	case "0", "false", "no":
		return false, true
	default:
		return false, false
	}
}

func getEnvBool(key string, fallback bool) bool {
	val := os.Getenv(key)
	if val == "" {
		return fallback
	}
	if b, ok := parseBool(val); ok {
		return b
	}
	return fallback
}

// getEnvBoolStrict parses a boolean setting like getEnvBool, but a value that
// is not one of 1/true/yes/0/false/no is an error instead of the fallback, so a
// typo in a switch that removes a capability can't leave it silently enabled.
func getEnvBoolStrict(key string, fallback bool) (bool, error) {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return fallback, nil
	}
	b, ok := parseBool(val)
	if !ok {
		return false, fmt.Errorf("%s: invalid boolean %q (use true or false)", key, val)
	}
	return b, nil
}

// parseComposeVersionCheck validates COMPOSE_VERSION_CHECK. Empty means warn.
func parseComposeVersionCheck(val string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(val)); v {
	case "":
		return "warn", nil
	case "warn", "require":
		return v, nil
	default:
		return "", fmt.Errorf("COMPOSE_VERSION_CHECK: invalid value %q (use warn or require)", strings.TrimSpace(val))
	}
}

// parseComposeSandbox validates COMPOSE_SANDBOX. Empty means auto.
func parseComposeSandbox(val string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(val)); v {
	case "":
		return "auto", nil
	case "auto", "required", "off":
		return v, nil
	default:
		return "", fmt.Errorf("COMPOSE_SANDBOX: invalid value %q (use auto, required or off)", strings.TrimSpace(val))
	}
}

// parseComposeSSHAgent validates COMPOSE_SSH_AGENT. Empty means deny.
func parseComposeSSHAgent(val string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(val)); v {
	case "":
		return "deny", nil
	case "allow", "deny":
		return v, nil
	default:
		return "", fmt.Errorf("COMPOSE_SSH_AGENT: invalid value %q (use allow or deny)", strings.TrimSpace(val))
	}
}

// DisabledCapabilities lists the capability names the operator switched off
// (exec, compose), for the startup log and for trimming advertised lists.
func (c *Config) DisabledCapabilities() []string {
	var out []string
	if c.DisableExec {
		out = append(out, protocol.CapExec)
	}
	if c.DisableCompose {
		out = append(out, protocol.CapCompose)
	}
	return out
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// secretFilePermissionOverride is the opt-in for group-readable secret files,
// for mounts that cannot be tightened (a shared Docker or Kubernetes group).
const secretFilePermissionOverride = "ALLOW_GROUP_READABLE_SECRETS"

func loadSecretFile(envName, path string) (string, error) {
	data, err := auth.ReadSecretFile(path, envName, getEnvBool(secretFilePermissionOverride, false))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// loadMetricsAuth reads the optional read-only /metrics credential named by
// PORTWING_METRICS_AUTH_FILE. It is read like the standard secret files.
// An empty file, or one holding the same value
// as TOKEN, is refused: either would leave the scraper with no separate
// credential while looking configured. So is one equal to the armed
// ENROLLMENT_TOKEN, which would let the scraper enroll a signing key. A match
// against TOKEN_HASH needs the Argon2 parameters and is checked by the server
// at startup. Edge mode has no authenticated routes,
// so the setting is ignored there with a warning.
func loadMetricsAuth(token, enrollmentToken string, edgeMode bool) (string, error) {
	const envName = "PORTWING_METRICS_AUTH_FILE"
	path := getEnv(envName, "")
	if path == "" {
		return "", nil
	}
	if edgeMode {
		slog.Warn(envName + " is set but DRYDOCK_URL is also set (edge mode): edge mode's operations listener has no authentication, so the metrics credential is ignored")
		return "", nil
	}
	metricsAuth, err := loadSecretFile(envName, path)
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", envName, err)
	}
	if metricsAuth == "" {
		return "", fmt.Errorf("%s: %s is empty", envName, path)
	}
	if token != "" && subtle.ConstantTimeCompare([]byte(metricsAuth), []byte(token)) == 1 {
		return "", fmt.Errorf("%s must hold a different credential than TOKEN: a shared value would give the scraper full Docker access", envName)
	}
	if enrollmentToken != "" && subtle.ConstantTimeCompare([]byte(metricsAuth), []byte(enrollmentToken)) == 1 {
		return "", fmt.Errorf("%s must hold a different credential than ENROLLMENT_TOKEN: a shared value would let the scraper enroll a signing key", envName)
	}
	return metricsAuth, nil
}

func loadTokenFile(path string) (string, error) {
	// #nosec G304 -- token file path is explicit operator configuration.
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}
