// SPDX-License-Identifier: MIT

import { RootProvider } from "fumadocs-ui/provider/next";
import type { Metadata, Viewport } from "next";
import { AnalyticsRuntime } from "@/components/analytics-runtime";
import { DocsShell } from "@/components/docs-shell";
import { Footer } from "@/components/footer";
import { SiteHeader } from "@/components/site-header";
import { packTree } from "@/lib/docs-tree";
import { BASE_URL, SITE_CONFIG } from "@/lib/site-config";
import { source } from "@/lib/source";
import "./skin-portwing.css";
import "./globals.css";

const SHARE_IMAGE = {
  url: new URL("/og-image.png", BASE_URL).toString(),
  width: 1200,
  height: 630,
  alt: `${SITE_CONFIG.name} Docs`,
};

export const metadata: Metadata = {
  title: {
    default: `${SITE_CONFIG.name} Docs`,
    template: `%s | ${SITE_CONFIG.name} Docs`,
  },
  description: SITE_CONFIG.description,
  metadataBase: new URL(BASE_URL),
  // summary_large_image needs an image, so the card and the image are declared together.
  openGraph: {
    siteName: `${SITE_CONFIG.name} Docs`,
    type: "website",
    images: [SHARE_IMAGE],
  },
  twitter: {
    card: "summary_large_image",
    images: [SHARE_IMAGE.url],
  },
};

export const viewport: Viewport = {
  themeColor: [
    { media: "(prefers-color-scheme: light)", color: "#f1f4f9" },
    { media: "(prefers-color-scheme: dark)", color: "#12151c" },
  ],
};

export default function RootLayout({
  children,
}: Readonly<{
  children: React.ReactNode;
}>) {
  return (
    <html
      lang="en"
      data-product="portwing"
      data-family="one-dark"
      data-mode="dark"
      suppressHydrationWarning
    >
      <body>
        <a className="skip" href="#main-content">
          Skip to content
        </a>
        {/*
         * RootProvider (fumadocs-ui/provider/next) initialises next-themes. The mode is mirrored
         * onto <html data-mode> for the shared skin and onto the `dark` class for Fumadocs. With
         * no saved choice it follows the system scheme, as website/ does. Search is not part of
         * these docs, so its dialog and hotkey are off.
         */}
        <RootProvider
          theme={{
            attribute: ["class", "data-mode"],
            defaultTheme: "system",
            enableSystem: true,
          }}
          search={{ enabled: false }}
        >
          <SiteHeader />
          <main id="main-content">
            <DocsShell tree={packTree(source.pageTree)}>{children}</DocsShell>
          </main>
          <Footer />
        </RootProvider>
        <AnalyticsRuntime />
      </body>
    </html>
  );
}
