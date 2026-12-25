# Portwing security model

This document is the citable specification for Portwing's security controls.
Each control is named and described precisely so downstream tools, auditors,
and compliance checks can reference it by name.

The controls below are numbered to serve as a stable citation surface
(Control *N*) and describe what the agent enforces in its own code. The
documentation site's security model page presents an expanded, independently
numbered set that additionally covers the Sockguard socket filter, the hardened
container runtime (read-only rootfs, dropped capabilities, `no-new-privileges`),
structured audit logging with external immutable export, and signed/verifiable releases. The two numbering
schemes are kept independent so these code-level control numbers don't shift.

## Controls

### 1. Proxy-first architecture

Every byte that would reach the Docker socket passes through Portwing's HTTP
server, which applies authentication before forwarding. There is no path by
which an unauthenticated caller can reach the Docker daemon directly. The
catch-all mux entry that implements the Docker API proxy is registered last
and is wrapped with the same auth middleware as every named route:

```go
mux.Handle("/", auth(s.handleDockerProxy))
```

This means a missing or misconfigured auth middleware would cause a build-time
or startup-time failure rather than a silent security gap.

Standard mode also fails closed at construction time when no raw token,
Argon2id token hash, or authorized-keys registry is configured. Local
unauthenticated development requires `ALLOW_UNAUTHENTICATED=true`; a
non-loopback bind additionally requires the independent
`ALLOW_UNAUTHENTICATED_REMOTE=true` acknowledgement.

### 2. Timing-safe token comparison

Raw token validation stores only a fixed-size SHA-256 digest in the verifier.
Each presented value is hashed and compared with
`crypto/subtle.ConstantTimeCompare` from the Go standard library. The
comparison therefore has fixed length regardless of the submitted token
length and the long-lived verifier does not retain the raw configured token.

Applies to all accepted credential headers: `Authorization: Bearer`,
`X-Portwing-Token`, and `X-Dd-Agent-Secret`.

### 3. Argon2id token-at-rest (TOKEN_HASH)

Portwing supports storing the token as an Argon2id hash rather than in
plaintext. Three mechanisms are available (evaluated in order):

| Mechanism | Environment variable | Description |
|-----------|----------------------|-------------|
| Plaintext | `TOKEN` / `DD_AGENT_SECRET` | Token value directly; read from env |
| Plaintext file | `TOKEN_FILE` / `DD_AGENT_SECRET_FILE` | Path to a file containing the token |
| Hash | `TOKEN_HASH` / `TOKEN_HASH_FILE` | Argon2id PHC string (see below) |

The `portwing hash-token` CLI subcommand generates a suitable hash using
OWASP-recommended parameters (m=19456 KiB, t=2, p=1). The token is read from
stdin so it never appears in shell history or process listings:

```bash
printf '%s' "$TOKEN" | portwing hash-token
# $argon2id$v=19$m=19456,t=2,p=1$<salt>$<hash>
```

Set the output as `TOKEN_HASH` (or write it to a file referenced by
`TOKEN_HASH_FILE`). Startup refuses a hash shorter than 16 bytes (the CLI emits
32), because a verifier that short matches a random credential by chance. A
request that presents no credential is rejected as unauthenticated before any
hash comparison, so a hash made from an empty string can't authenticate it. At runtime Portwing compares the incoming token against
the stored hash using Argon2id verification, still wrapped with
`crypto/subtle` for the final byte comparison to prevent timing leakage.

This means the plaintext token is never stored on disk; a compromised
environment variable dump or configuration file reveals only the hash.
Cold Argon2id work is bounded to two concurrent derivations across the agent.
Additional cold requests receive HTTP 429 before allocating Argon2 memory.
Until the first successful verification, a locked-out source still gets one
cold recovery comparison per failure window, so a controller sharing an address
with a noisy caller can still recover while that comparison is unspent. At most one recovery derivation runs at a
time, inside the cap of two. A failed comparison spends the opportunity without
extending the window, and a refusal for capacity leaves it available. Another
caller on the same source can use the opportunity first; a configured Ed25519
key has an independent path.
After the first successful verification, the verifier caches only a fixed-size
SHA-256 digest and uses the timing-safe fast path.

### 4. Compose path-traversal guard

All file paths in `ComposeRequest` are first checked lexically to remain within
`STACKS_DIR`. Uploaded Compose files and `.env.drydock` are then written
through Go's directory-scoped `os.Root` API. Every directory component and the
destination are checked without following symlinks, and the rooted open keeps
the operation confined even if a path is swapped concurrently.

```go
if !strings.HasPrefix(resolved, absBase+string(filepath.Separator)) && resolved != absBase {
    return "", fmt.Errorf("path %q escapes stacks directory", path)
}
```

A caller supplying `../../etc/passwd`, a symlinked directory, or a symlinked
destination receives a validation error; uploaded data is never written
outside the stacks directory.

Three more controls cover what Compose does with those files:

- **Input guard.** The agent loads the project with compose-go and refuses a
  stack whose model references a file outside its stack directory, before
  Compose runs. Bind mount sources aren't part of this check; Sockguard's
  policy covers them. `down`, `stop`, `start`, `restart`, `ps` and `logs` can still
  run on a refused stack by project label, without reading its files. A refusal
  about the agent's executable, the sandbox or the stack directory itself is
  final.
- **Sandbox.** On Linux 5.13 or later with Landlock enabled, Compose runs under
  a filesystem sandbox when one can be set up. `COMPOSE_SANDBOX=auto`, the
  default, otherwise runs it without one and logs a warning, and `required`
  refuses.
- **Update journal.** An update that fails before Compose starts has its
  previous files put back. After a crash partway through writing the files, the
  next start restores them, unless another writer changed the stack since or
  there's no usable `STATE_DIR`. If every new file was already in place, they're
  kept.

The [security model page](https://portwing.codeswhat.com/docs/security-model#compose-sandbox)
covers the guard and the sandbox in detail, and
[Configuration](https://portwing.codeswhat.com/docs/configuration) covers the
journal.

### 5. Compose env denylist

Environment variables passed in `ComposeRequest.EnvVars` are validated on two
axes before being written to `.env.drydock`:

1. **Key format:** Must match `^[a-zA-Z_][a-zA-Z0-9_]*$`.
2. **Denylist:** The following keys are rejected unconditionally:
   `LD_PRELOAD`, `LD_LIBRARY_PATH`, `PATH`, `DOCKER_HOST`, `DOCKER_CONFIG`,
   `DOCKER_CERT_PATH`, `DOCKER_TLS_VERIFY`, `DOCKER_CONTEXT`, `HOME`,
   `SHELL`, `BASH_ENV`, `ENV`, `CDPATH`, `IFS`.

The denylist covers dynamic linker hijacking (`LD_*`), shell init-file
injection (`BASH_ENV`, `ENV`), and Docker socket redirection (`DOCKER_HOST`,
`DOCKER_CONTEXT`).

The agent's own credential variables (`TOKEN`, `TOKEN_HASH`, `DD_AGENT_SECRET`,
`ENROLLMENT_TOKEN`, `ENROLL_CODE` and their `_FILE` forms) are stripped from the
environment of the Compose and `docker login` child processes, so a stack can't
interpolate them.

A request that supplies `registryAuth` logs in and runs Compose against its own
`DOCKER_CONFIG`: a private directory (`0700`, `config.json` `0600`) under the
temp directory, removed when the request ends however it ends. It holds a copy
of the operator's config with the supplied registry's `credHelpers` and `auths`
entries dropped, so the request's login is the one Compose uses for that
registry. That registry is also pinned to the file store, with or without an
operator `credsStore`, so Docker never auto-selects a host credential helper for
it. Other registries keep the operator's helpers and logins. When the operator's config has no credential state at all, the host helper the CLI would auto-detect (`osxkeychain`, `secretservice`, `pass` or `wincred`) is written into the copy's `credsStore`, so those registries still resolve through it. The config's credential fields are read the way the Docker CLI reads them, case-insensitively (`credhelpers` and `Auths` count), every spelling is merged and removed from the copy, and one canonical field of each is written. For Docker Hub the request's login is also written under `docker.io`, `index.docker.io`, `registry-1.docker.io` and `https://index.docker.io/v1/`, because Compose looks up the literal domain an image names. The registry is named once, the way `docker login`
does (lowercased, scheme and path removed, Docker Hub's `index.docker.io`,
`registry-1.docker.io` and `https://index.docker.io/v1/` all `docker.io`), and
the login argument, the file-store pin and the entries removed from the copy all
come from that one name. Docker looks a credential up under the exact host spelling an image names, so any other-case spelling of that host found in `registryAuth.server`, the stack's compose files, `.env.drydock`, `.env` and the files the request sent (`Reg.Example.COM` for `reg.example.com`) also gets the file-store pin and a copy of the saved login, up to 32 spellings sorted by name. For a server with a port, a mixed-case host found on its own is paired with that port, so `${HOST}:${PORT}` with the host in one variable and the port in another is covered. A spelling past the 32nd is left out with a warning and resolves the way any other registry does, through the operator's credential helper or logins. A mixed-case host that appears only where the agent doesn't read, such as a Dockerfile already on disk that the request didn't send, a value taken from the agent's own environment, or a host Compose assembles from smaller pieces of the name itself, isn't covered, so write registry hosts in lowercase there. If the agent's environment sets `DOCKER_AUTH_CONFIG`,
the Compose and `docker login` children get it with that registry removed
(other registries stay, and the variable is dropped when none are left), so the
environment can't hand Compose the operator's identity for it. Two overlapping deploys with different logins to
the same registry can't replace each other's identity, and the login is never
written to the operator's config. Requests without `registryAuth` use the
operator's config as before.

### 6. Compose flag-injection filter

Service names in `ComposeRequest.Services` are validated to not start with
`-`. Docker Compose passes service names as positional arguments; a name like
`--privileged` would be interpreted as a flag by the subprocess shell,
potentially escalating privileges or altering compose behaviour.

```go
if strings.HasPrefix(svc, "-") {
    return fmt.Errorf("invalid service name: %q", svc)
}
```

### 7. Rate limiting

Failed authentication attempts are tracked per remote IP in a fixed
one-minute window that opens at the first failure and resets 60 seconds later:

- **Threshold:** 10 failures within 60 seconds triggers a block.
- **Response:** HTTP 429 (`Too Many Requests`) until the window expires.
- **Comparisons after lockout:** the threshold decides the response, not how
  many guesses run. A locked-out source gets 10 further bearer comparisons per
  window, reserved before each runs. A correct credential gives its
  reservation back, so only wrong guesses spend it. Once it is spent, every
  bearer request from that source is refused with 429 without a comparison,
  correct or not, until the window ends. So a noisy neighbour on a shared
  address can't lock a controller out of signatures, but it can use up the
  bearer allowance, and it can use the one cold `TOKEN_HASH` recovery first
  (a failed recovery comparison spends it until the window ends). A controller
  using a bearer can then get 429. Ed25519 signatures use a separate
  path and are not refused for it. Sources the full table can't
  track share one allowance of 10 comparisons per window between them, so a
  flood of fresh addresses can't test guesses without limit. That shared
  allowance can also be spent by the flood, so while it is exhausted a valid
  bearer from an untracked source gets 429 too, until the window ends.
- **Connection reuse:** auth failures and admission rejections before body reads close the
  HTTP/1 connection and expire its read deadline. This is the permanent
  trade-off: a legitimate client reconnects after rejection, while a client
  that declares a body and never sends it cannot hold the handler in
  `net/http`'s post-response drain. HTTP/2 rejects only the affected stream
  and keeps its shared connection available for other requests. Replies that
  `ServeMux` or `net/http` produce before any handler runs (path-cleaning
  redirects, 404 and 405 replies, `OPTIONS *`) get the same treatment: a
  request that declares a body gets a 10-second read deadline before routing,
  lifted once the request authenticates. A signed body that stalls past that
  deadline counts as a failed attempt for its source.
- **Large signed bodies:** signed compose bodies over 1 MiB (or of unknown
  length) are buffered before the signature is checked, so they share four
  agent-wide slots and one source can hold only one of them at a time. A
  request with an unknown key or malformed signature headers is refused before
  it takes a slot.
- **Unauthenticated body pool:** buffered signed-request bodies draw from one
  agent-wide pool of 128 MiB (`PREAUTH_BODY_BUDGET_BYTES`). A source holds at
  most 1/4 of it, so one address or /64 can't fill it. Each request is charged
  the full body it may buffer (its declared length when known and within the
  cap, otherwise the cap), with no clamp to the share, so a 32 MiB compose
  upload is charged 32 MiB. A request that would exceed its source's share or
  the pool's remaining bytes is refused with 429 before its body is read, and
  the reservation is returned when verification ends, whatever the outcome. A
  non-positive setting disables the pool.
- **Memory cap:** At most 10,000 IP entries are tracked simultaneously;
  new entries beyond the cap are silently dropped to prevent memory
  exhaustion (fail-open for tracking, not for auth).
- **Cleanup:** A background goroutine prunes expired entries every 5 minutes.
- **Expensive-verification capacity:** no more than two authentication
  attempts per tracked IP and two cold Argon2id derivations agent-wide may be in
  flight; excess work receives HTTP 429 before credential verification. Sources
  omitted when the IP table is full are not covered by the per-IP cap; the
  agent-wide Argon2id cap still applies.
- **Enrollment abuse accounting:** malformed and oversized enrollment bodies
  use a separate per-IP failure window, so they cannot evade throttling while
  remaining independent of credential-failure accounting.
- **Enrollment admission:** request bodies have a 10-second read deadline, with
  at most two active enrollment handlers per client and 32 across the agent.
  Excess requests receive HTTP 429 before their bodies are read.

### 8. TLS 1.2+ AEAD-only

`TLS_CERT` and `TLS_KEY` must either both be configured or both be empty;
partial TLS configuration is a startup error. When configured, Portwing
presents TLS with:

- **Minimum version:** TLS 1.2 (`tls.VersionTLS12`)
- **Cipher suites (TLS 1.2):** ECDHE-ECDSA-AES256-GCM-SHA384,
  ECDHE-RSA-AES256-GCM-SHA384, ECDHE-ECDSA-AES128-GCM-SHA256,
  ECDHE-RSA-AES128-GCM-SHA256, ECDHE-ECDSA-CHACHA20-POLY1305,
  ECDHE-RSA-CHACHA20-POLY1305. All are AEAD modes; CBC and RC4 suites are
  not in the list.
- **Key exchange:** X25519MLKEM768, X25519, P-256. The `X25519MLKEM768` hybrid helps protect recorded traffic from being decrypted later
  by a quantum computer. It needs TLS 1.3 and a client that supports it, and it doesn't change the certificate or request signature algorithms.

TLS 1.3 cipher suites are controlled by Go's TLS stack, which selects only
AEAD suites by design.

Since v1.3, optional `TLS_CLIENT_CA` requires a trusted client certificate
on the entire native Standard HTTPS listener, including health endpoints. It is
rejected without native TLS or in Edge mode. Trust loads at startup, and
`SIGHUP` reloads it with the certificate and key. Existing HTTP credential/Ed25519 policies remain in force;
certificates are not mapped to principals or narrower Docker permissions. The
built-in probe uses separate `HEALTHCHECK_TLS_CERT`/`HEALTHCHECK_TLS_KEY` client
credentials while retaining its exact server-leaf pin. Certificate headers from
reverse proxies are not an authentication source. See the current configuration
reference for deployment and published-availability details.

### 9. Resource caps

| Resource | Limit | Purpose |
|----------|-------|---------|
| WebSocket read | 16 MB | Prevent memory exhaustion from large WebSocket frames |
| HTTP response body read | 16 MiB | Bound buffered Docker API responses in edge mode; a larger body gets a `TypeError` telling the controller to stream, never a truncated success |
| Legacy edge log response | 16 MiB | Bound a buffered `dd:container_log_response` for older controllers |
| Decoded Docker log chunk | 256 KiB | Stream larger Docker log frames in bounded chunks before the controller queue |
| Concurrent edge log streams | 128 | Bound Docker readers and per-stream goroutines independently of message handlers |
| Edge outbound queue | 256 frames / 128 MiB | Bulk frames (stream data, exec output, log chunks) wait above 192 frames or 96 MiB; control frames use the headroom. A controller that makes no progress for 30 s is evicted and reconnected instead of growing memory without limit |
| Legacy edge follow-log window | ~7s | Bound a non-streaming `follow=true` request so it can't hold a message-handler slot indefinitely |
| Exec request body | 10 MB | Limit exec payload size |
| Ed25519 signed-request body | 1 MB | Bound the request body buffered for signature verification |
| Enrollment request body | 64 KiB | Bound unauthenticated JSON parsing before enrollment authentication |
| Enrollment body read | 10 seconds | Stop unauthenticated slow-body handlers |
| Concurrent enrollment handlers | 32 agent-wide, 2 per client | Bound unauthenticated handlers before body parsing |
| Cold Argon2id derivations | 2 | Bound memory-hard authentication work across the agent |
| Concurrent exec sessions | 100 | Prevent unbounded goroutine growth |
| Concurrent stream sessions | 100 (role=readonly keys together: at most half, which keeps slots free for full-role streams only at a limit of 2 or more) | Prevent unbounded goroutine growth |
| Rate-limiter IP table | 10,000 entries | Prevent rate-limiter map exhaustion |

### 10. Panic recovery

The outermost HTTP handler is wrapped with `RecoveryMiddleware`, which uses
`defer/recover` to catch any panics in downstream handlers. On recovery it
logs the full stack trace at ERROR level and returns HTTP 500. This prevents
a single malformed request from crashing the agent process and taking the
Docker proxy offline.

### 11. Ed25519 per-client key authentication

When `AUTHORIZED_KEYS` is configured, Portwing authenticates requests using
per-client Ed25519 keypairs instead of (or alongside) the shared token. Full
design rationale is in `docs/design/ed25519-auth.md`.

**Key registry:** Operator writes an `authorized_keys`-style file listing
trusted 32-byte Ed25519 public keys (one per line, `ed25519 <base64> [comment]`
format). The agent loads this file at startup and on `SIGHUP`. Hot reload adds
or removes keys from the in-memory map without restarting.

**Key roles:** a line can start with `role=readonly` (`role=readonly ed25519
<base64> [comment]`). A readonly key is default-deny: GET/HEAD on a short list of
inspect, list, logs, stats, events and `/_portwing` read routes, plus
`POST /_portwing/mcp`, and `403 role_forbidden` for everything else (archive,
export, exec, attach, compose, every write). `Config.Env` is stripped from
container and image inspect responses. A line with no option is `full`, an
unknown role or option skips the line, and `SIGHUP` reloads roles. Refusals are
audited with reason `role_forbidden`, and `api_request`, `compose_op` and `exec_start` audit records carry `key_id` and
`role`. Standard mode only. See the Authentication page.

**Per-request signature:** Signature version 2 requests carry five
headers (`X-Portwing-Key-ID`, `X-Portwing-Timestamp`, `X-Portwing-Nonce`,
`X-Portwing-Signature`, and `X-Portwing-Signature-Version: 2`). The agent
verifies the Ed25519 signature over
`METHOD\nREQUEST-TARGET\nbody-sha256-hex\ntimestamp\nnonce`, where the request
target is the escaped path plus the exact raw query string. Unversioned legacy
signatures are accepted only for query-free requests whose path needs no
percent-encoding. No new dependencies.

**Audience-bound signatures (version 3):** `X-Portwing-Signature-Version: 3`
signs `portwing-sig-v3\nAGENT-ID\nMETHOD\nREQUEST-TARGET\nbody-sha256-hex\ntimestamp\nnonce`,
so a request captured for one agent does not verify on another that trusts the
same key. The agent ID is generated once and persisted under `STATE_DIR` (or
set with `AGENT_ID`, `^[a-z0-9-]{1,64}$`) and is served by `GET /_portwing/info`.
After a key first verifies a version 3 request the agent refuses that key's
version 2 and legacy signatures (`X-Portwing-Reason: signature-locked`), and
records the lock durably per key ID; `SIGNATURE_MIN_VERSION=3` refuses them for
every key. Both checks run only after the signature verified, so a caller
without the key learns nothing about lock state. An operator clears a lock with
`portwing signature-lock clear <keyID>`, which is audit-logged. A signature for
another agent reports `invalid-signature`, or `audience-mismatch` when the
request carries `X-Portwing-Audience`.

**Replay protection:** Three complementary mechanisms:

1. **Timestamp window:** Requests with `|now - timestamp| > MAX_CLOCK_SKEW_SECONDS`
   (default 60 s) are rejected with `X-Portwing-Reason: timestamp-skew`.
2. **Nonce LRU:** An in-memory nonce cache (capacity `NONCE_LRU_SIZE`, default
   10,000 entries per key) tracks nonces within the timestamp window. Repeated
   nonces return `X-Portwing-Reason: replay`, whichever key signed them. A key
   whose share is full of unexpired entries gets HTTP 401 with
   `X-Portwing-Reason: nonce-capacity`, so a readonly key can't use up the
   capacity a full-role key needs by flooding signed requests. Only capacity is
   partitioned: the seen set is global, so a signer who observes another key's
   nonce and uses it first gets that request refused as a replay. The cache
   never accepts a request without recording its nonce. The LRU is preserved across SIGHUP reloads.
3. **Replay marks:** The nonce cache and the startup check (refuse a timestamp
   older than the process start, with one second of grace) don't cover a request
   dated ahead of the agent's clock, whose nonce the next process doesn't know.
   The agent keeps the highest accepted timestamp per key in `replay-marks.json`
   under `STATE_DIR` (mode `0600`) and, after a restart, refuses that key's
   requests signed at or below it with `timestamp-skew`. There is no refusal
   window: a request signed after the mark verifies at once, and one signed in the
   same second as the last accepted request is refused, and passes when re-signed
   with a strictly later timestamp. A request dated ahead of the agent's clock is
   persisted before it is accepted, so a crash can't reopen it, provided the write
   succeeds. If it fails, the agent still accepts the request, logs a warning and
   holds off further synchronous writes for 30 seconds, so a crash in that
   interval can lose the mark and let the request replay once. Others are persisted at graceful
   shutdown; after a crash, a request accepted within about two seconds before the
   new process started can still replay once. Keys that share a keypair share a
   mark. With `STATE_DIR` unset, missing or not a directory, only the startup check
   applies. With a readable but unwritable `STATE_DIR`, the agent still enforces
   the marks it loads and records no new ones. A
   controller whose clock moved backwards across a restart is refused until it
   passes its old mark, at most about two skew windows.

**Verification order in middleware:** If `X-Portwing-Signature` is present, Ed25519
verification runs; if absent, the request falls through to the existing token
verifier. Both auth methods can coexist during migration.

**File security:** Authorized-keys and private-key paths must resolve to regular
files. On Unix, the agent rejects world-readable or group/world-writable
credential files while permitting group-readable mode `0640`. Validation uses
the already-open file descriptor, eliminating the stat-then-open race while
remaining compatible with symlinked secret mounts.

**Secret files:** `TOKEN_FILE`, `DD_AGENT_SECRET_FILE`, `ENROLLMENT_TOKEN_FILE`,
`ENROLL_CODE_FILE` and `PORTWING_METRICS_AUTH_FILE` get the same check at startup, but stricter on group read.
A group- or world-readable file, a group/world-writable file or a path that
isn't a regular file logs a warning and is still read. The next minor release
refuses to start on them. `ALLOW_GROUP_READABLE_SECRETS=true` allows a
group-readable file for mounts that can't be tightened; it never excuses a
world-readable or writable one. `TOKEN_HASH_FILE` isn't checked because a hash
isn't a credential.

**Edge-mode signed hello:** Edge (WebSocket) mode requires `PRIVATE_KEY_FILE`.
Configuration load fails fast when `DRYDOCK_URL` is set without it, because the
Drydock `/api/portwing/ws` endpoint is Ed25519-only and rejects token-hash
hellos. The agent signs the WebSocket hello with its Ed25519 private key,
embedding `pubKeyId`/`timestamp`/`nonce`/`signature` fields, which the
controller verifies before sending `welcome`. A `tokenHash` hello path still
exists in the code for non-edge use, but the config gate makes it unreachable
for a running edge agent.

**Model C enrollment (optional):** When `ENROLLMENT_TOKEN` is set alongside
`AUTHORIZED_KEYS`, the agent exposes `POST /api/portwing/enroll` (outside the
auth middleware, rate-limited). The configured enrollment token is retained
and compared only as a fixed-size SHA-256 digest. Bodies are capped at 64 KiB
and must contain a single JSON value. A caller presents the token and a public key;
the agent appends the key to the authorized_keys file, reloads the registry,
and burns the token (refusing further enrollment until restart).

Enrollment sends its bootstrap credential in the request body. Starting in v1.2,
plaintext enrollment returns HTTP 403 before the body is read and leaves the
credential armed. Native TLS is accepted. A TLS-terminating proxy is accepted
only when the direct peer is in `TRUSTED_PROXIES` and reports exactly one
`X-Forwarded-Proto: https` value. The proxy must overwrite that header, and
Portwing's backend listener must remain private. Client-supplied headers from
untrusted peers, protocol lists and duplicate headers do not establish HTTPS.

`ALLOW_INSECURE_ENROLLMENT=true` explicitly restores plaintext enrollment for
trusted local testing; the default is false. Startup warns when enrollment is
armed without native TLS, including behind a proxy. Version 1.1.x only warns
and has no opt-in setting.

See `docs/design/ed25519-auth.md` for full threat analysis, key rotation
procedures, and migration path from token auth.

### 12. Non-root runtime identity

The published image runs as the dedicated `portwing` user (UID 65532), the
final stage sets `USER 65532:65532`, and `/data/stacks` plus the user's home
directory are pre-owned by that UID so read-only-rootfs deployments work
without a writable layer. `DOCKER_CONFIG` points at the `/tmp` tmpfs so
`docker login` during Compose deploys works under `read_only: true`.

Because the agent must open the host's Docker socket (`root:docker 0660` on
typical hosts), deployments grant the socket's group explicitly: `group_add`
in Compose, `--group-add $(stat -c '%g' /var/run/docker.sock)` with
`docker run`, or `supplementalGroups` in Kubernetes. Mounted credential files
must be readable by UID 65532 (`chown 65532:65532` + `chmod 0400` on the host
file). `user: "0:0"` restores the old root-in-container behavior where an
environment requires it.

Root-vs-non-root is not the load-bearing boundary for a Docker-socket agent:
any process that reaches the socket can pivot to the host through the daemon,
but the non-root default removes root-owned files on shared volumes, blocks
accidental privileged access through other mounts, and satisfies
`runAsNonRoot` admission policies without overrides.

---

## CVE mapping

The table below maps classes of publicly known vulnerabilities to the Portwing
controls that structurally prevent them. "Structurally prevents" means the
architecture makes exploitation impossible regardless of token or config
values, not merely that a patch has been applied.

Only CVEs verified against public advisories at the time of writing are cited.
CVE identifiers that could not be independently verified have been omitted.

| CVE / Advisory | Vulnerability Class | Portwing Control | Architectural Reason |
|----------------|---------------------|-----------------|----------------------|
| **CVE-2024-41110** ([GHSA-v23v-6jw2-98fq](https://github.com/moby/moby/security/advisories/GHSA-v23v-6jw2-98fq)) | Docker AuthZ plugin bypass via zero-length `Content-Length` body. A crafted request with `Content-Length: 0` causes the daemon to forward the request to the AuthZ plugin without a body; plugins that default-deny on missing body are bypassed. CVSS 9.9. | Control 1: Proxy-First Architecture | Portwing does not use Docker's AuthZ plugin mechanism at all. Authentication is implemented at the Portwing HTTP layer (controls 1 + 2), before the request is ever forwarded to the Docker socket. There is no AuthZ plugin to bypass. |
| **Docker AuthZ plugin bypass via oversized body** | Class of bypass where oversized (>1 MB) request bodies are silently dropped before the AuthZ plugin sees them while the daemon still executes the original request, an incomplete fix for the zero-length-body class above. | Control 1: Proxy-First Architecture | Same reason as CVE-2024-41110: Portwing authenticates at the HTTP layer, not via Docker AuthZ plugins. The body-stripping behaviour in Docker's plugin dispatch path is irrelevant because Portwing's auth decision is made and enforced before the request reaches that path. |
| **Token-attaching proxy forwards before authenticating** | Class where a proxy/agent middleware attaches its auth token and forwards a request to a remote Docker agent *before* verifying the original caller is authenticated, letting unauthenticated callers reach remote agents. | Control 1: Proxy-First Architecture | Portwing's auth middleware is applied to every route including the catch-all proxy *before* any forwarding occurs (see `registerRoutes` in `internal/server/http.go`). The middleware cannot be bypassed by ordering. Auth wraps the handler, not the other way around. |
| **Privileged API paths missing from a per-path authorization map** | Class where management endpoints (e.g. Docker plugin install/enable under `/plugins/*`) are absent from a proxy's authorization handler map, letting unauthorized users reach them. | Control 1: Proxy-First Architecture | Portwing's catch-all handler applies auth uniformly to *all* paths, including `/plugins/*`. There is no per-path allow-list to misconfigure; omitting a path from the allow-list is not possible because the default is to authenticate everything. |
| **Security settings not enforced on an alternate API surface** | Class where endpoint security settings (privileged mode, host PID, device mapping, …) are enforced on one API path but not on an alternate surface such as Swarm service create/update. | Control 1: Proxy-First Architecture | Portwing does not implement its own container security policy; it relies on the Docker daemon's own access controls and the operator's token-based access model. All Docker API paths are proxied with the same auth enforcement. There are no Swarm-specific code paths with weakened controls. |
| **Partial-enforcement bind-mount bypass** | Class where a "disable bind mounts for non-administrators" control checks only `HostConfig.Binds` and not `HostConfig.Mounts`, so the restriction is bypassable via the unchecked field. | Control 1: Proxy-First Architecture | Portwing does not implement container creation policies; it proxies Docker API requests to authenticated callers. Access control is binary (token present and valid = full Docker API access). Portwing is therefore not a policy enforcement layer and does not reproduce this class of partial-enforcement flaw. |
| **GHSA-7vx4-hf96-mqq6** (Dockge console injection, High, published 2025-03-31, [GitHub Advisory](https://github.com/louislam/dockge/security/advisories)) | Terminal/console output injection in Dockge's web UI, likely via unsanitised container log or exec output rendered in the browser. | Not applicable (different attack surface) | Portwing does not have a web UI or a browser-rendered console. Log and exec output are streamed as raw bytes to authenticated API callers. Browser-side rendering is the responsibility of Drydock, not Portwing. |
| **CVE-2025-64419 / CVE-2025-66209–66213** ([Coolify, Aikido](https://www.aikido.dev/blog/ai-pentesting-coolify-cves)) | Coolify: command injection via docker-compose.yaml content and other inputs allowing root RCE on the host. CVSS up to 10.0. | Controls 4, 5, 6: Compose Guards | Portwing validates all compose inputs before execution: path traversal protection (control 4), env var key/denylist validation (control 5), service name flag-injection filter (control 6). Compose file content written via `files` map is stored as-is and executed by the Docker Compose binary. Operators should treat this with the same trust level as direct compose file access. |

### Notes on cited CVEs

- **Coolify CVEs beyond the batch above:** The Coolify disclosure referenced
  multiple additional CVEs; only the representative root-RCE class is cited here
  as it is the directly analogous attack surface.

### Scope caveat

Portwing is a privileged agent: an authenticated caller has full Docker API
access. The controls above prevent *unauthenticated or improperly authorized*
access and certain classes of *injection* attacks against the Compose path.
They do not limit what an authenticated caller can do with the Docker API.
Operators should treat the Portwing token as a root-equivalent credential.

### Container env vars are not redacted on `/api/containers`

`GET /api/containers` and the container inventory synced to Drydock over the
edge WebSocket (`dd:container_sync` / `dd:container_added` / `_updated`)
include each container's environment variables as plaintext key/value pairs
(`RuntimeDetails.Env` in `internal/adapter/containers.go`). This is a
deliberate design decision. Portwing does not redact or filter env values on
this surface; that responsibility belongs to Drydock (or another downstream
consumer) if redaction before display or storage is required. This is
distinct from the MCP `inspect_container` tool, which reports only an env-var
*count* and never the values (see the [README](../README.md#mcp--ai-assistant-integration)).
Any authenticated caller of `/api/containers`, and any system that receives
the edge sync, sees full env var values. This is most relevant to
standalone or no-Sockguard deployments where the caller/consumer trust
boundary is wider than "operator only."
