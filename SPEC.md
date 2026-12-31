# Portwing -- Technical Specification

> Lightweight remote Docker agent for the Drydock container monitoring platform.

## 1. Overview

Portwing is a standalone Go binary that runs on remote Docker hosts, providing Drydock with secure access to the Docker Engine API, container inventory with update metadata, host metrics, interactive exec sessions, and Docker Compose operations. It communicates directly with the Drydock controller.

```mermaid
flowchart LR
    subgraph server ["Your server"]
        DD["Drydock<br/>(controller + UI)"]
    end

    subgraph host ["Remote host (× N)"]
        direction LR
        LO["Portwing<br/>(agent)"]
        SG["sockguard<br/>(socket filter)"]
        DE["Docker Engine"]
        LO -- "DOCKER_SOCKET" --> SG --> DE
    end

    DD -- "HTTP + SSE · X-Dd-Agent-Secret<br/>(controller initiates inbound)" --> LO
```

The Drydock controller opens an inbound HTTP connection to each remote host's
Portwing independently — handshake on `/api/containers`, then a long-lived SSE
stream on `/api/events`. sockguard is the recommended socket filter between
Portwing and the Docker Engine.

**Language:** Go 1.26.12+ (module), built with Go 1.27 (CI)
**Dependencies:** `gorilla/websocket`, `google/uuid` -- zero Docker SDK dependency (raw HTTP over Unix socket)

## 2. Connection Modes

### 2.1 Mode Detection

```text
DRYDOCK_URL set + PRIVATE_KEY_FILE set  ->  Edge Mode (outbound WebSocket)
DRYDOCK_URL unset                       ->  Standard Mode (inbound HTTP server)
```

`PRIVATE_KEY_FILE` is mandatory whenever `DRYDOCK_URL` is set, unless first-start enrollment supplies the key (see below): the controller's edge endpoint is Ed25519-only and rejects token-only agents. `TOKEN` or `AUTHORIZED_KEYS` may also be set, but neither satisfies the edge-mode requirement on its own, and the checks are ordered: `TOKEN_HASH` set without `TOKEN` or `AUTHORIZED_KEYS` fails first with a `TOKEN_HASH`-specific error (`edge mode (DRYDOCK_URL) doesn't use TOKEN_HASH`), even if `PRIVATE_KEY_FILE` is also set. Past that check, `DRYDOCK_URL` without `PRIVATE_KEY_FILE` is a fatal startup error (`edge mode (DRYDOCK_URL) requires PRIVATE_KEY_FILE for Ed25519 authentication, or ENROLL_CODE to enroll a new key on first start; drydock rejects token-only agents`), not a silent fallback to Standard Mode.

**First-start enrollment (`dd:enroll`).** With `DRYDOCK_URL` set, no `PRIVATE_KEY_FILE`, and `ENROLL_CODE` (or `ENROLL_CODE_FILE`) set, the agent resolves its key from `<STATE_DIR>/enrolled-edge-key.pem`:

1. A confirmed key (no `enrolled-edge-key.pending` marker) is used and the code is ignored.
2. A pending key is reused and the code, if configured, is sent again.
3. With no key, the agent generates Ed25519, writes the pending marker, then the PEM (0600, temp file, fsync, exclusive link, never overwriting), and refuses to start if `STATE_DIR` isn't writable.
4. With no key and no code, startup fails as before.

The hello gains an additive `data.enroll` block, `{"code": "<20..128 chars [A-Za-z0-9_-]>", "publicKey": "<base64 raw 32-byte Ed25519 key>"}`, and `hello.capabilities` gains `dd:enroll`. Both appear only while enrolling. The hello is signed with the new key as usual; the signature is the proof of possession. While a code is in flight, a `welcome` confirms enrollment only if `welcome.capabilities` contains `dd:enroll` and `welcome.config.enrolled` is `"true"`; then the marker is deleted and the code is dropped. A `welcome` without both leaves the pending marker and the code in place, and the agent sends the code again on reconnect. A pending key that connects with no code configured (a retry after the controller already registered the key) is confirmed by any parsed `welcome`. The code is never logged or audited. The code is refused over `http://`/`ws://`, or when `TLS_SKIP_VERIFY=true`, unless `ALLOW_INSECURE_ENROLLMENT=true` (`ALLOW_INSECURE_EDGE_URL` still applies too). Rejection `error` frames use `enroll-code-invalid`, `enroll-code-expired`, `enroll-code-used`, `enroll-code-revoked`, `enroll-key-invalid` and `enroll-disabled` (terminal, key kept so a fresh code reuses it) and `enroll-rate-limited` (retried with backoff). An old controller answers `unknown-key`, which the agent reports as enrollment not accepted. This is agent-side only until Drydock confirms the controller side.

### 2.2 Standard Mode

Portwing runs an HTTP(S) server. The Drydock controller connects inbound.

- Transparent Docker API proxy (all paths forwarded to Docker socket)
- Dedicated agent endpoints under `/_portwing/*`
- Drydock-compatible REST + SSE endpoints under `/api/*` (Drydock compatibility)
- TLS 1.2+ with modern AEAD cipher suites

### 2.3 Edge Mode

Portwing initiates an outbound WebSocket connection to the Drydock controller's edge endpoint (`/api/portwing/ws`). All communication is multiplexed over this single connection. The endpoint is Ed25519-only and uses the stable `portwing/1.0` protocol. Full watcher/update support requires Drydock `v1.6.0-rc.11+`; older compatible controllers may still establish the wire connection without those additive feature semantics.

- Works behind NAT, firewalls, dynamic IPs
- Auto-reconnect with exponential backoff + jitter
- Private HTTP operations listener still serves health, readiness, metrics,
  and unauthenticated Edge audit export for local monitoring

## 3. WebSocket Protocol

**Protocol identifier:** `portwing/1.0`

### 3.1 Handshake

```mermaid
sequenceDiagram
    participant L as Portwing
    participant D as Drydock controller
    L->>D: WSS CONNECT /api/portwing/ws
    L->>D: hello (Ed25519 signature, caps, docker version)
    Note over D: verify Ed25519 signature, register agent
    D->>L: welcome (poll interval, config)
    L->>D: dd:component_sync (watcher/trigger descriptors)
    L->>D: dd:container_sync (full container inventory)
    L->>D: metrics (initial host metrics)
    Note over L,D: connection established
```

### 3.2 Hello Message

```json
{
  "type": "hello",
  "data": {
    "version": "1.12.0",
    "protocol": "portwing/1.0",
    "agentId": "uuid",
    "agentName": "my-server",
    "pubKeyId": "a3f2b1c9d8e7f6a4",
    "timestamp": 1749820800,
    "nonce": "0123456789abcdef0123456789abcdef",
    "signature": "<base64url-ed25519-signature>",
    "dockerVersion": "27.0.3",
    "hostname": "my-server",
    "capabilities": ["compose", "exec", "metrics", "events",
                      "edge-response-body-b64", "edge-request-body-stream",
                      "dd:container-sync", "dd:container-event", "dd:logs",
                      "dd:request-timeout", "dd:cancel", "event-replay"],
    "drydockCompat": "1.4.0",
    "watcherTypes": ["docker"],
    "triggerTypes": []
  }
}
```

The unsupported legacy `dd:watch` and `dd:trigger` capabilities are deliberately
absent. Discovery uses the Docker watcher descriptor (`execution: controller`)
and an empty trigger list; the corresponding wire message types remain reserved
for compatibility but are not advertised.

`edge-response-body-b64` is negotiated rather than just advertised: a
controller that supports it echoes the value in `welcome.capabilities`, and the
agent then carries every non-streaming Docker API response body as standard
base64 in the response message's `bodyBase64` field (legacy `body` left unset),
which lets non-JSON bodies such as the plain-text `OK` from `GET /_ping` cross
the wire. When `edge-response-body-b64` is absent from `welcome.capabilities`, including
when the array is omitted, the agent keeps the legacy JSON-only `body` encoding.
Non-JSON responses require this capability; without it the agent returns an
encoding error. JSON responses remain compatible without a protocol-version bump.

`edge-request-body-stream` gates the opposite direction: it tells a
controller the agent can accept a `request` whose body is not carried inline
in `body` but instead follows as one or more `stream` frames (each carrying a
base64 chunk) and a terminal `stream_end`, all sharing the request's
`requestId`. Set `request.bodyStream: true` and omit `body` to use it; the
agent reassembles the chunks in memory (bounded per request, in aggregate, and
by concurrent count, see §7.3 and §11.3) before dispatching the request.
Sending `bodyStream: true` to an agent whose `hello.capabilities` does not
contain the `edge-request-body-stream` token is undefined behavior a
controller must not rely on: that token is the only signal that the agent
will hold the request open for the follow-up frames rather than dispatch it
with no body at all. This exists because `request.body` is a JSON
`RawMessage`: it must be valid JSON to
marshal, which rules out a binary or otherwise non-JSON request body (a tar
build context, or any payload too large for a single WebSocket frame). A
controller that doesn't send `bodyStream: true` is unaffected; this is purely
additive, gated by the agent's own hello advertisement rather than a version
bump.

The Drydock sender needs Drydock 1.8 or later. Drydock sends raw request bytes in 32 KiB chunks, waiting for each WebSocket
write to complete before sending the next. Uploads have a 512 MiB per-body
and per-connection aggregate sender limit, plus a 30 second inactivity timeout.
For agents without this capability, Drydock keeps the inline JSON request path
and rejects binary bodies before sending any request.

An interrupted upload never sends `stream_end`. The controller may send an
`error` frame with `code: "request-cancelled"` and the upload's `requestId` to
discard a pending reassembly immediately. This cancels only the upload stage,
not a Docker request already dispatched after `stream_end` (`dd:cancel`, below, is
the superset that also cancels a dispatched request). Older agents ignore
that error and discard the incomplete upload on their existing idle timeout;
they never receive a terminal frame that could dispatch a partial body.
Disconnects discard pending uploads through the existing connection cleanup.

`dd:cancel` lets the controller abandon one in-flight request by id. The agent
advertises it in `hello.capabilities` (Edge only; Standard mode cancels by
closing the HTTP connection, and doesn't list it in `/_portwing/info`). A
controller must not send the frame to an agent whose hello lacks the token.
The frame is `{"type":"dd:cancel","data":{"requestId":"<1..128 bytes>","reason":"timeout"}}`.
`reason` is optional, at most 32 bytes (longer is truncated), and is only logged
and written to the audit record, never branched on. The agent handles the frame
on the read pump with no admission, and an empty or over-long `requestId` is
ignored.

- A pending `bodyStream` upload is discarded with no frame, exactly like
  `error{code:"request-cancelled"}`. `dd:cancel` is a strict superset of it, and
  that error keeps its upload-only meaning.
- An in-flight `request` has its context cancelled. The Docker round trip
  aborts, the handler returns, and the admission slot, any raw exec slot and any
  streamed-body byte reservation are released. A compose request gets its
  existing SIGTERM with a bounded wait. The audit record has outcome
  `cancelled` and the reason.
- An in-flight `dd:container_log_request` with `stream: true` is cancelled like
  `dd:container_log_cancel` and ends with the existing
  `dd:container_log_end{reason:"canceled"}`.
- An unknown or already finished id is a silent no-op with no frame. Buffered
  `dd:container_log_request`, `dd:container_delete_request` and exec sessions
  (which end on `exec_end`) are not cancelled by this frame.

For a request the agent processed a cancel for, it sends at most one terminal
frame, after the slots are released, so seeing it means capacity is free. If the
response header was not yet sent, that frame is `error` with
`code: "cancelled"` and message `request cancelled`. If a stream's
`response{isStream:true}` was already sent, it is `stream_end` with
`reason: "cancelled"`, not an `error`. Frames queued before the agent processed
the cancel (`stream` chunks, even a finished `response`) can still arrive, and a
controller drops frames for ids it no longer tracks. If the real response wins
the race, no `cancelled` frame follows. `cancelled` doesn't mean the Docker side
effect was undone: a cancelled `stop`, `pull` or `compose up` may have completed
or half-completed, so re-inspect. An older agent ignores `dd:cancel`, and an
older controller never sends it, so neither side changes behavior.

All JSON application messages are wrapped in an `Envelope` (`{"type": ..., "data": ...}`; see `internal/protocol/messages.go`) — the fields above live under `data`, not at the top level. (WebSocket ping/pong/close control frames are not wrapped.)

The Drydock `/api/portwing/ws` endpoint requires the Ed25519 fields (`pubKeyId`, `timestamp`, `nonce`, `signature`) and rejects token-hash hellos with `ed25519-required`. `tokenHash` (SHA-256 of the shared token) is only a fallback for non-edge endpoints.

### 3.3 Message Types

**Core:**

| Type | Direction | Purpose |
|------|-----------|---------|
| `hello` | Agent -> Server | Auth + capability exchange |
| `welcome` | Server -> Agent | Connection accepted; carries `capabilities` on controllers that negotiate them |
| `request` | Server -> Agent | Docker API request (with `requestId`), including controller-owned watcher/update calls; `bodyStream: true` (see `edge-request-body-stream` above) defers the body to follow-up `stream`/`stream_end` frames instead of inline `body` |
| `response` | Agent -> Server | Docker API response (correlated by `requestId`) |
| `stream` | Bidirectional | Streaming data (logs, exec, build); also carries a chunk of a `bodyStream: true` request body, keyed by that request's `requestId` |
| `stream_end` | Bidirectional | End of stream; also the terminal frame for a `bodyStream: true` request body |
| `metrics` | Agent -> Server | Host metrics payload |
| `container_event` | Agent -> Server | Docker lifecycle event; used instead of a duplicate controller event stream |
| `ping` / `pong` | Either | Keepalive (30s default) |
| `error` | Either | Error with optional `code`; `cancelled` is the terminal frame for a request the controller cancelled with `dd:cancel` before any response header |
| `dd:cancel` | Server -> Agent | Abandon one in-flight request by `requestId` (see `dd:cancel` above); only sent to an agent whose hello carries the `dd:cancel` capability |
| `exec_start` | Server -> Agent | Start interactive exec session |
| `exec_ready` | Agent -> Server | Exec session attached |
| `exec_input` | Server -> Agent | Terminal input (base64) |
| `exec_output` | Agent -> Server | Terminal output (base64) |
| `exec_resize` | Server -> Agent | Terminal resize (cols, rows) |
| `exec_end` | Bidirectional | End exec session |

**Drydock-specific (`dd:` namespace):**

| Type | Direction | Purpose |
|------|-----------|---------|
| `dd:container_sync` | Agent -> Server | Full container inventory with update metadata |
| `dd:container_added` | Agent -> Server | New container discovered |
| `dd:container_updated` | Agent -> Server | Container state/metadata changed |
| `dd:container_removed` | Agent -> Server | Container removed |
| `dd:container_event` | Agent -> Server | Raw Docker container lifecycle event (`die`, `oom`, `stop`, `start`, `restart`) for controller state alerts; advertised as `dd:container-event` |
| `dd:component_sync` | Agent -> Server | Watcher + trigger component descriptors |
| `dd:watch_request` | Server -> Agent | Reserved legacy remote-watcher message; not advertised by the controller-owned contract |
| `dd:watch_response` | Agent -> Server | Reserved legacy remote-watcher response |
| `dd:watch_container_request` | Server -> Agent | Reserved legacy single-container watcher message |
| `dd:watch_container_response` | Agent -> Server | Reserved legacy single-container watcher response |
| `dd:trigger_request` | Server -> Agent | Reserved legacy remote-trigger message; Portwing advertises no trigger |
| `dd:trigger_response` | Agent -> Server | Reserved legacy remote-trigger response |
| `dd:container_log_request` | Server -> Agent | Request container logs (`tail`, `since`, `until`, `follow`, `timestamps`, `stdout`, `stderr`). `stdout` and `stderr` are optional booleans; absent keeps the stream, and both `false` is answered with an error |
| `dd:container_log_response` | Agent -> Server | Container log data (correlated by `requestId`) |
| `dd:container_delete_request` | Server -> Agent | Drydock's Delete; nothing is removed |
| `dd:container_delete_response` | Agent -> Server | Delete result (`success`/`error`, correlated by `requestId`) |

Edge inventory changes wait for outbound queue space and leave room for control frames. If the writer stalls, Portwing closes the connection and the next session sends a full inventory sync.

`dd:container_delete_request` and `DELETE /api/containers/:id` don't remove
anything. Drydock's Delete means "stop tracking until rediscovered", and
Portwing's inventory mirrors Docker, so there's no tracking to turn off: both
only check the ID, and the container stays in `GET /api/containers`. To remove a
container, send `DELETE /containers/{id}` through the Docker API proxy: over
HTTP in Standard mode, or as a `request` frame in Edge mode. Add `?force=true`
if it's running, since Docker refuses otherwise.

The `dd:container_log_*` and `dd:container_delete_*` pairs each carry an
optional `requestId` that the agent echoes back on the response, so a controller
can correlate concurrent requests for the same container instead of matching
responses positionally (a controller must read the echo to use it; one matching
positionally is unaffected). `dd:container_log_response.logs` is plain text —
Docker's 8-byte stream-frame headers are stripped for a non-TTY container and a
TTY container's header-less stream is passed through unchanged — matching the
HTTP `/logs` route. `follow` is served as a **bounded** live window (the agent
asks the daemon to end the stream after 5 seconds, via a Unix-timestamp
`until`, with a 7-second handler deadline including the 2-second grace period)
because the response is a single buffered message, not a stream. When `follow`
is `true`, the handler replaces any caller-supplied `until` with that five-second
endpoint; the caller's cutoff does not constrain the stream.
Continuous tailing uses the `request`/`stream`/`stream_end` path against
`GET /containers/{id}/logs?follow=1`.

Logs over the 16 MiB buffered cap are not truncated. The agent sends a
`dd:container_log_response` whose `logs` is a short `error: logs exceed ...`
string and whose optional `code` is `response_too_large`. The same code is the
stable signal for an over-cap non-stream edge response: the `error` frame
carries `code: "response_too_large"` alongside the human-readable `message`
(`{"message":"response exceeds 16777216 bytes; use a streaming request","code":"response_too_large","requestId":"..."}`).
Match on `code`; the message text can change.

#### Per-request timeout hint (`dd:request-timeout`)

Non-stream Docker calls time out at `REQUEST_TIMEOUT` (30 s by default), which
a `stop?t=60`, a long `wait` or an `images/load` can't meet. An agent that
advertises `dd:request-timeout` (Edge `hello.capabilities`, Standard
`/_portwing/info` capabilities and the `dd:ack` event) accepts a per-request
hint, and a controller must not send it unless it saw the token.

| Mode | Carrier | Form |
|------|---------|------|
| Edge | `request.timeoutMs` | JSON integer, milliseconds |
| Standard | `X-Portwing-Timeout-Ms` header | ASCII decimal digits, at most 7 characters |

- The value clamps to `[1000, 900000]` ms. A missing, zero, negative,
  non-integer or non-numeric value is "no hint" and the default applies; the
  field is advisory and never rejects a request.
- It applies only to non-stream Docker round trips. Stream-classified routes,
  hijacked exec/attach, `/_portwing/compose` and the buffered
  `dd:container_log_*` and `dd:container_delete_*` pairs ignore it.
- The deadline starts when the Docker call is dispatched, so for a
  `bodyStream: true` request it starts after `stream_end`. It covers header and
  body read. Edge's frame liveness bounds (`writeWait`, stream stall, body idle
  timeout) don't scale with it.
- Without a hint, `POST /containers/{id}/stop?t=N` and `/restart?t=N` get
  `max(REQUEST_TIMEOUT, N + 15 s)` capped at 15 min (`t=-1` gets 15 min), and
  `POST /containers/{id}/wait` gets 15 min. An explicit hint wins. With
  `REQUEST_TIMEOUT=0` the default stays unbounded and only a hint adds a limit.
- Edge answers a deadline overrun with an `error` frame carrying
  `code: "request_timeout"` and `message` `docker request exceeded <duration>`;
  this applies to the default deadline too. Standard answers `504` with
  `X-Portwing-Code: request_timeout`, but only when the request carried the hint
  or hit an auto-deadline route. A plain default-timeout request keeps its `502`.
  Standard holds the response status until the first body byte, so a daemon
  that sends headers and then stalls still gets the `504`; a stall after body
  bytes were sent aborts the connection instead of ending a truncated `200`.
  Every adapter advertises `dd:request-timeout`, since both proxy paths honor it.
- The daemon may still finish the operation after the agent gives up, so a
  controller re-inspects before assuming state. A controller timer should run
  `timeoutMs + 5000` ms so the coded error wins the race.
- Standard strips `X-Portwing-Timeout-Ms` before the request reaches dockerd.

## 4. Standard Mode HTTP API

### 4.1 Agent Endpoints

| Endpoint | Method | Auth | Description |
|----------|--------|------|-------------|
| `/_portwing/health` | GET | No | `{"status":"healthy"}` + Docker connectivity |
| `/_portwing/info` | GET | Yes | Agent version, Docker version, mode, uptime, agent ID (the v3 signature audience), caps |
| `/_portwing/compose` | POST | Yes | Docker Compose operations |
| `/_portwing/metrics` | GET | Yes | Prometheus metrics (build/host/container + agent request series) |
| `/_portwing/audit` | GET | Yes | Recent audit records (JSON, newest-first) |
| `/_portwing/audit/export` | GET | Yes | Cursor-based audit records (NDJSON, oldest-first) |
| `/_portwing/mcp` | POST | Yes | Read-only MCP server, protocol revisions 2026-07-28 and 2025-11-25 (see below) |

The MCP endpoint serves both revisions on one URL and picks one per request. A
request whose `params._meta` carries `io.modelcontextprotocol/protocolVersion`,
or whose `MCP-Protocol-Version` header is `2026-07-28`, is served statelessly
under 2026-07-28: `server/discover`, `resultType` and server identity on every
result, `ttlMs: 3600000` and `cacheScope: "public"` on `tools/list` and
`server/discover`, and the `MCP-Protocol-Version`, `Mcp-Method` and `Mcp-Name`
headers validated against the body (`-32020` on 400). A version other than
2026-07-28 in `_meta` gets `-32022` on 400, and a method that revision doesn't
define, `ping` and `initialize` included, gets `-32601` on 404. Every other
request is served under 2025-11-25 with the `initialize` handshake, unchanged.
All five tools carry `readOnlyHint: true`. The endpoint is not registered in
Edge mode.

Edge mode keeps a local operations listener on `BIND_ADDRESS:PORT` for
`/health`, `/ready`, `/_portwing/health`, `/metrics`, and
`/_portwing/audit/export`. This is not the controller transport: control traffic
still dials Drydock over the outbound WebSocket. The listener does not apply
inbound authentication in Edge mode, so it is a private-operations trust
boundary and must not be exposed to an untrusted host, cluster, or public
network. Audit records can include client addresses, request paths, stack names,
and container identifiers.

### 4.2 Docker API Proxy

`/*` (all other paths) -> Transparent proxy to Docker Engine API.

- Streaming detection for `/logs`, `/attach`, `/exec/*/start`, `/events`, `/build`, `/images/create`, `/images/push`, `/export`, `/images/get`, and `/images/*/get`; `/containers/*/archive` is method-sensitive and streams on `GET` only (a `PUT` upload returns no tar body)
- Connection hijacking for interactive exec (`Upgrade: tcp`)
- Hop-by-hop header stripping
- Binary response auto-detection

### 4.3 Drydock-Compatible Endpoints

| Endpoint | Method | Auth | Description |
|----------|--------|------|-------------|
| `/api/events` | GET | Yes | SSE stream (`dd:ack`, `dd:container-added/updated/removed`) |
| `/api/containers` | GET | Yes | Full container inventory JSON |
| `/api/containers/:id/logs` | GET | Yes | Container logs (demuxed) |
| `/api/containers/:id` | DELETE | Yes | Drydock's Delete: checks the ID, returns 204, removes nothing |
| `/api/watchers` | GET | Yes | Watcher component descriptors |
| `/api/watchers/:type/:name` | GET | Yes | Single watcher descriptor (404 if unknown) |
| `/api/triggers` | GET | Yes | Trigger component descriptors |
| `/api/watchers/:type/:name` | POST | Yes | Legacy watcher route (501; controller owns execution) |
| `/api/watchers/:type/:name/container/:id` | POST | Yes | Legacy single-container route (501) |
| `/api/triggers/:type/:name` | POST | Yes | Legacy trigger route (501; no trigger advertised) |
| `/api/triggers/:type/:name/batch` | POST | Yes | Legacy batch-trigger route (501) |
| `/api/log/entries` | GET | Yes | Log entries — returns `[]` (Drydock `AgentClient.getLogEntries()` compatibility) |
| `/health` | GET | No | Simple health check |

### 4.4 Authentication

- **Header:** `Authorization: Bearer` (primary), `X-Portwing-Token`, `X-Dd-Agent-Secret` (Drydock compatibility)
- **Comparison:** `crypto/subtle.ConstantTimeCompare` (timing-safe)
- **Rate limiting:** 10 failed attempts per IP per minute, 10K IP cap, background cleanup every 5min
- Token is optional in Standard mode (if not configured, no auth required)
- **Key roles:** an `authorized_keys` line may start with `role=readonly` (default `full`). A readonly key is default-deny: `GET` and `HEAD` on a short list of inspect, list, logs, stats, events and Portwing read routes, plus `POST /_portwing/mcp`; everything else is `403` with `code: "role_forbidden"`. Standard mode only. See the authentication docs.
- **Source allowlist:** `ALLOWED_CIDRS` (Standard mode, empty means no restriction) refuses other sources with `403` before the body is read or any credential is checked. It doesn't cover the edge operations listener.
- **Capability switches:** `DISABLE_EXEC` and `DISABLE_COMPOSE` refuse the exec/attach and compose routes with `403` (`code: "capability_disabled"`) and drop `exec` or `compose` from the advertised capabilities. Container create plus start still works.

## 5. Docker Client Architecture

```go
type DockerClient struct {
    socketPath   string
    apiVersion   string          // Negotiated via GET /version (e.g., "v1.47")
    httpClient   *http.Client    // 30s timeout, 100 max idle conns
    streamClient *http.Client    // No timeout, for logs/exec/events
}
```

- **Transport:** `net.Dial("unix", socketPath)` -- raw HTTP over Unix domain socket
- **No Docker SDK** -- direct HTTP requests (~zero dependencies)
- **API version negotiation:** Query `/version` on startup, extract `ApiVersion`, prefix paths. Fallback: `v1.44`
- **Socket auto-detection order:** `/var/run/docker.sock`, `$HOME/.docker/run/docker.sock`, `$HOME/.orbstack/run/docker.sock`, `/run/docker.sock`

## 6. Docker Compose Operations

**Auto-detects** `docker compose` (v2) vs `docker-compose` (v1).

### 6.1 Supported Operations

| Operation | Flags |
|-----------|-------|
| `up` | `-d --remove-orphans`, optional `--build`, `--force-recreate`, `--no-deps {service}` |
| `down` | `--remove-orphans`, optional `--volumes` |
| `pull` | -- |
| `ps` | `--format json` |
| `logs` | `--tail N` |
| `restart` / `stop` / `start` | -- |

Every operation passes `-p <project>` before the subcommand. The project name is
`<normalized-relative-dir>-<10 hex of SHA-256(relative dir)>`, unique per
`STACKS_DIR`-relative stack directory, so nested stacks with the same basename
don't share a project (and `--remove-orphans` can't remove each other's
containers). `-p` is omitted when a compose file sets a top-level `name:`. A
stack with existing containers labeled `com.docker.compose.project=<basename>` and
`com.docker.compose.project.working_dir=<stack dir>` (deployed by <= 1.3) keeps
the basename.

### 6.2 Security

- **Path traversal protection:** All file paths resolved to absolute, verified within stack directory
- **Env var validation:** Keys must match `^[a-zA-Z_][a-zA-Z0-9_]*$`
- **Env var denylist:** `LD_PRELOAD`, `LD_LIBRARY_PATH`, `PATH`, `DOCKER_HOST`, `DOCKER_CONFIG`, `DOCKER_CERT_PATH`, `DOCKER_TLS_VERIFY`, `DOCKER_CONTEXT`, `HOME`, `SHELL`, `BASH_ENV`, `ENV`, `CDPATH`, `IFS`
- **Service name validation:** Reject values starting with `-` (flag injection prevention)
- **Registry auth:** `docker login --password-stdin` before `up`/`pull`
- **API version forwarding:** Sets `DOCKER_API_VERSION` + `DOCKER_HOST` in subprocess env

## 7. Exec / Terminal Sessions

### 7.1 Edge Mode (WebSocket)

```mermaid
sequenceDiagram
    participant D as Drydock controller
    participant L as Portwing
    participant E as Docker Engine
    D->>L: exec_start {execId, containerId, cmd, user, cols, rows, tty?}
    L->>E: POST /containers/{id}/exec
    L->>E: POST /exec/{id}/start (hijack → 101 Switching Protocols)
    L->>D: exec_ready {execId}
    L->>E: POST /exec/{id}/resize?h={rows}&w={cols}
    D->>L: exec_input {execId, data}
    L->>D: exec_output {execId, data}
    Note over D,L: bidirectional, base64-encoded, 4096-byte pooled buffers
    L-->>D: exec_end {execId, reason} (either side may send)
```

The controller should send `exec_input` after `exec_ready`. The agent also accepts and queues input from `exec_start` onward (`internal/edge/tunnel.go`), so early input isn't lost.

`tty` in `exec_start` is optional and defaults to `true`: omit it (or send `true`) to allocate a PTY, `false` to run the exec without one.

### 7.2 Standard Mode (HTTP Hijack)

- Detect `/exec/*/start` requests
- If client sends `Upgrade: websocket` or `Upgrade: tcp` -> hijack connection, bidirectional `io.Copy`
- Non-interactive exec -> return output as normal HTTP response

### 7.3 Limits

- Max 100 concurrent exec sessions (edge mode: fixed; standard mode: `MAX_EXEC_SESSIONS`, default 100, non-positive disables the bound)
- Max 100 concurrent stream sessions (edge mode: fixed; standard mode: `MAX_STREAM_SESSIONS`, default 100, non-positive disables the bound; keys with `role=readonly` together may hold at most half of the slots, minimum 1, and a readonly stream past that share gets the same `503`; at a limit of 1 a readonly stream can hold the only slot, so full-role streams get `503` until it ends). Covers the streaming Docker proxy responses and the adapter routes that bypass the proxy handler (`/api/events` SSE and follow-mode container logs), which share the same bound. A rejected adapter stream answers `503` with the same body as a rejected proxy stream. Non-follow log reads are a single bounded response and are never gated.
- Max 100 concurrent streamed request body reassemblies (edge mode, fixed; see `edge-request-body-stream` in §3.2 and the limits in §11.3). A `bodyStream: true` request does not claim a stream session slot until its `stream_end` arrives, so this is a separate bound on the reassembly stage, matched to the stream session limit because every pending reassembly claims one of those slots the moment it completes. Streamed bodies are also capped at 1 GB summed across every one the agent is holding in memory, which is what bounds agent memory: the 512 MB per-request cap multiplies by the number of concurrent requests without it. That sum spans both stages, the buffers still reassembling and the reassembled bodies already dispatched to Docker, which keep their bytes until the round trip ends. Charging only the reassembly stage would let a controller send `stream_end` on every pending request to drop the total to zero and immediately refill it, leaving the real ceiling at the concurrent stream session limit times the per-request cap. Either rejection answers with an `error` frame naming the `requestId`, the same shape as a duplicate-`requestId` rejection.
- Exec body size limit: 10 MB
- Retry loop for write/resize (up to 10 attempts, 50ms intervals)

## 8. Metrics Collection

**Interval:** 30 seconds

In addition to host/container metrics, the Prometheus endpoints (`/_portwing/metrics`, `/metrics`) expose agent-level series: `portwing_http_requests_total{method,code}` (counter), `portwing_http_request_duration_seconds` (histogram), `portwing_http_requests_in_flight` (gauge), `portwing_auth_failures_total{reason}` (counter), `portwing_rate_limited_total` (counter). It also exports container state and health and Docker event counts: `portwing_container_state{id,name,image,state}` and `portwing_container_health_status{id,name,image,status}` are one-hot gauges that cover stopped containers, and `portwing_container_events_total{event}` counts `die`, `oom`, `restart`, `kill` and `health_status` events seen since the agent started.

Set `PORTWING_OTLP_METRICS_ENDPOINT` to an HTTPS collector URL to export agent
metrics as OTLP/HTTP JSON in either mode. Export is off by default. One worker
sends a cumulative snapshot at startup and every minute with a five-second
timeout. It sends no host or per-container resource samples and queues no
failed exports. The collector must present a trusted certificate.

With Docker API v1.52 or later, the Prometheus scrape routes also export
`portwing_docker_disk_reclaimable_bytes{type}` using Docker's `/system/df` summary.
Each agent shares one collection in flight and caches its result for 60 seconds.
Scrapes wait up to 500 ms and use the previous sample during a slow refresh.
The shared collection has its own two-minute deadline. Requests that fail and types
without a reported count are omitted. `SKIP_DF_COLLECTION` disables collection.

```json
{
  "cpuUsage": 23.5,
  "cpuCores": 4,
  "memoryTotal": 8589934592,
  "memoryUsed": 4294967296,
  "memoryFree": 4294967296,
  "diskTotal": 107374182400,
  "diskUsed": 53687091200,
  "diskFree": 53687091200,
  "diskMetricsAvailable": true,
  "networkRxBytes": 1048576,
  "networkTxBytes": 524288,
  "uptime": 86400
}
```

`diskMetricsAvailable` is `false` when the `statfs` read on the Docker data root fails or reports an unusable block size, and also when `SKIP_DF_COLLECTION` is set, in which case `diskError` is empty because no read was attempted. On a failed read the disk fields above stay zero and `diskError` carries the path and the failing error; a successful read populates them and leaves `diskError` empty.

Its relationship to `ErrHostMetricsUnsupported`/`portwing_host_metrics_supported` (which cover the `/proc`-derived fields) is one-directional, not independent: a broken data root leaves the `/proc` fields intact, but a missing `/proc` short-circuits collection before `statfs` runs, so no disk figure is reported on a host without procfs even though `statfs` would have worked there.

**Failed collection.** When collection returns any error, including `ErrHostMetricsUnsupported` on a host without procfs, the tick emits an `error` frame with `code` `host-metrics-unavailable` and the collection error as its `message`, on the same configurable cadence as the `metrics` frame it replaces (`HEARTBEAT_INTERVAL`, default 30 seconds), and with no `requestId` because the tick answers no request. Changing `HEARTBEAT_INTERVAL` changes the interval between these error frames. It does **not** emit a `metrics` frame: collection returns a partially populated snapshot alongside the error, and a zero-filled `metrics` frame is indistinguishable from a real reading of a completely idle host. This is the wire's counterpart to `portwing_host_metrics_supported 0` on the Prometheus endpoints and to the MCP `host_metrics` tool's error: the failing tick carries something instead of nothing, so a controller that reads `code` off a `requestId`-less `error` frame can tell an unsupported host from a supported one that has stopped reporting. Reading it is opt-in, and no controller does yet. Drydock's edge adapter returns early on any `error` frame that carries no `requestId`, so the frame arrives and is dropped with no log and no state change; that same guard is what makes the frame safe to send unnegotiated, since no controller can mis-correlate it with a pending request.

| Metric | Source | Platform |
|--------|--------|----------|
| CPU usage | `/proc/stat` (delta-based) | Linux |
| CPU cores | `runtime.NumCPU()` | Cross-platform |
| Memory | `/proc/meminfo` | Linux |
| Disk | `syscall.Statfs(dockerDataRoot)` | Cross-platform |
| Network | `/proc/net/dev` (all non-lo interfaces) | Linux |
| Uptime | `/proc/uptime` | Linux |

`dockerDataRoot` is resolved from the Docker daemon's `/info` (`DockerRootDir`) on first collection, bounded by a 2s timeout and retried at most once per 30s on failure; it falls back to `/var/lib/docker` until a lookup succeeds. `SKIP_DF_COLLECTION` env var disables disk metrics entirely, skipping both the lookup and the `statfs` call.

## 9. Container Event Streaming

Subscribes to Docker `/events?type=container` API.

### 9.1 Action Whitelist

`create`, `start`, `stop`, `die`, `kill`, `restart`, `pause`, `unpause`, `destroy`, `rename`, `update`, `oom`, `health_status`

### 9.2 Mapping to Drydock Events

| Docker Action | Drydock Effect |
|---------------|----------------|
| `start` (new container) | `dd:container_added` |
| `start` (known container) | Status update in inventory |
| `die` / `stop` | Status update in inventory |
| `destroy` | `dd:container_removed` |
| `health_status` | Early inventory refresh, then `dd:container_updated` if health changed |

The inventory is refreshed every `DD_POLL_INTERVAL` seconds. A health event
starts an extra refresh so health changes are sent promptly. These extra
refreshes run at most about once a second, with a last one after a burst, and a
failed one is retried up to three times before the next poll takes over. The
event is only a hint: the reported health always comes from inspecting the
container. Health events are not forwarded as `dd:container_event`.

### 9.3 Reconnection

Dedicated non-pooled Unix socket. Exponential backoff (5s initial, 60s max), resets after 30s of stable connection.

## 10. Drydock Container Model

### 10.1 Container Structure

```go
type Container struct {
    ID              string            `json:"id"`
    Name            string            `json:"name"`
    DisplayName     string            `json:"displayName"`
    DisplayIcon     string            `json:"displayIcon,omitempty"`
    Status          string            `json:"status"`
    Watcher         string            `json:"watcher"`
    Agent           string            `json:"agent,omitempty"`
    Image           ContainerImage    `json:"image"`
    Result          *ContainerResult  `json:"result,omitempty"`
    Error           *ContainerError   `json:"error,omitempty"`
    UpdateAvailable bool              `json:"updateAvailable"`
    UpdateKind      ContainerUpdateKind `json:"updateKind"`
    IncludeTags     string            `json:"includeTags,omitempty"`
    ExcludeTags     string            `json:"excludeTags,omitempty"`
    TransformTags   string            `json:"transformTags,omitempty"`
    Labels          map[string]string `json:"labels,omitempty"`
    Details         *RuntimeDetails   `json:"details,omitempty"`
}
```

`Details` (the `details` field) carries per-container runtime information populated from Docker inspect data:

```go
type RuntimeDetails struct {
    Platform string        `json:"platform,omitempty"`
    Command  string        `json:"command,omitempty"`
    Ports    []PortMapping `json:"ports,omitempty"`
    Network  []NetworkInfo `json:"network,omitempty"`
    Volumes  []VolumeInfo  `json:"volumes,omitempty"`
    Env      []EnvVar      `json:"env,omitempty"`
    Created  string        `json:"created,omitempty"`
    Started  string        `json:"started,omitempty"`
    Health   string        `json:"health,omitempty"`
}

type EnvVar struct {
    Key   string `json:"key"`
    Value string `json:"value"`
}

type PortMapping struct {
    Container uint16 `json:"container"`
    Host      uint16 `json:"host,omitempty"`
    Protocol  string `json:"protocol"`
    IP        string `json:"ip,omitempty"`
}

type NetworkInfo struct {
    Name      string `json:"name"`
    IPAddress string `json:"ipAddress,omitempty"`
    Gateway   string `json:"gateway,omitempty"`
}

type VolumeInfo struct {
    Type        string `json:"type"`
    Source      string `json:"source"`
    Destination string `json:"destination"`
    ReadOnly    bool   `json:"readOnly"`
}
```

The Drydock adapter sends its own `details` shape: `ports`, `volumes`, `env`, `startedAt`, `networks` and `networkParent`. `networks` is the sorted list of network names. It is `[]` when the container has none and omitted when the daemon did not report network data. `networkParent` is the id or name from a `container:<ref>` network mode and is omitted for every other mode. Addresses and gateways are not sent to Drydock. Attaching or detaching a network is reported as a container update at the next poll.

`env` is parsed from Docker's `Config.Env` (matching Drydock's `ContainerRuntimeEnv` shape); redacting sensitive values is the Drydock controller's responsibility.

### 10.2 Label Parsing

| Label | Purpose |
|-------|---------|
| `dd.watch` | `true` to monitor this container |
| `dd.tag.include` | Regex for tag inclusion |
| `dd.tag.exclude` | Regex for tag exclusion |
| `dd.tag.transform` | Tag transformation rule |
| `dd.display.name` | Custom display name |
| `dd.display.icon` | Custom icon |
| `dd.group` | Container grouping |
| `dd.link.template` | Custom link template |

### 10.3 Controller-Owned Watcher and Update Model

Portwing's `docker` watcher descriptor declares
`transport=docker-api`, `execution=controller`, and `events=portwing`.

1. Drydock `v1.6.0-rc.11+` runs its native watcher and update trigger through
   Portwing's authenticated Docker proxy: HTTP in Standard Mode and correlated
   `request`/`response` messages in Edge Mode.
2. Portwing reads `dd.*` labels, reports raw inventory, and emits Docker
   lifecycle events; `events=portwing` avoids a duplicate controller event
   stream.
3. Edge Mode sends `dd:component_sync` before `dd:container_sync`, so Drydock
   establishes ownership before it ingests raw container state.
4. Portwing advertises no remote trigger. Trigger component lists stay empty
   and legacy watcher/trigger POST routes return 501.
5. Drydock enriches the raw `updateAvailable=false` / `updateKind=unknown`
   inventory after its controller-owned registry check and owns update state.

These fields are additive, so `DrydockCompat` remains `1.4.0`; older controllers
can be wire-compatible without providing full watcher/update support.

### 10.4 SSE Backward Compatibility

Standard mode `/api/events` SSE stream produces:

```text
data: {"type":"dd:ack","data":{"version":"0.9.0","os":"linux","arch":"amd64",...}}

data: {"type":"dd:container-added","data":{...Container...}}
data: {"type":"dd:container-updated","data":{...Container...}}
data: {"type":"dd:container-removed","data":{"id":"abc123"}}
data: {"type":"dd:container-event","data":{...ContainerEvent...}}
```

The stream also carries a `: heartbeat` comment line every 15 s. Drydock arms
its 45 s stalled-stream watchdog only after the first one, and it keeps
proxies with short idle timeouts from cutting a quiet stream.

`dd:container_event` (Edge) and `dd:container-event` (SSE) carry one raw Docker
event each, with no coalescing or classification:

```json
{"containerId":"abc123","name":"web","action":"die","exitCode":137,"time":1749820800123}
```

`action` is Docker's own name and is one of `die`, `oom`, `stop`, `start`,
`restart`; every other action (including `kill`) and every non-container event
is ignored. `exitCode` appears only on `die`, parsed from the event's `exitCode`
attribute, and is omitted when absent. `oomKilled` (`true`) appears only on
`oom`. `time` is Unix milliseconds from Docker's `timeNano` (or `time` x 1000
when `timeNano` is 0). `name` has no leading slash. A user stop emits `kill`,
`die`, `stop`; Portwing forwards the `die` and the `stop` as two messages and
never dedupes a `stop` that follows a `die`. Events are sent as they happen
and, with the `event-replay` capability (always advertised by the Drydock
adapter), replayed after a gap; see below. The inventory poll still reports
final state, and sends health changes promptly (see 9.2). Older controllers
ignore the unknown type.

**Event replay (`event-replay`).** Every `dd:container_event` and
`dd:container-event`, live or replayed, carries `timeNano` (Docker's `timeNano`
as a decimal string, since a JSON number loses precision past 2^53) and
`dedupeKey` (`<containerId>:<timeNano>:<action>`). `replayed: true` is set only
on catch-up events and omitted on live ones. `event-replay` is advertised
additively in the Edge `hello`, `/_portwing/info` and `dd:ack`. A controller
drops an event whose `dedupeKey` it already holds.

```json
{"containerId":"abc123","name":"web","action":"die","exitCode":137,"time":1749820800123,"timeNano":"1749820800123456789","dedupeKey":"abc123:1749820800123456789:die","replayed":true}
```

Two gaps are covered:

- *Controller link.* The agent keeps the produced payloads in a bounded
  in-memory ring (512 events, 1 MiB of encoded payload and 15 minutes, oldest
  evicted first; fixed, not configurable) and tracks the newest event it wrote
  to a controller session (the Edge send pump, or the SSE response writer, has
  written it; an event still queued when the link dropped does not count). When
  a new session is authenticated, Edge after the `hello`/`welcome` and the
  initial sync, SSE after `dd:ack` and `dd:watcher-snapshot`, every ring event
  newer than that is sent in order with `replayed: true`, then live events
  resume. Until that catch-up finishes new events are only recorded, so an event
  is sent at most once per session. Standard mode tracks one watermark for all
  SSE clients: a second controller connecting later is not sent what the first
  already took. An SSE client whose buffer is full when a replayable Docker event
  arrives is closed rather than skipped, so it reconnects and the replay resends
  what it missed. If the buffer fills during an inventory update, the client
  gets a fresh snapshot after its queue drains. Portwing sends any missed
  removals for still-absent containers before that snapshot. At 512 missed
  removals, Portwing closes the stream so the client reconnects and gets the full
  inventory. If no containers are left by then, Drydock keeps the missed ones
  until the next non-empty snapshot.
- *Docker socket.* When the Docker event stream reconnects it asks
  `/events?since=<seconds>.<nanoseconds>` from the last event it processed (or
  from when it last connected, if none). Events from the outage are delivered
  with `replayed: true`; one is a backfill when its time is before the moment
  the reconnect was requested. The daemon re-sends the event at the boundary, so
  the stream drops any it already delivered (by `dedupeKey`, last 2048 kept).

`portwing_container_events_total` counts each Docker event once, when the
stream first delivers it, so a backfilled event counts once and a re-sent one
not at all. Replay to a controller doesn't touch the counters. Nothing is
persisted: the ring is lost on agent restart, and events older than 15 minutes
or beyond the bounds are not replayed.

## 11. Security Model

### 11.1 Authentication

| Layer | Mechanism |
|-------|-----------|
| Standard mode | `X-Portwing-Token` or `X-Dd-Agent-Secret` header, timing-safe |
| Edge mode | Ed25519 signed hello (`pubKeyId`/`timestamp`/`nonce`/`signature`) when `PRIVATE_KEY_FILE` is set; the Drydock `/api/portwing/ws` endpoint requires it and rejects token-hash hellos |
| Rate limiting | 10 failures/min/IP, 10K IP cap, 5min cleanup |
| Token source | `TOKEN` env var or `TOKEN_FILE` |

### 11.2 TLS

| Setting | Value |
|---------|-------|
| Minimum version | TLS 1.2 |
| Cipher suites (1.2) | ECDHE+AES-256-GCM, ECDHE+AES-128-GCM, ECDHE+ChaCha20-Poly1305 |
| Key exchange | X25519MLKEM768, X25519, P-256 |
| Reload | `SIGHUP` re-reads `TLS_CERT`, `TLS_KEY` and `TLS_CLIENT_CA` in Standard mode. Invalid material is refused and the old material keeps serving; open connections keep what they negotiated |

The `X25519MLKEM768` hybrid helps protect recorded traffic from being decrypted later by a quantum computer. It needs TLS 1.3 and a client that supports it, and it doesn't change the certificate or request signature algorithms.

### 11.3 Resource Limits

| Resource | Limit |
|----------|-------|
| WebSocket read | 16 MB |
| Response body read (edge, buffered) | 16 MiB |
| Streamed request body (`edge-request-body-stream`) | 512 MB in-memory buffer per request; 1 GB summed across every streamed body held in memory, reassembling and already dispatched alike, the latter until its Docker round trip ends; 100 concurrent reassemblies; 30s idle timeout between chunks, re-armed by each chunk |
| Exec request body | 10 MB |
| Enrollment request body | 64 KiB / 10 seconds |
| MCP request body | 1 MiB; a longer body is cut there and fails to parse |
| MCP `container_logs` output | 500 lines and 256 KiB of line text, newest kept; `truncated: true` when anything was dropped or cut |
| Concurrent enrollment handlers | 32 agent-wide / 2 per client |
| Concurrent exec sessions | 100 (edge: fixed; standard: `MAX_EXEC_SESSIONS`, non-positive disables) |
| Concurrent stream sessions | 100 (edge: fixed; standard: `MAX_STREAM_SESSIONS`, non-positive disables). Shared by streaming proxy responses and the adapter `/api/events` SSE and follow-mode log routes; a rejected adapter stream answers `503`. `role=readonly` keys together may hold at most half of the slots (minimum 1). That keeps slots free for full-role streams only when the limit is 2 or more; at 1, a readonly stream can hold the only slot and full-role streams get 503 until it ends. A non-positive limit disables the bound for everyone. Non-follow log reads are not gated. |

## 12. Configuration

See [README.md](README.md) for the full configuration reference.

## 13. Reconnection and Keepalive

### 13.1 Edge Mode Reconnection

```text
Attempt 1: connect -> fail -> wait 1s (+/-25% jitter)
Attempt 2: connect -> fail -> wait 2s (+/-25% jitter)
...
Attempt N: connect -> fail -> wait min(2^N, 60s) (+/-25% jitter)
On success: reset backoff to 1s, but only once the connection has stayed up for 30s
(a connection that drops right after the welcome keeps backing off)
```

A hello rejection (`error` frame in place of `welcome`) is classified before
reconnecting. **Terminal** codes — where retrying the same configuration cannot
succeed (`ed25519-required`, `unknown-key`, `bad-signature`, `protocol-mismatch`,
`no-auth`, `invalid-agent-name`, `parse-error`, `expected-hello`,
`agent-name-claimed`) — stop the agent with an actionable error instead of
looping forever. Everything else (timing/capacity conditions like
`timestamp-skew`, `replay`, `rate-limited`, `registry-full`,
`agent-already-connected`, and any unrecognized code) is retried with backoff.
This code set mirrors the drydock controller and is not itself a versioned wire
contract, so an unrecognized code defaults to retry rather than a hard stop.

Per-connection state does not survive the drop. Exec sessions are closed and
`bodyStream: true` reassemblies still waiting for their `stream_end` are
dropped, releasing their `requestId`s, because the frames that would have
completed them died with the connection. A controller may therefore retry a
streamed request under the same `requestId` immediately after reconnecting
without drawing the duplicate-`requestId` rejection of §3.3.

### 13.2 Keepalive

- Agent sends `ping` every `HEARTBEAT_INTERVAL` seconds
- Read deadline: `max(2 * HEARTBEAT_INTERVAL, 60s)`
- Missing pong triggers reconnection

### 13.3 Graceful Shutdown

- Listens for `SIGINT` and `SIGTERM`
- Closes all exec sessions
- Sends WebSocket close frame (code 1000, reason "shutdown")
- HTTP server: `Shutdown()` with 10s timeout

### 13.4 Controller-Managed Upgrades

Portwing has no self-updater. A controller upgrades an Edge mode agent with the
proxied Docker API: pull by digest, create a candidate with the same
`AGENT_NAME`, `AGENT_ID`, `PRIVATE_KEY_FILE` secret, `STATE_DIR` volume, socket
mount and restart policy, start it, then stop the old container through the old
agent. While the old agent is connected the candidate's hello is rejected with
`agent-already-connected` (retryable, section 13.1); the rejected hello's
`version` and `hostname` prove the candidate can reach the controller. After the
old agent stops, the candidate connects on its next retry (worst case about 75s plus handshake: the 60s cap plus up to 25% jitter). The
controller removes the old container only after the new `hello.version` and the
inventory sync arrive, and treats the old agent's disconnect during the stop as
expected. No wire behavior changes.

Rollback gap: once the old agent is stopped, a candidate that never connects
leaves the host unreachable from the controller, because rollback needs a
working agent. An operator starts the old container on the host. Standard mode
self-upgrade is out of scope: the candidate can't bind the published port while
the old agent holds it. See the Drydock Integration page for the operator
procedure.

## 14. Build and Release

### 14.1 Targets

- **Binaries:** `CGO_ENABLED=0`, `-trimpath`, `-s -w` (stripped)
- **OS/Arch:** linux/amd64, linux/arm64, linux/arm/v7 (no macOS binaries; Mac users run the container image)
- **Docker:** Multi-arch manifest at `ghcr.io/codeswhat/portwing`
- **Runtime images:** `scratch` on amd64, arm64 and arm/v7, with Alpine certificates and metadata.

### 14.2 Docker Image

All three Linux architectures use a `FROM scratch` runtime containing Alpine
certificates and package metadata, plus statically linked Portwing, Docker and
Compose clients. No libc, shell, BusyBox, wget or package manager is installed
in the runtime. The image runs as UID 65532.

Docker CLI 29.10.2 comes from architecture-specific official static downloads
pinned by SHA256. Compose is built from checksum-pinned upstream 5.8.1 source
with containerd 2.4.3, x/net 0.65.0, klauspost/compress 1.20.5 and OpenTelemetry
1.48.0 using Go 1.27.5. It identifies itself as `v5.8.1-portwing.2` and is
available directly and as a
Docker CLI plugin. Health probes run `/usr/bin/portwing healthcheck` with HTTP
or TLS, according to the agent configuration.

## 15. Migration Strategy

1. **Phase 1: Drop-in Standard Mode** -- Replace existing Node.js agent with Portwing binary
2. **Phase 2: Edge Mode** -- Complete; the stable `portwing/1.0` endpoint is production supported, and Drydock `v1.6.0-rc.11+` implements the full controller-owned watcher/update contract
3. **Phase 3: Native WebSocket in Drydock** -- Replace AgentClient SSE with WebSocket
4. **Phase 4: Deprecate SSE** -- Remove SSE endpoints after one release cycle
