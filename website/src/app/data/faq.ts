// SPDX-License-Identifier: MIT

import { SITE_CONFIG } from "@/lib/site-config";

export const faqItems: Array<{ question: string; answer: string }> = [
  {
    question: "What does Portwing cost to run?",
    answer:
      "Portwing is self-hosted, MIT-licensed software with no software license fee. You provide and operate the Docker hosts, networking, and storage. Sponsorship helps fund project upkeep; it doesn't cover your deployment's running costs.",
  },
  {
    question: "What is Portwing and how does it relate to Drydock?",
    answer:
      "Portwing is a lightweight Go agent that connects a Docker host to Drydock. Drydock is the orchestrator: it manages container update policies, schedules checks, and sends update actions. Portwing is the agent it talks to on each host: it sits next to the Docker socket, proxies the Docker Engine API to Drydock, and handles container lifecycle actions on request. Without an agent on each host, Drydock can only reach hosts it has a direct network path to. Portwing adds two connection options: standard mode (Drydock connects inbound to the agent's HTTP port) and edge mode (the agent dials out to Drydock over a WebSocket, so NAT and firewalled hosts work too).",
  },
  {
    question: "What are standard mode and edge mode, and which should I use?",
    answer:
      "Standard mode runs an HTTP/SSE server on port 3000. The Drydock controller connects inbound, calls the agent's inventory endpoints, and holds a long-lived SSE stream for real-time events. Use it when the host is reachable from your Drydock instance. Edge mode flips the control direction: the agent dials out to Drydock over the stable portwing/1.0 WebSocket tunnel, so no inbound control port is published. Its unauthenticated local operations listener must remain private. Use Drydock v1.6.0-rc.11+ with Portwing v0.9.0 or later for the complete controller-owned watcher/update feature path.",
  },
  {
    question: "How does Ed25519 authentication work and why use it over a shared token?",
    answer:
      "In Standard mode, configure Ed25519 to give each client its own key and sign individual HTTP requests. Version 2 covers the method, escaped path and exact query, body hash, timestamp, and nonce; version 3 also binds the signature to the receiving agent's ID. The agent checks timestamps and nonces for replay protection. Public keys can be reloaded with SIGHUP. Standard mode also supports shared-secret authentication, so deploying Portwing alone does not select request signing. Edge mode requires an Ed25519-signed hello over TLS by default; ALLOW_INSECURE_EDGE_URL=true permits plaintext controller URLs for trusted testing only. Later WebSocket messages use that authenticated connection and aren't individually signed. Neither authentication mode grants narrower Docker permissions. Use a separately configured Sockguard policy to restrict Docker operations.",
  },
  {
    question: "Is it safe to expose Docker control through Portwing? What's the security model?",
    answer:
      "Portwing is not a firewall — it is an authenticated transport. Out of the box it authenticates callers and proxies Docker API requests to the daemon. If you want a socket-level allowlist that blocks individual Docker API paths and request body properties (privileged mode, host mounts, capability additions), pair Portwing with sockguard: sockguard writes a filtered unix socket into a shared volume, and Portwing talks to that filtered socket instead of the raw /var/run/docker.sock. The recommended compose file ships with this two-layer configuration pre-wired. All official images run with read_only: true, cap_drop: ALL, no-new-privileges, and Docker secrets instead of inline tokens. Edge mode publishes no inbound control port, but its local operations listener exposes metrics and audit export without inbound auth and must stay on a trusted network.",
  },
  {
    question: "What does the audit log record and how do I enable it?",
    answer:
      "Set AUDIT_LOG to a file path, stdout, or stderr. The agent writes one JSON record per line for every security-relevant event: authenticated API calls (api_request), failed auth attempts (auth_failure), rate-limit blocks (rate_limited), Compose lifecycle operations (compose_op), exec tunnel opens (exec_start), Ed25519 key enrollments (enrollment), key rotation (key_rotation), signature locks (signature_lock), and TLS reloads (tls_reload). Records carry a UTC nanosecond timestamp and event-specific fields such as the client IP, HTTP method, path, or outcome. To retain records of signature-lock clears, set AUDIT_LOG for the portwing signature-lock CLI process. That process writes clears to its own log destination. Portwing also keeps an in-memory ring buffer (default 256) with an authenticated Standard-mode JSON view and cursor-based NDJSON export. Edge mode exposes only the NDJSON export on its private operations listener without inbound auth, so restrict that listener to the trusted exporter or monitoring workload.",
  },
  {
    question: "What platforms does Portwing run on, and how do I install it?",
    answer:
      "Portwing ships as a multi-arch container image for linux/amd64, linux/arm64, and linux/arm/v7; as signed deb and rpm packages for those architectures; there are no macOS binaries, so on a Mac run the container image with Docker Desktop, OrbStack, or Colima. Docker Compose with sockguard remains the recommended hardened deployment, while native packages are convenient for host-managed services and local CLI use. See https://portwing.codeswhat.com/docs/installation for verification, configuration, upgrade, and uninstall instructions.",
  },
  {
    question: "Is Portwing production-ready?",
    answer: `Portwing v${SITE_CONFIG.version} is the current release line of the stable v1 series. GitHub Releases (https://github.com/CodesWhat/portwing/releases) lists what's published. The latest container tag follows the latest published stable release. The v1 semver guarantees already apply. The 0.9 line is no longer supported. Pin versions and review the changelog and stability policy. Both standard and edge modes are production supported: edge is gated by a real multi-agent reconnect/load soak with concurrent exec, continuous logs, and controller backpressure. Use Drydock v1.6.0-rc.11+ for full v0.9 watcher/update feature compatibility; the stable wire contract remains DrydockCompat 1.4.0. For the strongest deployment posture, pair either mode with sockguard. Report issues at https://github.com/CodesWhat/portwing/issues and security concerns at security@codeswhat.com.`,
  },
  {
    question: "Do I need sockguard? What does adding it actually change?",
    answer:
      "Sockguard is optional but recommended for production. Without it, Portwing proxies any Docker API request that passes authentication — which includes container creates with privileged mode, arbitrary bind mounts, or capability additions if a caller requests them. Sockguard sits between Portwing and the Docker socket and applies a default-deny allowlist: every Docker API call is blocked unless an explicit rule in sockguard.yaml permits it (method, path, and request body). The bundled sockguard.yaml tracks sockguard's portwing.yaml preset, which covers container lifecycle, image operations, events, container log reads, and narrow network and volume reads — check https://github.com/CodesWhat/sockguard/blob/main/app/configs/portwing.yaml for the current version. Even if Portwing were fully compromised, sockguard constrains it to that explicit allowlist. The two-layer docker-compose example in the repo pre-wires both containers with a shared filtered socket.",
  },
];
