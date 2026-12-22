// SPDX-License-Identifier: MIT

import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";

// The docs app is a Next static export with basePath "/docs", but its RSC
// flight data embeds page-tree urls without the prefix. Crawlers pull those
// out and request them at the host root, so the root vercel.json redirects
// them back under /docs.

const ROOT = path.resolve(import.meta.dirname, "..");
const DOCS_CONTENT = path.join(ROOT, "docs/content/docs");
const WEBSITE_APP = path.join(ROOT, "website/src/app");
const WEBSITE_PUBLIC = path.join(ROOT, "website/public");
const redirects =
  JSON.parse(fs.readFileSync(path.join(ROOT, "vercel.json"), "utf8")).redirects ?? [];

const VERSION_SOURCES = ["/:version(v\\d+\\.\\d+)", "/:version(v\\d+\\.\\d+)/:path*"];
const versionRedirects = redirects.filter((redirect) => VERSION_SOURCES.includes(redirect.source));
const currentRedirects = redirects.filter((redirect) => !VERSION_SOURCES.includes(redirect.source));

function currentSlugs() {
  const dir = path.join(DOCS_CONTENT, "current");
  const slugs = [];
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    if (entry.isDirectory()) slugs.push(entry.name);
    else if (entry.name.endsWith(".mdx") && entry.name !== "index.mdx") {
      slugs.push(entry.name.slice(0, -".mdx".length));
    }
  }
  return slugs.sort();
}

function versionDirs() {
  return fs
    .readdirSync(DOCS_CONTENT, { withFileTypes: true })
    .filter((entry) => entry.isDirectory() && entry.name !== "current")
    .map((entry) => entry.name)
    .sort();
}

function websiteRoutes() {
  const routes = new Set();
  const walk = (dir, prefix) => {
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
      if (entry.isDirectory()) {
        walk(path.join(dir, entry.name), `${prefix}/${entry.name}`);
      } else if (/^(page|route)\.[jt]sx?$/u.test(entry.name)) {
        routes.add(prefix || "/");
      } else if (/\.[jt]sx?$/u.test(entry.name) && /^(robots|sitemap)\./u.test(entry.name)) {
        routes.add(
          `${prefix}/${entry.name.replace(/\.[jt]sx?$/u, "")}${entry.name.startsWith("robots") ? ".txt" : ".xml"}`,
        );
      }
    }
  };
  walk(WEBSITE_APP, "");
  return routes;
}

// The first segment of every route and every public file, which is what a
// bare-path redirect could shadow.
function reservedFirstSegments() {
  const reserved = new Set(["docs", "_next", "api"]);
  for (const route of websiteRoutes()) reserved.add(route.split("/")[1]);
  for (const entry of fs.readdirSync(WEBSITE_PUBLIC)) reserved.add(entry);
  for (const entry of fs.readdirSync(WEBSITE_APP, { withFileTypes: true })) {
    if (!entry.isDirectory()) reserved.add(entry.name);
  }
  reserved.delete("");
  return reserved;
}

test("every redirect is permanent and lands under /docs", () => {
  assert.ok(redirects.length > 0);
  for (const redirect of redirects) {
    assert.equal(redirect.permanent, true, `${redirect.source} must be permanent`);
    assert.match(redirect.destination, /^\/docs\//u, `${redirect.source} must land under /docs`);
  }
});

test("every current docs slug has a redirect and there are no extras", () => {
  const slugs = currentSlugs();
  assert.ok(slugs.length > 0);
  assert.deepEqual(
    currentRedirects.map((redirect) => redirect.source).sort(),
    slugs.map((slug) => `/${slug}`).sort(),
  );
  for (const slug of slugs) {
    const redirect = currentRedirects.find((candidate) => candidate.source === `/${slug}`);
    assert.equal(redirect.destination, `/docs/${slug}`);
  }
});

test("current docs slugs without children have no wildcard redirect", () => {
  // current/ has no subdirectories today. If one appears, its slug needs a
  // `/<slug>/:path*` redirect and this test must be taught about it.
  const dirs = fs
    .readdirSync(path.join(DOCS_CONTENT, "current"), { withFileTypes: true })
    .filter((entry) => entry.isDirectory());
  assert.deepEqual(
    dirs.map((entry) => entry.name),
    [],
    "add /<slug>/:path* redirects for docs sections with children",
  );
});

test("no redirect source shadows a website route or a public file", () => {
  const reserved = reservedFirstSegments();
  for (const redirect of currentRedirects) {
    const first = redirect.source.split("/")[1];
    assert.ok(
      !reserved.has(first),
      `${redirect.source} collides with a website route or public file`,
    );
  }
  assert.ok(reserved.has("compare"), "route discovery must find /compare");
  assert.ok(reserved.has("llms.txt"), "public file discovery must find llms.txt");
});

test("version redirects match every docs version and nothing else", () => {
  assert.equal(versionRedirects.length, 2);
  const [bare, nested] = versionRedirects;
  assert.equal(bare.destination, "/docs/:version");
  assert.equal(nested.destination, "/docs/:version/:path*");
  const pattern = bare.source.match(/\(([^)]+)\)/u)[1];
  const versionRegex = new RegExp(`^${pattern}$`, "u");

  const versions = versionDirs();
  assert.ok(versions.length > 0);
  for (const version of versions) {
    assert.match(version, versionRegex, `${version} must be covered by the version pattern`);
    assert.match(`${version}/authentication`, new RegExp(`^${pattern}/.+$`, "u"));
  }
  for (const segment of [
    "v1",
    "v1.x",
    "1.2",
    "version",
    "v1.2.3",
    "vx.y",
    "compare",
    "docs",
    "installation",
  ]) {
    assert.doesNotMatch(segment, versionRegex, `${segment} must not match the version pattern`);
  }
});
