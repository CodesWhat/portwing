// SPDX-License-Identifier: MIT

import assert from "node:assert/strict";
import test from "node:test";

import {
  classify,
  escapeGoModule,
  evaluate,
  formatRow,
  parseArgs,
  parseDiff,
} from "./renovate-age-check.mjs";

const SHA_A = "a".repeat(40);
const SHA_B = "b".repeat(40);
const SHA_C = "c".repeat(40);

const DIFF = `diff --git a/package.json b/package.json
--- a/package.json
+++ b/package.json
@@ -1,5 +1,5 @@
-    "version": "1.0.0",
+    "version": "1.0.1",
-    "posthog-js": "1.457.5",
+    "posthog-js": "1.457.6",
+    "@biomejs/biome": "^2.4.1",
+    "node": ">=26",
diff --git a/.github/workflows/ci.yml b/.github/workflows/ci.yml
--- a/.github/workflows/ci.yml
+++ b/.github/workflows/ci.yml
-      - uses: actions/checkout@${SHA_A} # v6.0.0
+      - uses: actions/checkout@${SHA_B} # v6.0.1
+      - uses: github/codeql-action/analyze@${SHA_C} # v4.35.1
diff --git a/go.mod b/go.mod
--- a/go.mod
+++ b/go.mod
@@ -3,3 +3,4 @@
+go 1.27
+	github.com/Azure/go-thing v1.2.3
+require golang.org/x/net v0.63.0
 	github.com/untouched/dep v1.0.0
diff --git a/Dockerfile b/Dockerfile
--- a/Dockerfile
+++ b/Dockerfile
+FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:abc AS builder
`;

test("parseDiff reads npm bumps from added package.json lines only", () => {
  const npm = parseDiff(DIFF).filter((d) => d.ecosystem === "npm");
  assert.deepEqual(
    npm.map((d) => [d.name, d.version]),
    [
      ["posthog-js", "1.457.6"],
      ["@biomejs/biome", "2.4.1"],
    ],
  );
});

test("parseDiff reads action pins with their version comment and repo root", () => {
  const actions = parseDiff(DIFF).filter((d) => d.ecosystem === "action");
  assert.deepEqual(
    actions.map((d) => [d.name, d.tag]),
    [
      ["actions/checkout", "v6.0.1"],
      ["github/codeql-action", "v4.35.1"],
    ],
  );
});

test("parseDiff reads go.mod require lines and ignores the go directive", () => {
  const mods = parseDiff(DIFF).filter((d) => d.ecosystem === "go");
  assert.deepEqual(
    mods.map((d) => [d.name, d.version]),
    [
      ["github.com/Azure/go-thing", "v1.2.3"],
      ["golang.org/x/net", "v0.63.0"],
    ],
  );
});

test("parseDiff lists image references as image entries", () => {
  const images = parseDiff(DIFF).filter((d) => d.ecosystem === "image");
  assert.equal(images.length, 1);
  assert.match(images[0].name, /^golang:1\.27\.4-alpine@sha256/u);
});

test("escapeGoModule lowercases with a bang prefix", () => {
  assert.equal(escapeGoModule("github.com/Azure/go-thing"), "github.com/!azure/go-thing");
});

test("classify uses the injected clock against the minimum age", () => {
  const now = new Date("2026-12-07T00:00:00Z");
  assert.deepEqual(classify("2026-12-04T00:00:00Z", now, 14), { status: "YOUNG", ageDays: 3 });
  assert.equal(classify("2026-11-23T00:00:00Z", now, 14).status, "OK");
  assert.equal(classify("2026-11-22T00:00:00Z", now, 14).status, "OK");
  assert.equal(classify(null, now, 14).status, "UNKNOWN");
  assert.equal(classify("nonsense", now, 14).status, "UNKNOWN");
});

function fakes(table) {
  const lookup = async (key) => {
    if (!(key in table)) {
      throw new Error("404");
    }
    return table[key];
  };
  return { fetchJson: lookup, ghApi: lookup };
}

test("evaluate classifies each ecosystem and exits 1 when anything is young", async () => {
  const table = {
    "https://registry.npmjs.org/posthog-js": { time: { "1.457.6": "2026-12-04T00:00:00Z" } },
    "https://registry.npmjs.org/@biomejs%2Fbiome": { time: { "2.4.1": "2026-10-01T00:00:00Z" } },
    "repos/actions/checkout/releases/tags/v6.0.1": { published_at: "2026-10-01T00:00:00Z" },
    "repos/github/codeql-action/commits/v4.35.1": {
      commit: { committer: { date: "2026-10-02T00:00:00Z" } },
    },
    "https://proxy.golang.org/github.com/!azure/go-thing/@v/v1.2.3.info": {
      Time: "2026-10-03T00:00:00Z",
    },
    "https://proxy.golang.org/golang.org/x/net/@v/v0.63.0.info": { Time: "2026-10-04T00:00:00Z" },
  };
  const { rows, exitCode } = await evaluate(parseDiff(DIFF), {
    now: new Date("2026-12-07T00:00:00Z"),
    minDays: 14,
    ...fakes(table),
  });
  const status = Object.fromEntries(rows.map((r) => [r.name, r.status]));
  assert.equal(status["posthog-js"], "YOUNG");
  assert.equal(status["@biomejs/biome"], "OK");
  assert.equal(status["actions/checkout"], "OK");
  assert.equal(status["github/codeql-action"], "OK");
  assert.equal(status["github.com/Azure/go-thing"], "OK");
  assert.equal(exitCode, 1);
  assert.equal(formatRow(rows[0]), "posthog-js 1.457.6 2026-12-04T00:00:00Z 3.0d YOUNG");
});

test("evaluate exits 2 for unknown only and 0 when everything is old", async () => {
  const deps = parseDiff(DIFF).filter((d) => d.ecosystem !== "npm");
  const old = {
    "repos/actions/checkout/releases/tags/v6.0.1": { published_at: "2026-10-01T00:00:00Z" },
    "repos/github/codeql-action/releases/tags/v4.35.1": { published_at: "2026-10-01T00:00:00Z" },
    "https://proxy.golang.org/github.com/!azure/go-thing/@v/v1.2.3.info": {
      Time: "2026-10-03T00:00:00Z",
    },
  };
  const opts = { now: new Date("2026-12-07T00:00:00Z"), minDays: 14 };
  const missing = await evaluate(deps, { ...opts, ...fakes(old) });
  assert.equal(missing.rows.find((r) => r.name === "golang.org/x/net").status, "UNKNOWN");
  assert.equal(missing.exitCode, 2);

  const all = {
    ...old,
    "https://proxy.golang.org/golang.org/x/net/@v/v0.63.0.info": { Time: "2026-10-04T00:00:00Z" },
    "https://hub.docker.com/v2/repositories/library/golang/tags/1.27.4-alpine": {
      digest: "sha256:abc",
      last_updated: "2026-10-05T00:00:00Z",
    },
  };
  const clean = await evaluate(deps, { ...opts, ...fakes(all) });
  assert.equal(clean.rows.find((r) => r.ecosystem === "image").status, "OK");
  assert.equal(clean.exitCode, 0);
});

const HUB_URL = "https://hub.docker.com/v2/repositories/library/golang/tags/1.27.4-alpine";
const NEW_DIGEST = `sha256:${"7".repeat(64)}`;
const imageDep = (ref) => ({ ecosystem: "image", name: ref, version: "", file: "Dockerfile" });
const imageOpts = { now: new Date("2026-12-07T00:00:00Z"), minDays: 14 };

test("evaluate dates a Docker Hub image by the tag digest and last_updated", async () => {
  const table = { [HUB_URL]: { digest: NEW_DIGEST, last_updated: "2026-11-16T00:00:00Z" } };
  const { rows, exitCode } = await evaluate([imageDep(`golang:1.27.4-alpine@${NEW_DIGEST}`)], {
    ...imageOpts,
    ...fakes(table),
  });
  assert.equal(rows[0].status, "OK");
  assert.equal(rows[0].published, "2026-11-16T00:00:00Z");
  assert.equal(Math.round(rows[0].ageDays), 21);
  assert.equal(exitCode, 0);
});

test("evaluate dates a Docker Hub image by a matching images[] entry", async () => {
  const table = {
    "https://hub.docker.com/v2/repositories/acme/tool/tags/2.0": {
      digest: "sha256:other",
      last_updated: "2026-12-06T00:00:00Z",
      images: [
        { digest: "sha256:arm", last_pushed: "2026-12-06T00:00:00Z" },
        { digest: NEW_DIGEST, last_pushed: "2026-11-01T00:00:00Z" },
      ],
    },
  };
  const { rows } = await evaluate([imageDep(`acme/tool:2.0@${NEW_DIGEST}`)], {
    ...imageOpts,
    ...fakes(table),
  });
  assert.equal(rows[0].published, "2026-11-01T00:00:00Z");
  assert.equal(rows[0].status, "OK");
});

test("evaluate reports UNKNOWN when no Docker Hub digest matches", async () => {
  const table = {
    [HUB_URL]: {
      digest: "sha256:other",
      last_updated: "2026-11-16T00:00:00Z",
      images: [{ digest: "sha256:arm", last_pushed: "2026-11-16T00:00:00Z" }],
    },
  };
  const { rows, exitCode } = await evaluate([imageDep(`golang:1.27.4-alpine@${NEW_DIGEST}`)], {
    ...imageOpts,
    ...fakes(table),
  });
  assert.equal(rows[0].status, "UNKNOWN");
  assert.equal(exitCode, 2);
});

test("evaluate leaves non-Docker Hub images UNCHECKED without fetching", async () => {
  const { rows, exitCode } = await evaluate(
    [
      imageDep(`ghcr.io/acme/tool:1.0@${NEW_DIGEST}`),
      imageDep(`quay.io/acme/tool:1.0@${NEW_DIGEST}`),
    ],
    { ...imageOpts, fetchJson: () => assert.fail("fetched"), ghApi: () => assert.fail("fetched") },
  );
  assert.deepEqual(
    rows.map((r) => r.status),
    ["UNCHECKED", "UNCHECKED"],
  );
  assert.equal(exitCode, 0);
});

test("parseArgs defaults to 14 days and validates input", () => {
  assert.deepEqual(parseArgs(["588"]), { pr: "588", minDays: 14 });
  assert.deepEqual(parseArgs(["588", "--min-days", "7"]), { pr: "588", minDays: 7 });
  assert.throws(() => parseArgs([]));
  assert.throws(() => parseArgs(["abc"]));
});
