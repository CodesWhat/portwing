# Compatibility and Stability Policy

This document defines the compatibility promises Portwing makes from `v1.0`,
the first stable release. These guarantees are binding semver commitments.

The version matrix in [COMPATIBILITY.md](COMPATIBILITY.md) remains the
authoritative record of which Portwing, Drydock, and sockguard releases are
tested together.

## Versioning

Portwing follows Semantic Versioning:

- **Patch releases** fix defects or security issues without intentionally
  changing documented behavior.
- **Minor releases** add backward-compatible functionality and may deprecate
  behavior.
- **Major releases** may remove deprecated behavior or otherwise make breaking
  changes.

An urgent security fix may narrow or disable unsafe behavior in a patch or
minor release. The release notes must identify the exception, its impact, and
the migration path.

## HTTP and OpenAPI surface

Beginning with the first `v1.0` release, the following documented surfaces are stable:

- the generic REST and SSE API under `/api/v1`;
- the documented Drydock-compatible HTTP and SSE routes;
- `/ready`, `/_portwing/health`, `/_portwing/info`, `/_portwing/metrics`,
  `/_portwing/audit`, `/_portwing/audit/export`, and `/_portwing/mcp`;
- `/health` as a minimal unauthenticated liveness response; and
- Ed25519 HTTP signature versions 2 and 3, including their exact escaped-path
  and raw query request target and, for version 3, the `portwing-sig-v3`
  canonical bytes bound to the agent ID.

The following are backward-compatible:

- a new endpoint or event type;
- a new optional request field, query parameter, or response field;
- a new enum value where consumers are documented to tolerate unknown values;
- additional response headers; and
- a new optional authentication mechanism that does not weaken an existing
  one.

The following require a major release once `v1.0` ships:

- removing or renaming an endpoint, event, field, or required header;
- making an optional input required;
- changing an existing field's type or documented meaning;
- narrowing accepted input or changing success into failure for a previously
  valid request, except for a documented security fix; or
- weakening authentication, authorization, replay protection, or rate limits.

The raw Docker API proxy is intentionally outside this guarantee. Its paths,
payloads, and behavior follow the connected Docker daemon's negotiated API
version. Experimental endpoints are also outside the guarantee until their
documentation explicitly marks them stable.

## Audit event and export schemas

The structured audit sink schema, event identifiers, and ring-buffer export
schema documented in the audit logging reference are stable beginning with
`v0.8.0`. This earlier guarantee exists so external collectors can safely
persist and index security records before Portwing reaches v1.

Minor releases may add a new event identifier or optional field. Removing or
renaming an event or field, changing a field's type or meaning, reusing an
identifier for a different event, or changing cursor ordering is breaking.
The sink and export schemas intentionally differ: sink records use
`time`/`level`/`msg`, while ring and NDJSON export records use `cursor`/`ts`.
Both variants are covered by this policy.

## Environment variables

At `v1.0`, every variable in the configuration reference is stable in name,
value grammar, default, precedence, and security semantics.

Adding an optional variable is backward-compatible. Renaming or removing a
variable, changing its default, rejecting a previously valid value, or changing
precedence is breaking unless the old behavior is retained through a
deprecation alias. Secret-file variants remain subject to the same guarantee as
their inline counterparts.

Variables are deprecated through the process below. Undocumented internal test
variables are not public API.

## MCP surface

The MCP endpoint was experimental through `v0.x`. From `v1.0`, the
documented JSON-RPC transport, tool names, input schemas, output schemas, and
read-only security model become stable.

Adding a tool, an optional tool argument, or an optional result field is
backward-compatible. Removing or renaming a tool, making an argument required,
changing a field type, or granting an existing tool new mutation authority is
breaking. A new mutating MCP surface, if ever introduced, must use a separately
documented opt-in and must not silently change the existing read-only endpoint.

## Portwing/Drydock wire contract

The `portwing/1.0` WebSocket subprotocol consists of the envelope and message
shapes documented in `internal/protocol/messages.go` and
`docs/drydock-integration.md`.

Both peers must:

- ignore unknown JSON object fields;
- ignore unknown message types after logging them;
- correlate concurrent operations with `requestId` where the message defines
  one;
- preserve the ordering guarantees documented for exec input/output; and
- bound frames, queues, concurrent work, and stream lifetimes.

Adding an optional field or a new message type is backward-compatible. Removing
or renaming a message or field, changing its type or meaning, adding a required
field, or changing ordering/correlation semantics is breaking.

`drydockCompat` in the agent hello and `serverCompatLevel` in the controller
welcome use `MAJOR.MINOR.PATCH` syntax but the major component is the wire
compatibility epoch. A major mismatch is operator-visible and is not considered
a supported pairing. Minor and patch components may document additive
capabilities without rejecting the connection. Product versions and wire
compatibility versions are independent.

The exact supported product pairings and capability notes live in
[COMPATIBILITY.md](COMPATIBILITY.md). Every release must run contract tests
against the oldest and newest Drydock versions listed for that Portwing release
before the matrix is updated.

## Deprecation process

A stable feature can be deprecated only when all of the following are true:

1. The changelog and relevant reference page name the deprecated behavior.
2. Runtime use produces a bounded, actionable warning when practical.
3. A replacement or migration is documented.
4. The deprecated behavior remains functional for at least one minor release
   and 90 days.
5. Removal occurs only in the next major release.

Security fixes may shorten this window when continuing the behavior would leave
operators exposed. The advisory and release notes must explain the exception.

## Planned for the next major release

These changes break a stable surface, so they wait for v2.0.0. Each one is
listed here before it ships so operators can plan for it.

- **Health detail opt-in.** In standard mode the unauthenticated health
  routes, `/_portwing/health` and `/ready`, report the exact agent version and
  process uptime by default today. In v2 a new `HEALTH_EXPOSE_DETAILS` setting,
  off by default, will control that. With it off, `version` is `""` and
  `uptimeSeconds` is `0`; the fields stay in the response so parsers don't
  break. Monitors that read either value from a health route should read the
  version from the authenticated `/_portwing/info` route and uptime from
  `/metrics`, or set `HEALTH_EXPOSE_DETAILS=true`. With authentication on, both
  routes need a credential. For `/metrics`, a monitor can use the separate
  read-only credential from `PORTWING_METRICS_AUTH_FILE` instead of the
  standard one.

## Change-control gates

A release that changes a stable surface must update the corresponding artifact:

- `api/openapi.yaml` and API contract tests for HTTP changes;
- the audit logging reference and cursor/export tests for audit schema changes;
- the configuration reference and parser tests for environment changes;
- MCP protocol/tool tests for MCP changes;
- Portwing and Drydock wire-contract tests for WebSocket and wire-contract changes; and
- `COMPATIBILITY.md`, the changelog, and operator documentation for any support
  or deprecation change.

Protected-branch checks and required reviews remain mandatory for these
changes. Compatibility is not established by bypassing either repository's
ruleset.
