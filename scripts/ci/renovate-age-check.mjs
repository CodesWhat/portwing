// SPDX-License-Identifier: MIT
//
// Independent minimum-release-age check for a dependency PR. Renovate's
// `renovate/stability-days` status can report success for a release younger than
// the org preset's 14-day minimumReleaseAge, so this reads the PR diff, looks up
// when each bumped version was actually published, and fails on anything young.
//
// Usage: node scripts/ci/renovate-age-check.mjs <pr-number> [--min-days N]
// Exit:  1 if any dependency is YOUNG, 2 if any is UNKNOWN and none is YOUNG, else 0.
// Image references in Dockerfiles and compose files are listed as UNCHECKED and
// do not change the exit code.

import { execFileSync } from "node:child_process";
import { pathToFileURL } from "node:url";

const REPO = "CodesWhat/portwing";
const DEFAULT_MIN_DAYS = 14;
const DAY_MS = 86_400_000;
const SEMVER = /^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$/u;
const NPM_SKIP = new Set(["version", "node", "npm"]);

function fileName(line) {
  const match = /^\+\+\+ (?:b\/(.+)|\/dev\/null)$/u.exec(line);
  return match ? (match[1] ?? null) : undefined;
}

function parseLine(base, text, file) {
  if (base === "package.json") {
    const m = /^\s*"((?:@[\w.-]+\/)?[\w.-]+)"\s*:\s*"[\^~]?([^"]+)"\s*,?\s*$/u.exec(text);
    if (m && SEMVER.test(m[2]) && !NPM_SKIP.has(m[1])) {
      return { ecosystem: "npm", name: m[1], version: m[2], file };
    }
  } else if (base === "go.mod") {
    const m = /^\s*(?:require\s+)?([\w.-]+\.[\w.-]+\/[\w./~-]+)\s+(v\d[^\s]*)/u.exec(text);
    if (m) {
      return { ecosystem: "go", name: m[1], version: m[2], file };
    }
  } else if (/\.ya?ml$/u.test(base)) {
    const a = /\buses:\s*([\w.-]+\/[\w.-]+)(?:\/[^@\s]*)?@[^\s#]+\s*#\s*(v?\d[\w.+-]*)/u.exec(text);
    if (a) {
      return { ecosystem: "action", name: a[1], version: a[2], tag: a[2], file };
    }
    const image = /^\s*image:\s*(\S+)/u.exec(text);
    if (image) {
      return { ecosystem: "image", name: image[1], version: "", file };
    }
  } else if (/^Dockerfile/u.test(base)) {
    const from = /^FROM\s+(?:--\S+\s+)*(\S+)/u.exec(text);
    if (from) {
      return { ecosystem: "image", name: from[1], version: "", file };
    }
  }
  return null;
}

/**
 * Pulls bumped dependencies out of a unified diff. Only added lines count, and
 * each is read according to the file it sits in.
 * @returns {{ecosystem: string, name: string, version: string, tag?: string, file: string}[]}
 */
export function parseDiff(diff) {
  const found = new Map();
  let file = null;
  for (const raw of diff.split("\n")) {
    const next = fileName(raw);
    if (next !== undefined) {
      file = next;
      continue;
    }
    if (!file || !raw.startsWith("+") || raw.startsWith("+++")) {
      continue;
    }
    const dep = parseLine(file.split("/").pop(), raw.slice(1), file);
    if (dep) {
      found.set(`${dep.ecosystem}|${dep.name}|${dep.version}`, dep);
    }
  }
  return [...found.values()];
}

/** Go module proxy path escaping: uppercase letters become `!` plus lowercase. */
export function escapeGoModule(module) {
  return module.replace(/[A-Z]/gu, (c) => `!${c.toLowerCase()}`);
}

export function classify(publishedAt, now, minDays) {
  if (!publishedAt || Number.isNaN(Date.parse(publishedAt))) {
    return { status: "UNKNOWN", ageDays: null };
  }
  const ageDays = (now.getTime() - Date.parse(publishedAt)) / DAY_MS;
  return { status: ageDays >= minDays ? "OK" : "YOUNG", ageDays };
}

async function firstHit(paths, ghApi, pick) {
  for (const path of paths) {
    try {
      const value = pick(await ghApi(path));
      if (value) {
        return value;
      }
    } catch {
      // Not found under this spelling; try the next one.
    }
  }
  return null;
}

async function actionPublished(dep, ghApi) {
  const tags = [...new Set([dep.tag, dep.tag.startsWith("v") ? dep.tag : `v${dep.tag}`])];
  return (
    (await firstHit(
      tags.map((t) => `repos/${dep.name}/releases/tags/${t}`),
      ghApi,
      (release) => release?.published_at,
    )) ??
    (await firstHit(
      tags.map((t) => `repos/${dep.name}/commits/${t}`),
      ghApi,
      (commit) => commit?.commit?.committer?.date ?? commit?.commit?.author?.date,
    ))
  );
}

/**
 * Looks up the publish time. `fetchJson(url)` and `ghApi(path)` are injected so
 * tests never touch the network. Returns an ISO string or null.
 */
export async function publishedAt(dep, { fetchJson, ghApi }) {
  try {
    if (dep.ecosystem === "npm") {
      const doc = await fetchJson(`https://registry.npmjs.org/${dep.name.replace("/", "%2F")}`);
      return doc?.time?.[dep.version] ?? null;
    }
    if (dep.ecosystem === "go") {
      const info = await fetchJson(
        `https://proxy.golang.org/${escapeGoModule(dep.name)}/@v/${escapeGoModule(dep.version)}.info`,
      );
      return info?.Time ?? null;
    }
    if (dep.ecosystem === "action") {
      return await actionPublished(dep, ghApi);
    }
  } catch {
    return null;
  }
  return null;
}

/** @returns {Promise<{rows: object[], exitCode: number}>} */
export async function evaluate(deps, { now, minDays, fetchJson, ghApi }) {
  const rows = [];
  for (const dep of deps) {
    if (dep.ecosystem === "image") {
      rows.push({ ...dep, published: null, ageDays: null, status: "UNCHECKED" });
      continue;
    }
    const published = await publishedAt(dep, { fetchJson, ghApi });
    rows.push({ ...dep, published, ...classify(published, now, minDays) });
  }
  let exitCode = 0;
  if (rows.some((r) => r.status === "YOUNG")) {
    exitCode = 1;
  } else if (rows.some((r) => r.status === "UNKNOWN")) {
    exitCode = 2;
  }
  return { rows, exitCode };
}

export function formatRow(row) {
  const age = row.ageDays === null ? "-" : `${row.ageDays.toFixed(1)}d`;
  return `${row.name} ${row.version || "(image)"} ${row.published ?? "-"} ${age} ${row.status}`;
}

export function parseArgs(argv) {
  let minDays = DEFAULT_MIN_DAYS;
  let pr = null;
  for (let i = 0; i < argv.length; i += 1) {
    if (argv[i] === "--min-days") {
      i += 1;
      minDays = Number(argv[i]);
    } else if (argv[i].startsWith("--min-days=")) {
      minDays = Number(argv[i].slice("--min-days=".length));
    } else {
      pr = argv[i];
    }
  }
  if (!pr || !/^\d+$/u.test(pr) || !Number.isFinite(minDays) || minDays < 0) {
    throw new Error("usage: renovate-age-check.mjs <pr-number> [--min-days N]");
  }
  return { pr, minDays };
}

async function main() {
  const { pr, minDays } = parseArgs(process.argv.slice(2));
  const diff = execFileSync("gh", ["pr", "diff", pr, "--repo", REPO], {
    encoding: "utf8",
    maxBuffer: 256 * 1024 * 1024,
  });
  const fetchJson = async (url) => {
    const response = await fetch(url);
    if (!response.ok) {
      throw new Error(`${url}: ${response.status}`);
    }
    return response.json();
  };
  const ghApi = async (path) =>
    JSON.parse(
      execFileSync("gh", ["api", path], { encoding: "utf8", stdio: ["ignore", "pipe", "ignore"] }),
    );
  const deps = parseDiff(diff);
  if (deps.length === 0) {
    console.log(`PR #${pr}: no dependency bumps found in the diff`);
    return 0;
  }
  const { rows, exitCode } = await evaluate(deps, { now: new Date(), minDays, fetchJson, ghApi });
  for (const row of rows) {
    console.log(formatRow(row));
  }
  return exitCode;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  main().then(
    (code) => process.exit(code),
    (error) => {
      console.error(error.message);
      process.exit(2);
    },
  );
}
