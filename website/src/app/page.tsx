// SPDX-License-Identifier: MIT

import type { Metadata } from "next";
import { CompareSection } from "@/components/compare-section";
import { CtaButtons } from "@/components/cta-buttons";
import { Ecosystem } from "@/components/ecosystem";
import { FAQ } from "@/components/faq";
import { FeaturePalette } from "@/components/feature-palette";
import { Footer } from "@/components/footer";
import { GetStarted } from "@/components/get-started";
import { Ic } from "@/components/icons";
import { Roadmap } from "@/components/roadmap";
import { Section } from "@/components/section";
import { SiteHeader } from "@/components/site-header";
import { Terminal } from "@/components/terminal";
import { Topology } from "@/components/topology";
import {
  BASE_URL,
  GITHUB_RELEASES_URL,
  GITHUB_URL,
  REPO_SLUG,
  SITE_CONFIG,
} from "@/lib/site-config";
import { faqItems } from "./data/faq";
import { features } from "./data/features";

export const metadata: Metadata = {
  alternates: {
    canonical: BASE_URL,
  },
};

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

function JsonLd({ data }: { data: Record<string, unknown> }) {
  return (
    <script type="application/ld+json" dangerouslySetInnerHTML={{ __html: JSON.stringify(data) }} />
  );
}

export default function Home() {
  const softwareAppJsonLd = {
    "@context": "https://schema.org",
    "@type": "SoftwareApplication",
    name: SITE_CONFIG.name,
    url: BASE_URL,
    description: SITE_CONFIG.description,
    applicationCategory: "DeveloperApplication",
    operatingSystem: "Linux, Docker",
    license: SITE_CONFIG.licenseUrl,
    downloadUrl: GITHUB_RELEASES_URL,
    installUrl: `${BASE_URL}/docs/installation`,
    offers: {
      "@type": "Offer",
      price: "0",
      priceCurrency: "USD",
    },
    sameAs: [GITHUB_URL],
    author: {
      "@type": "Organization",
      name: "CodesWhat",
      url: "https://codeswhat.com",
      sameAs: ["https://github.com/CodesWhat"],
    },
    softwareHelp: {
      "@type": "WebPage",
      url: `${BASE_URL}/docs`,
    },
  };

  const websiteJsonLd = {
    "@context": "https://schema.org",
    "@type": "WebSite",
    name: SITE_CONFIG.name,
    url: BASE_URL,
    publisher: {
      "@type": "Organization",
      name: "CodesWhat",
    },
  };

  const faqPageJsonLd = {
    "@context": "https://schema.org",
    "@type": "FAQPage",
    mainEntity: faqItems.map((item) => ({
      "@type": "Question",
      name: item.question,
      acceptedAnswer: {
        "@type": "Answer",
        text: item.answer,
      },
    })),
  };

  return (
    <>
      <JsonLd data={softwareAppJsonLd} />
      <JsonLd data={websiteJsonLd} />
      <JsonLd data={faqPageJsonLd} />
      <SiteHeader home />
      <main id="main-content">
        <section className="hero" id="hero" aria-labelledby="h1" style={{ paddingTop: 64 }}>
          <div className="wrap">
            <div className="grid">
              <div className="lcol">
                <p className="ver">
                  <span className="chip t-neutral">v{SITE_CONFIG.version} · Open Source · MIT</span>
                </p>
                <h1 className="display" id="h1">
                  <span>Remote Docker</span> <span className="mut">Agent</span>
                </h1>
                <p className="lede">
                  Portwing runs next to the Docker socket on each remote host. Drydock connects to
                  it over HTTP or HTTPS, and a host behind NAT can dial out to Drydock instead. It
                  also runs standalone with a REST and SSE API. Standard mode can require
                  Ed25519-signed requests. The audit log records authenticated API calls, auth
                  failures and exec starts. Add Sockguard if you want an allowlist in front of the
                  Docker API.
                </p>
                <CtaButtons />
              </div>
              <div className="heroobj">
                <img
                  className="mascot"
                  src="/brand/pigeon-800.webp"
                  alt="Portwing mascot, a slate and violet toy pigeon"
                  width={800}
                  height={800}
                  fetchPriority="high"
                />
              </div>
            </div>
            <div className="proof2">
              <ul className="pstats" aria-label="At a glance">
                <li>
                  <b>{features.length}</b>
                  <span className="micro">capabilities</span>
                </li>
                <li>
                  <b>3</b>
                  <span className="micro">architectures</span>
                </li>
                <li className="sp">
                  <a href="https://github.com/sponsors/CodesWhat">
                    <Ic name="heart" />
                    Sponsor
                  </a>
                </li>
              </ul>
              <ul className="pbadges" aria-label="Project badges">
                {BADGES.map((badge) => (
                  <li key={badge.alt}>
                    <a href={badge.href}>
                      <img
                        src={badge.src}
                        alt={badge.alt}
                        height={20}
                        loading="lazy"
                        decoding="async"
                      />
                    </a>
                  </li>
                ))}
              </ul>
              <a
                className="starcard"
                href={STAR_CHART_PAGE}
                aria-label={`Star history for ${REPO_SLUG}`}
              >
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
          </div>
        </section>

        <Section
          id="features"
          headingId="features-h"
          eyebrow="What it does"
          title="What Portwing does"
          subtitle="Auth, socket policy, audit logging and release signing."
          split
        >
          <FeaturePalette />
        </Section>

        <GetStarted />

        <Section
          id="demo"
          headingId="demo-h"
          eyebrow="In the real CLI"
          title="Watch a signed request, then four rejected ones"
          subtitle="Recorded from the real CLI: generate a key, boot the agent, sign a request, and watch it reject four kinds of tampering in the audit log."
          strikeEyebrow
          split
        >
          <Terminal />
          <Topology />
        </Section>

        <Roadmap />
        <CompareSection />
        <Ecosystem />
        <FAQ />
      </main>
      <Footer full />
    </>
  );
}
