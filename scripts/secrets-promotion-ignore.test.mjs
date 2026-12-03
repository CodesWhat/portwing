// SPDX-License-Identifier: MIT

import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const workflow = fs.readFileSync(path.join(ROOT, ".github/workflows/ci-verify.yml"), "utf8");

const PROMOTION_STEP = "Carry reviewed gitleaks ignores on a release-line promotion";

function jobSection(source, jobId) {
  const lines = source.split("\n");
  const start = lines.indexOf(`  ${jobId}:`);
  if (start === -1) return "";
  let end = lines.length;
  for (let index = start + 1; index < lines.length; index += 1) {
    if (/^ {2}[a-z][a-z0-9-]*:$/u.test(lines[index])) {
      end = index;
      break;
    }
  }
  return lines.slice(start, end).join("\n");
}

function stepSection(job, name) {
  const marker = `      - name: ${name}\n`;
  const start = job.indexOf(marker);
  if (start === -1) return "";
  const rest = job.slice(start + marker.length);
  const next = rest.search(/^ {6}- name: /mu);
  return marker + (next === -1 ? rest : rest.slice(0, next));
}

const secrets = jobSection(workflow, "secrets");
const step = stepSection(secrets, PROMOTION_STEP);
const runBody = (step.split(/^ {8}run: \|\n/mu)[1] ?? "")
  .split("\n")
  .map((line) => line.slice(10))
  .join("\n");

const SHA_A = "a".repeat(40);
const SHA_B = "b".repeat(40);
const BASE_ENTRY = `${SHA_A}:a.go:generic-api-key:1`;
const NEW_ENTRY = `${SHA_B}:internal/auth/x_test.go:generic-api-key:62`;

test("promotion ignore step is gated to same-repo dev/v* heads into main, after the base restore", () => {
  const restore = stepSection(secrets, "Restore scanner policy from the base ref");
  assert.match(
    restore,
    /git checkout FETCH_HEAD -- scripts\/scan-secrets\.sh \.gitleaks\.toml \.gitleaksignore/u,
  );
  assert.ok(step, "missing promotion ignore step");
  assert.ok(
    secrets.indexOf(restore) < secrets.indexOf(step),
    "must run after the base-ref restore",
  );
  assert.ok(
    secrets.indexOf(step) < secrets.indexOf("- name: Scan secrets"),
    "must run before the scan",
  );
  const condition = step
    .match(/if: >-\n((?: {10}.*\n)+)/u)?.[1]
    .replace(/\s+/gu, " ")
    .trim();
  assert.equal(
    condition,
    "github.event_name == 'pull_request' && " +
      "github.event.pull_request.head.repo.full_name == github.repository && " +
      "startsWith(github.event.pull_request.head.ref, 'dev/v') && " +
      "github.base_ref == 'main'",
  );
  assert.ok(runBody, "missing run body");
  assert.doesNotMatch(runBody, /\$\{\{/u, "values must come through env, never inline expressions");
  assert.doesNotMatch(
    runBody,
    /scan-secrets\.sh|\.gitleaks\.toml/u,
    "script and toml stay from base",
  );
});

// A hook runs this test with GIT_DIR and GIT_WORK_TREE set. Dropping every GIT_*
// variable keeps the fixture repo from resolving to the outer repository.
function isolatedEnv(dir) {
  const env = Object.fromEntries(
    Object.entries(process.env).filter(
      ([name]) => !name.startsWith("GIT_") && name !== "XDG_CONFIG_HOME",
    ),
  );
  const emptyConfig = path.join(dir, "empty-gitconfig");
  fs.writeFileSync(emptyConfig, "");
  env.GIT_CONFIG_NOSYSTEM = "1";
  env.GIT_CONFIG_GLOBAL = emptyConfig;
  env.HOME = dir;
  return env;
}

function runStep({ headRepo, headRef, baseRef }) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "gitleaksignore-"));
  const baseEnv = isolatedEnv(dir);
  const git = (...args) => spawnSync("git", args, { cwd: dir, encoding: "utf8", env: baseEnv });
  try {
    git("init", "-q");
    git("config", "user.email", "t@example.com");
    git("config", "user.name", "t");
    fs.writeFileSync(path.join(dir, ".gitleaksignore"), `# head\n${BASE_ENTRY}\n${NEW_ENTRY}\n`);
    git("add", ".gitleaksignore");
    git("-c", "commit.gpgsign=false", "commit", "-q", "-m", "head");
    const headSha = git("rev-parse", "HEAD").stdout.trim();
    // Base file has no trailing newline, as a restored file may not.
    fs.writeFileSync(path.join(dir, ".gitleaksignore"), `# base\n${BASE_ENTRY}`);
    const result = spawnSync("bash", ["-c", runBody], {
      cwd: dir,
      encoding: "utf8",
      env: {
        ...baseEnv,
        RUNNER_TEMP: dir,
        HEAD_SHA: headSha,
        HEAD_REF: headRef,
        HEAD_REPO: headRepo,
        BASE_REPO: "CodesWhat/portwing",
        BASE_REF: baseRef,
      },
    });
    return { result, ignore: fs.readFileSync(path.join(dir, ".gitleaksignore"), "utf8") };
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

test("promotion ignore step appends only the head's missing entries and logs them", () => {
  const { result, ignore } = runStep({
    headRepo: "CodesWhat/portwing",
    headRef: "dev/v1.0",
    baseRef: "main",
  });
  assert.equal(result.status, 0, result.stderr);
  assert.equal(ignore, `# base\n${BASE_ENTRY}\n${NEW_ENTRY}\n`);
  assert.ok(result.stdout.includes(`appended ignore entry from dev/v1.0: ${NEW_ENTRY}`));
  assert.ok(!result.stdout.includes(BASE_ENTRY), "an entry base already has is not re-logged");
});

for (const [label, args] of [
  ["a fork head", { headRepo: "someone/portwing", headRef: "dev/v1.0", baseRef: "main" }],
  [
    "a non-release head branch",
    { headRepo: "CodesWhat/portwing", headRef: "feature/x", baseRef: "main" },
  ],
  [
    "a base other than main",
    { headRepo: "CodesWhat/portwing", headRef: "dev/v1.0", baseRef: "dev/v1.0" },
  ],
]) {
  test(`promotion ignore step leaves the base policy untouched for ${label}`, () => {
    const { result, ignore } = runStep(args);
    assert.equal(result.status, 0, result.stderr);
    assert.equal(ignore, `# base\n${BASE_ENTRY}`);
    assert.ok(!result.stdout.includes("appended"));
  });
}
