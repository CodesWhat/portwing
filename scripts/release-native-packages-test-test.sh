#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Mutation tests for scripts/release-native-packages-test.sh. Each case edits a
# temporary copy of release.yml and requires the named FAIL line.
set -euo pipefail

fixture="$(mktemp -d)"
trap 'rm -rf "${fixture}"' EXIT

workflow=".github/workflows/release.yml"
mutated="${fixture}/release.yml"

cp "${workflow}" "${mutated}"
if ! output="$(bash scripts/release-native-packages-test.sh "${mutated}" 2>&1)"; then
	echo "FAIL: the unmutated workflow must pass the native package gate checks" >&2
	echo "${output}" >&2
	exit 1
fi

# The cases run four at a time, each on its own copy of the workflow.
cases=0
pids=""
failed=0

wait_for_cases() {
	local pid
	for pid in ${pids}; do
		wait "${pid}" || failed=1
	done
	pids=""
}

check_mutation() {
	local output status=0

	sed "$1" "${workflow}" >"${mutated}"
	if cmp -s "${workflow}" "${mutated}"; then
		echo "FAIL: the mutation changed nothing: $3" >&2
		return 1
	fi
	output="$(bash scripts/release-native-packages-test.sh "${mutated}" 2>&1)" || status=$?
	if [ "${status}" -eq 0 ] || ! grep -Fq -- "$2" <<<"${output}"; then
		echo "FAIL: $3" >&2
		echo "${output}" >&2
		return 1
	fi
}

# expect_mutation <sed program> <expected FAIL line> <description>
expect_mutation() {
	cases=$((cases + 1))
	mutated="${fixture}/release-${cases}.yml"
	check_mutation "$@" &
	pids="${pids} $!"
	if [ $((cases % 4)) -eq 0 ]; then
		wait_for_cases
	fi
}

expect_mutation 's/- name: Download native packages and signatures$/- name: Download assets/' \
	'FAIL: verify-native-packages must have a "Download native packages and signatures" step' \
	"a missing download step must fail"
expect_mutation 's/- name: Verify install script and checksums signatures$/- name: Verify signatures/' \
	'FAIL: verify-native-packages must have a "Verify install script and checksums signatures" step' \
	"a missing signature and checksum step must fail"
# shellcheck disable=SC2016 # sed pattern for the literal workflow expansion.
expect_mutation 's/if \[ -n "\${extra}" \]; then/if false; then/' \
	"FAIL: the native-package download must fail when the draft carries an extra asset" \
	"a gate that ignores extra draft assets must fail"
expect_mutation 's/for arch in amd64 arm64 armv7; do/for arch in amd64; do/' \
	"FAIL: the native-package download must fetch all 23 release assets" \
	"a gate that stops requiring the arm packages must fail"
expect_mutation 's/rpm\.bundle tar\.gz /rpm.bundle /' \
	"FAIL: the native-package download must fail when portwing_9.9.9_linux_arm64.tar.gz is missing" \
	"a gate that stops requiring the archives must fail"
expect_mutation 's/rpm\.bundle tar\.gz tar\.gz\.cyclonedx\.json;/rpm.bundle tar.gz;/' \
	"FAIL: the native-package download must fail when portwing_9.9.9_linux_armv7.tar.gz.cyclonedx.json is missing" \
	"a gate that stops requiring the SBOMs must fail"
expect_mutation 's/ checksums\.txt\.sigstore\.json install-package\.sh / install-package.sh /' \
	"FAIL: the native-package download must fail when checksums.txt.sigstore.json is missing" \
	"a gate that stops requiring checksums.txt.sigstore.json must fail"
expect_mutation 's/select(\.state != "uploaded")/select(false)/' \
	"FAIL: the native-package download must fail when an asset is not in the uploaded state" \
	"a gate with no asset state check must fail"
expect_mutation '/^          sha256sum --check --strict checksums\.txt$/d' \
	"FAIL: the install script verification must fail when the bytes of portwing_9.9.9_linux_amd64.tar.gz do not match" \
	"a gate with no whole-file checksum check must fail"
expect_mutation 's/sha256sum --check --strict checksums/sha256sum --check checksums/' \
	"FAIL: the install script verification must fail when checksums.txt has a malformed line" \
	"a lenient checksum check must fail"
# shellcheck disable=SC2016 # sed pattern for the literal workflow expansion.
expect_mutation 's/\[ "\${unlisted}" -eq 0 \]/true/' \
	"FAIL: the install script verification must fail when checksums.txt does not list portwing_9.9.9_linux_amd64.tar.gz" \
	"a gate with no listing check must fail"
expect_mutation 's/for suffix in deb rpm tar\.gz tar\.gz\.cyclonedx\.json; do/for suffix in deb rpm; do/' \
	"FAIL: the install script verification must fail when checksums.txt does not list portwing_9.9.9_linux_arm64.tar.gz.cyclonedx.json" \
	"a listing check that skips archives and SBOMs must fail"
expect_mutation 's#--bundle="packages/checksums\.txt\.sigstore\.json"#--bundle="packages/checksums.txt.bundle"#' \
	"FAIL: the install script verification must run cosign verify-blob on checksums.txt with checksums.txt.sigstore.json" \
	"a gate that does not verify checksums.txt.sigstore.json must fail"
# shellcheck disable=SC2016 # sed pattern for the literal workflow expansion.
expect_mutation '/echo "assets-fingerprint=\${fingerprint}"/d' \
	"FAIL: the native-package download must export a sha256 fingerprint" \
	"a download step that exports no asset fingerprint must fail"
expect_mutation 's/sort_by(\.id) | //' \
	"FAIL: the asset fingerprint must not depend on asset order or digest" \
	"an unsorted asset fingerprint must fail"
expect_mutation 's/\[\.id, \.name, /[.name, /' \
	"FAIL: the asset fingerprint must change when an asset's id changes" \
	"an asset fingerprint without ids must fail"
expect_mutation 's/\[\.id, \.name, /[.id, /' \
	"FAIL: the asset fingerprint must change when an asset's name changes" \
	"an asset fingerprint without names must fail"
expect_mutation 's/\.state, \.size\]/.state]/' \
	"FAIL: the asset fingerprint must change when an asset's size changes" \
	"an asset fingerprint without sizes must fail"
expect_mutation 's/- name: Verify native package signatures$/- name: Verify packages/' \
	'FAIL: verify-native-packages must have a "Verify native package signatures" step' \
	"a missing package signature step must fail"
package_step='/- name: Verify native package signatures$/,/- name: Verify install script/'
expect_mutation "${package_step} s# packages/\*\.rpm; do#; do#" \
	"FAIL: the package signature verification must run cosign verify-blob on portwing_9.9.9_linux_amd64.rpm" \
	"a gate that skips rpm signatures must fail"
expect_mutation "${package_step} s#--bundle=\"\\\${package}\\.bundle\"#--bundle=\"packages/checksums.txt.bundle\"#" \
	"FAIL: the package signature verification must run cosign verify-blob on portwing_9.9.9_linux_arm64.deb with its own bundle" \
	"a gate that checks packages against another bundle must fail"
expect_mutation "${package_step} s#refs/tags/\\\${GITHUB_REF_NAME}#refs/heads/main#" \
	"FAIL: the package signature verification must run cosign verify-blob on portwing_9.9.9_linux_armv7.deb with its own bundle and the tag-pinned signer" \
	"a gate with an unpinned package signer must fail"
expect_mutation "${package_step} s#^              \"\\\${package}\"\$#& || true#" \
	"FAIL: the package signature verification must fail when cosign rejects portwing_9.9.9_linux_armv7.rpm" \
	"a gate that ignores a rejected package signature must fail"

wait_for_cases
if [ "${failed}" -ne 0 ]; then
	exit 1
fi

echo "Native package gate self-tests passed."
