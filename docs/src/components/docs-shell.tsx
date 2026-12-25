// SPDX-License-Identifier: MIT

"use client";

import { DocsLayout } from "fumadocs-ui/layouts/docs";
import { useMemo } from "react";
import { ThemeToggle } from "@/components/theme-toggle";
import { type PackedTree, unpackTree } from "@/lib/docs-tree";
import { versionTabsOption } from "@/lib/docs-versions";
import { SITE_CONFIG } from "@/lib/site-config";

// DocsLayout owns the sidebar. It is wrapped in a client component so the page
// tree can cross from the server packed (see lib/docs-tree.ts). The built-in
// theme switch and search toggle are disabled; the mode toggle lives in the
// sidebar footer instead.
export function DocsShell({
  tree: packed,
  children,
}: Readonly<{
  tree: PackedTree;
  children: React.ReactNode;
}>) {
  const tree = useMemo(() => unpackTree(packed), [packed]);

  return (
    <DocsLayout
      tree={tree}
      tabs={versionTabsOption(tree)}
      nav={{
        // Only the sub-header is shown, and only below md: it carries the button that opens
        // the docs sidebar as a drawer. The brand it would repeat is hidden in CSS.
        title: (
          <>
            {/* biome-ignore lint/performance/noImgElement: basePath="/docs" makes next/image prepend /docs to root-relative src; this asset lives at the marketing-site origin root, so a plain <img> is required. */}
            <img src="/brand/pigeon-64.webp" alt="" width={36} height={36} />
            <span>{SITE_CONFIG.name} docs</span>
          </>
        ),
        children: <span className="subnav-label">Docs navigation</span>,
      }}
      sidebar={{
        footer: (
          <div className="sidefoot">
            <ThemeToggle />
          </div>
        ),
      }}
      themeSwitch={{ enabled: false }}
      searchToggle={{ enabled: false }}
    >
      {children}
    </DocsLayout>
  );
}
