// SPDX-License-Identifier: MIT

"use client";

import { type CtaId, captureCta } from "@codeswhat/public-analytics";
import { usePathname } from "next/navigation";
import { useRef, useState } from "react";
import { HighlightedYaml } from "@/components/code-highlight";
import { Ic } from "@/components/icons";
import { Section } from "@/components/section";
import { TrackedLink } from "@/components/tracked-link";
import { GITHUB_RELEASES_URL, SITE_CONFIG } from "@/lib/site-config";

type Tab = "quick" | "secure" | "native";

const TABS: { id: Tab; label: string; icon: string }[] = [
  { id: "quick", label: "Quick", icon: "lightning" },
  { id: "secure", label: "Secure", icon: "shield-check" },
  { id: "native", label: "Native", icon: "package" },
];

const nativeDownloadUrl = `${GITHUB_RELEASES_URL}/download/v${SITE_CONFIG.version}`;
const nativePackageName = `portwing_${SITE_CONFIG.version}_linux_amd64`;

const INSTALL_CTA: Record<Tab, CtaId> = {
  quick: "install_quick",
  secure: "install_secure",
  native: "install_native",
};

// Hardened standard-mode compose from docs/getting-started.mdx.
// Runs read_only, drops all caps, and delivers the token as a
// Docker secret instead of an inline environment variable.
const dockerCompose = `# Portwing — standard mode, hardened defaults.
# The image runs as the non-root portwing user (UID 65532). Generate a token
# it can read, and export the numeric group ID of your Docker socket:
#   mkdir -m 0700 portwing-creds && cd portwing-creds &&
#     (umask 077 && set -C && openssl rand -hex 32 > portwing_token.txt) &&
#     sudo chown 65532:65532 portwing_token.txt && sudo chmod 0400 portwing_token.txt
#   export DOCKER_SOCK_GID=$(stat -c '%g' /var/run/docker.sock)
#
# This plaintext example publishes only on host loopback. For remote access,
# configure Portwing TLS before changing this bind, or keep the plaintext
# listener private behind a TLS-terminating reverse proxy.

services:
  portwing:
    image: ${SITE_CONFIG.dockerImage}:${SITE_CONFIG.version}
    restart: unless-stopped
    read_only: true
    cap_drop:
      - ALL
    security_opt:
      - no-new-privileges:true
    tmpfs:
      - /tmp
    user: "65532:65532"  # image default; explicit so it survives image overrides
    group_add:
      - "\${DOCKER_SOCK_GID:?set to the GID of /var/run/docker.sock (see header)}"
    ports:
      - "127.0.0.1:3000:3000"
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock:ro
      - portwing-stacks:/data/stacks
      - portwing-state:/data/credentials
    environment:
      - TOKEN_FILE=/run/secrets/portwing_token
    secrets:
      - portwing_token

secrets:
  portwing_token:
    file: ./portwing_token.txt

volumes:
  portwing-stacks:
  portwing-state:`;

export function GetStarted() {
  const [tab, setTab] = useState<Tab>("quick");
  const pathname = usePathname();
  const buttons = useRef<Record<Tab, HTMLButtonElement | null>>({
    quick: null,
    secure: null,
    native: null,
  });

  const selectTab = (next: Tab, focus = false) => {
    setTab(next);
    if (focus) buttons.current[next]?.focus();
  };

  // Enter and Space on a button arrive here as clicks. Arrow, Home and End don't.
  const onTabClick = (next: Tab) => {
    if (next !== tab) captureCta(pathname, "install_tab", "get_started");
    selectTab(next);
  };

  // Only the fact that something was copied is counted, never the text.
  const onCopy = (source: Tab, block: HTMLElement) => {
    const selection = window.getSelection();
    const command = block.querySelector("pre");
    if (!selection?.rangeCount || !command) return;
    // Clip the selection to the command, so selecting only the block's label doesn't count.
    const picked = selection.getRangeAt(0);
    const inside = document.createRange();
    inside.selectNodeContents(command);
    if (picked.compareBoundaryPoints(Range.START_TO_START, inside) > 0) {
      inside.setStart(picked.startContainer, picked.startOffset);
    }
    if (picked.compareBoundaryPoints(Range.END_TO_END, inside) < 0) {
      inside.setEnd(picked.endContainer, picked.endOffset);
    }
    if (!inside.toString().trim()) return;
    captureCta(pathname, INSTALL_CTA[source], "get_started");
  };

  const onKeyDown = (event: React.KeyboardEvent) => {
    const index = TABS.findIndex((t) => t.id === tab);
    const at = (i: number) => TABS[(i + TABS.length) % TABS.length].id;
    if (event.key === "ArrowRight") selectTab(at(index + 1), true);
    else if (event.key === "ArrowLeft") selectTab(at(index - 1), true);
    else if (event.key === "Home") selectTab(TABS[0].id, true);
    else if (event.key === "End") selectTab(TABS[TABS.length - 1].id, true);
    else return;
    event.preventDefault();
  };

  return (
    <Section
      id="get-started"
      headingId="gs-h"
      title="Install Portwing"
      subtitle="Add Portwing to your compose file and point Drydock at it. Run one agent per host."
      variant="b"
      split
    >
      <div className="tabs" role="tablist" aria-label="Install method" onKeyDown={onKeyDown}>
        {TABS.map(({ id, label, icon }) => (
          <button
            key={id}
            ref={(node) => {
              buttons.current[id] = node;
            }}
            role="tab"
            type="button"
            id={`tab-${id}`}
            aria-selected={tab === id}
            aria-controls={`panel-${id}`}
            tabIndex={tab === id ? 0 : -1}
            onClick={() => onTabClick(id)}
          >
            <Ic name={icon} />
            {label}
          </button>
        ))}
      </div>

      <div id="panel-quick" role="tabpanel" aria-labelledby="tab-quick" hidden={tab !== "quick"}>
        <div className="code" onCopy={(event) => onCopy("quick", event.currentTarget)}>
          <div className="lab">
            <Ic name="terminal-window" />
            Quick start · docker run
          </div>
          <pre tabIndex={0}>
            <code>
              <span className="y-c"># Linux Docker host (the group lookup uses GNU stat)</span>
              {`
`}
              <span className="y-v">docker run</span>
              {` -d \\
  --name portwing \\
  --group-add $(stat -c '%g' /var/run/docker.sock) \\
  -v /var/run/docker.sock:/var/run/docker.sock \\
  -v portwing-state:/data/credentials \\
  -p 127.0.0.1:3000:3000 \\
  -e TOKEN=$(openssl rand -hex 24) \\
  `}
              <span className="y-v">
                {SITE_CONFIG.dockerImage}:{SITE_CONFIG.version}
              </span>
            </code>
          </pre>
        </div>
        <p className="note">
          <span>
            TOKEN is visible in <code>docker inspect</code>. Use this to try Portwing locally, not
            in production.
          </span>
        </p>
      </div>

      <div id="panel-secure" role="tabpanel" aria-labelledby="tab-secure" hidden={tab !== "secure"}>
        <div className="code" onCopy={(event) => onCopy("secure", event.currentTarget)}>
          <div className="lab">
            <Ic name="terminal-window" />
            docker-compose.standard.yml
          </div>
          <pre tabIndex={0}>
            <code>
              <HighlightedYaml code={dockerCompose} />
            </code>
          </pre>
        </div>
        <p className="note">
          Token delivered as a Docker secret, never in env vars or inspect output.{" "}
          <TrackedLink
            href="/docs/getting-started"
            ctaId="docs_getting_started"
            placement="get_started"
          >
            Full getting-started docs →
          </TrackedLink>
        </p>
      </div>

      <div id="panel-native" role="tabpanel" aria-labelledby="tab-native" hidden={tab !== "native"}>
        <p className="note">
          <span>
            For Debian and Ubuntu on amd64, download the{" "}
            <a href={`${nativeDownloadUrl}/${nativePackageName}.deb`}>.deb package</a> and{" "}
            <a href={`${nativeDownloadUrl}/${nativePackageName}.deb.bundle`}>
              .deb signature bundle
            </a>
            .
          </span>
        </p>
        <p className="note">
          <span>
            For Fedora and RHEL on amd64, download the{" "}
            <a href={`${nativeDownloadUrl}/${nativePackageName}.rpm`}>.rpm package</a> and{" "}
            <a href={`${nativeDownloadUrl}/${nativePackageName}.rpm.bundle`}>
              .rpm signature bundle
            </a>
            .
          </span>
        </p>
        <div className="code" onCopy={(event) => onCopy("native", event.currentTarget)}>
          <div className="lab">
            <Ic name="package" />
            Native packages
          </div>
          <pre tabIndex={0}>
            <code>
              <span className="y-c"># macOS: no native binary, run the container image</span>
              {`

`}
              <span className="y-c"># Debian / Ubuntu: verify the publisher, then install</span>
              {`
cosign verify-blob \\
  --certificate-identity=https://github.com/CodesWhat/portwing/.github/workflows/release.yml@refs/tags/v${SITE_CONFIG.version} \\
  --certificate-oidc-issuer=https://token.actions.githubusercontent.com \\
  --bundle=portwing_${SITE_CONFIG.version}_linux_amd64.deb.bundle portwing_${SITE_CONFIG.version}_linux_amd64.deb \\
  && sudo apt install ./portwing_${SITE_CONFIG.version}_linux_amd64.deb

`}
              <span className="y-c"># Fedora / RHEL: same check, then install</span>
              {`
cosign verify-blob \\
  --certificate-identity=https://github.com/CodesWhat/portwing/.github/workflows/release.yml@refs/tags/v${SITE_CONFIG.version} \\
  --certificate-oidc-issuer=https://token.actions.githubusercontent.com \\
  --bundle=portwing_${SITE_CONFIG.version}_linux_amd64.rpm.bundle portwing_${SITE_CONFIG.version}_linux_amd64.rpm \\
  && sudo rpm --install ./portwing_${SITE_CONFIG.version}_linux_amd64.rpm`}
            </code>
          </pre>
        </div>
        <p className="note">
          Stable packages are checksummed and keyless-signed. The amd64 deb and rpm are
          install-tested on Ubuntu 24.04 and Fedora 42. Run the cosign check above before you
          install.{" "}
          <TrackedLink href="/docs/installation" ctaId="docs_installation" placement="get_started">
            Install and verify →
          </TrackedLink>
        </p>
      </div>
    </Section>
  );
}
