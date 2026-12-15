#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
set -euo pipefail

# Pins the dependency policy in AGENTS.md (hard invariant 1): go.mod's direct
# requirements must equal the allowlist below, and golang.org/x/crypto may only
# be imported for argon2. Adding a dependency means changing this list and
# AGENTS.md together, with maintainer approval.

repository_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
cd "${repository_root}"

allowed_direct="github.com/compose-spec/compose-go/v2
github.com/google/uuid
github.com/gorilla/websocket
go.yaml.in/yaml/v4
golang.org/x/crypto
golang.org/x/sys
golang.org/x/text"

failures=0
fail() {
	echo "FAIL: $1" >&2
	failures=$((failures + 1))
}

actual_direct="$(go mod edit -json | python3 -I -c '
import json, sys
mod = json.load(sys.stdin)
for req in mod.get("Require") or []:
    if not req.get("Indirect"):
        print(req["Path"])
' | LC_ALL=C sort)"
expected_direct="$(printf '%s\n' "${allowed_direct}" | LC_ALL=C sort)"

if [ "${actual_direct}" != "${expected_direct}" ]; then
	fail "go.mod direct requirements differ from the AGENTS.md allowlist"
	diff <(printf '%s\n' "${expected_direct}") <(printf '%s\n' "${actual_direct}") >&2 || true
fi

crypto_imports="$(git grep -ho 'golang.org/x/crypto/[a-z0-9]*' -- '*.go' | LC_ALL=C sort -u || true)"
if [ "${crypto_imports}" != "golang.org/x/crypto/argon2" ]; then
	fail "golang.org/x/crypto must only be imported for argon2, found: ${crypto_imports:-nothing}"
fi

if [ "${failures}" -ne 0 ]; then
	exit 1
fi
echo "go direct dependencies match the allowlist"
