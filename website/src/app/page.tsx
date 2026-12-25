// SPDX-License-Identifier: MIT

import type { Metadata } from "next";
import { CapabilityList } from "@/components/capability-list";
import { CompareSection } from "@/components/compare-section";
import { CtaButtons } from "@/components/cta-buttons";
import { Ecosystem } from "@/components/ecosystem";
import { FAQ } from "@/components/faq";
import { Footer } from "@/components/footer";
import { GetStarted } from "@/components/get-started";
import { ProjectBlock } from "@/components/project-block";
import { Roadmap } from "@/components/roadmap";
import { Section } from "@/components/section";
import { SiteHeader } from "@/components/site-header";
import { Terminal } from "@/components/terminal";
import { Topology } from "@/components/topology";
import { BASE_URL, GITHUB_RELEASES_URL, GITHUB_URL, SITE_CONFIG } from "@/lib/site-config";
import { faqItems } from "./data/faq";

export const metadata: Metadata = {
  alternates: {
    canonical: BASE_URL,
  },
};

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
                <p className="relline">
                  <a href={GITHUB_RELEASES_URL}>v{SITE_CONFIG.version}</a> · MIT · amd64, arm64,
                  arm/v7
                </p>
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
          </div>
        </section>

        <Section
          id="demo"
          headingId="demo-h"
          title="Watch a signed request, then four rejected ones"
          subtitle="Recorded from the real CLI: generate a key, boot the agent, sign a request, and watch it reject four kinds of tampering in the audit log."
          split
        >
          <Terminal />
          <Topology />
        </Section>

        <GetStarted />

        <Section
          id="features"
          headingId="features-h"
          title="What Portwing does"
          subtitle="Auth, socket policy, audit logging and release signing."
          split
        >
          <CapabilityList />
        </Section>

        <Roadmap />
        <CompareSection />
        <Ecosystem />
        <ProjectBlock />
        <FAQ />
      </main>
      <Footer full />
    </>
  );
}
