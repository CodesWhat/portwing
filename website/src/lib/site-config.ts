// SPDX-License-Identifier: MIT

/**
 * Portwing site config — edit ONLY this file to reskin.
 * Product content (hero copy, feature lists, comparison data) lives in the
 * per-section files under src/app/data/.
 */

const githubOwner = "CodesWhat";
const githubRepo = "portwing";

// Aurora palette options: "ember" | "ocean" | "violet" | "forest" | "mono"
export type AuroraPalette = "ember" | "ocean" | "violet" | "forest" | "mono";

export const SITE_CONFIG = {
  /** Brand name shown in the header, footer, and metadata. */
  name: "Portwing",
  /** Current release version shown in the hero badge. */
  version: "1.11.0",
  /** Short product tagline used in page titles and OG metadata. */
  tagline: "Security-first remote Docker agent",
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
  /** Twitter/X handle for the twitter:creator card. */
  twitterCreator: "@codeswhat",
  /** Discord community invite. */
  discordUrl: "https://discord.gg/mWHCPJRzSx",
  /** Logo asset in /public. */
  logo: "/portwing.png",
  /** Whether the logo inverts in dark mode (adds `dark:invert`). */
  logoInvertOnDark: true,
  /** Default OpenGraph / Twitter share image in /public (1200x630 banner). */
  ogImage: "/og-image.png",
  /** OpenGraph locale. */
  locale: "en_US",
  /** GHCR image path used in quick-start snippets. */
  dockerImage: "ghcr.io/codeswhat/portwing",
  /** License link shown in the footer. */
  licenseUrl: "https://opensource.org/licenses/MIT",
  /** Aurora background palette — violet matches the pigeon's slate palette. */
  aurora: "violet" as AuroraPalette,
} as const;

type SiteConfig = typeof SITE_CONFIG;

/** "owner/repo" slug — used in shields.io / OpenSSF scorecard badge URLs. */
export const REPO_SLUG = `${SITE_CONFIG.githubOwner}/${SITE_CONFIG.githubRepo}`;
/** Canonical GitHub repository URL. */
export const GITHUB_URL = `https://github.com/${REPO_SLUG}`;
/** GitHub releases page. */
export const GITHUB_RELEASES_URL = `${GITHUB_URL}/releases`;
/** CodesWhat org GitHub URL. */
export const GITHUB_ORG_URL = `https://github.com/${SITE_CONFIG.githubOwner}`;
/** GHCR package page (portwing ships to GHCR, not Docker Hub). */
export const GHCR_PACKAGE_URL = `https://github.com/orgs/CodesWhat/packages/container/package/portwing`;

/**
 * Site base URL. Prefers NEXT_PUBLIC_SITE_URL (Vercel/preview deploys),
 * falls back to the configured production domain.
 */
export const BASE_URL = process.env.NEXT_PUBLIC_SITE_URL || `https://${SITE_CONFIG.domain}`;
