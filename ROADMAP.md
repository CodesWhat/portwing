# Portwing Roadmap

> Portwing is stable software. The current release line is `v1.12.0`.
> The v1.2 line requires TLS for enrollment by default and uses a glibc-free
> container runtime.
> [GitHub Releases](https://github.com/CodesWhat/portwing/releases) lists what's published. This roadmap describes
> direction and priorities — not commitments. Items and ordering may change
> between releases. For the authoritative record of what has shipped, see the
> [CHANGELOG](CHANGELOG.md).

This direction covers work through August 2027.
Items without a release assignment remain demand-driven rather than promised.

## Shipped — edge mode, hardening, and quality gates

The security-hardening, release/supply-chain, test-coverage, and edge-tunnel
work previously tracked here as "in progress" landed across v0.5.0 through
v0.9.0 — see [CHANGELOG.md](CHANGELOG.md) for the itemized history. In
particular:

- **End-to-end edge mode.** Drydock 1.5 first shipped the matching
  `/api/portwing/ws` controller endpoint (Ed25519-only); Drydock 1.6 enables
  the stable `portwing/1.0` endpoint by default. Portwing can dial out and
  manage NAT'd / firewalled hosts with no inbound control port published.
- **Edge tunnel robustness.** Ordered exec I/O, a single-writer outbound
  backpressure path with per-frame write deadlines and slow-consumer eviction,
  and a dedicated wire-contract test harness (`internal/edge/wire_contract_test.go`).
- **Three-tier fuzzing, soak testing, and benchmark tracking** in CI, at
  parity with sockguard's quality posture — `quality-fuzz-nightly.yml` /
  `quality-fuzz-monthly.yml`, `quality-soak-weekly.yml`
  (`benchmarks/cmd/{mockdocker,loadgen}` + `scripts/soak.sh`), and
  `quality-bench-monthly.yml`.
- **Reproducible base images.** `Dockerfile`, `Dockerfile.armv7`,
  `Dockerfile.dev`, `Dockerfile.release`, and `.clusterfuzzlite/Dockerfile`
  pin every base image by digest, and Renovate keeps the digests current.
- **Controller-owned watcher/update execution.** Portwing marks the Docker
  watcher as `transport=docker-api`, `execution=controller`, and
  `events=portwing`; Drydock runs its native watcher and update trigger through
  Portwing over Standard HTTP or Edge correlated requests. The complete v0.9
  feature path requires Drydock `v1.6.0-rc.11+` while the stable wire contract
  remains `DrydockCompat` 1.4.0.
- **Shared Edge audit export.** The cursor-based NDJSON exporter is available
  on Edge Mode's private operations listener, with deployment examples that
  isolate its intentionally unauthenticated trust boundary.

## Shipped in `v1.0`

`v1.0` shipped once these concrete, verifiable items were met, rather than on
a calendar date:

- **Completed 2026-08-29 (re-verified 2026-10-26): Competitive review gate.**
  The market audit is published at
  [portwing.codeswhat.com/docs/competitive-landscape](https://portwing.codeswhat.com/docs/competitive-landscape). Comparison claims must
  stay tied to primary sources. The audit found no missing container lifecycle,
  streaming, Compose, observability, or authentication primitive that requires
  new Portwing code for v1.0. The release review refreshed primary-source
  evidence for the current peer versions, with edition and artifact limits
  recorded on the canonical page. Recheck claims that change.
- **Completed 2026-08-29: Tagged acceptance matrix.** Published Portwing's
  then-current release, Drydock v1.6.0, and Sockguard v2.0.0 artifacts passed the full
  Standard/Edge matrix in the
  [hosted conformance run](https://github.com/CodesWhat/sockguard/actions/runs/33283283870).
  A real Drydock controller exercised enrollment, overlapping-key rotation,
  revocation, two SIGHUP reloads, and clock-skew rejection and recovery. The
  legacy-floor row passed alongside the current Standard and Edge rows.
- **Completed for rc.1: Candidate artifact verification.** The exact
  published candidate passed Standard, Edge and legacy-floor rows with Drydock
  [v1.6.0](https://github.com/CodesWhat/sockguard/actions/runs/38836428734) and
  [v1.6.1](https://github.com/CodesWhat/sockguard/actions/runs/38837070094), both
  with Sockguard v2.2.10. These runs did not verify later development work.
- **Completed for rc.2: Final candidate evidence.** The rc.2
  [release run](https://github.com/CodesWhat/portwing/actions/runs/40236426154)
  passed, including Verify Published and the cosign attestation, the
  per-platform Grype scans and the native package checks. The
  [sockguard tri-tool conformance run](https://github.com/CodesWhat/sockguard/actions/runs/40266007939)
  passed with Drydock v1.7.0 and Sockguard 2.2.11. Managed rotation was run on
  the NAS with Drydock v1.8.0-rc.1 against image digest
  `sha256:4ef115970be2ceacfb58cdc603745da509b7637a62501507a40f300633048c3e`,
  and the published image passed a smoke run on the mainframe. Each later release needs its own published-artifact verification;
  see [COMPATIBILITY.md](COMPATIBILITY.md) for the exact runs.
- **Completed for v0.8 — Edge-mode graduation.** Drydock 1.6 enables
  `/api/portwing/ws` by default, with `DD_EXPERIMENTAL_PORTWING=false` retained
  as an emergency disable. Drydock's `quality-portwing-fleet-soak.yml` runs the
  real cross-repo multi-agent soak: reconnect storms, sustained exec sessions,
  continuous logs, and controller-side backpressure with machine-checked RSS
  and heap budgets. Portwing's own weekly soak separately covers the
  Standard/generic HTTP path and SSE churn under an RSS-growth budget.
- **Completed for v0.8 — Published wire/API stability policy.** Semantic-versioning guarantees for
  the HTTP API surface, the environment-variable surface, and the
  MCP tool surface and `DrydockCompat` wire contract are defined in
  [STABILITY.md](STABILITY.md).
- **Completed for v0.8 — Package-manager distribution.** Signed/checksummed `deb`/`rpm` packages
  built through the existing GoReleaser pipeline, so installation doesn't
  require a container image or pulling the raw binary off GitHub Releases.
  A Homebrew tap shipped alongside them at the time and has since been
  retired along with the macOS binaries; Mac users run the container image.
- **Completed for v0.8 — Continuous edge logs.** The `dd:container_log_*`
  namespace now supports correlated stdout/stderr chunks, explicit end/error
  frames, viewer cancellation, bounded agent/controller queues, and a legacy
  one-shot fallback for mixed-version fleets.
- **Completed for v0.8 — Operational ergonomics.** Mode-aware liveness and
  readiness, shared standard/edge metrics, cursor-based NDJSON audit export,
  and ready-to-run Compose/Kubernetes observability examples.
- **Completed for v0.9 — Controller-owned update integration.** Additive
  watcher transport/ownership/event markers, component-before-inventory Edge
  ordering, no remote-trigger advertisement, and documented Standard/Edge
  proxy paths are coordinated with Drydock `v1.6.0-rc.11+`.
- **Completed for v0.9 — Edge audit export hardening.** Standard and Edge
  modes share one exporter implementation; public docs and Kubernetes examples
  explicitly isolate Edge Mode's unauthenticated operations listener.
- **Completed for the initial v1.0 candidate: Versioned docs archive.** The `v0.9` docs
  were frozen from the final v0.9 release tag and are served at `/docs/v0.9/...`,
  with their source tree verified by the archive contract. The live
  `docs/content/docs/current/` tree serves at the unversioned `/docs/...` URLs
  and now includes the rotation feature. Preserve frozen archives when
  preparing later release lines. The v0.9 line is no longer supported as of
  v1.0.
- **SLSA Build L2 is the ceiling for now.** Provenance attestation (see
  [RELEASING.md](RELEASING.md)) stays at Build L2 because GoReleaser, cosign,
  and attest all run inline inside `release.yml`. Build L3 needs an isolated,
  org-shared reusable release workflow in `CodesWhat/.github`; none exists yet
  for any CodesWhat repo. The trigger is that workflow landing — portwing's
  release job moves onto it then, not before.

**Shipped in v1.0, first available in rc.2: controller-assisted
two-key rotation.** Opt-in durable managed credentials, Standard replacement
proof and Edge signed-hello handoff require Drydock v1.8.0-rc.1+ on the v1.8
line. Operator docs, API and release metadata record the supporting tags together
in [COMPATIBILITY.md](COMPATIBILITY.md#controller-assisted-rotation).

**For later releases:** rerun conformance against the exact new artifacts and
record the successful hosted runs. Earlier evidence does not carry forward. Keep
release/support metadata aligned; the existing wire level does not establish
additive feature support. Follow
[RELEASING.md](RELEASING.md#release-documentation-and-compatibility).
Legacy query-free HTTP signatures have no scheduled removal.

**Shipped in v1.1: audience-bound signatures.** Ed25519 signature version 3
binds a request to one agent, with a stable agent ID kept under
`/data/credentials`. It needs Drydock 1.9 or later; version 2 and legacy
signatures stay accepted. See [COMPATIBILITY.md](COMPATIBILITY.md#http-signature-compatibility).

**In v1.2: enrollment requires TLS.** Native TLS or exactly one
`X-Forwarded-Proto: https` value from a direct peer in `TRUSTED_PROXIES` is
required, unless `ALLOW_INSECURE_ENROLLMENT=true` opts in to plaintext for
trusted local testing. The proxy must overwrite the header and the backend
listener must stay private. Version 1.1.x only warns at startup.

**In v1.3: optional client certificates.** Native Standard HTTPS can require an
operator-managed client certificate through `TLS_CLIENT_CA`, in addition to
existing request authentication. The local healthcheck supports a dedicated
client certificate and preserves server-leaf verification. Since v1.9, `SIGHUP` reloads the certificate, key and client CA without a
restart. Edge mode and reverse-proxy certificate headers are outside this option.

**In v1.3: unique capability advertisements.** Standard info and Edge hello keep
each case-sensitive capability once, in first-seen order. Wire compatibility is
unchanged.

**Shipped in v1.4: container lifecycle events.** Container die, oom, stop, start and
restart events are forwarded to Drydock as `dd:container_event` for state
alerts, in Standard and Edge mode. Patch releases through v1.4.3 fixed edge
backpressure, log streaming, Compose project naming and release verification.

**Shipped in v1.5: correctness, robustness and gates.** A completion-plan pass
fixed sporadic 429s on valid requests, signed Compose bodies up to the documented
32 MiB, graceful shutdown with open streams, edge backpressure and upload
budgets, and `docker compose` deploys killed by a dropped tunnel. It also
tightened auth rate limiting, added audit cursor generations and `key_id` on
audit records, and made Compose deploy file modes configurable.

**Shipped in v1.6: request timeouts, cancel and enrollment.** The
`dd:request-timeout` hint lets a controller set a per-request deadline for long
Docker calls, `dd:cancel` abandons one in-flight Edge request, and Edge
first-start enrollment (`ENROLL_CODE`) generates the agent key on the host. The
macOS binaries and Homebrew cask were removed, so Mac users run the container
image. CI also reuses a verified dev-tree run for promotion PRs. See
[CHANGELOG.md](CHANGELOG.md).

**Shipped in v1.7: audit hardening and verified releases.** The 2026-11-29
audit landed in two waves: a signature replay floor that survives restarts, a
bounded audit ring that unauthenticated floods can't push privileged records out
of, a shared pre-auth upload pool, and per-source limits on bearer guesses.
`PORTWING_METRICS_AUTH_FILE` adds a read-only credential that can scrape
`/metrics` and nothing else. Compose requests that carry `registryAuth` now log
in with request-scoped registry credentials instead of sharing login state.
Releases are published as a draft and promoted only after the image and
packages are verified. A follow-up patch release fixed
[GHSA-x9mf-hwwc-68p3](https://github.com/CodesWhat/portwing/security/advisories/GHSA-x9mf-hwwc-68p3):
unauthenticated callers could hold the pre-auth body pool and get signed
requests refused with 429. See [CHANGELOG.md](CHANGELOG.md).

**Shipped in v1.8: compose env and secret file checks.** `clearEnvFile` on a
compose deploy removes a stale `.env.drydock` and skips `--env-file` for that
run. The bundled Docker Compose plugin moves to v5.8.1 and the bundled Sockguard
presets match Sockguard 3.0.0. Startup now refuses credential files that world
can read, that group or world can write, or that aren't regular files. Secret
files (`TOKEN_FILE`, `DD_AGENT_SECRET_FILE`, `ENROLLMENT_TOKEN_FILE`,
`ENROLL_CODE_FILE`, `PORTWING_METRICS_AUTH_FILE`) are also refused when group
can read them, so use mode `0600` or `0400`.
`ALLOW_GROUP_READABLE_SECRETS=true` still permits group read for those secret
files on Docker and Kubernetes secret mounts. Private keys and state files
accept mode `0640` whether or not that setting is on. See
[CHANGELOG.md](CHANGELOG.md).

**Shipped in v1.9: access control and observability.** `SIGHUP`
reloads `TLS_CERT`, `TLS_KEY` and `TLS_CLIENT_CA` in Standard mode, so renewals
need no restart; an invalid reload is refused and the old material keeps
serving. `ALLOWED_CIDRS` restricts which source addresses can reach the
Standard-mode listener (the edge operations listener isn't covered).
`DISABLE_EXEC` and `DISABLE_COMPOSE` turn off the exec, attach and compose
routes; container create plus start still works, so pair them with Sockguard or
a socket policy. `/metrics` adds container state and health gauges, which
include stopped containers, and Docker lifecycle event counters. A `readonly`
key role for Standard mode gives MCP clients and monitors a key limited to read
routes and the MCP endpoint. Container events are kept in a bounded in-memory
ring (512 events, 1 MiB, 15 minutes) and replayed after an Edge tunnel drop or a
Docker socket gap, flagged `replayed: true` and carrying `timeNano` and
`dedupeKey` (capability `event-replay`). Releases also ship a cosign-signed
`install-package.sh` that verifies and installs the deb or rpm. See
[CHANGELOG.md](CHANGELOG.md).

**Shipped in v1.10: compose file boundaries and Podman detection.** Compose
`up` and `pull` are refused when the stack references a file outside its own
directory. On Linux 5.13 and later with Landlock, Compose also
runs under a filesystem sandbox (`COMPOSE_SANDBOX`, default `auto`), and it no
longer gets the agent's SSH agent unless `COMPOSE_SSH_AGENT=allow`. File updates
are journaled under `STATE_DIR`, so the next start can recover an interrupted
one. A refused stack can still be stopped, inspected and removed by its Compose
project labels, without removing volumes. `COMPOSE_VERSION_CHECK` checks the
host's Compose on native installs. The proxy serves only the Docker-compatible
API and refuses Podman's `/libpod` routes, and with `DOCKER_SOCKET` unset and no
Docker socket Portwing can detect a Podman socket. Drydock `die` events take
their exit code from engine inspect, and the `api_request` audit record of a
refused request now says `denied`. These narrow what earlier releases accepted, so read the upgrade notes
in [CHANGELOG.md](CHANGELOG.md).

**Shipped in v1.11: safer compose update recovery.** Recovery of an interrupted
update keeps the new files only when the compose input guard accepts them, and
holds the stack when the guard can't decide. A file saved while an update is
being undone is kept, and pruning the retained backups is done per stack. File
keys that collide by case or Unicode normalization, or that use a `.portwing-`
name, are refused. Read the upgrade notes in [CHANGELOG.md](CHANGELOG.md).

**Shipped in v1.12: hybrid post-quantum key exchange.** The Standard HTTPS
listener offers `X25519MLKEM768` alongside X25519 and P-256. It needs TLS 1.3
and a client that supports it, and certificates and request signatures don't
change. Delete in Drydock no longer removes the running container on a
Portwing host. The examples pin Sockguard 3.5.15.

**Next.** Drydock v1.9.0-rc.3 (prerelease) and later send the request-timeout
hint and cancel.
Drydock v1.9.0-rc.4 (prerelease) and later support
enrollment; see [COMPATIBILITY.md](COMPATIBILITY.md).

Controller-managed upgrade/rollback waves remain controller-owned. A controller can
upgrade Portwing today with no agent change (the documented replacement sequence,
Standard mode is out of scope, and the rollback gap is covered in
[Drydock integration](https://portwing.codeswhat.com/docs/drydock-integration)).
New transport work needs a concrete failing case. Neither direction
expands the socket policy or introduces an agent self-update path.

## Non-goals

- **Container orchestration** — Portwing controls a single host's Docker daemon.
  It is not a scheduler and not a Swarm / Kubernetes replacement.
- **A bundled UI** — Portwing is an agent; the control plane (e.g. Drydock) owns
  the user-facing interface.
- **Host administration** — arbitrary host shells, host-file browsing, volume
  backup, and secrets-vault behavior do not belong in the agent.
- **Fleet product features** — RBAC, GitOps, schedules, alert routing,
  vulnerability workflows, and agent rollout policy belong in Drydock.

---

*Detailed internal planning is tracked separately and intentionally not
published here.*
