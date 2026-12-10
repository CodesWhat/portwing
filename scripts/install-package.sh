#!/bin/sh
# SPDX-License-Identifier: MIT
#
# Installs the Portwing deb or rpm package from a GitHub release, after
# checking it, then writes the service config and starts the service.
#
# Read it before you run it. Download it, verify it, then run it from disk:
#
#   curl -fsSLO https://github.com/CodesWhat/portwing/releases/latest/download/install-package.sh
#   curl -fsSLO https://github.com/CodesWhat/portwing/releases/latest/download/install-package.sh.bundle
#   cosign verify-blob \
#     --certificate-identity="https://github.com/CodesWhat/portwing/.github/workflows/release.yml@refs/tags/<tag>" \
#     --certificate-oidc-issuer="https://token.actions.githubusercontent.com" \
#     --bundle=install-package.sh.bundle install-package.sh \
#     && sudo sh install-package.sh --drydock-url https://drydock.example:3001 --enroll-code-file ./enroll-code
#
# Nothing is installed until every check has passed:
#   1. checksums.txt must verify against the release's keyless cosign bundle
#      (identity release.yml@refs/tags/<tag>, GitHub Actions OIDC issuer).
#      Without cosign the script refuses, unless --skip-signature is passed.
#   2. The package's SHA-256 must match its line in checksums.txt. Always
#      enforced, --skip-signature or not.
# Any failure exits non-zero before dpkg or rpm runs.
#
# The enroll code is read from --enroll-code-file or a no-echo prompt, never
# from an argument, so it stays out of ps and shell history.
set -eu

REPO="CodesWhat/portwing"
CONFIG_DIR="/etc/portwing"
CONFIG_FILE="${CONFIG_DIR}/config"
STATE_DIR_VALUE="/var/lib/portwing"
SERVICE_NAME="portwing"
OS_RELEASE_FILE="/etc/os-release"
SYSTEMD_RUN_DIR="/run/systemd/system"
OIDC_ISSUER="https://token.actions.githubusercontent.com"

version=""
enroll_code_file=""
drydock_url=""
from_dir=""
force=0
skip_signature=0

tmpdir=""
tty_state=""

usage() {
	cat <<'EOF'
Usage: sh install-package.sh [options]

Installs the Portwing deb or rpm package, writes /etc/portwing/config and
starts the service. Run as root.

Options:
  --version vX.Y.Z          Release to install. Default: the latest release.
  --drydock-url URL         Drydock URL for Edge mode, such as https://host:3001.
                            Must be https:// or wss://. Plaintext http:// and
                            ws:// are refused.
  --enroll-code-file PATH   File holding the single-use enroll code. Without it
                            the script prompts (no echo). An empty answer skips
                            Edge enrollment.
  --force                   Replace an existing /etc/portwing/config. The old
                            file is kept as /etc/portwing/config.bak (mode 0600).
  --skip-signature          Install without cosign verification. The checksum
                            is still enforced. Not recommended.
  --from-dir DIR            Use release files already in DIR instead of
                            downloading them (for testing).
  -h, --help                Show this help.
EOF
}

info() { printf '[INFO] %s\n' "$*"; }
warn() { printf '[WARN] %s\n' "$*" >&2; }
die() {
	printf '[ERROR] %s\n' "$*" >&2
	exit 1
}

cleanup() {
	if [ -n "${tty_state}" ]; then
		stty "${tty_state}" </dev/tty 2>/dev/null || true
		tty_state=""
	fi
	if [ -n "${tmpdir}" ] && [ -d "${tmpdir}" ]; then
		rm -rf "${tmpdir}"
	fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

need_value() {
	[ "$2" -ge 2 ] || die "$1 needs a value."
}

parse_args() {
	while [ "$#" -gt 0 ]; do
		case "$1" in
		--version)
			need_value "$1" "$#"
			version="$2"
			shift 2
			;;
		--version=*)
			version="${1#--version=}"
			shift
			;;
		--drydock-url)
			need_value "$1" "$#"
			drydock_url="$2"
			shift 2
			;;
		--drydock-url=*)
			drydock_url="${1#--drydock-url=}"
			shift
			;;
		--enroll-code-file)
			need_value "$1" "$#"
			enroll_code_file="$2"
			shift 2
			;;
		--enroll-code-file=*)
			enroll_code_file="${1#--enroll-code-file=}"
			shift
			;;
		--from-dir)
			need_value "$1" "$#"
			from_dir="$2"
			shift 2
			;;
		--from-dir=*)
			from_dir="${1#--from-dir=}"
			shift
			;;
		--force)
			force=1
			shift
			;;
		--skip-signature)
			skip_signature=1
			shift
			;;
		-h | --help)
			usage
			exit 0
			;;
		*)
			usage >&2
			die "Unknown option: ${1%%=*}"
			;;
		esac
	done
}

detect_arch() {
	case "$(uname -m)" in
	x86_64 | amd64) echo amd64 ;;
	aarch64 | arm64) echo arm64 ;;
	armv7l | armv7 | armhf) echo armv7 ;;
	*) die "Unsupported architecture: $(uname -m). Packages exist for amd64, arm64 and armv7." ;;
	esac
}

# Prints deb or rpm. Looks at os-release first, then at the package tools.
detect_family() {
	os_ids=""
	if [ -r "${OS_RELEASE_FILE}" ]; then
		# shellcheck source=/dev/null
		os_ids=$(. "${OS_RELEASE_FILE}" && printf '%s %s' "${ID:-}" "${ID_LIKE:-}")
	fi
	case " ${os_ids} " in
	*" debian "* | *" ubuntu "*)
		echo deb
		return 0
		;;
	*" rhel "* | *" fedora "* | *" centos "*)
		echo rpm
		return 0
		;;
	esac
	if [ -z "${os_ids# }" ]; then
		if command -v dpkg >/dev/null 2>&1; then
			echo deb
			return 0
		fi
		if command -v rpm >/dev/null 2>&1; then
			echo rpm
			return 0
		fi
	fi
	die "Unsupported distribution (${os_ids:-unknown}). This script handles deb and rpm hosts. See https://portwing.codeswhat.com/docs/installation for the container and tar archive installs."
}

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sum_line=$(sha256sum "$1")
	elif command -v shasum >/dev/null 2>&1; then
		sum_line=$(shasum -a 256 "$1")
	else
		die "Neither sha256sum nor shasum is available, so the download can't be checked. Nothing was installed."
	fi
	printf '%s\n' "${sum_line%% *}"
}

latest_version() {
	command -v curl >/dev/null 2>&1 || die "curl is required to look up the latest release."
	api_body=$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest") ||
		die "Could not look up the latest release. Pass --version vX.Y.Z."
	latest=$(printf '%s\n' "${api_body}" |
		sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)
	[ -n "${latest}" ] || die "The release lookup returned no tag. Pass --version vX.Y.Z."
	printf '%s\n' "${latest}"
}

normalize_version() {
	case "$1" in
	v*) ;;
	*) set -- "v$1" ;;
	esac
	case "$1" in
	*[!0-9A-Za-z.+-]*) die "Invalid version: $1" ;;
	esac
	printf '%s\n' "$1"
}

# prompt_line <label> <secret: 0|1>: reads from the terminal into REPLY_VALUE.
prompt_line() {
	[ -t 0 ] && [ -r /dev/tty ] && [ -w /dev/tty ] || return 1
	printf '%s' "$1" >/dev/tty
	if [ "$2" = 1 ]; then
		tty_state=$(stty -g </dev/tty) || return 1
		stty -echo </dev/tty || return 1
	fi
	REPLY_VALUE=""
	read_status=0
	IFS= read -r REPLY_VALUE </dev/tty || read_status=$?
	if [ "$2" = 1 ]; then
		stty "${tty_state}" </dev/tty 2>/dev/null || true
		tty_state=""
		printf '\n' >/dev/tty
	fi
	return "${read_status}"
}

valid_enroll_code() {
	case "$1" in
	*[!A-Za-z0-9_-]*) return 1 ;;
	esac
	code_len=${#1}
	[ "${code_len}" -ge 20 ] && [ "${code_len}" -le 128 ]
}

valid_url() {
	case "$1" in
	https://?* | wss://?*) ;;
	*) return 1 ;;
	esac
	case "$1" in
	*[!A-Za-z0-9:/._~%@?=\&+,-]*) return 1 ;;
	esac
}

# Fills enroll_code and drydock_url before anything is downloaded or installed,
# so a bad input fails with the system untouched.
collect_config_inputs() {
	enroll_code=""
	write_config=0

	if [ -e "${CONFIG_FILE}" ] && [ "${force}" -ne 1 ]; then
		if [ -n "${enroll_code_file}" ]; then
			warn "${CONFIG_FILE} already exists, so --enroll-code-file is ignored. Pass --force to replace it."
		else
			info "Keeping the existing ${CONFIG_FILE}. Pass --force to replace it."
		fi
		return 0
	fi

	if [ -n "${enroll_code_file}" ]; then
		[ -f "${enroll_code_file}" ] && [ -r "${enroll_code_file}" ] ||
			die "Cannot read the enroll code file: ${enroll_code_file}"
		enroll_code=$(head -n 1 "${enroll_code_file}" | tr -d ' \t\r\n')
	else
		if prompt_line "Enroll code (input hidden, blank to skip Edge enrollment): " 1; then
			enroll_code=$(printf '%s' "${REPLY_VALUE}" | tr -d ' \t\r\n')
		else
			info "No terminal to prompt on. Skipping Edge enrollment; pass --enroll-code-file to set it up."
		fi
	fi

	if [ -z "${enroll_code}" ]; then
		return 0
	fi
	valid_enroll_code "${enroll_code}" ||
		die "The enroll code must be 20 to 128 characters from A-Z, a-z, 0-9, _ and -."

	if [ -z "${drydock_url}" ]; then
		prompt_line "Drydock URL (for example https://drydock.example:3001): " 0 ||
			die "An enroll code needs --drydock-url."
		drydock_url="${REPLY_VALUE}"
	fi
	valid_url "${drydock_url}" ||
		die "Invalid Drydock URL. Use an https:// or wss:// URL with no spaces or quotes. Plaintext http:// and ws:// enrollment is refused."
	write_config=1
}

fetch() {
	# fetch <name>: places <name> in tmpdir from --from-dir or the release.
	if [ -n "${from_dir}" ]; then
		[ -f "${from_dir}/$1" ] || die "${from_dir}/$1 is missing."
		cp "${from_dir}/$1" "${tmpdir}/$1"
	else
		curl -fsSL "${base_url}/$1" -o "${tmpdir}/$1" ||
			die "Could not download ${base_url}/$1. Nothing was installed."
	fi
}

verify_signature() {
	if [ "${skip_signature}" -eq 1 ]; then
		warn "--skip-signature: NOT verifying who published checksums.txt. The checksum below only proves the download matches that file, not that CodesWhat released it."
		return 0
	fi
	command -v cosign >/dev/null 2>&1 ||
		die "cosign is not installed, so the release signature can't be verified. Install cosign (https://docs.sigstore.dev/cosign/system_config/installation/) or pass --skip-signature. Nothing was installed."
	[ -n "${version}" ] ||
		die "Signature verification needs the release tag. Pass --version vX.Y.Z with --from-dir. Nothing was installed."
	fetch checksums.txt.bundle
	if ! cosign verify-blob \
		--certificate-identity="https://github.com/${REPO}/.github/workflows/release.yml@refs/tags/${version}" \
		--certificate-oidc-issuer="${OIDC_ISSUER}" \
		--bundle="${tmpdir}/checksums.txt.bundle" \
		"${tmpdir}/checksums.txt" >/dev/null 2>&1; then
		die "cosign could not verify the signature on checksums.txt. Nothing was installed."
	fi
	info "Signature verified for checksums.txt"
}

verify_checksum() {
	expected=""
	while read -r sum_hash sum_name _; do
		if [ "${sum_name}" = "$1" ] || [ "${sum_name}" = "*$1" ]; then
			expected="${sum_hash}"
			break
		fi
	done <"${tmpdir}/checksums.txt"
	[ -n "${expected}" ] || die "checksums.txt has no entry for $1. Nothing was installed."
	actual=$(sha256_of "${tmpdir}/$1")
	[ "${actual}" = "${expected}" ] ||
		die "Checksum mismatch for $1 (expected ${expected}, got ${actual}). Nothing was installed."
	info "Checksum verified for $1"
}

find_local_package() {
	# Sets package_name from the single matching file in --from-dir.
	package_name=""
	found=0
	for candidate in "${from_dir}"/portwing_*_linux_"${arch}"."${family}"; do
		[ -f "${candidate}" ] || continue
		package_name=${candidate##*/}
		found=$((found + 1))
	done
	[ "${found}" -eq 1 ] ||
		die "Expected exactly one portwing_*_linux_${arch}.${family} in ${from_dir}, found ${found}."
}

install_package() {
	case "${family}" in
	deb) dpkg -i "${tmpdir}/${package_name}" ;;
	rpm) rpm -U --replacepkgs "${tmpdir}/${package_name}" ;;
	esac
}

write_config_file() {
	mkdir -p "${CONFIG_DIR}"
	if [ -e "${CONFIG_FILE}" ]; then
		(umask 077 && cp "${CONFIG_FILE}" "${CONFIG_FILE}.bak") || die "Could not back up ${CONFIG_FILE}. Nothing was replaced."
		chmod 0600 "${CONFIG_FILE}.bak"
		info "Backed up the old config to ${CONFIG_FILE}.bak (mode 0600)"
	fi
	chmod 0750 "${CONFIG_DIR}" 2>/dev/null || true
	config_tmp=$(umask 077 && mktemp "${CONFIG_DIR}/.config.XXXXXX")
	{
		printf '# Written by install-package.sh. Edit as needed; see\n'
		printf '# https://portwing.codeswhat.com/docs/configuration\n'
		printf 'DRYDOCK_URL=%s\n' "${drydock_url}"
		printf 'ENROLL_CODE=%s\n' "${enroll_code}"
		printf 'STATE_DIR=%s\n' "${STATE_DIR_VALUE}"
	} >"${config_tmp}"
	chmod 0600 "${config_tmp}"
	mv -f "${config_tmp}" "${CONFIG_FILE}"
	info "Wrote ${CONFIG_FILE} (mode 0600)"
}

start_service() {
	if [ ! -d "${SYSTEMD_RUN_DIR}" ] || ! command -v systemctl >/dev/null 2>&1; then
		info "systemd isn't running here, so the service was not started. Start it with: systemctl enable ${SERVICE_NAME} && systemctl restart ${SERVICE_NAME}"
		return 0
	fi
	if [ ! -e "${CONFIG_FILE}" ]; then
		info "No ${CONFIG_FILE} yet, so the service was not started. Create it, then run: systemctl enable ${SERVICE_NAME} && systemctl restart ${SERVICE_NAME}"
		return 0
	fi
	systemctl daemon-reload
	systemctl enable "${SERVICE_NAME}"
	# restart, not --now: an upgrade or --force config must take effect on a running service
	systemctl restart "${SERVICE_NAME}"
	systemctl status "${SERVICE_NAME}" --no-pager || true
}

main() {
	parse_args "$@"

	[ "$(uname -s)" = Linux ] ||
		die "Unsupported OS: $(uname -s). Run Portwing as a container: https://portwing.codeswhat.com/docs/installation"
	[ "$(id -u)" -eq 0 ] || die "Run this as root, for example: sudo sh install-package.sh"

	arch=$(detect_arch)
	family=$(detect_family)

	if [ -n "${version}" ]; then
		version=$(normalize_version "${version}")
	fi
	if [ -n "${from_dir}" ]; then
		[ -d "${from_dir}" ] || die "--from-dir ${from_dir} is not a directory."
	elif [ -z "${version}" ]; then
		latest=$(latest_version)
		version=$(normalize_version "${latest}")
	fi

	collect_config_inputs

	tmpdir=$(mktemp -d)
	base_url="https://github.com/${REPO}/releases/download/${version}"

	if [ -n "${from_dir}" ]; then
		find_local_package
	else
		package_name="portwing_${version#v}_linux_${arch}.${family}"
	fi
	info "Installing ${package_name} (${family}, ${arch})"

	fetch "${package_name}"
	fetch checksums.txt
	verify_signature
	verify_checksum "${package_name}"

	install_package

	if [ "${write_config}" -eq 1 ]; then
		write_config_file
	fi
	start_service
	info "Portwing installed."
}

main "$@"
