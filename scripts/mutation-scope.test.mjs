// SPDX-License-Identifier: MIT

import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";

const workflow = fs.readFileSync(
  new URL("../.github/workflows/quality-mutation-monthly.yml", import.meta.url),
  "utf8",
);

const ROOT = path.resolve(import.meta.dirname, "..");
const EXCLUDE_SCRIPT = path.join(ROOT, "scripts/ci/mutation-exclude-files.sh");
const DOCKER_LEGS = [
  "docker",
  "docker-compose",
  "docker-compose-txn",
  "docker-compose-runtime",
];

// No leg mutates these: they are built only with the integration tag, so the
// tests Gremlins runs can't reach them.
const INTEGRATION_ONLY = ["compose_integration_hooks.go"];

// The production files of internal/docker, by basename.
function dockerProductionFiles() {
  return fs
    .readdirSync(path.join(ROOT, "internal/docker"))
    .filter((file) => file.endsWith(".go") && !file.endsWith("_test.go"))
    .sort();
}

function excludePattern(leg, dir) {
  const result = spawnSync("bash", [EXCLUDE_SCRIPT, leg, ...(dir ? [dir] : [])], {
    cwd: ROOT,
    encoding: "utf8",
  });
  return { ...result, pattern: result.stdout.trim() };
}

function runGatingStep(pkg, baselineFails = false, advisory = false, leg = "") {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "pw-mutation-scope-"));
  try {
    fs.mkdirSync(path.join(dir, "scripts/ci"), { recursive: true });
    fs.mkdirSync(path.join(dir, "bin"));
    for (const [name, body] of [
      ["go", 'echo go >> "$EVENTS"; printf "%s\\n" "$@" > "$GO_ARGS"; exit "$BASELINE_STATUS"'],
      [
        "gremlins",
        `if [ "\${2:-}" = --help ]; then
  printf '%s\\n' ' --invert-logical ' ' --invert-bitwise ' ' --invert-bwassign ' ' --invert-assignments ' ' --invert-loopctrl ' ' --remove-self-assignments '
  exit 0
fi
echo gremlins >> "$EVENTS"
printf '%s\\n' "$@" > "$GREMLINS_ARGS"
while [ "$#" -gt 0 ]; do
  if [ "$1" = --output ]; then
    printf '%s\\n' '{"test_efficacy":100,"mutants_killed":1,"mutator_statistics":{"invert_logical":1}}' > "$2"
    break
  fi
  shift
done`,
      ],
    ]) {
      fs.writeFileSync(path.join(dir, "bin", name), `#!/bin/bash\n${body}\n`, { mode: 0o755 });
    }
    fs.writeFileSync(path.join(dir, "scripts/ci/mutation-gate.sh"), "#!/bin/bash\nexit 0\n", {
      mode: 0o755,
    });
    // The docker legs scope themselves with this script, run from the
    // checkout's root and reading the package's real file names.
    fs.copyFileSync(EXCLUDE_SCRIPT, path.join(dir, "scripts/ci/mutation-exclude-files.sh"));
    fs.mkdirSync(path.join(dir, "internal/docker"), { recursive: true });
    for (const file of dockerProductionFiles()) {
      fs.writeFileSync(path.join(dir, "internal/docker", file), "package docker\n");
    }
    const name = advisory
      ? "Measure the default-disabled mutators"
      : "Run Gremlins mutation testing";
    const step = workflow.split(`      - name: ${name}\n`)[1];
    assert.ok(step);
    const lines = step.split("        run: |\n")[1].split("\n");
    const body = [];
    for (const line of lines) {
      if (line.trim() && !line.startsWith("          ")) break;
      body.push(line.slice(10));
    }
    const script = body.join("\n").replace(/\$\{\{ matrix\.([^}]+) \}\}/gu, (_, key) => {
      if (key === "package") return pkg;
      if (key === "name") return leg;
      if (key === "zero_mutants || false") return "false";
      if (key === "efficacy" || key === "mcover") return "100";
      return "";
    });
    const result = spawnSync("bash", ["-c", script], {
      cwd: dir,
      encoding: "utf8",
      timeout: 10_000,
      env: {
        ...process.env,
        PATH: `${path.join(dir, "bin")}:${process.env.PATH}`,
        EVENTS: path.join(dir, "events"),
        GO_ARGS: path.join(dir, "go-args"),
        GREMLINS_ARGS: path.join(dir, "gremlins-args"),
        BASELINE_STATUS: baselineFails ? "1" : "0",
        PACKAGES: `${pkg}|${leg || "fixture"}|100`,
      },
    });
    const read = (file) =>
      fs.existsSync(path.join(dir, file))
        ? fs.readFileSync(path.join(dir, file), "utf8").trim().split("\n")
        : [];
    return { ...result, events: read("events"), go: read("go-args"), args: read("gremlins-args") };
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

test("CLI mutation tests use the real module suite after a matching baseline", () => {
  const result = runGatingStep("./cmd/portwing");
  assert.equal(result.status, 0, result.stderr);
  assert.deepEqual(result.events, ["go", "gremlins"]);
  assert.deepEqual(result.go, ["test", "-tags=", "./..."]);
  assert.ok(result.args.includes("--integration"));
  assert.equal(result.args.at(-1), "./cmd/portwing");
});

test("a broken full-suite baseline cannot produce false CLI kills", () => {
  const result = runGatingStep("./cmd/portwing", true);
  assert.notEqual(result.status, 0);
  assert.deepEqual(result.events, ["go"]);
});

test("banner excludes only its generator, while runtime packages keep their scope", () => {
  const banner = runGatingStep("./internal/banner");
  assert.equal(banner.status, 0, banner.stderr);
  const exclusion = banner.args[banner.args.indexOf("--exclude-files") + 1];
  assert.ok(exclusion, "banner generator exclusion missing");
  const regex = new RegExp(exclusion, "u");
  assert.match("internal/banner/gen/main.go", regex);
  assert.doesNotMatch("internal/banner/banner.go", regex);
  assert.doesNotMatch("internal/banner/tty_unix.go", regex);
  const server = runGatingStep("./internal/server");
  assert.equal(server.status, 0, server.stderr);
  assert.ok(!server.args.includes("--exclude-files"));
  assert.ok(!server.args.includes("--integration"));
});

test("branch validation cannot cancel another ref's monthly mutation run", () => {
  const group = workflow.match(/^ {2}group: (.+)$/mu)?.[1];
  assert.ok(group?.includes("github.ref"), "mutation concurrency must include the ref");
});

test("advisory CLI and banner measurements use the same corrected scope", () => {
  const cli = runGatingStep("./cmd/portwing", false, true);
  assert.equal(cli.status, 0, cli.stderr);
  assert.deepEqual(cli.events, ["go", "gremlins"]);
  assert.ok(cli.args.includes("--integration"));
  const broken = runGatingStep("./cmd/portwing", true, true);
  assert.notEqual(broken.status, 0);
  assert.deepEqual(broken.events, ["go"]);
  const banner = runGatingStep("./internal/banner", false, true);
  assert.equal(banner.status, 0, banner.stderr);
  assert.ok(banner.args.includes("--exclude-files"));
  const server = runGatingStep("./internal/server", false, true);
  assert.equal(server.status, 0, server.stderr);
  assert.ok(!server.args.includes("--integration"));
  assert.ok(!server.args.includes("--exclude-files"));
});

test("each docker leg mutates its own files, and every production file is accounted for", () => {
  const files = dockerProductionFiles();
  assert.ok(files.includes("compose.go") && files.includes("client.go"));
  const owners = new Map(files.map((file) => [file, []]));
  for (const leg of DOCKER_LEGS) {
    const result = excludePattern(leg);
    assert.equal(result.status, 0, result.stderr);
    assert.ok(!result.pattern.includes(","), "Gremlins splits --exclude-files on commas");
    const regex = new RegExp(result.pattern, "u");
    for (const file of files) {
      if (!regex.test(`internal/docker/${file}`)) owners.get(file).push(leg);
    }
  }
  for (const [file, legs] of owners) {
    const want = INTEGRATION_ONLY.includes(file) ? 0 : 1;
    assert.equal(
      legs.length,
      want,
      `${file} is mutated by ${JSON.stringify(legs)}, want ${want} leg(s)`,
    );
  }
  // Only a file the unit tests can't build may be left out.
  for (const file of INTEGRATION_ONLY) {
    const source = fs.readFileSync(path.join(ROOT, "internal/docker", file), "utf8");
    assert.match(source, /^\/\/go:build integration$/mu, `${file} is built without the tag`);
  }
  // The split is by file, so spot-check the ones it was drawn around.
  assert.deepEqual(owners.get("client.go"), ["docker"]);
  assert.deepEqual(owners.get("compose_guard.go"), ["docker-compose"]);
  assert.deepEqual(owners.get("compose_txn.go"), ["docker-compose-txn"]);
  assert.deepEqual(owners.get("compose_txn_displaced.go"), ["docker-compose-runtime"]);
  assert.deepEqual(owners.get("compose_sandbox_run.go"), ["docker-compose-runtime"]);
});

test("the docker exclusion refuses a compose file no leg claims and an unknown leg", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "pw-mutation-exclude-"));
  try {
    fs.writeFileSync(path.join(dir, "client.go"), "package docker\n");
    fs.writeFileSync(path.join(dir, "client_test.go"), "package docker\n");
    fs.writeFileSync(path.join(dir, "compose_future.go"), "package docker\n");
    const unclaimed = excludePattern("docker", dir);
    assert.notEqual(unclaimed.status, 0);
    assert.match(unclaimed.stderr, /compose_future\.go belongs to no leg/u);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
  const unknown = excludePattern("docker-everything");
  assert.notEqual(unknown.status, 0);
  assert.match(unknown.stderr, /unknown leg 'docker-everything'/u);
  const missing = excludePattern("docker", path.join(os.tmpdir(), "pw-no-such-docker-dir"));
  assert.notEqual(missing.status, 0);
});

test("the gating and advisory runs scope each docker leg with its own exclusion", () => {
  for (const advisory of [false, true]) {
    for (const leg of DOCKER_LEGS) {
      const run = runGatingStep("./internal/docker", false, advisory, leg);
      assert.equal(run.status, 0, `${leg} ${advisory ? "advisory" : "gating"}: ${run.stderr}`);
      const flagCount = run.args.filter((arg) => arg === "--exclude-files").length;
      assert.equal(flagCount, 1, `${leg} must pass --exclude-files once`);
      assert.equal(
        run.args[run.args.indexOf("--exclude-files") + 1],
        excludePattern(leg).pattern,
        `${leg} must pass the pattern the script prints`,
      );
      assert.equal(run.args.at(-1), "./internal/docker");
    }
  }
});

test("a docker run that cannot work out its exclusion does not start Gremlins", () => {
  const run = runGatingStep("./internal/docker", false, false, "docker-everything");
  assert.notEqual(run.status, 0);
  assert.deepEqual(run.events, []);
});
