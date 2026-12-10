#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Contract test for scripts/install-package.sh. Runs the script against fake
# release files with stub dpkg, rpm, cosign, systemctl, uname and id, so it
# needs no root, no network and no package manager. The real package install
# on clean Debian, Ubuntu and Fedora containers is scripts/ci/install-package-smoke.sh.
set -euo pipefail

test_root="$(mktemp -d "${TMPDIR:-/tmp}/portwing-install-package.XXXXXX")"
cleanup() {
	rm -rf "${test_root}"
}
trap cleanup EXIT

failures=0
fail() {
	echo "FAIL: $*" >&2
	failures=$((failures + 1))
}

stub_bin="${test_root}/bin"
cosign_ok_bin="${test_root}/cosign-ok"
cosign_fail_bin="${test_root}/cosign-fail"
mkdir -p "${stub_bin}" "${cosign_ok_bin}" "${cosign_fail_bin}"

cat >"${stub_bin}/uname" <<'EOF'
#!/bin/sh
case "${1:-}" in
-s) printf '%s\n' "${STUB_UNAME_S:-Linux}" ;;
-m) printf '%s\n' "${STUB_UNAME_M:-x86_64}" ;;
*) exit 1 ;;
esac
EOF
cat >"${stub_bin}/id" <<'EOF'
#!/bin/sh
printf '%s\n' "${STUB_UID:-0}"
EOF
for tool in dpkg rpm systemctl; do
	cat >"${stub_bin}/${tool}" <<'EOF'
#!/bin/sh
printf '%s %s\n' "$(basename "$0")" "$*" >>"${STUB_LOG}"
exit 0
EOF
done
cat >"${cosign_ok_bin}/cosign" <<'EOF'
#!/bin/sh
printf 'cosign %s\n' "$*" >>"${STUB_LOG}"
exit 0
EOF
cat >"${cosign_fail_bin}/cosign" <<'EOF'
#!/bin/sh
printf 'cosign %s\n' "$*" >>"${STUB_LOG}"
exit 1
EOF
chmod +x "${stub_bin}"/* "${cosign_ok_bin}/cosign" "${cosign_fail_bin}/cosign"

sha256_file() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d ' ' -f 1
	else
		shasum -a 256 "$1" | cut -d ' ' -f 1
	fi
}

file_mode() {
	if mode="$(stat -f '%Lp' "$1" 2>/dev/null)"; then
		printf '%s\n' "${mode}"
	else
		stat -c '%a' "$1"
	fi
}

# make_release <dir> <format> <arch>: a fake package, checksums.txt and bundle.
make_release() {
	local dir="$1" format="$2" arch="$3" name
	name="portwing_1.2.3_linux_${arch}.${format}"
	mkdir -p "${dir}"
	printf 'fixture package for %s\n' "${name}" >"${dir}/${name}"
	printf '%s  %s\n' "$(sha256_file "${dir}/${name}")" "${name}" >"${dir}/checksums.txt"
	printf 'fixture bundle\n' >"${dir}/checksums.txt.bundle"
}

enroll_code="Zx9Qk2LmN4pR7sT1vW3yB5dF8hJ0"
printf '%s\n' "${enroll_code}" >"${test_root}/enroll-code"

# run_case <name> <release-dir|-> <os-id> <path-prefix|-> <want: ok|fail> [installer args...]
# Runs a copy of the installer pointed at a per-case config directory and
# os-release file. Leaves out.log, stub.log and the case tree for assertions.
run_case() {
	local name="$1" release_dir="$2" os_id="$3" prefix="$4" want="$5"
	shift 5
	local case_root="${test_root}/case-${name}" status=0 case_path="${stub_bin}:/usr/bin:/bin"
	mkdir -p "${case_root}/etc"
	printf 'ID=%s\n' "${os_id}" >"${case_root}/os-release"
	sed \
		-e "s|^CONFIG_DIR=.*$|CONFIG_DIR=\"${case_root}/etc/portwing\"|" \
		-e "s|^OS_RELEASE_FILE=.*$|OS_RELEASE_FILE=\"${case_root}/os-release\"|" \
		-e "s|^SYSTEMD_RUN_DIR=.*$|SYSTEMD_RUN_DIR=\"${case_root}/no-systemd\"|" \
		scripts/install-package.sh >"${case_root}/install-under-test.sh"
	: >"${case_root}/stub.log"
	if [ "${prefix}" != "-" ]; then
		case_path="${prefix}:${case_path}"
	fi
	if [ "${release_dir}" != "-" ]; then
		set -- --from-dir "${release_dir}" "$@"
	fi
	PATH="${case_path}" STUB_LOG="${case_root}/stub.log" \
		/bin/sh "${case_root}/install-under-test.sh" "$@" \
		>"${case_root}/out.log" 2>&1 </dev/null || status=$?

	case "${want}" in
	ok)
		if [ "${status}" -ne 0 ]; then
			fail "${name}: expected success, got exit ${status}"
			cat "${case_root}/out.log" >&2
		fi
		;;
	fail)
		if [ "${status}" -eq 0 ]; then
			fail "${name}: installer accepted input it should reject"
		fi
		if grep -Eq '^(dpkg|rpm) ' "${case_root}/stub.log"; then
			fail "${name}: dpkg or rpm ran despite the rejection"
		fi
		if [ -e "${case_root}/etc/portwing/config" ]; then
			fail "${name}: a config was written despite the rejection"
		fi
		;;
	esac
}

assert_log_has() {
	grep -Fq -- "$2" "$1" || fail "$3 (missing: $2)"
}

assert_no_secret() {
	local case_root="$1"
	if grep -Fq -- "${enroll_code}" "${case_root}/out.log" "${case_root}/stub.log"; then
		fail "$(basename "${case_root}"): the enroll code leaked into output or a command line"
	fi
}

deb_release="${test_root}/release-deb"
rpm_release="${test_root}/release-rpm"
make_release "${deb_release}" deb amd64
make_release "${rpm_release}" rpm amd64

# Happy path, deb: installs, writes a 0600 config, never shows the code.
run_case happy-deb "${deb_release}" ubuntu - ok --skip-signature --drydock-url https://drydock.example:3001 --enroll-code-file "${test_root}/enroll-code"
c="${test_root}/case-happy-deb"
assert_log_has "${c}/stub.log" "dpkg -i " "happy-deb: dpkg -i must install the package"
assert_log_has "${c}/out.log" "NOT verifying" "happy-deb: --skip-signature must warn loudly"
assert_log_has "${c}/etc/portwing/config" "ENROLL_CODE=${enroll_code}" "happy-deb: config must hold the enroll code"
assert_log_has "${c}/etc/portwing/config" "DRYDOCK_URL=https://drydock.example:3001" "happy-deb: config must hold the Drydock URL"
if [ "$(file_mode "${c}/etc/portwing/config")" != "600" ]; then
	fail "happy-deb: config mode is $(file_mode "${c}/etc/portwing/config"), want 600"
fi
assert_no_secret "${c}"

# With systemd running and a config in place the service is enabled and started.
mkdir -p "${test_root}/case-systemd/no-systemd"
run_case systemd "${deb_release}" ubuntu - ok --skip-signature --drydock-url https://drydock.example:3001 --enroll-code-file "${test_root}/enroll-code"
assert_log_has "${test_root}/case-systemd/stub.log" "systemctl enable portwing" "systemd: must enable the service"
assert_log_has "${test_root}/case-systemd/stub.log" "systemctl restart portwing" "systemd: must restart the service"
assert_no_secret "${test_root}/case-systemd"

# Happy path, rpm.
run_case happy-rpm "${rpm_release}" fedora - ok --skip-signature
assert_log_has "${test_root}/case-happy-rpm/stub.log" "rpm -U " "happy-rpm: rpm -U must install the package"

# A Debian derivative is picked up from ID_LIKE.
printf 'ID=raspbian\nID_LIKE=debian\n' >"${test_root}/like-os-release"
mkdir -p "${test_root}/case-like"
sed -e "s|^OS_RELEASE_FILE=.*$|OS_RELEASE_FILE=\"${test_root}/like-os-release\"|" \
	-e "s|^CONFIG_DIR=.*$|CONFIG_DIR=\"${test_root}/case-like/etc\"|" \
	scripts/install-package.sh >"${test_root}/case-like/i.sh"
: >"${test_root}/case-like/stub.log"
PATH="${stub_bin}:/usr/bin:/bin" STUB_LOG="${test_root}/case-like/stub.log" \
	/bin/sh "${test_root}/case-like/i.sh" --from-dir "${deb_release}" --skip-signature >/dev/null 2>&1 </dev/null ||
	fail "ID_LIKE=debian must resolve to the deb family"
assert_log_has "${test_root}/case-like/stub.log" "dpkg -i " "ID_LIKE=debian must install with dpkg"

# Tampered package: one byte flipped after checksums.txt was written.
tampered="${test_root}/release-tampered"
make_release "${tampered}" deb amd64
printf 'X' | dd of="${tampered}/portwing_1.2.3_linux_amd64.deb" bs=1 seek=3 conv=notrunc 2>/dev/null
run_case tampered "${tampered}" debian - fail --skip-signature
assert_log_has "${test_root}/case-tampered/out.log" "Checksum mismatch" "tampered: must report the checksum mismatch"

# checksums.txt without a line for the package.
nolines="${test_root}/release-nolines"
make_release "${nolines}" deb amd64
printf '%s  %s\n' "$(sha256_file "${nolines}/portwing_1.2.3_linux_amd64.deb")" "portwing_1.2.3_linux_arm64.deb" >"${nolines}/checksums.txt"
run_case no-checksum-line "${nolines}" debian - fail --skip-signature
assert_log_has "${test_root}/case-no-checksum-line/out.log" "no entry" "no-checksum-line: must say the entry is missing"

# No cosign and no --skip-signature: refuse.
run_case no-cosign "${deb_release}" debian - fail --version v1.2.3
assert_log_has "${test_root}/case-no-cosign/out.log" "cosign is not installed" "no-cosign: must refuse without cosign"
assert_log_has "${test_root}/case-no-cosign/out.log" "--skip-signature" "no-cosign: must name the --skip-signature escape"

# cosign present and rejecting the bundle: non-zero, nothing installed.
run_case bad-signature "${deb_release}" debian "${cosign_fail_bin}" fail --version v1.2.3
assert_log_has "${test_root}/case-bad-signature/out.log" "could not verify the signature" "bad-signature: must report the failed verification"

# cosign accepting: invoked with the release identity and issuer, install runs.
run_case good-signature "${deb_release}" debian "${cosign_ok_bin}" ok --version v1.2.3
c="${test_root}/case-good-signature"
assert_log_has "${c}/stub.log" "verify-blob" "good-signature: must call cosign verify-blob"
assert_log_has "${c}/stub.log" "--certificate-identity=https://github.com/CodesWhat/portwing/.github/workflows/release.yml@refs/tags/v1.2.3" "good-signature: must pin the release.yml identity for the tag"
assert_log_has "${c}/stub.log" "--certificate-oidc-issuer=https://token.actions.githubusercontent.com" "good-signature: must pin the GitHub Actions issuer"
assert_log_has "${c}/stub.log" "dpkg -i " "good-signature: must install after verifying"

# Signature checking needs a tag when files come from a directory.
run_case sig-needs-version "${deb_release}" debian "${cosign_ok_bin}" fail
assert_log_has "${test_root}/case-sig-needs-version/out.log" "--version" "sig-needs-version: must ask for --version"

# An existing config is kept without --force and replaced with it.
existing_root="${test_root}/case-existing"
mkdir -p "${existing_root}/etc/portwing"
printf 'PORT=4187\n' >"${existing_root}/etc/portwing/config"
run_case existing "${deb_release}" debian - ok --skip-signature --drydock-url https://drydock.example:3001 --enroll-code-file "${test_root}/enroll-code"
if [ "$(cat "${existing_root}/etc/portwing/config")" != "PORT=4187" ]; then
	fail "existing: config was overwritten without --force"
fi
mkdir -p "${test_root}/case-existing-force/etc/portwing"
printf 'PORT=4187\n' >"${test_root}/case-existing-force/etc/portwing/config"
run_case existing-force "${deb_release}" debian - ok --skip-signature --force --drydock-url https://drydock.example:3001 --enroll-code-file "${test_root}/enroll-code"
assert_log_has "${test_root}/case-existing-force/etc/portwing/config" "ENROLL_CODE=" "existing-force: --force must write the new config"
fb="${test_root}/case-existing-force/etc/portwing/config.bak"
if [ ! -f "${fb}" ] || [ "$(cat "${fb}")" != "PORT=4187" ] || [ "$(file_mode "${fb}")" != "600" ]; then
	fail "existing-force: --force must keep the old config as config.bak at mode 600"
fi
assert_log_has "${test_root}/case-existing-force/out.log" "config.bak" "existing-force: must say where the backup went"

# A failed latest-release lookup stops the run before any prompt or install.
mkdir -p "${test_root}/curl-fail"
printf '#!/bin/sh\nexit 22\n' >"${test_root}/curl-fail/curl"
chmod +x "${test_root}/curl-fail/curl"
run_case latest-lookup-fails - debian "${test_root}/curl-fail" fail --skip-signature
assert_log_has "${test_root}/case-latest-lookup-fails/out.log" "Could not look up the latest release" "latest-lookup-fails: must report the failed lookup"
if grep -Fq -- "Enroll code" "${test_root}/case-latest-lookup-fails/out.log" || grep -Fq "Installing" "${test_root}/case-latest-lookup-fails/out.log"; then
	fail "latest-lookup-fails: the script went past the failed lookup"
fi

# Bad inputs fail before anything is installed.
printf 'short\n' >"${test_root}/short-code"
run_case short-code "${deb_release}" debian - fail --skip-signature --drydock-url https://drydock.example:3001 --enroll-code-file "${test_root}/short-code"
run_case missing-code-file "${deb_release}" debian - fail --skip-signature --enroll-code-file "${test_root}/does-not-exist"
run_case bad-url "${deb_release}" debian - fail --skip-signature --drydock-url 'https://x.example/"; rm' --enroll-code-file "${test_root}/enroll-code"
run_case http-url "${deb_release}" debian - fail --skip-signature --drydock-url http://drydock.example:3001 --enroll-code-file "${test_root}/enroll-code"
run_case ws-url "${deb_release}" debian - fail --skip-signature --drydock-url ws://drydock.example:3001 --enroll-code-file "${test_root}/enroll-code"
run_case wss-url "${deb_release}" debian - ok --skip-signature --drydock-url wss://drydock.example:3001 --enroll-code-file "${test_root}/enroll-code"
run_case code-without-url "${deb_release}" debian - fail --skip-signature --enroll-code-file "${test_root}/enroll-code"

# The enroll code is not accepted as an argument, and a refused one isn't echoed.
run_case code-as-arg "${deb_release}" debian - fail --skip-signature --enroll-code="${enroll_code}"
assert_no_secret "${test_root}/case-code-as-arg"
assert_log_has "${test_root}/case-code-as-arg/out.log" "Unknown option" "code-as-arg: must reject --enroll-code"

# Refusals: not root, wrong OS, unsupported arch and distro, odd version.
STUB_UID=1000 run_case not-root "${deb_release}" debian - fail --skip-signature
STUB_UNAME_S=Darwin run_case darwin "${deb_release}" debian - fail --skip-signature
STUB_UNAME_M=riscv64 run_case riscv "${deb_release}" debian - fail --skip-signature
run_case alpine "${deb_release}" alpine - fail --skip-signature
assert_log_has "${test_root}/case-alpine/out.log" "Unsupported distribution" "alpine: must refuse an unsupported distribution"
run_case bad-version "${deb_release}" debian - fail --skip-signature --version 'v1;rm'

# arm package names: armv7l maps to the armv7 file.
arm_release="${test_root}/release-arm"
make_release "${arm_release}" deb armv7
STUB_UNAME_M=armv7l run_case armv7 "${arm_release}" debian - ok --skip-signature

if [ "${failures}" -ne 0 ]; then
	echo "${failures} install-package check(s) failed." >&2
	exit 1
fi
echo "install-package.sh contract checks passed."
