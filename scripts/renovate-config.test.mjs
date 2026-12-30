// SPDX-License-Identifier: MIT

import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";

const ROOT = path.resolve(import.meta.dirname, "..");

function readConfig() {
  return JSON.parse(fs.readFileSync(path.join(ROOT, "renovate.json"), "utf8"));
}

function readPackage() {
  return JSON.parse(fs.readFileSync(path.join(ROOT, "package.json"), "utf8"));
}

function readLock() {
  return JSON.parse(fs.readFileSync(path.join(ROOT, "package-lock.json"), "utf8"));
}

function assertScheduledLockMaintenanceDisabled(config) {
  assert.deepEqual(config.lockFileMaintenance, { enabled: false });
}

function assertPackageVersion(lock, name, version) {
  assert.ok(lock.packages[name], `${name} is missing`);
  assert.equal(lock.packages[name].version, version, name);
}

function versionParts(version) {
  return version.split(".").map(Number);
}

function assertAtLeast(version, floor, label) {
  const [actual, minimum] = [versionParts(version), versionParts(floor)];
  const order = actual.reduce((diff, part, index) => diff || part - minimum[index], 0);
  assert.ok(order >= 0, `${label} ${version} is below the declared floor ${floor}`);
}

// sharp's own optionalDependencies name the platform package versions it was
// published against, so the lock is checked against that, not a literal.
function assertSharpPackagesCurrent(lock, packageJson) {
  const sharp = lock.packages["node_modules/sharp"];
  assert.ok(sharp, "node_modules/sharp is missing");
  assertAtLeast(sharp.version, packageJson.overrides.next.sharp.replace(/^[\^~]/u, ""), "sharp");
  const sharpPackages = Object.entries(lock.packages).filter(
    ([name]) =>
      name === "node_modules/sharp" ||
      name.endsWith("/node_modules/sharp") ||
      name.includes("/@img/sharp-"),
  );
  assert.ok(sharpPackages.length > 0);
  for (const [name, packageData] of sharpPackages) {
    const platform = name.slice(name.indexOf("@img/"));
    const expected = name.includes("sharp-libvips")
      ? sharp.optionalDependencies[platform]
      : (sharp.optionalDependencies[platform] ?? sharp.version);
    assert.ok(expected, `${name} is not an optional dependency of sharp`);
    assert.equal(packageData.version, expected, name);
  }
}

function assertSharpPlatformPackage(lock, name) {
  const sharp = lock.packages["node_modules/sharp"];
  assertPackageVersion(lock, name, sharp.optionalDependencies[name.slice(name.indexOf("@img/"))]);
}

test("Renovate disables scheduled lock maintenance while retaining dependency updates", () => {
  const config = readConfig();
  assertScheduledLockMaintenanceDisabled(config);

  const oldConfig = { ...config };
  delete oldConfig.lockFileMaintenance;
  assert.throws(() => assertScheduledLockMaintenanceDisabled(oldConfig));
  assert.ok(config.packageRules.length > 0);
});

test("workspace PostCSS overrides follow the direct dependency when Renovate updates it", () => {
  for (const workspace of ["docs", "website"]) {
    const config = JSON.parse(fs.readFileSync(path.join(ROOT, workspace, "package.json"), "utf8"));
    assert.ok(config.dependencies?.postcss || config.devDependencies?.postcss, workspace);
    assert.equal(config.overrides.postcss, "$postcss", workspace);
    assert.equal(config.overrides.next.postcss, "$postcss", workspace);
  }
});

test("the root PostCSS override follows workspace patch floors", () => {
  const floor = readPackage().overrides.postcss.replace(/^\^/u, "");
  for (const workspace of ["docs", "website"]) {
    const config = JSON.parse(fs.readFileSync(path.join(ROOT, workspace, "package.json"), "utf8"));
    const declared = (config.dependencies?.postcss ?? config.devDependencies.postcss).replace(
      /^\^/u,
      "",
    );
    assertAtLeast(floor, declared, `${workspace} root PostCSS override`);
  }
  for (const [name, dependency] of Object.entries(readLock().packages)) {
    if (name.endsWith("node_modules/postcss")) {
      assertAtLeast(dependency.version, floor, name);
    }
  }
});

test("the refreshed Next dependency keeps Sharp and every optional platform package current", () => {
  const packageJson = readPackage();
  const lock = readLock();
  assert.match(packageJson.overrides.next.sharp, /^\^\d+\.\d+\.\d+$/u);
  assertSharpPackagesCurrent(lock, packageJson);

  for (const name of [
    "node_modules/@img/sharp-darwin-arm64",
    "node_modules/@img/sharp-linux-x64",
    "node_modules/@img/sharp-libvips-darwin-arm64",
    "node_modules/@img/sharp-libvips-linux-x64",
  ]) {
    assertSharpPlatformPackage(lock, name);
  }
  const lightningcss = lock.packages["node_modules/lightningcss"].version;
  for (const name of [
    "node_modules/lightningcss-darwin-arm64",
    "node_modules/lightningcss-linux-x64-gnu",
  ]) {
    assertPackageVersion(lock, name, lightningcss);
  }

  const lockWithoutDarwin = { packages: { ...lock.packages } };
  delete lockWithoutDarwin.packages["node_modules/@img/sharp-darwin-arm64"];
  assert.throws(() =>
    assertSharpPlatformPackage(lockWithoutDarwin, "node_modules/@img/sharp-darwin-arm64"),
  );

  const lockWithNestedStaleSharp = { packages: { ...lock.packages } };
  lockWithNestedStaleSharp.packages["node_modules/next/node_modules/sharp"] = { version: "0.0.1" };
  assert.throws(() => assertSharpPackagesCurrent(lockWithNestedStaleSharp, packageJson));

  const belowFloor = { packages: { ...lock.packages } };
  belowFloor.packages["node_modules/sharp"] = {
    ...lock.packages["node_modules/sharp"],
    version: "0.0.1",
  };
  assert.throws(
    () => assertSharpPackagesCurrent(belowFloor, packageJson),
    /below the declared floor/u,
  );

  const oldConfig = {
    ...packageJson,
    overrides: {
      ...packageJson.overrides,
      next: { ...packageJson.overrides.next, sharp: "^0.35.3" },
    },
  };
  assert.notEqual(oldConfig.overrides.next.sharp, packageJson.overrides.next.sharp);
});

function dockerfiles() {
  return fs
    .readdirSync(ROOT)
    .filter((name) => /^Dockerfile/u.test(name))
    .map((name) => ({ name, text: fs.readFileSync(path.join(ROOT, name), "utf8") }));
}

function compileManager(manager) {
  const pattern = manager.managerFilePatterns[0].slice(1, -1);
  return {
    files: new RegExp(pattern, "u"),
    matches: manager.matchStrings.map((source) => new RegExp(source, "gu")),
  };
}

function managerFor(config, depName) {
  return config.customManagers.find((manager) =>
    depName
      ? manager.depNameTemplate === depName
      : manager.matchStrings.some((source) => source.includes("?<depName>")),
  );
}

function matchesIn(manager, text) {
  return compileManager(manager).matches.flatMap((re) =>
    [...text.matchAll(re)].map((match) => match.groups),
  );
}

test("bundled docker CLI archives in every Dockerfile are tracked by a custom manager", () => {
  const manager = managerFor(readConfig(), "docker/cli");
  assert.equal(manager.datasourceTemplate, "github-releases");
  assert.ok(compileManager(manager).files.test("Dockerfile.release"));
  let tracked = 0;
  for (const { name, text } of dockerfiles()) {
    const expected = [...text.matchAll(/stable\/[a-z0-9_]+\/docker-(\d+\.\d+\.\d+)\.tgz/gu)];
    const found = matchesIn(manager, text);
    assert.equal(found.length, expected.length, name);
    for (const group of found) {
      assert.match(group.currentValue, /^\d+\.\d+\.\d+$/u, name);
    }
    tracked += found.length;
  }
  assert.ok(tracked > 0);
});

test("the docker/compose version in the build ldflags is tracked by a custom manager", () => {
  const manager = managerFor(readConfig(), "docker/compose");
  assert.equal(manager.datasourceTemplate, "github-releases");
  const hits = dockerfiles().filter(({ text }) => matchesIn(manager, text).length === 1);
  assert.deepEqual(hits.map(({ name }) => name).sort(), [
    "Dockerfile",
    "Dockerfile.armv7",
    "Dockerfile.release",
  ]);
  for (const { text } of hits) {
    const [group] = matchesIn(manager, text);
    assert.ok(text.includes(`Compose v${group.currentValue}`));
  }
});

test("go get module pins in the Dockerfiles are tracked by the go datasource", () => {
  const manager = managerFor(readConfig());
  assert.equal(manager.datasourceTemplate, "go");
  const text = fs.readFileSync(path.join(ROOT, "Dockerfile"), "utf8");
  const pins = Object.fromEntries(
    matchesIn(manager, text).map((group) => [group.depName, group.currentValue]),
  );
  for (const module of [
    "github.com/containerd/containerd/v2",
    "golang.org/x/net",
    "github.com/klauspost/compress",
    "go.opentelemetry.io/otel",
    "go.opentelemetry.io/otel/sdk",
    "go.opentelemetry.io/otel/trace",
  ]) {
    assert.match(pins[module] ?? "", /^v\d+\.\d+\.\d+$/u, module);
  }
  assert.equal(
    Object.keys(pins).some((name) => name.includes("docker/compose")),
    false,
  );
});

test("checksum-pinned bundled dependencies never automerge and carry a human-update note", () => {
  const rule = readConfig().packageRules.find((r) => r.matchPackageNames?.includes("docker/cli"));
  assert.ok(rule, "checksum packageRule is missing");
  assert.deepEqual([...rule.matchPackageNames].sort(), ["docker/cli", "docker/compose"]);
  assert.equal(rule.automerge, false);
  assert.ok(rule.addLabels.includes("needs-checksum-update"));
  assert.match(rule.prBodyNotes.join(" "), /checksum/iu);
});

test("compose-go minors wait for approval without blocking security fixes", () => {
  const config = readConfig();
  const rules = config.packageRules.filter((r) =>
    r.matchPackageNames?.includes("github.com/compose-spec/compose-go/v2"),
  );
  assert.ok(rules.some((r) => r.separateMinorPatch === true));
  const hold = rules.find((r) => r.dependencyDashboardApproval === true);
  assert.ok(hold, "compose-go approval rule is missing");
  assert.deepEqual(hold.matchUpdateTypes, ["major", "minor"]);
  assert.equal(hold.groupName, null);
  // allowedVersions and enabled also apply to vulnerability fixes.
  for (const rule of rules) {
    assert.equal(rule.allowedVersions, undefined);
    assert.equal(rule.enabled, undefined);
  }
  assert.equal(config.vulnerabilityAlerts?.dependencyDashboardApproval, undefined);
});
