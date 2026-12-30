# Security Policy

## Supported Versions

Security fixes are shipped on the **latest stable release line**. The v1.12
line keeps the existing wire protocol. Enrollment requires TLS, either natively
or through a trusted proxy reporting HTTPS; `ALLOW_INSECURE_ENROLLMENT=true`
opts in to plaintext for trusted local testing. Review
[COMPATIBILITY.md](COMPATIBILITY.md) and the v1.11 upgrade notes in
[CHANGELOG.md](CHANGELOG.md) before upgrading from v1.10 or earlier.

The support table takes effect when [GitHub Releases](https://github.com/CodesWhat/portwing/releases) publishes v1.12.0. The v1.11 line stays supported until then.

| Version | Supported |
| --- | --- |
| 1.12.x (latest stable) | :white_check_mark: |
| 1.11.x | :x: |
| 1.10.x | :x: |
| 1.9.x | :x: |
| 1.8.x | :x: |
| 1.7.x | :x: |
| 1.6.x | :x: |
| 1.5.x | :x: |
| 1.4.x | :x: |
| 1.3.x | :x: |
| 1.2.x | :x: |
| 1.1.x | :x: |
| 1.0.x | :x: |
| < 1.0 | :x: |

## Reporting a Vulnerability

If you discover a security vulnerability in Portwing, please report it responsibly.

**Do not open a public GitHub issue for security vulnerabilities.**

Instead, use [GitHub's private vulnerability reporting](https://github.com/CodesWhat/portwing/security/advisories/new) or email **<security@codeswhat.com>**. GitHub private reports are preferred because they keep report details private and tie disclosure to the advisory and fix workflow.

You can expect:

- **Acknowledgement** within 48 hours
- **Status update** within 7 days
- **Fix or mitigation** as soon as feasible, depending on severity

We appreciate responsible disclosure and will credit reporters in the release notes unless you prefer to stay anonymous.

## Scope

### In scope

- The Go agent — authentication (token, Argon2id `TOKEN_HASH`, Ed25519 per-request signatures), rate limiting, the Docker API proxy, the drydock and generic adapters, the edge-mode WebSocket tunnel, the enrollment endpoint, compose stack handling, the audit log, the MCP server, the health/metrics endpoints, and config parsing.
- The published container image at `ghcr.io/codeswhat/portwing:<tag>`, including its OCI SBOM attestation, build provenance, and cosign signatures.
- Any compiled binary or native `deb`/`rpm` package distributed via a GitHub release tagged `v0.x.x` or later, including its per-archive CycloneDX SBOM, cosign signature, and SLSA Build L2 provenance attestation (`gh attestation verify <asset> --repo CodesWhat/portwing`).

### Out of scope

- Drydock itself — separate project, report issues there.
- Third-party deployments of Portwing. If you find an unauthenticated agent exposed in the wild, contact that operator directly. We can help triage but we can't ship a fix for it.
- Denial-of-service via CPU/memory exhaustion from an *authenticated* client. An authenticated Portwing client already has full Docker control on that host; the trust boundary is the credential, and a client inside it is assumed to be cooperating in good faith.

If you're unsure whether something is in scope, err on the side of reporting — we'd rather deduplicate than miss a real bug.

## Threat model and container runtime identity

Portwing's job is remote Docker control: an authenticated client can do anything the Docker daemon allows. The primary security boundary is therefore **authentication**, not API filtering — and the controls below exist to keep credentials strong, replay-proof, and brute-force-resistant.

The published image runs as the dedicated **non-root `portwing` user (UID 65532)** — the final stage sets `USER 65532:65532`, and `/data/stacks` plus the user's home directory ship pre-owned by that UID so read-only-rootfs deployments work out of the box. Because the agent must open the host's Docker socket (`root:docker 0660` on typical hosts), a non-root agent needs the socket's group added at deploy time: `group_add: ["<gid>"]` in compose or `--group-add $(stat -c '%g' /var/run/docker.sock)` with `docker run`. Mounted credential files (tokens, Ed25519 keys) must be readable by UID 65532 — `chown 65532:65532` + `chmod 0400` on the host file is the recommended shape. Ed25519 authorized-key and private-key paths must resolve to regular files; on Unix the agent rejects world-readable and group/world-writable modes while allowing group-readable `0640` secret mounts. Permissions are checked on the opened descriptor to avoid path-swap races. If your environment genuinely requires the old behavior, `user: "0:0"` restores it. Be aware that root-vs-non-root is *not* the load-bearing boundary for this class of tool: any process that can reach the Docker socket can ask the daemon to create a privileged container and pivot to the host, regardless of its own UID. It does, however, remove a class of in-container nuisance (no root-owned files on volumes, no accidental privileged file access through other mounts) and satisfies `runAsNonRoot` admission policies without overrides.

The controls that materially harden a deployment:

- **High-entropy shared secrets** — generate `TOKEN` and the secret behind `TOKEN_HASH` with `openssl rand -hex 32`. Rate limiting is per IPv4 address and per IPv6 /64, so it slows guessing but doesn't stop an attacker with many sources; only entropy does.
- **Strong credentials** — set `TOKEN_HASH` (Argon2id PHC string from `portwing hash-token`) so a leaked config doesn't expose the credential, or use Ed25519 per-request signing (`AUTHORIZED_KEYS`) so no shared secret exists at all.
- **Read-only root filesystem, dropped capabilities, no new privileges** — `read_only: true`, `cap_drop: [ALL]`, `security_opt: ["no-new-privileges:true"]`. See `examples/` for ready-to-run compose files.
- **Socket filtering with sockguard** — put [sockguard](https://github.com/CodesWhat/sockguard) between Portwing and the Docker socket so even a fully compromised agent is constrained to an explicit API allowlist (`examples/docker-compose.with-sockguard.yml`).
- **Edge mode** — `DRYDOCK_URL` makes control traffic dial out over WebSocket; no inbound control port needs publishing. The unauthenticated operations listener still serves health, metrics, and audit export, so Edge mode binds it to loopback by default and refuses to start on a non-loopback `BIND_ADDRESS` unless `ALLOW_UNAUTHENTICATED_REMOTE=true` is also set. Choose that override only on an isolated monitoring network. Edge mode's controller trust is **TLS-only**: the signed hello (`PRIVATE_KEY_FILE`) lets the controller verify the agent, but nothing verifies the controller's identity in return, so `DRYDOCK_URL` must use `https://`/`wss://`. Portwing refuses to start with a plaintext `http://`/`ws://` `DRYDOCK_URL` unless `ALLOW_INSECURE_EDGE_URL=true` is also set, which is for trusted local testing only.
- **Rootless Docker on the host** — reduces the daemon's authority at the actual trust boundary.

**sockguard idle-session timeout:** when sockguard fronts the Docker socket, its `HijackHandler` force-closes any hijacked bidirectional stream — interactive `exec`/`attach` sessions — after 10 minutes with zero bytes of traffic in either direction (`hijackInactivityTimeout` in sockguard's `app/internal/proxy/hijack.go`). This limit doesn't exist when Portwing talks directly to `/var/run/docker.sock`. Operators pairing Portwing with sockguard should expect an idle terminal session (e.g. one left open with no keystrokes or output) to be dropped after 10 minutes of inactivity; send periodic traffic or reconnect if you need longer-lived idle sessions.

## Security measures

Portwing implements the following:

- **Authentication**: Standard mode fails closed without a configured credential. Raw-token verifiers retain a fixed-size SHA-256 digest and use `crypto/subtle`; Argon2id PHC hashes (`TOKEN_HASH`) never store the token in clear; Ed25519 request signatures (`AUTHORIZED_KEYS`) cover the full request target in version 2 and add nonce/timestamp replay protection; version 3 also binds the signature to the receiving agent's ID and, once a key signs it, locks that key out of version 2 and legacy signatures. `TOKEN` and `TOKEN_HASH` are mutually exclusive.
- **Enrollment**: optional single-use `ENROLLMENT_TOKEN` for bootstrapping the first Ed25519 key — retained and compared only as a fixed-size SHA-256 digest, burned on first **successful** use, audit-logged, and limited to one 64 KiB JSON value delivered within 10 seconds. At most two enrollment requests per client and 32 across the agent may be in flight. Bad credentials share the auth-failure limiter; malformed, timed-out, or oversized bodies feed a separate per-IP abuse limiter. The token is deliberately **not** burned on a failed attempt: doing so would let any unauthenticated caller disable enrollment with a single bad request. Use a high-entropy value (e.g. `openssl rand -hex 32`).
- **Rate limiting**: 10 failed auth attempts per source per minute, applied *after* credential verification, so a noisy caller's failures don't stop a valid credential from being checked. That doesn't make a controller immune on a shared address: its Ed25519 signatures and the one cold `TOKEN_HASH` recovery comparison still work, but a bearer can get 429 once a neighbour on the same address has spent the source's comparison allowance. The threshold decides the response, not how many guesses run: a locked-out source gets 10 further bearer comparisons per window, a correct credential returns its reservation, and once they are spent every bearer request from that source gets 429 without a comparison until the window ends. An Ed25519 signature is unaffected. A source is one IPv4 address or one IPv6 /64 prefix; at 10,000 tracked sources, new untracked sources are refused rather than let through. This is a speed bump, not a brute-force guarantee: it is keyed by address, so an attacker with many addresses or many /64s gets a budget for each. Shared-secret tokens (`TOKEN`, and the secret behind `TOKEN_HASH`) must be high-entropy, for example `openssl rand -hex 32`, so guessing is infeasible whatever the rate limit does; at most two cold Argon2id derivations agent-wide may be in flight. Excess cold work returns HTTP 429 before Argon2 memory allocation. Until the first successful `TOKEN_HASH` verification, a locked-out source gets one cold recovery comparison per failure window, so a legitimate controller that shares an address with a noisy caller can still recover while that comparison is unspent; at most one such recovery runs at a time, inside the cap of two. A failed comparison spends the opportunity without extending the window, a refusal for capacity leaves it available, and another caller on the same source can use it up first. A configured Ed25519 key is unaffected, since its signature is checked on a separate path.
- **Audit log**: structured JSON audit trail (`AUDIT_LOG`) of auth failures, enrollment attempts, and mutating operations.
- **TLS**: TLS 1.2+ with modern AEAD cipher suites only; certificate and key must be configured together or startup fails.
- **Docker Compose security**: root-confined symlink-resistant file writes, path traversal protection, env var validation and denylist, service name injection prevention, and refusal, before Compose runs, of any stack file reference the loaded Compose model declares outside the stack directory (env_file, label_file, build context, dockerfile, additional contexts and ssh keys, extends, include, secrets and configs files), remote includes and provider services. The check loads the project with compose-go, the library the bundled Compose CLI uses, and walks the merged model with symlinks resolved, before Compose starts. Compose then runs with the exact compose and env files that were checked. That covers declared references.
- **Compose sandbox**: on Linux 5.13 or later with Landlock enabled, Compose, Buildx and the docker CLI can run under a Landlock filesystem sandbox (`COMPOSE_SANDBOX`, default `auto`). When it's active, they can't open agent files outside the stack directory, whatever the stack says. When it isn't available, `auto` runs Compose without it and `required` refuses. Reads are confined from Landlock ABI 1; truncation needs ABI 3 (kernel 6.2), and `COMPOSE_SANDBOX=required` demands it. Compose can still read the registry credentials it needs, though credential helpers named in a Docker config can't run inside the sandbox, and the Docker socket and registry network stay reachable, so Sockguard remains the API boundary. SSH agent forwarding is off unless `COMPOSE_SSH_AGENT=allow`, in every sandbox mode. An executable, plugin directory or Docker config under `STACKS_DIR` refuses compose operations in every mode.
- **Resource limits**: WebSocket read (16 MB), buffered response body (16 MiB), exec body (10 MB), signed-request body (1 MB, 32 MiB for compose; unauthenticated bodies share a 128 MiB pool with at most 1/4 per source), enrollment body (64 KiB / 10 seconds), concurrent enrollment handlers (32 agent-wide / 2 per client), concurrent sessions (100, role=readonly keys together at most half of the stream sessions), cold Argon2 derivations (2), nonce LRU (10,000 per key).

### Nonce cache capacity

Capacity rejection returns HTTP 401 with `X-Portwing-Reason: nonce-capacity`
and increments `portwing_auth_failures_total{reason="nonce-capacity"}`. It is
distinct from `replay`, `timestamp-skew`, `unknown-key`, and `invalid-signature`.
Expiry follows insertion order because all entries share one retention TTL;
refusing a full cache of fresh nonces takes constant time, and each expired
entry is removed once. Capacity is counted per key ID, so a key that fills its
own share, such as a stolen `role=readonly` key sending signed requests the role
gate then refuses, gets `nonce-capacity` for itself and leaves every other key's
requests alone. Replay detection stays global across keys: a nonce recorded
under one key ID is refused under every other.

The nonce LRU cache (capacity controlled by `NONCE_LRU_SIZE`, default 10,000) tracks nonces within the ±60 s timestamp window to block replayed Ed25519-signed requests. At capacity the cache first evicts every entry past its retention TTL — those nonces can no longer pass the timestamp check, so dropping them opens nothing — and records the new nonce in the space that frees. If nothing has expired, the request is refused instead of being admitted unrecorded: accepting a nonce the cache cannot store would leave that exact request replayable for the rest of its timestamp window. Nonces are only recorded *after* a valid Ed25519 signature has been verified, so an unauthenticated attacker cannot fill the cache; the default 10,000 entries per key exceeds expected request volume for a single-host agent, and an operator driving more can raise `NONCE_LRU_SIZE`. A key removed on SIGHUP keeps its nonce entries until they expire, so worst-case memory is that size times the number of keys that have recorded nonces within the TTL, which includes recently removed keys, not only the currently authorized ones.

- **Minimal attack surface**: static binary, seven direct dependencies, stdlib crypto plus golang.org/x/crypto for Argon2id, scratch runtime with Alpine certificates/metadata and static Docker/Compose clients, without a runtime package manager.
- **Supply chain**: SHA-pinned GitHub Actions with harden-runner on every job, weekly govulncheck/grype/gosec scans, OpenSSF Scorecard, cosign-signed images, SLSA Build L2 provenance, per-archive CycloneDX SBOMs, and a container-image SBOM attestation on every release.
- **Vulnerability gates**: what ships is hard-gated. Grype fails every PR on HIGH/CRITICAL findings in Go modules, the pre-push and Go CI Qlty osv-scanner check covers `go.mod`/`go.sum`, and the image scans cover the built and published images. The website and docs build toolchain (`package-lock.json`) never ships in the binary or image, so its findings fail only PRs that change a `package.json` or `package-lock.json`, plus the scheduled and manual runs; on other PRs they show up as warnings.
- **Published-image rescan**: every Monday, Grype rescans the currently published GHCR release image (the latest non-prerelease tag, all three platforms: `linux/amd64`, `linux/arm64`, and `linux/arm/v7`) at the same HIGH/CRITICAL cutoff and `.grype.yaml` suppressions used at release time, so a CVE disclosed after a release ships doesn't go unnoticed until the next one. A failing scan fails the workflow run and uploads SARIF results to the Security tab; the lane runs on the Monday cron and on manual dispatch, and isn't wired into the automated quality-lane tracking-issue notifier, so a red run has to be caught in the Actions tab.

## What to include in a report

A good report makes triage fast and reduces the risk we misread the severity. Please include as much of the following as you can:

- **Portwing version and image digest** — `GET /api/v1/version` (or `portwing version`) and the digest of the image you tested (`docker image inspect`).
- **Reproducer** — the minimal config, environment, and request(s) that demonstrate the issue. If it needs a specific Docker daemon version or adapter (`drydock` vs `generic`), say which.
- **Observed behavior** — what Portwing did, including any relevant audit-log lines, `X-Portwing-Reason` headers, and status codes.
- **Expected behavior** — what you believe Portwing should have done instead, and why.
- **Impact assessment** — your read on severity, who it affects, and whether it requires a valid credential, network position, or host access.
- **Disclosure timeline** — when you found it, whether you've told anyone else, and whether a specific embargo date suits you.

If the bug involves a supply-chain concern (a tampered image, a cosign verification failure, a compromised dependency), also include the exact `cosign verify` / `gh attestation verify` command you ran and its full output.
