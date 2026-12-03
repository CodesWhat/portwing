// SPDX-License-Identifier: MIT

import type { ComparisonRouteRawConfig } from "@/lib/comparison-route-data/types";
import { SITE_CONFIG } from "@/lib/site-config";

export const arcaneComparisonRouteData = {
  slug: "arcane",
  comparisonTable: `
Remote Docker control|Yes (Arcane Agent)|Yes (Portwing agent)|tie
Connection modes|Outbound only (gRPC with WebSocket fallback); v3.0.0 removed direct agents and polling|Standard HTTP/S; persistent edge WebSocket|self
Agent authentication|Single-use or reusable enrollment tokens exchanged for an agent key; optional auto-enrolled agent mTLS with ML-DSA-87 keys for new CAs and agent keys|Request-bound Ed25519 HTTP signatures or configured shared secret; signed edge hello; classical signatures|tie
Transparent Docker API|No (Arcane-specific API)|Yes|self
Docker socket hardening|Recommended wollomatic method/path proxy for the manager; raw-socket remote-agent examples|Recommended Sockguard method/path presets for the agent|tie
Audit location|Agent/controller events; OTLP logs and traces|Structured agent request audit with cursor-based NDJSON export|tie
Release verification|Cosign images/checksums, SPDX SBOMs and build provenance verified on v2.16.1; v3.x not re-verified (v3.2.1 assets include a Sigstore bundle)|Cosign + CycloneDX SBOM + SLSA Build L2 provenance|tie
Fleet UI, RBAC, GitOps, scans, and Swarm|Yes|Owned by Drydock; Swarm is an agent non-goal|competitor
Prometheus agent scrape endpoint|Yes, opt-in exporter (v3.2.1 source inspection, not run); also OTLP|Yes|tie
Documented read-only MCP endpoint|Not documented|Yes|self
License|BSD-3-Clause|MIT|tie
`,
  highlightsTable: `
keyround|Different Authentication Options|Arcane offers opt-in agent mTLS where new CAs and agent keys use ML-DSA-87. Agents under an existing P-384 CA keep classical certificates until renewal, and the agent key from enrollment remains part of the flow. This does not establish post-quantum key exchange. Portwing uses classical Ed25519 for request-bound HTTP signatures and its signed edge hello; standard mode can also use configured shared-secret authentication.
shieldcheck|Compare the Actual Socket Policy|Arcane recommends a wollomatic method/path allowlist for its manager, including builds and Swarm. Its remote-agent examples mount the raw socket. Portwing recommends Sockguard presets scoped to the agent's needs, with builds denied by default and explicit opt-in build presets.
network|Transparent Docker Compatibility|Portwing preserves Docker Engine request and response formats for compatible clients. Arcane exposes its own controller API and UI workflows.
activity|Mediation-Point Audit|Portwing records API, authentication, enrollment, Compose, and exec activity at the host agent and supports cursor-based export. Arcane persists agent and controller events and can export logs and traces through OTLP.
packagecheck|Both Publish Verifiable Artifacts|On v2.16.1, Arcane image signatures and signed checksums verified successfully (v3.x was not re-verified); its images also carry SPDX SBOMs and BuildKit/GitHub provenance statements. Portwing publishes Cosign signatures, CycloneDX SBOMs, and SLSA Build L2 provenance. SBOM format is a difference, not evidence that Arcane lacks provenance.
bot|Read-Only MCP|Portwing exposes five read-only host and container inspection tools over MCP. Arcane does not document an MCP endpoint in the reviewed material.
`,
  highlightIconMap: {
    keyround: "key",
    shieldcheck: "shield-check",
    network: "plugs-connected",
    activity: "heartbeat",
    packagecheck: "package",
    bot: "cpu",
  },
  metadataTitle: "Arcane Agent vs Portwing — Remote Docker Agent Comparison",
  metadataDescription: `Compare Arcane Agent v3.2.1 and Portwing v${SITE_CONFIG.version} across edge transport, ML-DSA-87 mTLS and Ed25519 auth, Docker API compatibility, socket policy, auditing, and fleet scope.`,
  metadataKeywords: [
    "arcane agent vs portwing",
    "arcane docker alternative",
    "remote docker agent comparison",
    "docker edge agent mtls",
    "docker agent ed25519 auth",
    "docker socket proxy",
  ],
  openGraphDescription:
    "Arcane and Portwing both manage remote Docker hosts. Compare Arcane's outbound-only agents and mTLS with Portwing's signed requests, transparent API, Sockguard policy, audit export, and MCP.",
  twitterDescription: `Arcane Agent v3.2.1 vs Portwing v${SITE_CONFIG.version}: transport, authentication, socket policy, audit, and product scope.`,
  competitorName: "Arcane",
  heroTitle: "Arcane vs Portwing",
  heroDescription: (
    <p>
      Arcane v3.2.1 is a broad Docker management platform with outbound-only agents (v3.0.0 removed
      direct agents and polling), RBAC, GitOps, scanning, Swarm, and opt-in agent mTLS that uses
      ML-DSA-87 keys for new CAs and agents. Agents under an existing ECDSA P-384 CA keep their
      P-384 certificates until renewal, then move to an ML-DSA-87 key. Portwing v
      {SITE_CONFIG.version} is a narrower access agent for Drydock, focused on{" "}
      <strong>
        replay-resistant signed requests, transparent Docker compatibility, Sockguard policy, and
        mediation-point audit
      </strong>
      . Reviewed December 2, 2026.
    </p>
  ),
  migrationTitle: "Evaluating Arcane Agent?",
  migrationDescription:
    "Choose the controller first. Arcane Agent belongs to Arcane's integrated UI and fleet model; Portwing belongs to Drydock and can also expose a generic REST or transparent Docker API. If moving to Portwing, use the matching Sockguard preset and Ed25519 keys, then validate every required Arcane workflow against Drydock rather than assuming controller-level parity.",
  jsonLdName: "Arcane Agent vs Portwing — Remote Docker Agent Comparison",
  jsonLdDescription: `Evidence-backed comparison of Arcane Agent v3.2.1 and Portwing v${SITE_CONFIG.version} for remote Docker access.`,
} satisfies ComparisonRouteRawConfig;
