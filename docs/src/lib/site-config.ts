// SPDX-License-Identifier: MIT

/**
 * Portwing site config — edit ONLY this file to reskin.
 * Product content (hero copy, feature lists, comparison data) lives in the
 * per-section files under src/app/data/.
 */

const githubOwner = "CodesWhat";
const githubRepo = "portwing";

export const SITE_CONFIG = {
  /** Brand name shown in the header, footer, and metadata. */
  name: "Portwing",
  /**
   * Default meta / OpenGraph / Twitter description.
   * Standard mode: HTTP/SSE. Edge mode: outbound WebSocket (for NAT/firewalled hosts).
   * Auth: Ed25519 per-client (or token/TOKEN_HASH). sockguard is an optional sibling.
   */
  description:
    "Lightweight Go agent that connects remote Docker hosts to Drydock. Drydock connects to it over HTTP/SSE (standard mode), or it dials out over a WebSocket tunnel from hosts behind NAT or a firewall (edge mode). Standard mode supports Ed25519 signed requests or a shared token, and the audit log records security-relevant events. Part of the CodesWhat stack: Drydock orchestrates, Portwing is the agent, and sockguard can optionally filter the socket.",
  /** Production domain (no protocol, no trailing slash). */
  domain: "portwing.codeswhat.com",
  /** GitHub owner/org. */
  githubOwner,
  /** GitHub repository name. */
  githubRepo,
  /** Discord community invite. */
  discordUrl: "https://discord.gg/mWHCPJRzSx",
  /** License link shown in the footer. */
  licenseUrl: "https://opensource.org/licenses/MIT",
} as const;

/** "owner/repo" slug — used to build GitHub URLs. */
const REPO_SLUG = `${SITE_CONFIG.githubOwner}/${SITE_CONFIG.githubRepo}`;
/** Canonical GitHub repository URL. */
export const GITHUB_URL = `https://github.com/${REPO_SLUG}`;
/** GitHub releases page. */
export const GITHUB_RELEASES_URL = `${GITHUB_URL}/releases`;
/** CodesWhat org GitHub URL. */
export const GITHUB_ORG_URL = `https://github.com/${SITE_CONFIG.githubOwner}`;

/**
 * Site base URL. Prefers NEXT_PUBLIC_SITE_URL (Vercel/preview deploys),
 * falls back to the configured production domain.
 */
export const BASE_URL = process.env.NEXT_PUBLIC_SITE_URL || `https://${SITE_CONFIG.domain}`;
