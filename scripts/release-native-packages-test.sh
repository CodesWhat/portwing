#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Behavior tests for release.yml's verify-native-packages job: the download
# step and the two signature steps are extracted from the workflow and run
# against stub gh, cosign and sha256sum. Takes the workflow path as an
# optional argument so release-native-packages-test-test.sh can mutate a copy.
set -euo pipefail

workflow="${1:-.github/workflows/release.yml}"
failures=0

workflow_job_block() {
	local file="$1"
	local job="$2"

	awk -v job="${job}" '
		$0 == "  " job ":" { in_job = 1 }
		in_job && $0 != "  " job ":" && /^  [A-Za-z0-9_-]+:[[:space:]]*$/ { exit }
		in_job { print }
	' "${file}"
}

# Print the `run:` script of the named step in a job block, dedented.
workflow_step_run() {
	local block="$1"
	local step="$2"

	awk -v step="${step}" '
		/^      - name:/ { in_step = ($0 == "      - name: " step); in_run = 0; next }
		in_step && /^        run: \|$/ { in_run = 1; next }
		in_run && /^          / { sub(/^          /, ""); print; next }
		in_run && /^$/ { print; next }
		in_run { in_run = 0 }
	' <<<"${block}"
}

# The native-package check must see exactly the full asset set, fully uploaded,
# before it verifies anything. Run the download step against a gh stub that
# serves a draft with a configurable asset list.
native_job="$(workflow_job_block "${workflow}" "verify-native-packages")"
native_run="$(workflow_step_run "${native_job}" "Download native packages and signatures")"
if [ -z "${native_run}" ]; then
	echo 'FAIL: verify-native-packages must have a "Download native packages and signatures" step with a run script' >&2
	failures=$((failures + 1))
else
	native_fixture="$(mktemp -d)"
	mkdir -p "${native_fixture}/bin"
	printf '%s\n' "${native_run}" >"${native_fixture}/step.sh"
	# The step runs sha256sum on the Linux runner; older macOS hosts only have
	# shasum.
	if ! command -v sha256sum >/dev/null 2>&1; then
		printf '#!/bin/sh\nexec shasum -a 256 "$@"\n' >"${native_fixture}/bin/sha256sum"
		chmod +x "${native_fixture}/bin/sha256sum"
	fi
	cat >"${native_fixture}/bin/gh" <<'STUB'
#!/usr/bin/env bash
# `gh api` stub: one draft release (id 42) whose asset names come from
# $STUB_ASSETS. $STUB_EDIT is a jq filter applied to the release.
[ "$1" = "api" ] || exit 98
expr=
args=("$@")
for ((i = 0; i < ${#args[@]}; i++)); do
	[ "${args[i]}" = "--jq" ] && expr="${args[i + 1]}"
done
path=
for arg in "${args[@]}"; do
	case "${arg}" in repos/*) path="${arg}" ;; esac
done
case "${path}" in
*"/releases?per_page=100") echo '[{"id":42,"tag_name":"v9.9.9","draft":true}]' ;;
*"/releases/42")
	release="$(jq -Rn '[inputs | select(length > 0) | split(" ")] | to_entries | {id: 42, assets: map({id: (.key + 100), name: .value[0], state: (.value[1] // "uploaded"), size: 10})}' <"${STUB_ASSETS}" | jq -c "${STUB_EDIT:-.}")"
	if [ -n "${expr}" ]; then jq -r "${expr}" <<<"${release}"; else echo "${release}"; fi ;;
*"/releases/assets/"*) echo "asset ${path##*/}" ;;
*) exit 97 ;;
esac
STUB
	chmod +x "${native_fixture}/bin/gh"
	native_assets="checksums.txt checksums.txt.bundle checksums.txt.sigstore.json install-package.sh install-package.sh.bundle"
	for arch in amd64 arm64 armv7; do
		for suffix in deb deb.bundle rpm rpm.bundle tar.gz tar.gz.cyclonedx.json; do
			native_assets="${native_assets} portwing_9.9.9_linux_${arch}.${suffix}"
		done
	done
	# run_native_step <name to omit, or ""> [<extra "name [state]" lines>...]:
	# serves the full asset list minus the omitted name, plus the extras.
	run_native_step() {
		local omit="$1" name
		shift
		: >"${native_fixture}/assets"
		for name in ${native_assets}; do
			[ "${name}" = "${omit}" ] || echo "${name}" >>"${native_fixture}/assets"
		done
		for name in "$@"; do echo "${name}" >>"${native_fixture}/assets"; done
		rm -rf "${native_fixture}/packages"
		: >"${native_fixture}/out"
		(cd "${native_fixture}" && PATH="${native_fixture}/bin:${PATH}" GITHUB_REPOSITORY="CodesWhat/portwing" \
			GITHUB_REF_NAME="v9.9.9" GITHUB_OUTPUT="${native_fixture}/out" STUB_ASSETS="${native_fixture}/assets" \
			bash step.sh >"${native_fixture}/log" 2>&1)
	}
	# expect_native_failure <error text> <description> <run_native_step args>...
	expect_native_failure() {
		local error="$1" description="$2"
		shift 2
		if run_native_step "$@" || ! grep -Fq -- "${error}" <<<"$(grep -F '::error::' "${native_fixture}/log" || true)"; then
			echo "FAIL: the native-package download must fail ${description}" >&2
			failures=$((failures + 1))
		fi
	}
	native_complete=1
	run_native_step "" || native_complete=0
	for name in ${native_assets}; do
		[ -s "${native_fixture}/packages/${name}" ] || native_complete=0
	done
	if [ "${native_complete}" -ne 1 ] ||
		[ "$(find "${native_fixture}/packages" -type f | wc -l | tr -d ' ')" -ne 23 ] ||
		[ "$(grep -v '^assets-fingerprint=' "${native_fixture}/out")" != "release-id=42" ]; then
		echo "FAIL: the native-package download must fetch all 23 release assets and export the release id" >&2
		failures=$((failures + 1))
	fi
	# fingerprint_for <jq edit of the release>: what the step exports for it.
	fingerprint_for() {
		STUB_EDIT="$1" run_native_step "" || return 0
		sed -n 's/^assets-fingerprint=//p' "${native_fixture}/out"
	}
	base_fingerprint="$(fingerprint_for .)"
	if ! [[ ${base_fingerprint} =~ ^[0-9a-f]{64}$ ]]; then
		echo "FAIL: the native-package download must export a sha256 fingerprint of the draft's assets" >&2
		failures=$((failures + 1))
	fi
	if [ "$(fingerprint_for '.assets |= reverse | .assets[0].digest = "sha256:late"')" != "${base_fingerprint}" ]; then
		echo "FAIL: the asset fingerprint must not depend on asset order or digest" >&2
		failures=$((failures + 1))
	fi
	# A renamed asset has to stay inside the expected set to get this far, so
	# two assets trade names.
	# The id that changes is the last one, so the sorted order stays the same.
	# shellcheck disable=SC2016 # $first is a jq variable.
	for change in 'id:.assets[-1].id += 1000' \
		'name:.assets[0].name as $first | .assets[0].name = .assets[1].name | .assets[1].name = $first' \
		'size:.assets[0].size += 1'; do
		changed_fingerprint="$(fingerprint_for "${change#*:}")"
		if [ -z "${changed_fingerprint}" ] || [ "${changed_fingerprint}" = "${base_fingerprint}" ]; then
			echo "FAIL: the asset fingerprint must change when an asset's ${change%%:*} changes" >&2
			failures=$((failures + 1))
		fi
	done
	for required_asset in \
		portwing_9.9.9_linux_arm64.deb \
		portwing_9.9.9_linux_armv7.rpm.bundle \
		portwing_9.9.9_linux_arm64.tar.gz \
		portwing_9.9.9_linux_armv7.tar.gz.cyclonedx.json \
		install-package.sh install-package.sh.bundle \
		checksums.txt checksums.txt.bundle checksums.txt.sigstore.json; do
		expect_native_failure "no unique asset named ${required_asset}." \
			"when ${required_asset} is missing from the draft" "${required_asset}"
	done
	for extra_asset in portwing_9.9.9_linux_riscv64.deb unrelated.bundle portwing_9.9.9_linux_riscv64.tar.gz notes.txt; do
		expect_native_failure "outside the expected set: ${extra_asset}" \
			"when the draft carries an extra asset (${extra_asset})" "" "${extra_asset}"
	done
	expect_native_failure "no unique asset named portwing_9.9.9_linux_amd64.tar.gz." \
		"when an asset is duplicated" "" portwing_9.9.9_linux_amd64.tar.gz
	expect_native_failure "not fully uploaded: portwing_9.9.9_linux_amd64.tar.gz" \
		"when an asset is not in the uploaded state" \
		portwing_9.9.9_linux_amd64.tar.gz "portwing_9.9.9_linux_amd64.tar.gz starter"
	rm -rf "${native_fixture}"
fi

# Every deb and rpm must be checked against its own bundle with the exact
# tag-pinned signer, and a rejection of any one of them must fail the step.
package_verify_run="$(workflow_step_run "${native_job}" "Verify native package signatures")"
if [ -z "${package_verify_run}" ]; then
	echo 'FAIL: verify-native-packages must have a "Verify native package signatures" step with a run script' >&2
	failures=$((failures + 1))
else
	package_fixture="$(mktemp -d)"
	mkdir -p "${package_fixture}/bin" "${package_fixture}/packages"
	printf '%s\n' "${package_verify_run}" >"${package_fixture}/step.sh"
	# shellcheck disable=SC2016 # The stub body is written literally; it expands when it runs.
	printf '#!/bin/sh\necho "cosign $*" >>"${STEP_LOG}"\ncase "$*" in *"${COSIGN_FAIL:-no-failure}"*) exit 1 ;; esac\n' >"${package_fixture}/bin/cosign"
	chmod +x "${package_fixture}/bin/cosign"
	native_packages=""
	for arch in amd64 arm64 armv7; do
		for suffix in deb rpm; do
			native_packages="${native_packages} portwing_9.9.9_linux_${arch}.${suffix}"
		done
	done
	for package in ${native_packages}; do
		: >"${package_fixture}/packages/${package}"
		: >"${package_fixture}/packages/${package}.bundle"
	done
	run_package_verify() {
		: >"${package_fixture}/step.log"
		(cd "${package_fixture}" && PATH="${package_fixture}/bin:${PATH}" GITHUB_REF_NAME="v9.9.9" \
			STEP_LOG="${package_fixture}/step.log" COSIGN_FAIL="${1:-}" bash step.sh >/dev/null 2>&1)
	}
	if ! run_package_verify; then
		echo "FAIL: the package signature verification must pass when cosign accepts every package" >&2
		failures=$((failures + 1))
	fi
	package_calls="$(cat "${package_fixture}/step.log")"
	signer="--certificate-identity=https://github.com/CodesWhat/portwing/.github/workflows/release.yml@refs/tags/v9.9.9 --certificate-oidc-issuer=https://token.actions.githubusercontent.com"
	for package in ${native_packages}; do
		if ! grep -Fxq -- "cosign verify-blob ${signer} --bundle=packages/${package}.bundle packages/${package}" <<<"${package_calls}"; then
			echo "FAIL: the package signature verification must run cosign verify-blob on ${package} with its own bundle and the tag-pinned signer" >&2
			failures=$((failures + 1))
		fi
		if run_package_verify "--bundle=packages/${package}.bundle "; then
			echo "FAIL: the package signature verification must fail when cosign rejects ${package}" >&2
			failures=$((failures + 1))
		fi
	done
	rm -rf "${package_fixture}"
fi

# The installer is what users run, so the gate must verify it. The verify step
# runs against a cosign stub that records its calls: the script and
# checksums.txt must each be checked against their own bundle (checksums.txt
# against both of its bundles) with the exact tag-pinned signer, and a cosign
# failure must fail the step. Then every file in checksums.txt must match, and
# every package, archive, SBOM and the script must be listed.
installer_verify_run="$(workflow_step_run "${native_job}" "Verify install script and checksums signatures")"
if [ -z "${installer_verify_run}" ]; then
	echo 'FAIL: verify-native-packages must have a "Verify install script and checksums signatures" step with a run script' >&2
	failures=$((failures + 1))
else
	installer_fixture="$(mktemp -d)"
	mkdir -p "${installer_fixture}/bin" "${installer_fixture}/packages"
	printf '%s\n' "${installer_verify_run}" >"${installer_fixture}/step.sh"
	# shellcheck disable=SC2016 # The stub body is written literally; it expands when it runs.
	printf '#!/bin/sh\necho "cosign $*" >>"${STEP_LOG}"\ncase "$*" in *"${COSIGN_FAIL:-no-failure}"*) exit 1 ;; esac\n' >"${installer_fixture}/bin/cosign"
	# The step runs sha256sum on the Linux runner; older macOS hosts only have
	# shasum. The wrapper also records when the manifest was first read.
	if command -v sha256sum >/dev/null 2>&1; then
		real_sha256="$(command -v sha256sum)"
	else
		real_sha256="shasum -a 256"
	fi
	# shellcheck disable=SC2016 # The stub body is written literally; it expands when it runs.
	printf '#!/bin/sh\necho "sha256sum $*" >>"${STEP_LOG}"\nexec %s "$@"\n' "${real_sha256}" >"${installer_fixture}/bin/sha256sum"
	chmod +x "${installer_fixture}/bin/cosign" "${installer_fixture}/bin/sha256sum"
	installer_listed="install-package.sh"
	for arch in amd64 arm64 armv7; do
		for suffix in deb rpm tar.gz tar.gz.cyclonedx.json; do
			installer_listed="${installer_listed} portwing_9.9.9_linux_${arch}.${suffix}"
		done
	done
	# write_manifest [<name to leave out>]: fresh files and their checksums.txt.
	write_manifest() {
		local name
		: >"${installer_fixture}/packages/checksums.txt"
		for name in ${installer_listed}; do
			echo "fixture ${name}" >"${installer_fixture}/packages/${name}"
			[ "${name}" = "${1:-}" ] ||
				(cd "${installer_fixture}/packages" && shasum -a 256 "${name}" >>checksums.txt)
		done
	}
	run_installer_verify() {
		: >"${installer_fixture}/step.log"
		(cd "${installer_fixture}" && PATH="${installer_fixture}/bin:${PATH}" GITHUB_REF_NAME="v9.9.9" \
			STEP_LOG="${installer_fixture}/step.log" COSIGN_FAIL="${1:-}" bash step.sh >"${installer_fixture}/out.log" 2>&1)
	}
	write_manifest
	if ! run_installer_verify; then
		echo "FAIL: the install script verification must pass when cosign and every checksum pass" >&2
		failures=$((failures + 1))
	fi
	# Kept from the passing run; the rejection runs below overwrite the log.
	cosign_calls="$(cat "${installer_fixture}/step.log")"
	for signature in install-package.sh:bundle checksums.txt:bundle checksums.txt:sigstore.json; do
		verified_file="${signature%%:*}"
		signature_file="${verified_file}.${signature#*:}"
		signature_call="$(grep -F -- "--bundle=packages/${signature_file} packages/${verified_file}" <<<"${cosign_calls}" || true)"
		if ! grep -Fq -- "release.yml@refs/tags/v9.9.9 " <<<"${signature_call}" ||
			! grep -Fq -- "--certificate-oidc-issuer=https://token.actions.githubusercontent.com " <<<"${signature_call}"; then
			echo "FAIL: the install script verification must run cosign verify-blob on ${verified_file} with ${signature_file} and the tag-pinned signer" >&2
			failures=$((failures + 1))
		fi
		if run_installer_verify "--bundle=packages/${signature_file} "; then
			echo "FAIL: the install script verification must fail when cosign rejects ${signature_file}" >&2
			failures=$((failures + 1))
		elif grep -q '^sha256sum ' "${installer_fixture}/step.log"; then
			echo "FAIL: the install script verification must not use checksums.txt before ${signature_file} verifies" >&2
			failures=$((failures + 1))
		fi
	done
	for listed_file in install-package.sh portwing_9.9.9_linux_arm64.deb portwing_9.9.9_linux_armv7.rpm \
		portwing_9.9.9_linux_amd64.tar.gz portwing_9.9.9_linux_arm64.tar.gz.cyclonedx.json; do
		write_manifest
		echo "corrupt" >"${installer_fixture}/packages/${listed_file}"
		if run_installer_verify; then
			echo "FAIL: the install script verification must fail when the bytes of ${listed_file} do not match checksums.txt" >&2
			failures=$((failures + 1))
		fi
		write_manifest "${listed_file}"
		if run_installer_verify ||
			! grep -Fq "::error::checksums.txt does not list ${listed_file}." "${installer_fixture}/out.log"; then
			echo "FAIL: the install script verification must fail when checksums.txt does not list ${listed_file}" >&2
			failures=$((failures + 1))
		fi
	done
	write_manifest
	echo "not a checksum line" >>"${installer_fixture}/packages/checksums.txt"
	if run_installer_verify; then
		echo "FAIL: the install script verification must fail when checksums.txt has a malformed line" >&2
		failures=$((failures + 1))
	fi
	rm -rf "${installer_fixture}"
fi

if [ "${failures}" -ne 0 ]; then
	echo "${failures} native package gate check(s) failed" >&2
	exit 1
fi

echo "Native package gate checks passed."
