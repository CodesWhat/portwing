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
  readFileSync,
  readdirSync,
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

// Comment lines of a file with the leading "#   " removed.
function commentedBlock(path, startNeedle) {
  const lines = read(path).split("\n");
  const start = lines.findIndex((line) => line.includes(startNeedle));
  assert.ok(start >= 0, `${path} must contain: ${startNeedle}`);
  const out = [];
  for (let i = start; i < lines.length && /^#( |$)/.test(lines[i]); i += 1) {
    out.push(lines[i].replace(/^#( {1,3})?/, ""));
  }
  return out.join("\n");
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
  stub("sudo", `printf 'sudo %s\\n' "$*" >>"$SANDBOX/calls.log"\ncase "$1" in chown) exit 0 ;; *) exec "$@" ;; esac`);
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
  assert.deepEqual(lines(box, "first-write-modes.log"), ["600"], "created owner-only under umask 022");
});

