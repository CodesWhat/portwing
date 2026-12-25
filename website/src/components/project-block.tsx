// SPDX-License-Identifier: MIT

import { GITHUB_URL, REPO_SLUG, SITE_CONFIG } from "@/lib/site-config";

type Badge = { href: string; src: string; alt: string };

// Live project badges. Each link goes to the page that reports the value.
const BADGES: Badge[] = [
  {
    href: `${GITHUB_URL}/blob/main/LICENSE`,
    src: `https://img.shields.io/github/license/${REPO_SLUG}`,
    alt: "License",
  },
  {
    href: `${GITHUB_URL}/actions/workflows/ci-verify.yml`,
    src: `${GITHUB_URL}/actions/workflows/ci-verify.yml/badge.svg?branch=main`,
    alt: "CI",
  },
  {
    href: `https://securityscorecards.dev/viewer/?uri=github.com/${REPO_SLUG}`,
    src: `https://img.shields.io/ossf-scorecard/github.com/${REPO_SLUG}?label=openssf+scorecard&style=flat`,
    alt: "OpenSSF Scorecard",
  },
  {
    href: "https://www.bestpractices.dev/projects/14029",
    src: "https://www.bestpractices.dev/projects/14029/badge",
    alt: "OpenSSF Best Practices",
  },
  {
    href: `https://qlty.sh/gh/${SITE_CONFIG.githubOwner}/projects/${SITE_CONFIG.githubRepo}`,
    src: "https://qlty.sh/badges/0c146428-4c10-46d3-8b6e-0622a7b07720/maintainability.svg",
    alt: "Maintainability",
  },
  {
    href: `${GITHUB_URL}/stargazers`,
    src: `https://img.shields.io/github/stars/${REPO_SLUG}?style=flat`,
    alt: "GitHub stars",
  },
  {
    href: `https://codecov.io/gh/${REPO_SLUG}`,
    src: `https://codecov.io/gh/${REPO_SLUG}/graph/badge.svg`,
    alt: "Coverage",
  },
];

const STAR_CHART_URL = `https://api.star-history.com/chart?repos=${REPO_SLUG}&type=date&legend=top-left`;
const STAR_CHART_PAGE = `https://www.star-history.com/?repos=${encodeURIComponent(REPO_SLUG)}&type=date&legend=top-left`;

/** Live badges and the star history chart, below the ecosystem section. */
export function ProjectBlock() {
  return (
    <section id="project" className="projblock" aria-labelledby="project-h">
      <div className="wrap">
        <h2 id="project-h">Project</h2>
        <ul className="pbadges" aria-label="Project badges">
          {BADGES.map((badge) => (
            <li key={badge.alt}>
              <a href={badge.href}>
                <img src={badge.src} alt={badge.alt} height={20} loading="lazy" decoding="async" />
              </a>
            </li>
          ))}
        </ul>
        <a className="starcard" href={STAR_CHART_PAGE} aria-label={`Star history for ${REPO_SLUG}`}>
          <img
            className="sl"
            src={STAR_CHART_URL}
            alt={`Star history chart for ${REPO_SLUG}`}
            width={800}
            height={533}
            loading="lazy"
            decoding="async"
          />
          <img
            className="sd"
            src={`${STAR_CHART_URL}&theme=dark`}
            alt=""
            width={800}
            height={533}
            loading="lazy"
            decoding="async"
          />
        </a>
      </div>
    </section>
  );
}
