// SPDX-License-Identifier: MIT
//
// Contract for the credential handling in the setup and client examples.
//
// The documented snippets are extracted from the docs and run under a
// permissive umask with stub tools, so these tests check what the snippets do
// (the mode at the first write, what ends up in process arguments, what is
// left behind), not just what they say.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import {
  chmodSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readdirSync,
  readFileSync,
  rmSync,
  statSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";

const root = new URL("../", import.meta.url);
const read = (path) => readFileSync(new URL(path, root), "utf8");

const SECRET = "dummy-credential-0123456789abcdef";

// Fenced code blocks of one language from a markdown or mdx file.
function fencedBlocks(path, lang = "bash") {
  const blocks = [];
  const pattern = new RegExp("^```" + lang + "[^\\n]*\\n([\\s\\S]*?)^```", "gm");
  for (const match of read(path).matchAll(pattern)) {
    blocks.push(match[1]);
  }
  return blocks;
}

function blockContaining(path, needle, lang = "bash") {
  const block = fencedBlocks(path, lang).find((candidate) => candidate.includes(needle));
  assert.ok(block, `${path} must have a ${lang} block containing: ${needle}`);
  return block;
}

// A sandbox with stub tools on PATH. Every stub appends its argument list to
// calls.log and, when it writes a credential through stdout, records the file
// mode at that moment (the mode at the first write).
function sandbox() {
  const dir = mkdtempSync(join(tmpdir(), "portwing-docs-credentials-"));
  const bin = join(dir, "bin");
  const work = join(dir, "work");
  const staging = join(dir, "tmp");
  mkdirSync(bin);
  mkdirSync(work);
  mkdirSync(staging);

  const stub = (name, body) => {
    writeFileSync(join(bin, name), `#!/bin/bash\n${body}\n`);
    chmodSync(join(bin, name), 0o755);
  };
  // Mode (octal) of whatever fd 1 points at, taken when the stub starts.
  const stdoutMode = `perl -e 'printf "%o\\n", (stat(STDOUT))[2] & 07777' >>"$SANDBOX/first-write-modes.log"`;

  stub(
    "openssl",
    `printf 'openssl %s\\n' "$*" >>"$SANDBOX/calls.log"
if [ "$1" = rand ]; then
  ${stdoutMode}
  printf '%s\\n' "${SECRET}"
  exit 0
fi
# openssl req ... -keyout K -out C
while [ "$#" -gt 0 ]; do
  case "$1" in
  -keyout) key="$2"; shift 2 ;;
  -out) crt="$2"; shift 2 ;;
  *) shift ;;
  esac
done
printf 'key\\n' >"$key"; printf 'crt\\n' >"$crt"
perl -e 'printf "%o\\n", (stat($ARGV[0]))[2] & 07777' "$key" >>"$SANDBOX/first-write-modes.log"`,
  );
  const keygen = `${stdoutMode}
printf -- '-----BEGIN PRIVATE KEY-----\\n${SECRET}\\n-----END PRIVATE KEY-----\\nssh-ed25519 AAAA edge\\n'`;
  stub(
    "portwing",
    `printf 'portwing %s\\n' "$*" >>"$SANDBOX/calls.log"
case "$1" in
hash-token) cat >/dev/null; printf 'dummy-argon2id-hash\\n' ;;
keygen)
  if [ "$2" = -pub-from ]; then printf 'ssh-ed25519 AAAA edge\\n'; exit 0; fi
  ${keygen}
  ;;
esac`,
  );
  stub(
    "docker",
    `printf 'docker %s\\n' "$*" >>"$SANDBOX/calls.log"
case " $* " in
*" keygen "*)
  ${keygen}
  ;;
esac`,
  );
  stub(
    "kubectl",
    `printf 'kubectl %s\\n' "$*" >>"$SANDBOX/calls.log"
case " $* " in
*" create secret "*)
  for arg in "$@"; do
    case "$arg" in
    --from-file=*|--cert=*|--key=*)
      path="\${arg#*=}"; path="\${path#*=}"
      if [ -f "$path" ]; then
        perl -e 'printf "%o\\n", (stat($ARGV[0]))[2] & 07777' "$path" >>"$SANDBOX/staged-modes.log"
        ls "$(dirname "$path")" >>"$SANDBOX/staged-listing.log"
      fi
      ;;
    esac
  done
  [ -z "\${KUBECTL_FAIL:-}" ] || exit 1
  ;;
esac
exit 0`,
  );
  stub(
    "sudo",
    `printf 'sudo %s\\n' "$*" >>"$SANDBOX/calls.log"\ncase "$1" in chown) exit 0 ;; *) exec "$@" ;; esac`,
  );
  stub("stat", `echo 999`);
  stub("jq", `cat`);
  stub(
    "curl",
    `{
  printf 'ARGV:'
  for arg in "$@"; do printf ' [%s]' "$arg"; done
  printf '\\n'
} >>"$SANDBOX/curl-argv.log"
prev=""
for arg in "$@"; do
  if [ "$prev" = -H ] && [ "\${arg#@}" != "$arg" ]; then
    file="\${arg#@}"
    printf 'HEADERFILE %s mode=' "$file" >>"$SANDBOX/curl-headers.log"
    perl -e 'printf "%o", (stat($ARGV[0]))[2] & 07777' "$file" >>"$SANDBOX/curl-headers.log"
    printf ' content=%s\\n' "$(cat "$file")" >>"$SANDBOX/curl-headers.log"
  fi
  prev="$arg"
done
exit 0`,
  );

  return { dir, bin, work, staging };
}

function runBash(box, script, { input = "", env = {}, cwd = box.work } = {}) {
  const result = spawnSync("bash", ["-c", `umask 022\n${script}`], {
    cwd,
    input,
    encoding: "utf8",
    env: {
      PATH: `${box.bin}:/usr/bin:/bin`,
      HOME: box.dir,
      TMPDIR: box.staging,
      SANDBOX: box.dir,
      ...env,
    },
  });
  return result;
}

const lines = (box, name) => {
  const path = join(box.dir, name);
  return existsSync(path) ? readFileSync(path, "utf8").split("\n").filter(Boolean) : [];
};

const modeOf = (path) => (statSync(path).mode & 0o7777).toString(8);

function cleanup(box) {
  rmSync(box.dir, { recursive: true, force: true });
}

// ---------------------------------------------------------------------------
// The standalone guide must not start the agent with a fixed public credential.
// ---------------------------------------------------------------------------

const standalone = "docs/content/docs/current/standalone-mode.mdx";

test("standalone guide generates a per-installation credential and mounts it read-only", () => {
  const block = blockContaining(standalone, "ADAPTER=generic");
  assert.match(block, /openssl rand -hex 32 > portwing_token\.txt/);
  assert.doesNotMatch(block, /-e\s+TOKEN=/, "no credential value in docker arguments");
  assert.doesNotMatch(block, /my-secret|changeme|secret123/i);

  const mount = block.match(/-v "\$PWD\/portwing_token\.txt:([^:"]+):ro"/);
  assert.ok(mount, "the credential file must be bind-mounted read-only");
  const tokenFile = block.match(/-e TOKEN_FILE=(\S+)/);
  assert.ok(tokenFile, "the agent must read its credential through TOKEN_FILE");
  assert.equal(tokenFile[1], mount[1], "TOKEN_FILE must point at the mounted path");
  assert.match(block, /-p 127\.0\.0\.1:3000:3000/, "the listener publishes on loopback only");
  assert.match(block, /sudo chown 65532:65532 portwing_token\.txt/);
  assert.match(block, /sudo chmod 0400 portwing_token\.txt/);
});

test("standalone guide runnable block keeps the credential out of docker arguments", (t) => {
  const box = sandbox();
  t.after(() => cleanup(box));
  const block = blockContaining(standalone, "ADAPTER=generic");
  const result = runBash(box, block);
  assert.equal(result.status, 0, result.stderr);

  const dockerCalls = lines(box, "calls.log").filter((line) => line.startsWith("docker run"));
  assert.equal(dockerCalls.length, 1);
  assert.ok(!dockerCalls[0].includes(SECRET), "credential must not appear in docker arguments");
  assert.match(dockerCalls[0], /TOKEN_FILE=\/run\/secrets\/portwing_token/);

  const creds = join(box.work, "portwing-creds");
  assert.equal(modeOf(creds), "700", "the credential directory is owner-only");
  assert.equal(modeOf(join(creds, "auth_header.txt")), "600");
  assert.equal(
    readFileSync(join(creds, "auth_header.txt"), "utf8"),
    `Authorization: Bearer ${SECRET}\n`,
  );
  assert.equal(modeOf(join(creds, "portwing_token.txt")), "400");
  assert.deepEqual(
    lines(box, "first-write-modes.log"),
    ["600"],
    "created owner-only under umask 022",
  );
});

// ---------------------------------------------------------------------------
// Setup recipes restrict permissions before any credential byte is written.
// ---------------------------------------------------------------------------

const tokenSetupFiles = [
  ["README.md", "openssl rand -hex 32 > portwing_token.txt"],
  ["docs/content/docs/current/getting-started.mdx", "openssl rand -hex 32 > portwing_token.txt"],
  ["docs/content/docs/current/index.mdx", "openssl rand -hex 32 > portwing_token.txt"],
  ["examples/README.md", "openssl rand -hex 32 > portwing_token.txt"],
];

for (const [file, needle] of tokenSetupFiles) {
  test(`${file} token setup creates the credential owner-only and refuses to overwrite`, (t) => {
    const box = sandbox();
    t.after(() => cleanup(box));
    const block = blockContaining(file, needle);
    const setup = block
      .split("\n")
      .filter((line) => !/^(curl|docker compose|export|#)/.test(line))
      .join("\n");

    const first = runBash(box, setup);
    assert.equal(first.status, 0, first.stderr);
    assert.deepEqual(lines(box, "first-write-modes.log"), ["600"], "mode at the first write");
    const creds = join(box.work, "portwing-creds");
    assert.equal(modeOf(creds), "700");
    assert.equal(modeOf(join(creds, "portwing_token.txt")), "400");

    // A rerun must fail without touching the existing credential.
    chmodSync(join(creds, "portwing_token.txt"), 0o600);
    writeFileSync(join(creds, "portwing_token.txt"), "existing-credential\n");
    const second = runBash(box, setup);
    assert.notEqual(second.status, 0, "a rerun must not succeed over existing credentials");
    assert.equal(readFileSync(join(creds, "portwing_token.txt"), "utf8"), "existing-credential\n");
  });
}

const edgeSetupFiles = [
  ["README.md", 'portwing keygen -comment "edge-host-01" > portwing_ed25519.pem'],
  [
    "docs/content/docs/current/getting-started.mdx",
    'keygen -comment "edge-host-01" > portwing_ed25519.pem',
  ],
];

for (const [file, needle] of edgeSetupFiles) {
  test(`${file} edge key setup creates the key owner-only and refuses to overwrite`, (t) => {
    const box = sandbox();
    t.after(() => cleanup(box));
    const block = blockContaining(file, needle);
    const setup = block
      .split("\n")
      .filter((line) => !/^(curl|docker compose|export|#)/.test(line))
      .join("\n");

    const first = runBash(box, setup);
    assert.equal(first.status, 0, first.stderr);
    assert.deepEqual(lines(box, "first-write-modes.log"), ["600"], "mode at the first write");
    const creds = join(box.work, "portwing-creds");
    assert.equal(modeOf(creds), "700");
    assert.equal(modeOf(join(creds, "portwing_ed25519.pem")), "400");

    chmodSync(join(creds, "portwing_ed25519.pem"), 0o600);
    writeFileSync(join(creds, "portwing_ed25519.pem"), "existing-key\n");
    const second = runBash(box, setup);
    assert.notEqual(second.status, 0);
    assert.equal(readFileSync(join(creds, "portwing_ed25519.pem"), "utf8"), "existing-key\n");
  });
}

for (const file of [
  "examples/docker-compose.standard.yml",
  "examples/docker-compose.with-sockguard.yml",
  "examples/docker-compose.edge.yml",
  "examples/docker-compose.edge-with-exec.yml",
]) {
  test(`${file} header setup restricts permissions before writing the credential`, () => {
    const header = read(file)
      .split("\n")
      .filter((line) => line.startsWith("#"))
      .join("\n");
    assert.match(header, /mkdir -m 0700 portwing-creds/);
    assert.match(header, /umask 077 && set -C/);
    assert.doesNotMatch(header, /^#\s+(openssl rand|portwing keygen).*>.*\n#\s+sudo chown/m);
  });
}

test("Compose secret sources match the files the setup recipes create", () => {
  const created = {
    "examples/docker-compose.standard.yml": ["./portwing_token.txt"],
    "examples/docker-compose.with-sockguard.yml": ["./portwing_token.txt"],
    "examples/docker-compose.edge.yml": ["./portwing_ed25519.pem"],
    "examples/docker-compose.edge-with-exec.yml": ["./portwing_ed25519.pem"],
    "examples/observability/docker-compose.yml": [
      "../portwing_token.txt",
      "../portwing_metrics_auth.txt",
      "../portwing_ed25519.pem",
      "../tls/portwing.crt",
      "../tls/portwing.key",
    ],
  };
  for (const [file, sources] of Object.entries(created)) {
    const text = read(file);
    for (const source of sources) {
      assert.ok(text.includes(`file: ${source}`), `${file} must source ${source}`);
    }
    for (const match of text.matchAll(/^\s+file:\s+(\S+)$/gm)) {
      assert.ok(sources.includes(match[1]), `${file} has an unexpected secret source ${match[1]}`);
    }
  }
});

test("observability setup creates every credential under umask 077", (t) => {
  const box = sandbox();
  t.after(() => cleanup(box));
  const block = blockContaining("examples/README.md", "-subj /CN=portwing-standard");
  const setup = block
    .split("\n")
    .filter((line) => !/^(docker compose|export|DRYDOCK_URL|#| {2}docker compose)/.test(line))
    .join("\n");
  const result = runBash(box, setup);
  assert.equal(result.status, 0, result.stderr);
  assert.deepEqual(lines(box, "first-write-modes.log"), ["600", "600", "600", "600"]);
  assert.equal(modeOf(join(box.work, "portwing_token.txt")), "400");
  assert.equal(modeOf(join(box.work, "portwing_metrics_auth.txt")), "400");
  assert.equal(modeOf(join(box.work, "portwing_ed25519.pem")), "400");
  assert.equal(modeOf(join(box.work, "tls", "portwing.key")), "400");

  // A rerun must not overwrite the credentials.
  chmodSync(join(box.work, "portwing_token.txt"), 0o600);
  writeFileSync(join(box.work, "portwing_token.txt"), "existing\n");
  const again = runBash(box, setup);
  assert.notEqual(again.status, 0);
  assert.equal(readFileSync(join(box.work, "portwing_token.txt"), "utf8"), "existing\n");
});

test("kubernetes standard manifest accepts its group-readable secret mounts", () => {
  // fsGroup plus defaultMode 0440 makes every mounted credential file
  // group-readable by design. Without ALLOW_GROUP_READABLE_SECRETS=true the
  // agent warns in 1.7 and refuses to start in 1.8.
  const manifest = read("examples/kubernetes/standard.yaml");
  assert.match(manifest, /fsGroup: 65532/);
  assert.match(manifest, /defaultMode: 0440/);
  assert.match(manifest, /- name: ALLOW_GROUP_READABLE_SECRETS\n\s+value: "true"/);
});

const kubernetesRecipes = [
  ["standard", "-subj /CN=portwing.portwing.svc", 3],
  ["edge", 'portwing keygen -pub-from "$staging', 1],
];

for (const [name, needle, secrets] of kubernetesRecipes) {
  const file = "examples/README.md";
  const manifest = `examples/kubernetes/${name}.yaml`;

  test(`kubernetes ${name} import stages credentials privately and removes them`, (t) => {
    const box = sandbox();
    t.after(() => cleanup(box));
    const block = blockContaining(file, needle)
      .split("\n")
      .filter((line) => !line.startsWith("#"))
      .join("\n");
    assert.match(block, /mktemp -d/);

    const ok = runBash(box, block);
    assert.equal(ok.status, 0, ok.stderr);
    assert.ok(lines(box, "staged-modes.log").length >= 1, "the import must read staged files");
    for (const mode of lines(box, "staged-modes.log")) assert.equal(mode, "600");
    for (const mode of lines(box, "first-write-modes.log")) assert.equal(mode, "600");
    assert.deepEqual(readdirSync(box.staging), [], "staged credentials are removed on success");
    assert.ok(!existsSync(join(box.work, "portwing_token.txt")));
    assert.ok(!existsSync(join(box.work, "portwing_ed25519.pem")));
    assert.ok(!existsSync(join(box.work, "portwing.key")));
    assert.ok(
      lines(box, "calls.log").some((line) => line.startsWith("kubectl -n portwing create secret")),
      `the ${secrets} Secret import must run`,
    );
  });

  test(`kubernetes ${name} import removes staged credentials when the import fails`, (t) => {
    const box = sandbox();
    t.after(() => cleanup(box));
    const block = blockContaining(file, needle)
      .split("\n")
      .filter((line) => !line.startsWith("#"))
      .join("\n");
    const failed = runBash(box, block, { env: { KUBECTL_FAIL: "1" } });
    assert.ok(
      lines(box, "staged-listing.log").length >= 1,
      "the failing import must have seen staged files",
    );
    assert.deepEqual(
      readdirSync(box.staging),
      [],
      `staged credentials survived a failed import: ${failed.stderr}`,
    );
  });

  test(`${manifest} header uses the same private staging recipe`, () => {
    const header = read(manifest)
      .split("\n")
      .filter((line) => line.startsWith("#"))
      .join("\n");
    assert.match(header, /mktemp -d/);
    assert.match(header, /umask 077/);
    assert.match(header, /rm -rf "\$staging"/);
    assert.doesNotMatch(header, /^#\s+(openssl rand|portwing keygen) .*> portwing_/m);
  });
}

// The authentication guide's secret-file recipes, run end to end.
const fileRecipes = [
  ["token", "TOKEN_FILE", "/run/secrets/portwing-token", `${SECRET}`],
  ["token-hash", "TOKEN_HASH_FILE", "/run/secrets/portwing-token-hash", "dummy-argon2id-hash\n"],
];

for (const [name, variable, target, content] of fileRecipes) {
  test(`authentication guide ${variable} recipe creates an owner-only file and mounts it`, (t) => {
    const box = sandbox();
    t.after(() => cleanup(box));
    const source = `portwing-creds/${name}`;
    const block = blockContaining(
      "docs/content/docs/current/authentication.mdx",
      `-e ${variable}=${target}`,
    );
    assert.match(block, /umask 077 && set -C/);
    assert.ok(block.includes(`-v "$PWD/${source}:${target}:ro"`), "bind the created file");
    // The hash recipe reuses the TOKEN the guide generated just above it.
    const env = { TOKEN: SECRET };

    const first = runBash(box, block, { env });
    assert.equal(first.status, 0, first.stderr);
    const file = join(box.work, source);
    assert.equal(modeOf(join(box.work, "portwing-creds")), "700");
    assert.equal(modeOf(file), "400");
    assert.equal(readFileSync(file, "utf8"), content);
    const dockerCalls = lines(box, "calls.log").filter((line) => line.startsWith("docker run"));
    assert.equal(dockerCalls.length, 1);
    assert.ok(!dockerCalls[0].includes(SECRET), "credential must not appear in docker arguments");
    assert.ok(dockerCalls[0].includes("-p 127.0.0.1:3000:3000"));

    // A rerun must not overwrite the existing credential, or start an agent
    // that would use it.
    chmodSync(file, 0o600);
    writeFileSync(file, "existing-credential\n");
    const rerun = runBash(box, block, { env });
    assert.notEqual(rerun.status, 0);
    assert.equal(readFileSync(file, "utf8"), "existing-credential\n");
    const runs = lines(box, "calls.log").filter((line) => line.startsWith("docker run"));
    assert.equal(runs.length, 1, "a failed credential step must not reach docker run");
  });
}

// ---------------------------------------------------------------------------
// Client examples keep the credential out of process arguments.
// ---------------------------------------------------------------------------

const clientDocs = [
  "docs/content/docs/current/standalone-mode.mdx",
  "docs/content/docs/current/api-reference.mdx",
  "docs/content/docs/current/audit-logging.mdx",
  "docs/content/docs/current/observability.mdx",
];

for (const file of clientDocs) {
  test(`${file} client examples never put the credential in curl arguments`, () => {
    const text = read(file);
    assert.doesNotMatch(text, /Bearer \$\{?TOKEN/, "no bearer value in a command line");
    assert.doesNotMatch(text, /-H "X-Portwing-Token: /);
    assert.doesNotMatch(text, /TOKEN=my-secret/);
  });

  test(`${file} client examples read the header from an owner-only file`, (t) => {
    const box = sandbox();
    t.after(() => cleanup(box));
    const blocks = fencedBlocks(file).filter(
      (block) =>
        block.includes("curl ") && (block.includes("AUTH_HEADER_FILE") || file === standalone),
    );
    const setups = fencedBlocks(file).filter((block) =>
      block.includes('AUTH_HEADER_FILE="$(mktemp)"'),
    );
    if (file !== standalone) assert.ok(setups.length >= 1, `${file} must build the header file`);

    // The standalone guide builds auth_header.txt during setup; reproduce it.
    const headerFile = join(box.dir, "standalone-auth-header.txt");
    writeFileSync(headerFile, `Authorization: Bearer ${SECRET}\n`, { mode: 0o600 });
    const preamble = file === standalone ? `export AUTH_HEADER_FILE=${headerFile}\n` : "";
    const script = [preamble, ...setups, ...blocks.filter((block) => !setups.includes(block))].join(
      "\n",
    );

    const result = runBash(box, script, { input: `${SECRET}\n` });
    assert.equal(result.status, 0, result.stderr);

    const argv = readFileSync(join(box.dir, "curl-argv.log"), "utf8");
    assert.ok(argv.length > 0, "the examples must run curl");
    assert.ok(!argv.includes(SECRET), "the credential must not appear in any curl argument");
    assert.ok(/\[-H\]\s+\[@/.test(argv), "authenticated requests pass -H @file");

    const headers = lines(box, "curl-headers.log");
    assert.ok(headers.length >= 1, "curl must be given a header file");
    for (const header of headers) {
      assert.match(header, /mode=600 /);
      assert.ok(header.endsWith(`content=Authorization: Bearer ${SECRET}`), header);
    }
    if (file !== standalone) {
      const leftover = headers.map((header) => header.match(/^HEADERFILE (\S+)/)[1]);
      for (const path of leftover)
        assert.ok(!existsSync(path), "the temporary header file is removed at exit");
    }
  });
}

test("the Edge audit example stays credential-free", () => {
  const block = blockContaining(
    "docs/content/docs/current/api-reference.mdx",
    "http://portwing-edge:3000/_portwing/audit/export",
  );
  assert.doesNotMatch(block, /Authorization|-H/);
});

test("the Drydock compatibility script keeps the credential out of curl arguments", () => {
  const script = read("scripts/drydock-compat-check.sh");
  assert.match(script, /auth_args=\(-H "@\$\{AUTH_HEADER_FILE\}"\)/);
  assert.doesNotMatch(script, /-H "[^"]*\$\{?TOKEN/);
});
