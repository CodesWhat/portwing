#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Runs scripts/install-package.sh inside a clean Debian-family or RPM-family
# container against the GoReleaser snapshot packages in /dist, then checks what
# it did. The container has no network (docker run --network none) and no
# systemd, so this proves verification, install and config, not service start.
#
# Usage (inside the container): install-package-smoke.sh <deb|rpm>
# Expects /dist (snapshot output), /scripts (this repo's scripts/) and a real
# cosign at /usr/local/bin/cosign, all mounted read-only.
set -euo pipefail

format="${1:?usage: install-package-smoke.sh <deb|rpm>}"
dist=/dist
installer=/scripts/install-package.sh
enroll_code="Zx9Qk2LmN4pR7sT1vW3yB5dF8hJ0"
drydock_url="https://drydock.example:3001"
safe_path="/usr/sbin:/usr/bin:/sbin:/bin"

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

work="$(mktemp -d)"
cp "${dist}/checksums.txt" "${work}/"
shopt -s nullglob
packages=("${dist}"/portwing_*_linux_amd64."${format}")
[ "${#packages[@]}" -eq 1 ] || fail "expected one amd64 ${format} in ${dist}, found ${#packages[@]}"
package_name="$(basename "${packages[0]}")"
cp "${packages[0]}" "${work}/${package_name}"

printf '%s\n' "${enroll_code}" >"${work}/enroll-code"
chmod 0600 "${work}/enroll-code"

installed() {
	case "${format}" in
	deb) dpkg -s portwing >/dev/null 2>&1 ;;
	rpm) rpm -q portwing >/dev/null 2>&1 ;;
	esac
}

# run_installer <log> <args...>: runs the installer from /bin/sh and returns its
# exit status without letting set -e end this script.
run_installer() {
	local log="$1" status=0
	shift
	/bin/sh "${installer}" "$@" >"${log}" 2>&1 || status=$?
	return "${status}"
}

expect_reject() {
	local name="$1" log="$2" message="$3"
	shift 3
	if run_installer "${log}" "$@"; then
		fail "${name}: the installer exited 0"
	fi
	installed && fail "${name}: portwing is installed after a rejected run"
	[ ! -e /etc/portwing/config ] || fail "${name}: a config was written after a rejected run"
	grep -Fq -- "${message}" "${log}" || {
		cat "${log}" >&2
		fail "${name}: output does not say: ${message}"
	}
	echo "ok: ${name}"
}

# 1. Tampered package: one byte flipped after the checksum was recorded.
tampered="$(mktemp -d)"
cp "${work}/checksums.txt" "${work}/${package_name}" "${tampered}/"
printf 'X' | dd of="${tampered}/${package_name}" bs=1 seek=100 conv=notrunc 2>/dev/null
expect_reject tampered-package "${work}/tampered.log" "Checksum mismatch" \
	--from-dir "${tampered}" --skip-signature

# 2. A bad checksums signature with a real cosign on PATH.
bad_sig="$(mktemp -d)"
cp "${work}/checksums.txt" "${work}/${package_name}" "${bad_sig}/"
printf 'not a sigstore bundle\n' >"${bad_sig}/checksums.txt.bundle"
command -v cosign >/dev/null 2>&1 || fail "cosign is missing from the container"
expect_reject bad-signature "${work}/badsig.log" "could not verify the signature" \
	--from-dir "${bad_sig}" --version v0.0.0

# 3. No cosign and no --skip-signature: refuse.
if PATH="${safe_path}" command -v cosign >/dev/null 2>&1; then
	fail "cosign is on the restricted PATH; the no-cosign case can't run"
fi
PATH="${safe_path}" expect_reject no-cosign "${work}/nocosign.log" "cosign is not installed" \
	--from-dir "${work}" --version v0.0.0

# 4. The enroll code is not accepted as an argument.
expect_reject code-as-argument "${work}/codearg.log" "Unknown option" \
	--from-dir "${work}" --skip-signature "--enroll-code=${enroll_code}"
if grep -Fq -- "${enroll_code}" "${work}/codearg.log"; then
	fail "code-as-argument: the rejected argument was echoed"
fi

# 5. Happy path, sampling every process's command line while it runs.
samples="${work}/cmdline-samples"
: >"${samples}"
/bin/sh "${installer}" --from-dir "${work}" --skip-signature \
	--drydock-url "${drydock_url}" --enroll-code-file "${work}/enroll-code" \
	>"${work}/happy.log" 2>&1 &
installer_pid=$!
while kill -0 "${installer_pid}" 2>/dev/null; do
	for cmdline in /proc/[0-9]*/cmdline; do
		tr '\0' ' ' <"${cmdline}" 2>/dev/null || true
		echo
	done >>"${samples}"
done
happy_status=0
wait "${installer_pid}" || happy_status=$?
if [ "${happy_status}" -ne 0 ]; then
	cat "${work}/happy.log" >&2
	fail "happy path: the installer exited ${happy_status}"
fi
installed || fail "happy path: portwing is not installed"
[ -s "${samples}" ] || fail "happy path: no command lines were sampled"
echo "ok: happy path installed ${package_name}"

[ -f /usr/lib/systemd/system/portwing.service ] || fail "the systemd unit is missing"
grep -Fq "ExecStart=/usr/bin/portwing" /usr/lib/systemd/system/portwing.service || fail "the unit has the wrong ExecStart"
/usr/bin/portwing version >/dev/null || fail "portwing version failed"
[ "$(stat -c '%a' /etc/portwing/config)" = "600" ] || fail "config mode is $(stat -c '%a' /etc/portwing/config), want 600"
grep -Fxq "ENROLL_CODE=${enroll_code}" /etc/portwing/config || fail "the config has no ENROLL_CODE line"
grep -Fxq "DRYDOCK_URL=${drydock_url}" /etc/portwing/config || fail "the config has no DRYDOCK_URL line"
grep -Fq "NOT verifying" "${work}/happy.log" || fail "--skip-signature did not print its warning"
echo "ok: unit present, config is 0600 with the enroll code"

# 6. The code stayed out of every command line and out of the installer output.
if grep -Fq -- "${enroll_code}" "${samples}"; then
	fail "the enroll code appeared in a process command line"
fi
if grep -Fq -- "${enroll_code}" "${work}/happy.log"; then
	fail "the enroll code appeared in the installer output"
fi
echo "ok: enroll code not in ps samples or output"

# 7. A second run keeps the existing config without --force.
before="$(cksum </etc/portwing/config)"
run_installer "${work}/rerun.log" --from-dir "${work}" --skip-signature \
	--drydock-url "${drydock_url}" --enroll-code-file "${work}/enroll-code" ||
	fail "rerun: the installer exited non-zero"
[ "$(cksum </etc/portwing/config)" = "${before}" ] || fail "rerun: the config changed without --force"
echo "ok: existing config kept without --force"

echo "install-package smoke (${format}) passed"
