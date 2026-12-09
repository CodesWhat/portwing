#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Fails when the docs name a Go version that disagrees with the real ones:
# the minimum from go.mod and the Compose build toolchain from
# Dockerfile.release. Those were fixed by hand in #482, #485, #612 and #613.
#
# Usage: docs-version-drift-test.sh [root-dir]
set -euo pipefail

if [ "$#" -ge 1 ]; then
	root="$1"
else
	root="$(git rev-parse --show-toplevel 2>/dev/null || true)"
	if [ -z "${root}" ]; then
		root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
	fi
fi

failures=0

fail() {
	echo "FAIL: $1" >&2
	failures=$((failures + 1))
}

require_text() {
	local file="$1"
	local text="$2"
	local description="$3"

	if ! grep -Fq -- "$text" "${root}/${file}"; then
		fail "${description} (${file} must contain: ${text})"
	fi
}

go_min="$(sed -n 's/^go \([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)[[:space:]]*$/\1/p' "${root}/go.mod" | head -n 1)"
go_build="$(grep -E 'AS compose-builder' "${root}/Dockerfile.release" |
	sed -n 's/.*golang:\([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)-alpine.*/\1/p' | head -n 1)"

if [ -z "${go_min}" ]; then
	echo "FAIL: could not parse the go directive from go.mod" >&2
	exit 1
fi
if [ -z "${go_build}" ]; then
	echo "FAIL: could not parse golang:X.Y.Z-alpine from the compose-builder FROM line in Dockerfile.release" >&2
	exit 1
fi

require_text CONTRIBUTING.md "**Install Go ${go_min}+**" "CONTRIBUTING must name the go.mod minimum in the install step"
require_text CONTRIBUTING.md "# should be ${go_min}+" "CONTRIBUTING must name the go.mod minimum in the go version check"
require_text SPEC.md "Go ${go_min}+ (module)" "SPEC must name the go.mod minimum"

# A partial bump leaves an older minimum behind next to the new one.
for file in CONTRIBUTING.md SPEC.md; do
	stale="$(grep -oE '(Go|should be) 1\.[0-9]+\.[0-9]+\+' "${root}/${file}" |
		sed -E 's/^(Go|should be) //; s/\+$//' | sort -u | grep -vxF "${go_min}" || true)"
	if [ -n "${stale}" ]; then
		fail "${file} names a Go minimum other than ${go_min}: $(echo "${stale}" | tr '\n' ' ')"
	fi
done

# The Compose paragraphs wrap across lines, so join each file's lines first.
# The Docker CLI line's "built with Go 1.27.4" is upstream's binary and is
# intentionally different, so only the Compose sentences are matched.
check_compose_go() {
	local file="$1"
	local pattern="$2"
	local description="$3"
	local found

	found="$(tr '\n' ' ' <"${root}/${file}" | sed 's/[[:space:]][[:space:]]*/ /g' |
		grep -oE "${pattern}" | sed -E 's/.*Go ([0-9]+\.[0-9]+\.[0-9]+).*/\1/' | sort -u || true)"
	if [ -z "${found}" ]; then
		fail "${description} (${file} has no sentence matching: ${pattern})"
	elif [ "${found}" != "${go_build}" ]; then
		fail "${description} (${file} names Go $(echo "${found}" | tr '\n' ' '), Dockerfile.release builds with ${go_build})"
	fi
}

check_compose_go RELEASING.md 'and Go [0-9]+\.[0-9]+\.[0-9]+\. It identifies itself as' \
	"RELEASING Compose description must name the Compose build Go version"
check_compose_go SPEC.md 'using Go [0-9]+\.[0-9]+\.[0-9]+\. It identifies itself as' \
	"SPEC Compose description must name the Compose build Go version"

if [ "${failures}" -ne 0 ]; then
	exit 1
fi

echo "PASS: docs name go ${go_min} (min) and ${go_build} (Compose build)"
