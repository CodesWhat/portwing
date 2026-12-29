// SPDX-License-Identifier: MIT

export type Milestone = {
  version: string;
  title: string;
  status: "released" | "next" | "planned";
  items: string[];
};

// Milestones in chronological order (oldest first).
// The roadmap component reverses this for display — newest/planned at the top.
// HEAD is automatically the last entry with status "released".
export const roadmap: Milestone[] = [
  {
    version: "v0.1.0",
    title: "Foundation",
    status: "released",
    items: [
      "Standard mode: HTTP/SSE inbound server and transparent Docker Engine API proxy",
      "Edge mode: outbound WebSocket tunnel to the Drydock platform for hosts that cannot take inbound connections",
      "Drydock adapter with container sync and SSE event stream at /api/events",
      "Token authentication with timing-safe comparison, plus rate limiting of failed attempts per IP",
      "Health endpoint (/_portwing/health) for Docker HEALTHCHECK directives",
      "Multi-arch image: linux/amd64 + linux/arm64 on a Wolfi base, static CGO-free binary",
    ],
  },
  {
    version: "v0.2.0",
    title: "Security & observability",
    status: "released",
    items: [
      "Ed25519 per-request signatures with nonce LRU replay protection and SIGHUP key reload",
      "Single-use key enrollment (ENROLLMENT_TOKEN) with burn-on-first-use and audit logging",
      "Argon2id token hashing (TOKEN_HASH), Bearer auth, and TRUSTED_PROXIES for rate-limit client IPs",
      "Read-only MCP server at /_portwing/mcp, plus a headless generic REST adapter",
      "Prometheus metrics, structured JSON audit logging, and an OpenAPI 3.1 spec",
      "Cosign keyless signing, CycloneDX SBOMs, and SLSA build provenance on release artifacts",
      "Hardened Docker Compose examples for standard, edge, and sockguard-layered deployments",
    ],
  },
  {
    version: "v0.3.0",
    title: "Rename & edge fixes",
    status: "released",
    items: [
      "Renamed from Lookout to Portwing: module path, binary, image, headers, and metrics",
      "Startup banner with a version, mode, and adapter summary",
      "GoReleaser dockers_v2 migration: one multi-arch OCI index per tag with an image SBOM attestation",
      "Edge reconnect backoff restarts from RECONNECT_DELAY after a long-lived session drops",
      "Edge read deadline held at a steady state so a silent controller triggers a reconnect",
      "Fuzz worker cap so the coordinator keeps a core and the fuzz smoke stops flaking",
    ],
  },
  {
    version: "v0.4.0",
    title: "Quality gates",
    status: "released",
    items: [
      "Monthly one-hour deep fuzz pass, completing the smoke, nightly, and monthly tiers",
      "Weekly soak test: resident-set budget under sustained SSE and proxy load",
      "Monthly benchmark tracking: hot-path ns/op and allocs/op kept as a 90-day artifact",
      "Edge tunnel test harness covering hello signing, dispatch, and the exec-session lifecycle",
      "Ordered edge exec I/O: input that arrives before the exec is up is buffered and replayed",
      "Outbound backpressure: bounded write queue, per-frame deadline, slow-consumer eviction",
      "Dependency scanning standardized on Grype and govulncheck, with the Go toolchain pinned to go1.26.4",
    ],
  },
  {
    version: "v0.5.0",
    title: "Hardening",
    status: "released",
    items: [
      "Request and application Prometheus metrics: request counts, duration, in-flight, auth failures, rate limits",
      "Audit ring buffer (AUDIT_BUFFER_SIZE) with an authenticated GET /_portwing/audit endpoint",
      "Pre-auth body cap: signed requests buffered through a 1 MB limit before signature verification",
      "Registry-auth and proxy query parameters validated before reaching the daemon",
      "Private-key file-permission check: PRIVATE_KEY_FILE is rejected when group or world accessible",
      "Outbound TLS 1.2 floor, and edge mode now requires PRIVATE_KEY_FILE",
      "Kubernetes DaemonSet examples for standard and edge mode",
    ],
  },
  {
    version: "v0.6.0",
    title: "Non-root & cross-repo parity",
    status: "released",
    items: [
      "Agent info surfaced in the Drydock UI: memoryGb, logLevel, and pollInterval reported on every dd:ack",
      "Edge-mode container deletion: dd:container_delete_request/response over the WebSocket tunnel",
      "Container environment variables in RuntimeDetails, parsed from Docker's Config.Env",
      "COMPATIBILITY.md: canonical cross-repo version matrix for Portwing × Drydock × sockguard",
      "BREAKING: container image now runs as non-root (UID 65532) by default. Root is an explicit opt-in",
      "CI egress lockdown with harden-runner egress-policy: block across all jobs in every workflow",
    ],
  },
  {
    version: "v0.7.0",
    title: "Fail-closed security",
    status: "released",
    items: [
      "Standard mode fails closed without credentials; unauthenticated development requires explicit loopback and remote opt-ins",
      "Ed25519 HTTP signature v2 binds the escaped path and exact raw query; legacy signatures are query-free only",
      "Cold Argon2id work is capped agent-wide and per IP; raw-token verifiers retain fixed-size digests",
      "Credential files require regular-file descriptors and safe Unix permissions, checked after open",
      "Enrollment bodies are capped and abuse-limited; Compose uploads use root-confined, symlink-resistant writes",
      "Edge request correlation, bounded log-follow options, and terminal hello-rejection classification",
      "Generated CSP and browser security headers cover every exported website and docs route",
    ],
  },
  {
    version: "v0.8.0",
    title: "Toward v1.0",
    status: "released",
    items: [
      "Edge mode graduated to production support, enabled by default in Drydock 1.6 and gated by a real cross-repo multi-agent load/soak",
      "Published stability policy: semver guarantees for the HTTP API, env-var surface, MCP tools, and DrydockCompat wire contract",
      "Package-manager distribution: apt/rpm packages via the existing GoReleaser pipeline",
      "Continuous edge live-tail under the dd: namespace, with cancellation, stdout/stderr framing, and bounded backpressure",
      "Mode-aware liveness/readiness, edge/backpressure metrics, stable cursor-based NDJSON audit export, and runnable observability examples",
    ],
  },
  {
    version: "v0.9.0",
    title: "Controller-owned updates",
    status: "released",
    items: [
      "Drydock watcher/update execution runs controller-side through Portwing's authenticated Docker proxy in Standard and Edge modes",
      "Watcher descriptor declares transport=docker-api, execution=controller, and events=portwing; no remote trigger is advertised",
      "Edge sends component ownership before raw inventory; full feature compatibility requires Drydock v1.6.0-rc.11+ while DrydockCompat remains 1.4.0",
      "Edge mode shares the cursor-based NDJSON audit exporter on its explicitly private, unauthenticated operations listener",
      "Exec and Docker proxy failures preserve bounded daemon/sockguard error details through the controller path",
      "Tagged Portwing × Drydock × Sockguard acceptance matrix passed in standard and edge modes, completed 2026-08-29",
      "Controller-backed enrollment, overlapping-key rotation, revocation, and clock-skew recovery exercised against a real Drydock controller, completed 2026-08-29",
    ],
  },
  {
    version: "v1.0",
    title: "Stable release",
    status: "released",
    items: [
      "Stable HTTP API and environment-variable surface under semantic-versioning guarantees",
      "Stable agent ↔ controller wire protocol: no breaking changes without a major bump",
      "Threat model review; the HIGH+ CVE gate is already enforced on every release image, and v1.0 keeps it",
      "Competitive review refreshed against primary sources",
      "Final v0.9 docs archived from the release tag with byte-for-byte provenance checks",
      "The release candidate passed the Standard/Edge and legacy-floor conformance matrix before GA; each later release needs fresh published-artifact verification",
    ],
  },
  {
    version: "v1.1",
    title: "Audience-bound signatures",
    status: "released",
    items: [
      "Ed25519 request signature version 3 binds each signature to one agent, so a captured request can't be replayed against another agent that trusts the same key (needs Drydock 1.9 or later)",
      "Stable agent ID, generated once and kept in the new STATE_DIR (default /data/credentials); mount /data/credentials and v3 works with no other change",
      "SIGNATURE_MIN_VERSION and the portwing signature-lock command control the downgrade lock on version 2 and legacy signatures",
    ],
  },
  {
    version: "v1.2",
    title: "Enrollment TLS and container runtime",
    status: "released",
    items: [
      "Enrollment requires native TLS or HTTPS reported by a trusted proxy unless ALLOW_INSECURE_ENROLLMENT=true opts in for trusted local testing",
      "Scratch images use Alpine certificates and static Docker/Compose clients on amd64, arm64 and arm/v7, without a glibc runtime package",
      "Compose builds with the patched compression dependency and image scans keep the HIGH severity gate on every platform",
    ],
  },
  {
    version: "v1.3",
    title: "Native client certificates",
    status: "released",
    items: [
      "Opt-in native Standard HTTPS client certificates through TLS_CLIENT_CA, on top of existing request authentication",
      "Dedicated healthcheck client certificate that keeps server-leaf verification",
      "Standard info and Edge hello advertise each capability once, in first-seen order",
    ],
  },
  {
    version: "v1.4",
    title: "Container lifecycle events",
    status: "released",
    items: [
      "Container die, oom, stop, start and restart events forwarded to Drydock as dd:container_event for state alerts, in Standard and Edge mode",
      "Edge backpressure on bulk streams, so a slow controller no longer drops the whole tunnel",
      "Unique Compose project names per stack directory",
    ],
  },
  {
    version: "v1.5",
    title: "Correctness, robustness and gates",
    status: "released",
    items: [
      "Valid requests no longer get sporadic 429s, and signed Compose bodies can carry the documented 32 MiB",
      "Graceful shutdown with open streams, a dropped tunnel no longer SIGKILLs a Compose deploy, and edge upload budgets are charged accurately",
      "IPv6 /64 auth rate limiting, audit cursor generations and key_id on audit records",
      "Compose deploy files can set a mode, and vulnerability gates hard-fail on what ships",
    ],
  },
  {
    version: "v1.6",
    title: "Timeouts, cancel and enrollment",
    status: "released",
    items: [
      "dd:request-timeout: a controller can send a per-request deadline hint so long stop, wait, images/load and prune calls no longer die at REQUEST_TIMEOUT",
      "dd:cancel: a controller can abandon one in-flight Edge request and free its slots",
      "Edge first-start enrollment with ENROLL_CODE: the agent generates its Ed25519 key and sends a single-use code in its signed hello",
      "macOS binaries and the Homebrew cask removed; on a Mac, run the container image",
      "Drydock v1.9.0-rc.3 (prerelease) and later implement the timeout hint and cancel; Drydock v1.9.0-rc.4 (prerelease) and later support enrollment",
    ],
  },
  {
    version: "v1.7",
    title: "Audit hardening and verified releases",
    status: "released",
    items: [
      "The 2026-11-29 audit in two waves: a replay floor that survives restarts, a bounded audit ring, a shared pre-auth upload pool and per-source limits on bearer guesses",
      "PORTWING_METRICS_AUTH_FILE: a read-only credential that scrapes /metrics and nothing else",
      "Compose requests with registryAuth use request-scoped registry credentials instead of sharing login state",
      "Releases publish as a draft and promote only after the image and packages are verified",
    ],
  },
  {
    version: "v1.8",
    title: "Compose env and secret file checks",
    status: "released",
    items: [
      "clearEnvFile on compose deploys removes a stale .env.drydock and skips --env-file for that run",
      "Bundled Docker Compose plugin moves to v5.8.1 and the bundled Sockguard presets match Sockguard 3.0.0",
      "Startup refuses credential files that world can read or that group or world can write; secret files (TOKEN_FILE, DD_AGENT_SECRET_FILE, ENROLLMENT_TOKEN_FILE, ENROLL_CODE_FILE, PORTWING_METRICS_AUTH_FILE) are also refused when group can read them unless ALLOW_GROUP_READABLE_SECRETS=true; private keys and state files accept mode 0640",
    ],
  },
  {
    version: "v1.9",
    title: "Access control and observability",
    status: "released",
    items: [
      "SIGHUP reloads TLS_CERT, TLS_KEY and TLS_CLIENT_CA in Standard mode, so certificate renewals need no restart",
      "ALLOWED_CIDRS restricts which source addresses can reach the Standard-mode listener; the edge operations listener is not covered",
      "DISABLE_EXEC and DISABLE_COMPOSE turn off the exec, attach and compose routes; container create plus start still works, so pair them with Sockguard",
      "Container state, health and Docker lifecycle event metrics on /metrics",
      "A readonly key role for Standard mode, for MCP clients, scripts and monitors",
      "Container events missed during an Edge tunnel drop or a Docker socket gap are replayed, flagged replayed and deduped by dedupeKey (event-replay capability). The in-memory ring keeps the last 512 events, 1 MiB or 15 minutes, so a long outage can evict older ones",
      "A cosign-signed install-package.sh that verifies and installs the deb or rpm for your distribution",
    ],
  },
  {
    version: "v1.10",
    title: "Compose file boundaries and Podman detection",
    status: "released",
    items: [
      "Compose up and pull are refused when a stack references a file outside its own directory",
      "On Linux 5.13 and later with Landlock, Compose runs under a filesystem sandbox (COMPOSE_SANDBOX, default auto), and it gets no SSH agent unless COMPOSE_SSH_AGENT=allow",
      "Stack file updates are journaled under STATE_DIR, so the next start can recover an interrupted one",
      "A refused stack can still be stopped, inspected and removed by its Compose project labels, without removing volumes",
      "The proxy serves only the Docker-compatible API, and Portwing can detect a Podman socket when there is no Docker socket; Compose is untested on Podman",
      "Drydock die events take their exit code from engine inspect, and the api_request audit record of a refused request now says denied",
    ],
  },
  {
    version: "v1.11",
    title: "Safer compose update recovery",
    status: "released",
    items: [
      "Recovery of an interrupted update keeps the new files only when the compose input guard accepts them, and holds the stack when it can't decide",
      "A file saved while an update is being undone is kept instead of overwritten",
      "Retained backups are pruned per stack, so one stack can't push out another stack's only copy",
      "Compose file keys that collide by case or Unicode normalization, or use a .portwing- name, are refused",
    ],
  },
  {
    version: "v1.12",
    title: "Hybrid post-quantum key exchange",
    status: "released",
    items: [
      "The Standard HTTPS listener offers the X25519MLKEM768 hybrid key exchange to TLS 1.3 clients that support it",
      "Certificates and request signatures don't change",
      "Delete in Drydock no longer removes the running container on a Portwing host",
      "Examples pin Sockguard 3.5.15",
    ],
  },
  {
    version: "Post-v1",
    title: "Demand-driven",
    status: "planned",
    items: [
      "Controller-owned upgrade and rollback waves",
      "Polling and intermittent edge transport",
    ],
  },
];
