#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Self-tests for scripts/docs-version-drift-test.sh.
#
# Each case mutates a copy of the real files in exactly one way and asserts the
# contract notices (or, for the Docker CLI line, correctly ignores it).
set -euo pipefail

test_root="$(mktemp -d "${TMPDIR:-/tmp}/portwing-docsdrift.XXXXXX")"
trap 'rm -rf "${test_root}"' EXIT

reset_fixtures() {
	cp go.mod Dockerfile.release CONTRIBUTING.md SPEC.md RELEASING.md "${test_root}/"
}

# Portable in-place edit: BSD and GNU sed disagree about -i.
edit() {
	local file="$1"
	local expr="$2"

	sed "${expr}" "${test_root}/${file}" >"${test_root}/${file}.tmp"
	mv "${test_root}/${file}.tmp" "${test_root}/${file}"
	if cmp -s "${test_root}/${file}" "${file}"; then
		echo "FAIL: mutation did not change ${file}: ${expr}" >&2
		exit 1
	fi
}

run_contract() {
	bash scripts/docs-version-drift-test.sh "${test_root}" 2>&1
}

assert_passes() {
	local message="$1"
	local output
	local status

	set +e
	output="$(run_contract)"
	status=$?
	set -e
	if [ "${status}" -ne 0 ]; then
		echo "FAIL: ${message}" >&2
		echo "${output}" >&2
		exit 1
	fi
}

assert_rejected() {
	local message="$1"
	local output
	local status

	set +e
	output="$(run_contract)"
	status=$?
	set -e
	if [ "${status}" -eq 0 ]; then
		echo "FAIL: ${message}" >&2
		exit 1
	fi
	if ! echo "${output}" | grep -q '^FAIL:'; then
		echo "FAIL: ${message} (exited ${status} without a FAIL line)" >&2
		echo "${output}" >&2
		exit 1
	fi
}

reset_fixtures
assert_passes "the unmodified docs must pass"

reset_fixtures
edit go.mod 's/^go [0-9][0-9.]*$/go 1.26.99/'
assert_rejected "bumping go.mod without the docs must fail"

reset_fixtures
edit CONTRIBUTING.md 's|# should be [0-9.]*+|# should be 1.25.1+|'
assert_rejected "changing only the CONTRIBUTING go version check must fail"

reset_fixtures
edit Dockerfile.release '/AS compose-builder/s/golang:[0-9.]*-alpine/golang:1.27.99-alpine/'
assert_rejected "bumping the Dockerfile.release compose-builder Go without RELEASING and SPEC must fail"

# Each case below leaves every other check satisfied, so only one assertion in
# the guard can catch it.
reset_fixtures
edit CONTRIBUTING.md 's/# should be \([0-9.]*\)+/&, or Go 1.20+/'
assert_rejected "a leftover older Go minimum in CONTRIBUTING must fail"

reset_fixtures
edit SPEC.md 's/Go [0-9.]*+ (module)/&, Go 1.20+/'
assert_rejected "a leftover older Go minimum in SPEC must fail"

reset_fixtures
edit SPEC.md 's/Go [0-9.]*+ (module)/Go 1.20 (module)/'
assert_rejected "SPEC dropping the go.mod minimum must fail"

reset_fixtures
edit RELEASING.md 's/and Go [0-9.]*\. It identifies/and Go 1.99.9. It identifies/'
assert_rejected "the RELEASING Compose Go version drifting on its own must fail"

reset_fixtures
edit SPEC.md 's/using Go [0-9.]*\. It identifies/using Go 1.99.9. It identifies/'
assert_rejected "the SPEC Compose Go version drifting on its own must fail"

reset_fixtures
edit RELEASING.md 's/^   [0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\. Compose/   1.99.9. Compose/'
assert_passes "the Docker CLI's upstream Go version must not be checked"

reset_fixtures
edit go.mod 's/^go [0-9.]*$/go 1.27/'
edit CONTRIBUTING.md 's/Install Go [0-9.]*+/Install Go 1.27+/; s/should be [0-9.]*+/should be 1.27+/'
edit SPEC.md 's/Go [0-9.]*+ (module)/Go 1.27+ (module)/'
assert_passes "a two-component go directive with matching docs must pass"

echo "Docs version drift contract self-tests passed."
