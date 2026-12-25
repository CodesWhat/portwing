#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
set -euo pipefail

failures=0
release_version_pattern='(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-rc\.(0|[1-9][0-9]*))?'
release_value_pattern='[0-9]+\.[0-9]+\.[0-9]+(-[[:alnum:].-]+)?'

require_text() {
	local file="$1"
	local text="$2"
	local description="$3"

	if ! grep -Fq -- "$text" "$file"; then
		echo "FAIL: ${description} (${file} must contain: ${text})" >&2
		failures=$((failures + 1))
	fi
}

# grep -Fq matches anywhere in the file, comments included, which is a false
# pass waiting to happen for a pinned release value: a stale
# `# was GRYPE_VERSION: "0.122.1"` line satisfies it while the active
# assignment says something else, and so does a second assignment that YAML
# would actually be the one to use. Match active lines only and require exactly
# one, so a stale comment and a duplicate key both fail here.
active_lines() {
	grep -vE '^[[:space:]]*#' "$1"
}

# Print the Portwing services (Compose) or containers (Kubernetes) in a file
# that do not mount exactly /data/credentials, space separated, or "(none
# found)" when the file runs no Portwing service at all. Comment lines are
# ignored. Compose: a service is Portwing when its own block, or a YAML anchor
# it merges with `<<: *name`, sets the Portwing image, and the mount is read
# from the same two places. Kubernetes: a container is Portwing when its image
# is, and only mountPath entries inside that container count.
portwing_services_missing_credentials() {
	local file="$1"
	local mode=compose
	case "${file}" in
	*.yaml) mode=kubernetes ;;
	esac
	active_lines "${file}" | awk -v mode="${mode}" '
		function indent(s) { match(s, /^ */); return RLENGTH }
		function strip(s) {
			sub(/[[:space:]]+#.*$/, "", s)
			sub(/^[[:space:]]+/, "", s)
			sub(/[[:space:]]+$/, "", s)
			return s
		}
		function unquote(s) {
			gsub(/^["\047]|["\047]$/, "", s)
			return s
		}
		function is_image(s) { return s ~ /^image:[[:space:]]*["\047]?ghcr\.io\/codeswhat\/portwing:/ }
		# Compose short syntax src:/data/credentials[:opts], or long syntax target:.
		function is_compose_mount(s,   v) {
			if (s ~ /^target:/) {
				v = unquote(strip(substr(s, 8)))
				return v == "/data/credentials"
			}
			if (s !~ /^-[[:space:]]/) return 0
			v = unquote(strip(substr(s, 2)))
			return v ~ /^[^:]+:\/data\/credentials(:[a-z,]+)?$/
		}
		function is_k8s_mount(s,   v) {
			if (s !~ /^mountPath:/) return 0
			v = unquote(strip(substr(s, 11)))
			return v == "/data/credentials"
		}
		{
			ind = indent($0)
			line = strip($0)
			if (line == "") next
		}
		mode == "compose" {
			if (ind == 0) {
				section = line
				unit = ""
				if (line ~ /^x-[^:]*:[[:space:]]*&/) {
					name = line
					sub(/^[^&]*&/, "", name)
					sub(/[[:space:]].*$/, "", name)
					unit = "&" name
				}
				next
			}
			if (section ~ /^services:/ && ind == 2 && line ~ /^[A-Za-z0-9_.-]+:$/) {
				unit = line
				sub(/:$/, "", unit)
				order[++n] = unit
				next
			}
			if (unit == "") next
			if (is_image(line)) img[unit] = 1
			if (is_compose_mount(line)) mnt[unit] = 1
			if (line ~ /^<<:[[:space:]]*\*/) {
				name = line
				sub(/^<<:[[:space:]]*\*/, "", name)
				sub(/[[:space:]].*$/, "", name)
				merge[unit] = merge[unit] " &" name
			}
			next
		}
		# Kubernetes: every "- name:" list item is a unit, tracked by the
		# column of its dash so nested items (volumeMounts, env) never replace
		# the container they sit in. A sibling item clears everything deeper.
		{
			if (line == "---") { for (i in cur) delete cur[i]; next }
			if (line ~ /^-[[:space:]]+name:/) {
				for (i in cur) if (i + 0 >= ind) delete cur[i]
				units++
				cur[ind] = units
				uname[units] = unquote(strip(substr(line, index(line, "name:") + 5)))
				next
			}
			if (is_image(line) && (ind - 2) in cur) {
				u = cur[ind - 2]
				img[u] = 1
				order[++n] = u
				next
			}
			if (is_k8s_mount(line)) for (i in cur) mnt[cur[i]] = 1
		}
		END {
			found = 0
			missing = ""
			for (k = 1; k <= n; k++) {
				u = order[k]
				portwing = (u in img)
				mounted = (u in mnt)
				count = split(merge[u], parents, " ")
				for (j = 1; j <= count; j++) {
					if (parents[j] in img) portwing = 1
					if (parents[j] in mnt) mounted = 1
				}
				if (!portwing) continue
				found++
				if (!mounted) missing = missing (missing == "" ? "" : " ") (mode == "kubernetes" ? uname[u] : u)
			}
			if (found == 0) print "(none found)"
			else print missing
		}
	'
}

require_exactly_one_active() {
	local file="$1"
	local pattern="$2"
	local text="$3"
	local description="$4"
	local total
	local matching

	total="$(active_lines "$file" | grep -cE -- "$pattern" || true)"
	matching="$(active_lines "$file" | grep -cF -- "$text" || true)"
	if [ "${total}" -ne 1 ] || [ "${matching}" -ne 1 ]; then
		echo "FAIL: ${description} (${file} must contain exactly one active: ${text})" >&2
		failures=$((failures + 1))
	fi
}

require_file() {
	local file="$1"
	local description="$2"

	if [ ! -f "$file" ]; then
		echo "FAIL: ${description} (${file} is missing)" >&2
		failures=$((failures + 1))
	fi
}

require_first_line() {
	local file="$1"
	local expected="$2"
	local description="$3"
	local actual

	actual="$(sed -n '1p' "$file")"
	if [ "$actual" != "$expected" ]; then
		echo "FAIL: ${description} (${file} first line must be: ${expected})" >&2
		failures=$((failures + 1))
	fi
}

require_last_line() {
	local file="$1"
	local expected="$2"
	local description="$3"
	local actual

	actual="$(tail -n 1 "$file")"
	if [ "$actual" != "$expected" ]; then
		echo "FAIL: ${description} (${file} last line must be: ${expected}, got: ${actual})" >&2
		failures=$((failures + 1))
	fi
}

require_sha256() {
	local file="$1"
	local expected="$2"
	local description="$3"
	local actual

	actual="$(shasum -a 256 "$file" | awk '{print $1}')"
	if [ "$actual" != "$expected" ]; then
		echo "FAIL: ${description} (${file} SHA-256 must be ${expected}, got ${actual})" >&2
		failures=$((failures + 1))
	fi
}

reject_text() {
	local file="$1"
	local text="$2"
	local description="$3"

	if grep -Fq -- "$text" "$file"; then
		echo "FAIL: ${description} (${file} must not contain: ${text})" >&2
		failures=$((failures + 1))
	fi
}

# Case-insensitive variant, for rejecting hostnames. Hostnames resolve the same
# in any case, so a case-sensitive reject is trivially defeated by an embed
# written as WARPCHART.DEV, which makes the identical third-party request.
reject_text_ci() {
	local file="$1"
	local text="$2"
	local description="$3"

	if grep -Fiq -- "$text" "$file"; then
		echo "FAIL: ${description} (${file} must not contain, in any case: ${text})" >&2
		failures=$((failures + 1))
	fi
}

# Native packages install as root, so the signature check has to gate the
# install, not follow it. Join each fenced bash block's backslash continuations
# into logical commands and fail any command that runs a package install or
# upgrade without a `cosign verify-blob` earlier in the same command, pinned to
# the release workflow identity for the selected tag and the GitHub Actions
# OIDC issuer, and joined to the install with `&&`. A verify on a separate line
# does not count: nothing stops the install when it fails.
require_verify_before_install() {
	local file="$1"
	local pattern="$2"
	local report

	report="$(awk -v pattern="${pattern}" '
		function flush(   at, before, vpos, between, ok) {
			if (cmd == "") return
			if (match(cmd, pattern)) {
				installs++
				before = substr(cmd, 1, RSTART - 1)
				vpos = index(before, "cosign verify-blob")
				ok = vpos > 0 &&
					index(before, "release.yml@refs/tags/v${VERSION}") > 0 &&
					index(before, "token.actions.githubusercontent.com") > 0
				if (ok) {
					between = substr(before, vpos)
					ok = (between ~ /&&[[:space:]]*(sudo[[:space:]]+)?$/)
				}
				if (!ok) print "unverified: " cmd
			}
			cmd = ""
		}
		/^```bash[[:space:]]*$/ { in_block = 1; cmd = ""; next }
		/^```/ { if (in_block) flush(); in_block = 0; next }
		in_block {
			line = $0
			if (cmd == "" && line ~ /^[[:space:]]*#/) next
			if (line ~ /\\[[:space:]]*$/) {
				sub(/\\[[:space:]]*$/, "", line)
				cmd = cmd line " "
				next
			}
			cmd = cmd line
			flush()
		}
		END { if (installs == 0) print "no package install command found" }
	' "${file}")"
	if [ -n "${report}" ]; then
		echo "FAIL: native package examples must verify the publisher before installing (${file}:)" >&2
		printf '%s\n' "${report}" >&2
		failures=$((failures + 1))
	fi
}

# README and the website show the commands as a flat snippet, so the contract is
# ordering: the first cosign verify-blob must come before the first package
# install line, and the identity must name the current release tag.
require_verify_first() {
	local file="$1"
	local signer_version="${2:-${release_version}}"
	local first_verify
	local first_install

	first_verify="$(grep -n -m1 -F 'cosign verify-blob' "${file}" | cut -d: -f1 || true)"
	first_install="$(grep -n -m1 -F 'apt install ./portwing_' "${file}" | cut -d: -f1 || true)"
	if [ -z "${first_verify}" ] || [ -z "${first_install}" ] || [ "${first_verify}" -ge "${first_install}" ]; then
		echo "FAIL: native package examples must verify the publisher before installing (${file} must run cosign verify-blob before apt install ./portwing_)" >&2
		failures=$((failures + 1))
	fi
	require_text "${file}" "release.yml@refs/tags/v${signer_version}" "native package examples must pin the signer to the current release tag"
}

validate_current_release_example_values() {
	local file="$1"
	local matches="$2"
	local description="$3"
	local stale_matches

	if [ -z "${matches}" ]; then
		echo "FAIL: ${description} (${file} has no recognized active release example)" >&2
		failures=$((failures + 1))
		return
	fi

	stale_matches="$(printf '%s\n' "${matches}" |
		grep -Eo "${release_value_pattern}" |
		grep -Fvx -- "${release_version}" || true)"
	if [ -n "${stale_matches}" ]; then
		echo "FAIL: active release examples must use ${release_version} (${file} contains:)" >&2
		echo "${stale_matches}" >&2
		failures=$((failures + 1))
	fi
}

require_current_release_examples() {
	local file="$1"
	local pattern="$2"
	local description="$3"
	local matches

	matches="$(grep -Eo -- "${pattern}" "${file}" || true)"
	validate_current_release_example_values "${file}" "${matches}" "${description}"
}

workflow_job_block() {
	local file="$1"
	local job="$2"

	awk -v job="${job}" '
		$0 == "  " job ":" { in_job = 1 }
		in_job && $0 != "  " job ":" && /^  [A-Za-z0-9_-]+:[[:space:]]*$/ { exit }
		in_job { print }
	' "${file}"
}

require_block_text() {
	local block="$1"
	local text="$2"
	local description="$3"

	if ! grep -Fq -- "$text" <<<"${block}"; then
		echo "FAIL: ${description} (workflow job must contain: ${text})" >&2
		failures=$((failures + 1))
	fi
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

portwing_build_timestamp="$(awk '
	/^builds:[[:space:]]*$/ { in_builds = 1; next }
	in_builds && /^[^[:space:]#]/ { exit }
	in_builds && /^  - id:/ { in_portwing = ($0 == "  - id: portwing") }
	in_portwing && /^    mod_timestamp:/ {
		sub(/^[[:space:]]*/, "")
		sub(/[[:space:]]+#.*/, "")
		sub(/[[:space:]]*$/, "")
		print
	}
' .goreleaser.yml)"
if [ "${portwing_build_timestamp}" != 'mod_timestamp: "{{ .CommitTimestamp }}"' ]; then
	echo "FAIL: release binaries must be byte-reproducible (portwing build must pin mod_timestamp to the commit)" >&2
	failures=$((failures + 1))
fi

# The binary's mtime being pinned doesn't make the archive reproducible on its
# own: GoReleaser auto-includes LICENSE*/README*/CHANGELOG* with the source
# file's own filesystem mtime whenever `files:` is unset. An explicit `files:`
# entry per glob, each carrying its own commit-pinned mtime, is what actually
# closes that gap — so assert each entry individually (require_exactly_one_active
# so a commented-out or duplicated entry still fails) and assert the mtime
# override count separately, since the same "{{ .CommitDate }}" line repeats
# once per entry and require_exactly_one_active can't express "exactly three".
require_exactly_one_active ".goreleaser.yml" \
	'^[[:space:]]*- src: LICENSE\*$' \
	'- src: LICENSE*' \
	"release archives must include LICENSE* with a pinned mtime"
require_exactly_one_active ".goreleaser.yml" \
	'^[[:space:]]*- src: README\*$' \
	'- src: README*' \
	"release archives must include README* with a pinned mtime"
require_exactly_one_active ".goreleaser.yml" \
	'^[[:space:]]*- src: CHANGELOG\*$' \
	'- src: CHANGELOG*' \
	"release archives must include CHANGELOG* with a pinned mtime"
archive_mtime_overrides="$(active_lines ".goreleaser.yml" | grep -cF 'mtime: "{{ .CommitDate }}"' || true)"
if [ "${archive_mtime_overrides}" -ne 3 ]; then
	echo "FAIL: release archives must pin all three LICENSE*/README*/CHANGELOG* entries' mtime to the commit date (.goreleaser.yml has ${archive_mtime_overrides} active mtime: \"{{ .CommitDate }}\" line(s), want 3)" >&2
	failures=$((failures + 1))
fi
# shellcheck disable=SC2016 # literal GoReleaser template, not a shell expansion
require_text ".goreleaser.yml" 'signature: "${artifact}.bundle"' "checksums and packages must keep their .bundle cosign signatures"
# GoReleaser runs sign entries concurrently and concurrent cosign processes race
# on ~/.sigstore, so every entry must be `flock <the one lock> cosign ...`. Read
# with a YAML parser (mikefarah yq v4) so indentation can't hide an entry, and
# list the five known signers exactly so a missing or extra one fails too.
expected_signers='docker_signs - flock /tmp/portwing-cosign.lock cosign sign
signs checksums flock /tmp/portwing-cosign.lock cosign sign-blob
signs checksums-sigstore flock /tmp/portwing-cosign.lock cosign sign-blob
signs install-script flock /tmp/portwing-cosign.lock cosign sign-blob
signs packages flock /tmp/portwing-cosign.lock cosign sign-blob'
# shellcheck disable=SC2016 # $root and $block are yq variables, not shell
signer_query='. as $root | ("signs", "docker_signs", "binary_signs") as $block
	| ($root[$block] // [])[]
	| [$block, .id // "-", .cmd // "-", .args[0] // "-", .args[1] // "-", .args[2] // "-"]
	| join(" ")'
if ! command -v yq >/dev/null 2>&1 || ! yq_version="$(yq --version 2>&1)" || ! grep -Eq 'mikefarah/yq.* v?4\.' <<<"${yq_version}"; then
	echo "FAIL: mikefarah yq v4 is required to check the cosign signers and was not found on PATH" >&2
	failures=$((failures + 1))
elif ! signers="$(yq eval -r "${signer_query}" .goreleaser.yml 2>&1)"; then
	echo "FAIL: every cosign signer must run through the shared lock (.goreleaser.yml is not readable YAML: ${signers})" >&2
	failures=$((failures + 1))
elif [ "$(LC_ALL=C sort <<<"${signers}")" != "${expected_signers}" ]; then
	signer_count="$(grep -c . <<<"${signers}" || true)"
	echo "FAIL: every cosign signer must run through the shared lock: expected exactly 4 signs and 1 docker_signs entries running flock /tmp/portwing-cosign.lock cosign sign-blob|sign, found ${signer_count}:" >&2
	echo "${signers}" >&2
	failures=$((failures + 1))
fi

for install_block in checksum release; do
	if ! awk -v block="${install_block}" '
		/^[a-z_]+:/ { in_block = ($1 == block ":") }
		in_block && /glob: scripts\/install-package\.sh$/ { found = 1 }
		END { exit !found }
	' .goreleaser.yml; then
		echo "FAIL: the install script must be listed in ${install_block}.extra_files (.goreleaser.yml)" >&2
		failures=$((failures + 1))
	fi
done
require_text ".goreleaser.yml" 'signature: "install-package.sh.bundle"' "the install script must get a detached keyless signature"
require_text ".goreleaser.yml" "id: install-script" "the install script signature must have its own signs entry"
# shellcheck disable=SC2016 # literal GoReleaser template, not a shell expansion
require_text ".goreleaser.yml" 'signature: "${artifact}.sigstore.json"' "checksums.txt must also carry a Scorecard-recognised .sigstore.json signature"
require_text ".goreleaser.yml" "nfpms:" "GoReleaser must define native Linux packages"
require_text ".goreleaser.yml" "formats: [deb, rpm]" "GoReleaser must build deb and rpm packages"
require_text ".goreleaser.yml" "src: scripts/portwing.service" "native packages must include the systemd unit"
require_text ".goreleaser.yml" "dst: /usr/lib/systemd/system/portwing.service" "the systemd unit must use the portable package path"
# macOS binaries and the Homebrew cask are no longer published: the binary was
# never Developer ID signed, so Gatekeeper blocked it. Mac users run the image.
reject_text ".goreleaser.yml" "homebrew_casks:" "GoReleaser must not publish a Homebrew cask"
reject_text ".goreleaser.yml" "brews:" "GoReleaser must not publish a Homebrew formula"
reject_text ".goreleaser.yml" "HOMEBREW_TAP_TOKEN" "GoReleaser must not use the Homebrew tap credential"
if goreleaser_active="$(active_lines ".goreleaser.yml")" && grep -qiE '^[[:space:]]+- (darwin|windows)$' <<<"${goreleaser_active}"; then
	echo "FAIL: GoReleaser must build linux binaries only (.goreleaser.yml has an active darwin or windows goos entry)" >&2
	failures=$((failures + 1))
fi
public_site="https://portwing.codeswhat.com"
protected_site="https://getportwing-codeswhat.vercel.app"

toolchain_version="$(awk '$1 == "toolchain" { sub(/^go/, "", $2); print $2 }' go.mod)"
if ! grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$' <<<"${toolchain_version}"; then
	echo "FAIL: go.mod must pin an exact Go toolchain patch version" >&2
	failures=$((failures + 1))
	toolchain_version="unresolved"
fi

for dockerfile in Dockerfile Dockerfile.release Dockerfile.armv7 Dockerfile.dev; do
	credential_root="/out"
	if [ "${dockerfile}" = "Dockerfile.dev" ]; then
		credential_root=""
	fi
	require_text "${dockerfile}" "install -d -m 0700 -o 65532 -g 65532 ${credential_root}/data/credentials" "rotation storage must be private and owned by the runtime user"
done

# The build context is deny-by-default and the from-source recipes copy only the
# module files and Go source trees, so a local .env, key or bearer file in the
# checkout can never land in an image layer or a shared builder cache.
if [ "$(active_lines .dockerignore | sed -n '1p')" != "*" ]; then
	echo "FAIL: .dockerignore must deny everything by default with a leading * rule" >&2
	failures=$((failures + 1))
fi
dockerignore_allowed='!go.mod
!go.sum
!cmd/**/*.go
!internal/**/*.go
!internal/banner/portwing.ans
!.clusterfuzzlite/
!linux/amd64/portwing
!linux/arm64/portwing
!linux/arm/v7/portwing'
while IFS= read -r allow_rule; do
	if ! grep -Fxq -- "${allow_rule}" <<<"${dockerignore_allowed}"; then
		echo "FAIL: .dockerignore allows a path outside the build allowlist (${allow_rule})" >&2
		failures=$((failures + 1))
	fi
done < <(active_lines .dockerignore | grep -E '^!' || true)
while IFS= read -r allow_rule; do
	if ! dockerignore_active="$(active_lines .dockerignore)" || ! grep -Fxq -- "${allow_rule}" <<<"${dockerignore_active}"; then
		echo "FAIL: .dockerignore must allow ${allow_rule#!} for the image builds" >&2
		failures=$((failures + 1))
	fi
done <<<"${dockerignore_allowed}"
for secret_rule in '**/.env' '**/.env.*' '**/*.pem' '**/*.key' '**/authorized_keys' '**/.planning' '**/.claude' '**/.roadmap'; do
	if ! dockerignore_active="$(active_lines .dockerignore)" || ! grep -Fxq -- "${secret_rule}" <<<"${dockerignore_active}"; then
		echo "FAIL: .dockerignore must re-exclude local credential and state files (${secret_rule})" >&2
		failures=$((failures + 1))
	fi
done
for dockerfile in Dockerfile Dockerfile.armv7 Dockerfile.dev; do
	if dockerfile_active="$(active_lines "${dockerfile}")" && grep -Eq '^COPY[[:space:]]+\.[[:space:]]+\.' <<<"${dockerfile_active}"; then
		echo "FAIL: ${dockerfile} must not copy the whole build context (COPY . .)" >&2
		failures=$((failures + 1))
	fi
	require_text "${dockerfile}" "COPY cmd/ ./cmd/" "${dockerfile} must copy only the cmd source tree"
	require_text "${dockerfile}" "COPY internal/ ./internal/" "${dockerfile} must copy only the internal source tree"
done
require_text "Dockerfile.dev" "COPY --from=builder /portwing /portwing" "the development image must carry only the built binary, not the source tree"

builder_ref=""
for dockerfile in Dockerfile Dockerfile.armv7 Dockerfile.dev; do
	# shellcheck disable=SC2016 # Match the literal Docker BUILDPLATFORM arg.
	current_ref="$(sed 's/^FROM --platform=\$BUILDPLATFORM /FROM /' "${dockerfile}" | grep -E '^FROM golang:' | sed -n '1p' || true)"
	if ! grep -Eq "^FROM golang:${toolchain_version//./\\.}-alpine@sha256:[0-9a-f]{64}([[:space:]]+AS[[:space:]]+builder)?$" <<<"${current_ref}"; then
		echo "FAIL: ${dockerfile} must use the exact go.mod toolchain in a digest-pinned Alpine builder" >&2
		failures=$((failures + 1))
	fi
	if [ -z "${builder_ref}" ]; then
		builder_ref="${current_ref%% AS builder}"
	elif [ "${current_ref%% AS builder}" != "${builder_ref}" ]; then
		echo "FAIL: all from-source Dockerfiles must use the same Go builder reference" >&2
		failures=$((failures + 1))
	fi
done

# Every supported runtime must use static clients and omit glibc packages.
for dockerfile in Dockerfile Dockerfile.release; do
	if dockerfile_active="$(active_lines "${dockerfile}")" && grep -Eq 'wolfi-base|packages[.]wolfi[.]dev' <<<"${dockerfile_active}"; then
		echo "FAIL: ${dockerfile} runtime must not depend on glibc packages" >&2
		failures=$((failures + 1))
	fi
	for docker_arch in x86_64 aarch64 armhf; do
		if ! grep -Eq "^ADD --checksum=sha256:[0-9a-f]{64} https://download[.]docker[.]com/linux/static/stable/${docker_arch}/docker-[0-9]+[.][0-9]+[.][0-9]+[.]tgz /tmp/docker[.]tgz$" "${dockerfile}"; then
			echo "FAIL: ${dockerfile} must checksum-pin official static Docker for ${docker_arch}" >&2
			failures=$((failures + 1))
		fi
	done
done

# Static clients retain Alpine OS metadata for scanners on every architecture.
for dockerfile in Dockerfile Dockerfile.armv7 Dockerfile.release; do
	arm_recipe="$(active_lines "${dockerfile}" | sed -n '/^FROM alpine:/,/^FROM /p')"
	if ! grep -Eq '^[[:space:]]+ca-certificates-bundle alpine-release' <<<"${arm_recipe}"; then
		echo "FAIL: ${dockerfile} ARM rootfs must retain Alpine distro metadata" >&2
		failures=$((failures + 1))
	fi
	if grep -Eq '^[[:space:]]+ca-certificates.*docker-cli' <<<"${arm_recipe}"; then
		echo "FAIL: ${dockerfile} ARM rootfs must not install outdated Alpine Docker clients" >&2
		failures=$((failures + 1))
	fi
	if grep -Eq '^[[:space:]]+ca-certificates.*(busybox|ssl_client)' <<<"${arm_recipe}"; then
		echo "FAIL: ${dockerfile} ARM rootfs must not retain BusyBox" >&2
		failures=$((failures + 1))
	fi
	runtime_stage="$(active_lines "${dockerfile}" | awk '/^FROM / { stage = "" } { stage = stage $0 ORS } END { printf "%s", stage }')"
	# A bare CMD runs the probe as the container's default command, so the check
	# has to see it inside a HEALTHCHECK instruction, continuation lines joined.
	runtime_instructions="$(awk '{ if (sub(/\\$/, "")) { joined = joined $0; next } print joined $0; joined = "" }' <<<"${runtime_stage}")"
	last_healthcheck="$(awk 'toupper($0) ~ /^[[:space:]]*HEALTHCHECK[[:space:]]/ { last = $0 } END { print last }' <<<"${runtime_instructions}")"
	if ! grep -Eq '^[[:space:]]*HEALTHCHECK[[:space:]].*CMD \["/usr/bin/portwing", "healthcheck"\]$' <<<"${last_healthcheck}"; then
		echo "FAIL: ${dockerfile} must use the shell-free Portwing healthcheck" >&2
		failures=$((failures + 1))
	fi
	if ! grep -Fq 'github.com/containerd/containerd/v2@v2.4.3' "${dockerfile}"; then
		echo "FAIL: ${dockerfile} Compose must build with patched containerd" >&2
		failures=$((failures + 1))
	fi
	compression_pins="$(
		active_lines "${dockerfile}" |
			sed -E 's/[[:space:]]#.*$//' |
			grep -oE 'github[.]com/klauspost/compress@v[0-9]+[.][0-9]+[.][0-9]+([-+][0-9A-Za-z.+-]*)?' || true
	)"
	if [ "${compression_pins}" != 'github.com/klauspost/compress@v1.20.5' ]; then
		echo "FAIL: ${dockerfile} Compose must build with patched compression" >&2
		failures=$((failures + 1))
	fi
	for asset_pattern in \
		'^ADD --checksum=sha256:[0-9a-f]{64} https://download[.]docker[.]com/linux/static/stable/armhf/docker-[0-9]+[.][0-9]+[.][0-9]+[.]tgz /tmp/docker[.]tgz$' \
		'^ADD --checksum=sha256:[0-9a-f]{64} https://github[.]com/docker/compose/archive/[0-9a-f]{40}[.]tar[.]gz /tmp/compose[.]tar[.]gz$'; do
		if ! grep -Eq "${asset_pattern}" "${dockerfile}"; then
			echo "FAIL: ${dockerfile} ARM Docker assets must use official versioned URLs and SHA256 checksums" >&2
			failures=$((failures + 1))
		fi
	done
done

# release_version, release_date, and previous_version come from CHANGELOG.md
# rather than being hand-set here. A hand-set constant can only ever agree
# with the docs it was written to expect, not with the version actually
# being released — that's exactly how this contract sat pinned at v0.9.2
# through two release cuts and stayed green while the docs it exists to
# police went stale. CHANGELOG.md's newest dated stable or RC heading
# is the same value release-cut.yml already requires to exist
# before it will push a tag ("Validate CHANGELOG entry for release tag"),
# so sourcing it from there too leaves no separate constant to forget.
changelog_heading_regex="^## \\[v${release_version_pattern}\\] - [0-9]{4}-[0-9]{2}-[0-9]{2}$"
release_heading="$(grep -E "${changelog_heading_regex}" CHANGELOG.md | sed -n '1p' || true)"
previous_heading="$(grep -E "${changelog_heading_regex}" CHANGELOG.md | sed -n '2p' || true)"
release_version="$(printf '%s\n' "${release_heading}" | sed -E 's/^## \[v([^]]+)\].*/\1/')"
release_date="$(printf '%s\n' "${release_heading}" | sed -E 's/.*- ([0-9-]+)$/\1/')"
previous_version="$(printf '%s\n' "${previous_heading}" | sed -E 's/^## \[v([^]]+)\].*/\1/')"

if ! grep -qE "^${release_version_pattern}$" <<<"${release_version}" ||
	! grep -qE '^[0-9]{4}-[0-9]{2}-[0-9]{2}$' <<<"${release_date}" ||
	! grep -qE "^${release_version_pattern}$" <<<"${previous_version}"; then
	echo "FAIL: could not derive release_version, release_date, and previous_version from CHANGELOG.md's two newest dated stable or RC headings" >&2
	failures=$((failures + 1))
	release_version="unresolved"
	release_date="unresolved"
	previous_version="unresolved"
fi

# A prep PR can rename an already-released heading instead of inserting a
# fresh one above it (portwing#283: v0.9.12's heading was edited in place to
# read v0.9.13, so every v0.9.12 entry now reads as if it shipped in
# v0.9.13). A missing release_version/previous_version pair above cannot
# catch that, because the rename still leaves exactly two dated headings in
# place. Check every locally known "vX.Y.Z" tag instead: each one names a
# release that already happened, so CHANGELOG.md must still carry that
# heading. This only sees tags the checkout actually has, which is why it
# runs locally on pre-push as well as in CI. The Release Contract job in
# ci-verify.yml and release-cut.yml check out with fetch-depth: 0 so the tags
# come along, but the org's reusable GoReleaser gate runs this script from a
# depth-1 clone that carries no tags at all. A shallow checkout therefore
# says so and skips this one check, loudly, instead of passing vacuously or
# failing every PR; a full checkout with no release tags is a hard failure,
# because that shape can only be a broken clone. Releases
# through v0.6.0 headed the section without a "v" prefix ("## [0.6.0]");
# accept either form so this doesn't flag that older, still-correct
# convention. The match is anchored to the start of the line and requires a
# trailing "YYYY-MM-DD" date, so a heading-shaped substring inside prose or a
# code fence (e.g. "see the old \`## [v0.6.0] -\` format") cannot stand in for
# a real heading.
if command -v git >/dev/null 2>&1 && git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
	release_tags="$(git tag -l 'v[0-9]*.[0-9]*.[0-9]*' | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' || true)"
	if [ "$(git rev-parse --is-shallow-repository 2>/dev/null)" = "true" ] && [ -z "${release_tags}" ]; then
		echo "SKIP: shallow checkout carries no release tags, so the tag-heading check did not run here; it runs in Release Contract, release-cut, and pre-push" >&2
	elif [ -z "${release_tags}" ]; then
		echo "FAIL: no release tags found in a full checkout" >&2
		failures=$((failures + 1))
	else
		missing_tag_headings=""
		for release_tag in ${release_tags}; do
			unprefixed_tag="${release_tag#v}"
			release_tag_regex="${release_tag//./\\.}"
			unprefixed_tag_regex="${unprefixed_tag//./\\.}"
			if ! grep -Eq "^## \[${release_tag_regex}\] - [0-9]{4}-[0-9]{2}-[0-9]{2}\$" CHANGELOG.md &&
				! grep -Eq "^## \[${unprefixed_tag_regex}\] - [0-9]{4}-[0-9]{2}-[0-9]{2}\$" CHANGELOG.md; then
				missing_tag_headings="${missing_tag_headings} ${release_tag}"
			fi
		done
		if [ -n "${missing_tag_headings}" ]; then
			echo "FAIL: CHANGELOG.md has no '## [vX.Y.Z] - YYYY-MM-DD' heading for tag(s):${missing_tag_headings} (a prep PR likely renamed an existing heading instead of inserting a new one; restore the missing section(s) with their original entries)" >&2
			failures=$((failures + 1))
		fi
	fi
fi

require_text ".goreleaser.yml" "${public_site}/" "published package metadata must use the public website"
require_text "README.md" "${public_site}/docs/installation" "the repository landing page must link the public package guide"
require_text "docs/src/lib/site-config.ts" 'domain: "portwing.codeswhat.com"' "documentation metadata must use the public website"
require_text "website/src/lib/site-config.ts" 'domain: "portwing.codeswhat.com"' "website metadata must use the public website"
require_text "website/public/llms.txt" "Website: ${public_site}" "agent discovery metadata must use the public website"
require_text "README.md" "The current release line is \`v${release_version}\`" "the repository landing page must identify the current release"
release_version_regex="${release_version//./\\.}"
stale_readme_examples="$(grep -Eo "(VERSION=|portwing_)${release_value_pattern}" README.md |
	grep -Ev "^(VERSION=|portwing_)${release_version_regex}$" || true)"
if [ -n "${stale_readme_examples}" ]; then
	echo "FAIL: README release commands and asset names must use ${release_version}:" >&2
	echo "${stale_readme_examples}" >&2
	failures=$((failures + 1))
fi
require_text "website/src/lib/site-config.ts" "version: \"${release_version}\"" "website metadata must identify the current release"
# The website builds its package names from SITE_CONFIG.version, which the check above pins.
# shellcheck disable=SC2016 # The template placeholder is matched literally.
require_text "website/src/components/get-started.tsx" 'portwing_${SITE_CONFIG.version}_linux_amd64.deb' "website package examples must use the current release"
require_text "docs/content/docs/current/installation.mdx" "VERSION=${release_version}" "installation examples must use the current release"
require_text "docs/content/docs/current/verification.mdx" "TAG=${release_version}" "verification examples must use the current release"
# The docs version switcher labels the live tree with the minor it documents.
# A minor release that forgets to bump the title would publish v0.9 docs
# under a v0.10 binary.
docs_version_title="$(sed -nE 's/^[[:space:]]*"title":[[:space:]]*"([^"]*)".*/\1/p' docs/content/docs/current/meta.json | sed -n '1p')"
expected_docs_version_title="v$(printf '%s' "${release_version}" | sed -E 's/^([0-9]+\.[0-9]+)\..*/\1/')"
if [ "${release_version}" != "unresolved" ] && [ "${docs_version_title}" != "${expected_docs_version_title}" ]; then
	echo "FAIL: docs/content/docs/current/meta.json title must be ${expected_docs_version_title} for release ${release_version} (found: ${docs_version_title:-none})" >&2
	failures=$((failures + 1))
fi
require_text "website/public/llms.txt" "Portwing v${release_version} is" "agent discovery metadata must identify the current release"
require_text "ROADMAP.md" "The current release line is \`v${release_version}\`" "the roadmap must identify the current release"
release_label="release metadata"
case "${release_version}" in
*-rc.*) release_label="release candidate" ;;
esac
require_text "COMPATIBILITY.md" "| v${release_version} (${release_label}) |" "the compatibility matrix must identify the release metadata"
require_text "api/openapi.yaml" "  version: ${release_version}" "the OpenAPI contract must identify the current release"
for example_file in \
	examples/docker-compose.edge.yml \
	examples/docker-compose.edge-with-exec.yml \
	examples/docker-compose.standard.yml \
	examples/docker-compose.with-sockguard.yml \
	examples/kubernetes/edge.yaml \
	examples/kubernetes/standard.yaml \
	examples/observability/docker-compose.yml; do
	require_text "${example_file}" "ghcr.io/codeswhat/portwing:${release_version}" "the example ${example_file} must pin the current release"
	reject_text "${example_file}" "ghcr.io/codeswhat/portwing:latest" "the examples must not track the latest tag"
	validate_current_release_example_values "${example_file}" \
		"$(grep -E 'ghcr\.io/codeswhat/portwing:' "${example_file}" || true)" \
		"the example ${example_file} must pin the current release"
	# Signature version 3 needs a persistent agent ID and persistent downgrade
	# locks, so every Portwing service or container in an example must mount
	# exactly /data/credentials. Counting matching lines would let a near-match
	# such as /data/credentials-backup, or a mount on another service, pass.
	missing_credential_mounts="$(portwing_services_missing_credentials "${example_file}")"
	if [ -n "${missing_credential_mounts}" ]; then
		echo "FAIL: every Portwing service in ${example_file} must mount /data/credentials (missing on: ${missing_credential_mounts})" >&2
		failures=$((failures + 1))
	fi
	image_values="$(awk '
		/^[[:space:]]*image:[[:space:]]*/ {
			sub(/^[[:space:]]*image:[[:space:]]*/, "")
			sub(/[[:space:]]+#.*/, "")
			sub(/[[:space:]]*$/, "")
			sub(/^["\047]/, "")
			sub(/["\047]$/, "")
			if ($0 ~ /^ghcr\.io\/codeswhat\/portwing([:@]|$)/) print
		}
	' "${example_file}")"
	if [ -z "${image_values}" ] || [ -n "$(printf '%s\n' "${image_values}" | grep -Fvx -- "ghcr.io/codeswhat/portwing:${release_version}" || true)" ]; then
		echo "FAIL: active Portwing images must use ghcr.io/codeswhat/portwing:${release_version} (${example_file})" >&2
		failures=$((failures + 1))
	fi
done
require_exactly_one_active "examples/observability/docker-compose.yml" '^[[:space:]]+test:' \
	'test: ["CMD", "/usr/bin/portwing", "healthcheck"]' \
	"the observability example must use the shell-free Portwing healthcheck"
# The example Prometheus only needs the public certificate as its CA file.
# Mounting the whole kubernetes.io/tls secret would also hand it the server
# private key, which the Compose example already avoids. Check each volume that
# references portwing-tls: it must carry an items list whose only key is
# tls.crt. standard.yaml keeps its full mount because the agent serves TLS.
observability_tls_volumes="$(active_lines examples/kubernetes/observability-standard.yaml | awk '
	function finish() {
		if (in_tls) {
			found++
			if (!has_items || keys != 1 || bad) failed = 1
		}
		in_tls = 0; has_items = 0; keys = 0; bad = 0
	}
	/^---/ || /^[[:space:]]*- name:/ { finish() }
	/^[[:space:]]*secretName:[[:space:]]*portwing-tls[[:space:]]*$/ { in_tls = 1; next }
	in_tls && /^[[:space:]]*items:/ { has_items = 1; next }
	in_tls && /^[[:space:]]*- key:/ {
		keys++
		if ($0 !~ /^[[:space:]]*- key:[[:space:]]*tls\.crt[[:space:]]*$/) bad = 1
	}
	END {
		finish()
		if (found == 0) print "missing"
		else if (failed) print "failed"
		else print "ok"
	}
')"
if [ "${observability_tls_volumes}" != "ok" ]; then
	echo "FAIL: the example Prometheus must receive only the public TLS certificate, never the server private key (examples/kubernetes/observability-standard.yaml)" >&2
	failures=$((failures + 1))
fi
reject_text "examples/kubernetes/observability-standard.yaml" "tls.key" "the example Prometheus must receive only the public TLS certificate, never the server private key"
require_text "examples/kubernetes/standard.yaml" "TLS_KEY" "the standard Kubernetes example must keep mounting the server key for the agent"
require_text "examples/kubernetes/standard.yaml" "volumeMount (mountPath /etc/portwing-metrics) and the portwing-metrics-auth" "the standard Kubernetes example must tell operators who drop Prometheus to remove the metrics volumeMount along with the Secret and env var"
require_text "examples/kubernetes/standard.yaml" "volume under volumes" "the standard Kubernetes example must tell operators who drop Prometheus to remove the metrics Secret volume"
openapi_agent_version_examples="$(awk '
	/^        (version|agentVersion):[[:space:]]*$/ { in_agent_version = 1; next }
	in_agent_version && /^[[:space:]]+example: "[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?"$/ {
		print
		in_agent_version = 0
		next
	}
	in_agent_version && /^        [A-Za-z][A-Za-z0-9]*:/ { in_agent_version = 0 }
' api/openapi.yaml)"
validate_current_release_example_values "api/openapi.yaml" \
	"${openapi_agent_version_examples}" \
	"OpenAPI agent-version examples must identify the current release"
require_current_release_examples "api/openapi.yaml" \
	"\"type\":\"dd:ack\".*\"version\":\"${release_version_pattern}\"" \
	"OpenAPI Drydock handshake examples must identify the current release"
require_current_release_examples "docs/content/docs/current/api-reference.mdx" \
	"\"(agentVersion|version)\"[[:space:]]*:[[:space:]]*\"${release_version_pattern}\"" \
	"API reference response examples must identify the current release"
require_current_release_examples "docs/content/docs/current/standalone-mode.mdx" \
	"\"(agentVersion|version)\"[[:space:]]*:[[:space:]]*\"${release_version_pattern}\"" \
	"standalone-mode response examples must identify the current release"
require_current_release_examples "docs/content/docs/current/observability.mdx" \
	"\"version\"[[:space:]]*:[[:space:]]*\"${release_version_pattern}\"" \
	"observability response examples must identify the current release"
require_current_release_examples "docs/content/docs/current/observability.mdx" \
	"portwing_build_info\\{version=\"${release_version_pattern}\"\\}" \
	"observability build metadata examples must identify the current release"
require_current_release_examples "docs/content/docs/current/security-model.mdx" \
	"^VERSION=${release_version_pattern}$" \
	"security verification examples must identify the current release"

# The checks above assert the new version is present on each surface they name.
# This asserts the previous one is gone everywhere else, which is what actually
# catches a half-finished bump: an rpm example sitting next to a checked deb
# example, a sample JSON payload, an attestation command in a doc. Enumerating
# surfaces only ever finds the surfaces someone remembered to enumerate.
# A "since v<previous>" callout in README.md is the one deliberate exception:
# a docs-only patch's release note (README's advisory block, v0.9.13) names the
# prior release on purpose to say nothing binary changed since it, which is
# not a forgotten bump. The exemption is scoped to that one file and that
# exact phrase, so the same stale literal sitting in any other matched file -
# an rpm example, a doc's attestation command - still fails; a broader
# file-wide exemption would let a stale version hide behind an unrelated
# "since v<previous>" line anywhere in the repo.
#
# The other exemption is docs/content/docs/vX.Y/: an archive is a frozen copy of
# the docs at an older release, so it names that release's versions on purpose,
# and editing them would break its byte-for-byte tie to the tag. The archive
# contract (docs-archive-config-test.sh) polices those files instead. current/
# gets no such pass.
# Published matrix rows and their dated introduction in COMPATIBILITY.md retain
# the exact tested version, including the previous version's RC rows. The active
# release row is checked separately above; other previous-version references in
# the same file still fail.
stale_previous_version_matches="$(git grep -n -F -- "$previous_version" -- \
	'*.md' '*.mdx' '*.ts' '*.tsx' '*.yaml' '*.yml' '*.txt' \
	':(exclude)CHANGELOG.md' \
	':(exclude)docs/content/docs/v[0-9]*' \
	':(exclude)scripts/package-release-config-test.sh' || true)"
if [ -n "${stale_previous_version_matches}" ]; then
	stale_previous_version_matches="$(awk -v exempt="since v${previous_version}" -v previous="${previous_version}" '
		index($0, "README.md:") == 1 && index($0, exempt) { next }
		index($0, "COMPATIBILITY.md:") == 1 && (index($0, ":The exact v" previous " artifacts passed the hosted matrix on ") ||
			index($0, ":| v" previous " | v") || index($0, ":The exact v" previous "-rc.") ||
			index($0, ":| v" previous "-rc.")) { next }
		# DrydockCompat is the wire-compat constant, versioned independently of
		# the release. It can equal the previous release number (1.4.0), and
		# its matrix column cells carry it without naming the field.
		index(tolower($0), "drydockcompat") { next }
		index($0, "COMPATIBILITY.md:") == 1 && index($0, "| `" previous "` |") { next }
		# Peer versions that merely share the previous release number: the Drydock
		# v<previous>-rc.11 watcher/update minimum, Drydock v<previous> in a
		# matrix row or sentence, and the Sockguard run link that names it. Strip
		# them and fail only if the previous version is still named elsewhere on
		# the line. Portwing RC references outside COMPATIBILITY.md still fail.
		{
			line = $0
			esc = previous
			gsub(/\./, "\\.", esc)
			gsub("v" esc "-rc\\.11", "", line)
			gsub("Drydock v" esc, "", line)
			gsub("\\| v[0-9.]+(-rc\\.[0-9]+)? \\| v" esc " \\|", "", line)
			gsub("\\[v" esc "\\]\\(https://github.com/CodesWhat/sockguard/", "", line)
			# Watchtower uses its own release numbers in the comparison and migration guides.
			if ($0 ~ /^(README[.]md|docs\/migrating-from-watchtower[.]md|docs\/content\/docs\/current\/(competitive-landscape|migrating-from-watchtower)[.]mdx|website\/src\/lib\/comparison-route-data\/watchtower[.]tsx):/) {
				gsub("Watchtower v" esc, "", line)
				gsub("https://github[.]com/containrrr/watchtower/(releases/tag|blob)/v" esc, "", line)
			}
			if (index(line, previous) == 0) next
		}
		{ print }
	' <<<"${stale_previous_version_matches}")"
fi
if [ -n "${stale_previous_version_matches}" ]; then
	echo "FAIL: stale references to v${previous_version} remain outside the changelog" >&2
	echo "${stale_previous_version_matches}" >&2
	failures=$((failures + 1))
fi

if git grep -F -- "$protected_site" -- . \
	':(exclude)CHANGELOG.md' \
	':(exclude)security_best_practices_report.md' \
	':(exclude)scripts/package-release-config-test.sh'; then
	echo "FAIL: active public surfaces must not link to Vercel's protected team alias" >&2
	failures=$((failures + 1))
fi

reject_text ".github/workflows/release.yml" "HOMEBREW_TAP_TOKEN" "the release must not pass the tap credential to GoReleaser"
require_text ".github/workflows/release.yml" "Verify deb package install" "the release must install-test the deb package"
require_text ".github/workflows/release.yml" "Verify rpm package install" "the release must install-test the rpm package"
reject_text ".github/workflows/release.yml" "verify-homebrew" "the release must not carry a Verify Homebrew job"
reject_text ".github/workflows/release.yml" "Verify Homebrew" "the release must not carry a Verify Homebrew job"
reject_text ".github/workflows/release.yml" "macos-" "the release must not run on macOS runners"
require_text ".github/workflows/release.yml" "ubuntu:24.04@sha256:" "the deb smoke image must be digest-pinned"
require_text ".github/workflows/release.yml" "fedora:42@sha256:" "the rpm smoke image must be digest-pinned"
# shellcheck disable=SC2016 # The workflow expands GITHUB_REF_NAME.
require_text ".github/workflows/release.yml" 'release.yml@refs/tags/${GITHUB_REF_NAME}' "release verification must bind the signer identity to the exact release tag"
reject_text ".github/workflows/release.yml" "certificate-identity-regexp" "release verification must not accept an unanchored signer identity"

expected_scan_action_ref="anchore/scan-action@11983a512817154c80a9db660c1a184be7513ed6"
scan_action_count="$(awk -v expected="${expected_scan_action_ref}" \
	'$1 == "uses:" && $2 == expected && $3 == "#" && $4 == "v7.4.3" { count++ } END { print count + 0 }' \
	.github/workflows/security-grype.yml)"
# Counting only the lines that match would still pass with a fourth scanner lane
# pinned to an older scan-action sitting beside the three correct ones, which is
# the shape a partial bump actually takes. Count every scan-action use as well,
# so an added lane has to be at the reviewed pin or fail here.
#
# Four uses across three lanes: grype-image (built from the branch), grype-deps
# (twice since the 2026-11-18 split: the shipped-surface Go gate and the web
# toolchain lockfile scan), and grype-published-release (the GHCR manifest users
# actually pull). The count is deliberately exact rather
# than a floor — a lane silently dropped is as much a regression as one added
# off-pin, and this is the only place that would notice.
scan_action_total="$(awk \
	'$1 == "uses:" && $2 ~ /^anchore\/scan-action@/ { count++ } END { print count + 0 }' \
	.github/workflows/security-grype.yml)"
if [ "${scan_action_count}" -ne 4 ] || [ "${scan_action_total}" -ne 4 ]; then
	echo "FAIL: security-grype.yml must use anchore/scan-action v7.4.3 at the reviewed pin in all three scanner lanes" >&2
	failures=$((failures + 1))
fi
require_exactly_one_active ".github/workflows/release.yml" \
	'^[[:space:]]*GRYPE_VERSION:' \
	'GRYPE_VERSION: "0.122.1"' \
	"release Grype version must match anchore/scan-action@v7.4.3's Grype v0.122.1"
require_exactly_one_active ".github/workflows/release.yml" \
	'--certificate-identity[= ]"?https://github\.com/anchore/grype/' \
	'--certificate-identity "https://github.com/anchore/grype/.github/workflows/release.yaml@refs/heads/main"' \
	"release Grype checksum verification must use the exact Anchore Grype release workflow identity"

# Match the shell variable as source text. The workflow expands it at runtime.
# shellcheck disable=SC2016
require_exactly_one_active ".github/workflows/release.yml" \
	'--bundle[[:space:]]+"[$][{]sums[}][.]sigstore[.]json"' \
	'--bundle "${sums}.sigstore.json"' \
	"release Grype checksums must be verified with their published Sigstore bundle"

# Publishing holds contents, packages, identity, and attestation write access.
# Keep all provenance checks in a separate read-only job, then make the
# privileged job depend on it. Checking these strings file-wide would let the
# publish job run independently while an unrelated job carried the right text.
release_job="$(workflow_job_block ".github/workflows/release.yml" "release")"
require_block_text "${release_job}" "environment: Production" \
	"the privileged release job must use the Production environment"

release_prerequisite_job="$({
	awk '
		$0 == "jobs:" { in_jobs = 1; next }
		in_jobs && /^  [A-Za-z0-9_-]+:[[:space:]]*$/ {
			if (job != "" && checks_main && checks_ci && found == "") found = job
			job = $1
			sub(/:$/, "", job)
			checks_main = 0
			checks_ci = 0
			next
		}
		in_jobs && /git merge-base --is-ancestor/ && /origin\/main/ { checks_main = 1 }
		in_jobs && /uses: \.\/\.github\/actions\/verify-ci-success/ { checks_ci = 1 }
		END {
			if (job != "" && checks_main && checks_ci && found == "") found = job
			print found
		}
	' .github/workflows/release.yml
} || true)"

if [ -z "${release_prerequisite_job}" ]; then
	echo "FAIL: release.yml must have a read-only prerequisite job that proves the tag commit is on origin/main and passed ci-verify.yml" >&2
	failures=$((failures + 1))
else
	release_prerequisite_block="$(workflow_job_block ".github/workflows/release.yml" "${release_prerequisite_job}")"
	require_block_text "${release_prerequisite_block}" "actions: read" \
		"the release prerequisite must have only the read access needed to inspect CI"
	require_block_text "${release_prerequisite_block}" "contents: read" \
		"the release prerequisite must have only the read access needed to inspect the tag and main"
	if grep -Eq '^[[:space:]]+[A-Za-z0-9_-]+:[[:space:]]*write[[:space:]]*$' <<<"${release_prerequisite_block}"; then
		echo "FAIL: the release prerequisite must be unprivileged (its job permissions must not grant write access)" >&2
		failures=$((failures + 1))
	fi
	if ! grep -Eq 'target_sha="\$\(git rev-parse[[:space:]]+"?\$\{GITHUB_REF(_NAME)?\}\^\{commit\}"?\)"' <<<"${release_prerequisite_block}"; then
		# shellcheck disable=SC2016 # The diagnostic names the literal workflow expression.
		echo 'FAIL: the release prerequisite must resolve the pushed tag to a commit with git rev-parse "${GITHUB_REF}^{commit}"' >&2
		failures=$((failures + 1))
	fi
	if ! grep -Eq 'git merge-base --is-ancestor[[:space:]]+"?\$\{target_sha\}"?[[:space:]]+origin/main' <<<"${release_prerequisite_block}"; then
		echo "FAIL: the release prerequisite must prove the resolved tag commit is an ancestor of origin/main" >&2
		failures=$((failures + 1))
	fi
	# shellcheck disable=SC2016 # Asserting the literal text of the workflow.
	require_block_text "${release_prerequisite_block}" 'echo "sha=${target_sha}" >> "$GITHUB_OUTPUT"' \
		"the release prerequisite must expose the resolved tag commit to the CI check"
	require_block_text "${release_prerequisite_block}" "workflow-file: ci-verify.yml" \
		"the release prerequisite must query ci-verify.yml"
	if ! grep -Eq 'target-sha:[[:space:]]+\$\{\{[[:space:]]*steps\.target\.outputs\.sha[[:space:]]*\}\}' <<<"${release_prerequisite_block}"; then
		echo "FAIL: the release prerequisite must query CI for the exact commit resolved from the pushed tag" >&2
		failures=$((failures + 1))
	fi

	release_needs="$(awk '
		$1 == "needs:" {
			field_count = NF
			$1 = ""
			gsub(/[\[\],]/, " ")
			print
			if (field_count == 1) collecting = 1
			next
		}
		collecting && $1 == "-" { print $2; next }
		collecting { exit }
	' <<<"${release_job}" | tr ' ' '\n' | sed '/^$/d')"
	if ! grep -Fxq -- "${release_prerequisite_job}" <<<"${release_needs}"; then
		echo "FAIL: the privileged release job must depend on the read-only release prerequisite" >&2
		failures=$((failures + 1))
	fi
fi

release_cut_main_line="$(grep -nE 'git merge-base --is-ancestor[[:space:]]+"?\$\{TARGET_SHA\}"?[[:space:]]+origin/main' \
	.github/workflows/release-cut.yml | sed -n '1s/:.*//p' || true)"
release_cut_tag_line="$(grep -nF -- '- name: Create and push release tag' \
	.github/workflows/release-cut.yml | sed -n '1s/:.*//p' || true)"
if [ -z "${release_cut_main_line}" ] || [ -z "${release_cut_tag_line}" ] ||
	[ "${release_cut_main_line:-0}" -ge "${release_cut_tag_line:-0}" ]; then
	echo "FAIL: release-cut.yml must prove TARGET_SHA is on origin/main before creating the release tag" >&2
	failures=$((failures + 1))
fi

# The cut waits for main's CI, which can queue behind other repos on the shared
# runner pool: at least 45 minutes of polling, inside a job limit that leaves 10
# minutes for checkout, the contract tests and the tag push.
cut_job="$(workflow_job_block ".github/workflows/release-cut.yml" "cut")"
cut_attempts="$(sed -nE 's/^          max-attempts: "([0-9]+)"$/\1/p' <<<"${cut_job}")"
cut_limit_minutes="$(sed -nE 's/^    timeout-minutes: ([0-9]+)$/\1/p' <<<"${cut_job}")"
poll_seconds="$(sed -nE 's/^ +sleep_seconds=([0-9]+)$/\1/p' .github/actions/verify-ci-success/action.yml)"
cut_wait_seconds=$((${cut_attempts:-0} * ${poll_seconds:-0}))
if [ "${cut_wait_seconds}" -lt 2700 ] ||
	[ $((${cut_limit_minutes:-0} * 60)) -lt $((cut_wait_seconds + 600)) ]; then
	echo "FAIL: release-cut.yml must wait at least 45 minutes for CI inside a job limit with 10 minutes to spare (wait ${cut_wait_seconds}s, limit ${cut_limit_minutes:-none} minutes)" >&2
	failures=$((failures + 1))
fi

# The published image is the only artifact users actually pull, and until this
# job existed nothing scanned it: security-grype.yml's container scan builds its
# own image from the root Dockerfile and never sees the real manifest. Each
# assertion below guards a specific way this gate could be quietly weakened
# back into decoration.
require_text ".github/workflows/release.yml" "Run Grype against the published image" \
	"the release must scan the actual published image, not a locally rebuilt approximation"
require_text ".github/workflows/release.yml" "registry:ghcr.io/codeswhat/portwing@" \
	"the published-image scan must target an immutable digest, not a mutable tag"
# The gate map below is only meaningful if an unrecognized value is rejected. A
# `case` that fell through to no `--fail-on` would silently un-gate any leg
# whose gate got typo'd.
require_text ".github/workflows/release.yml" "Unknown gate" \
	"the published-image scan must fail on an unrecognized gate value, not default to report-only"

# Assert against the grype command ITSELF, not the file. A file-wide grep for
# "--fail-on high" is satisfied by the `case` branch that builds the array, and
# a grep for the platform flag is satisfied by a comment — so both passed while
# the invocation had been stripped of the flags entirely. Deleting
# ${fail_on[@]+"${fail_on[@]}"} from the command left amd64 and arm64 scanning
# with no gate at all and this test still exiting 0 (measured, not assumed).
#
# Extract the invocation by following the line continuations, then require each
# flag inside it. An empty extraction fails every assertion below, so renaming
# or restructuring the command cannot silently un-assert it.
grype_invocation="$(awk '
	/grype "registry:/ { collecting = 1 }
	collecting { print; if ($0 !~ /\\[[:space:]]*$/) exit }
' .github/workflows/release.yml)"

require_in_grype_command() {
	local text="$1"
	local description="$2"

	if ! grep -Fq -- "$text" <<<"${grype_invocation}"; then
		echo "FAIL: ${description} (the grype invocation in .github/workflows/release.yml must contain: ${text})" >&2
		failures=$((failures + 1))
	fi
}

require_in_grype_command "registry:ghcr.io/codeswhat/portwing@" \
	"the published-image scan must target an immutable digest, not a mutable tag"
# shellcheck disable=SC2016 # Asserting the literal text of the workflow.
require_in_grype_command '--platform "${PLATFORM}"' \
	"the published-image scan must select the matrix platform, not the runner's native arch; without this the matrix stays intact while every leg scans the runner's own arch"
require_in_grype_command "--config .grype.yaml" \
	"the published-image scan must use the repo's reviewed suppression policy, not grype defaults"
# shellcheck disable=SC2016 # Asserting the literal text of the workflow.
require_in_grype_command '${fail_on[@]+"${fail_on[@]}"}' \
	"the per-platform gate must actually reach the grype command; the gate map is decoration if the flags never get passed"

require_text "scripts/verify-scanner-exclusions.sh" "github.com/docker/docker/daemon/pkg/plugin" \
	"the Compose advisory exclusion must stay guarded against linking Docker Engine's daemon plugin package"
require_text "scripts/verify-scanner-exclusions.sh" "github.com/docker/docker/pkg/authorization" \
	"the Compose advisory exclusion must stay guarded against linking Docker Engine's authorization package"
# The per-platform gate is the actual security posture, so assert the whole map
# rather than the substring "--fail-on high" — that string survives intact even
# if every leg is flipped to report-only.
#
# All three platforms now gate on HIGH and above. Keep ARMv7 explicit so a
# future package regression cannot be hidden by dropping or un-gating its leg.
# Changing these values must update RELEASING.md and the matrix comment too.
expected_grype_gates="linux/amd64=high
linux/arm64=high
linux/arm/v7=high"
actual_grype_gates="$(awk '
	$0 == "  grype-published-image:" { injob = 1; next }
	injob && /^  [^ ]/ { injob = 0 }
	injob && $1 == "-" && $2 == "platform:" { platform = $3; next }
	injob && $1 == "gate:" { print platform "=" $2 }
' .github/workflows/release.yml)"
if [ "${actual_grype_gates}" != "${expected_grype_gates}" ]; then
	echo "FAIL: the published-image scan's per-platform gates changed (expected '${expected_grype_gates//$'\n'/, }', got '${actual_grype_gates//$'\n'/, }')" >&2
	failures=$((failures + 1))
fi

# Publish only after verification. The GitHub release is created as a draft,
# the image is pushed under a staging tag only, and a final `promote` job in the
# Production environment is the only thing that adds the public version tag and
# `latest` and undrafts the release. Each assertion below guards one way that
# ordering could quietly collapse back into publish-then-scan.
require_exactly_one_active ".goreleaser.yml" \
	'^[[:space:]]+draft:' \
	'  draft: true' \
	"GoReleaser must create the GitHub release as a draft; release.yml's promote job undrafts it after verification"

require_exactly_one_active ".goreleaser.yml" \
	'^[[:space:]]+replace_existing_draft:' \
	'  replace_existing_draft: false' \
	"GoReleaser must not replace drafts by title (it can delete another tag's draft); release.yml removes the same-tag draft by id"

goreleaser_active="$(active_lines ".goreleaser.yml")"
goreleaser_image_tags="$(awk '
	/^dockers_v2:/ { in_images = 1; next }
	in_images && /^[^[:space:]]/ { exit }
	in_images && /^    tags:/ { in_tags = 1; next }
	in_images && in_tags && /^      - / { print; next }
	in_images && in_tags { exit }
' <<<"${goreleaser_active}")"
if [ "${goreleaser_image_tags}" != '      - "staging-{{ .Version }}"' ]; then
	echo "FAIL: dockers_v2 must push only the staging-{{ .Version }} tag; the public version and latest tags belong to the promote job (got: ${goreleaser_image_tags:-none})" >&2
	failures=$((failures + 1))
fi

release_jobs="$(awk '
	$0 == "jobs:" { in_jobs = 1; next }
	in_jobs && /^[^[:space:]]/ { exit }
	in_jobs && /^  [A-Za-z0-9_-]+:[[:space:]]*$/ { name = $1; sub(/:$/, "", name); print name }
' .github/workflows/release.yml)"

# Collect the needs of one job, whether written as a scalar, a flow list or a
# block list.
job_needs() {
	awk '
		$1 == "needs:" {
			field_count = NF
			$1 = ""
			gsub(/[\[\],]/, " ")
			print
			if (field_count == 1) collecting = 1
			next
		}
		collecting && $1 == "-" { print $2; next }
		collecting { exit }
	' <<<"$1" | tr ' ' '\n' | sed '/^$/d'
}

promote_job="$(workflow_job_block ".github/workflows/release.yml" "promote")"
if [ -z "${promote_job}" ]; then
	echo "FAIL: release.yml must have a promote job that adds the public tags and undrafts the release after verification" >&2
	failures=$((failures + 1))
else
	require_block_text "${promote_job}" "environment: Production" \
		"the promote job must run in the Production environment"
	require_block_text "${promote_job}" "docker buildx imagetools create" \
		"the promote job must add the public tags to the verified digest with imagetools create"
	# shellcheck disable=SC2016 # Asserting the literal text of the workflow.
	require_block_text "${promote_job}" '"${image}@${DIGEST}"' \
		"the promote job must tag from the digest, not from a tag"
	require_block_text "${promote_job}" "needs.release.outputs.digest" \
		"the promote job must consume the digest output of the release job"
	require_block_text "${promote_job}" "draft=false" \
		"the promote job must undraft the GitHub release"
	# shellcheck disable=SC2016 # Asserting the literal text of the workflow.
	require_block_text "${promote_job}" 'needs.verify-native-packages.outputs.release-id' \
		"the promote job must publish the release id that verify-native-packages verified"
	require_block_text "$(workflow_job_block ".github/workflows/release.yml" "verify-native-packages")" 'release-id=' \
		"verify-native-packages must export the id of the draft whose packages it verified"
	promote_needs="$(job_needs "${promote_job}")"
	while IFS= read -r job; do
		[ -n "${job}" ] || continue
		[ "${job}" = "promote" ] && continue
		[ "${job}" = "promote-latest" ] && continue
		[ "${job}" = "${release_prerequisite_job:-}" ] && continue
		if ! grep -Fxq -- "${job}" <<<"${promote_needs}"; then
			echo "FAIL: the promote job must depend on every release, scan and verify job (missing: ${job})" >&2
			failures=$((failures + 1))
		fi
	done <<<"${release_jobs}"
	for required_job in release grype-published-image verify-published verify-native-packages; do
		if ! grep -Fxq -- "${required_job}" <<<"${promote_needs}"; then
			echo "FAIL: the promote job must depend on ${required_job}" >&2
			failures=$((failures + 1))
		fi
	done
fi

# The stale-draft cleanup runs before GoReleaser and deletes only the draft
# whose tag_name is this tag, by id. Run it against a gh stub serving a release
# list: other tags' drafts (even ones sharing a title) and published releases
# must survive, and an ambiguous pair of same-tag drafts must fail untouched.
release_job="$(workflow_job_block ".github/workflows/release.yml" "release")"
stale_run="$(workflow_step_run "${release_job}" "Remove a stale draft for this tag")"
if [ -z "${stale_run}" ]; then
	echo 'FAIL: the release job must have a "Remove a stale draft for this tag" step with a run script' >&2
	failures=$((failures + 1))
else
	stale_order="$(awk '/^      - name: / { sub(/^      - name: /, ""); print }' <<<"${release_job}" | grep -nxF -e 'Remove a stale draft for this tag' -e 'Run GoReleaser' | cut -d: -f2 | tr '\n' '|')"
	if [ "${stale_order}" != "Remove a stale draft for this tag|Run GoReleaser|" ]; then
		echo "FAIL: the stale-draft cleanup must run before GoReleaser creates the new draft (got: ${stale_order})" >&2
		failures=$((failures + 1))
	fi
	stale_fixture="$(mktemp -d)"
	mkdir -p "${stale_fixture}/bin"
	printf '%s\n' "${stale_run}" >"${stale_fixture}/step.sh"
	cat >"${stale_fixture}/bin/gh" <<'STUB'
#!/usr/bin/env bash
# `gh api` stub: serves the fixture release list and logs every other call.
set -euo pipefail
[ "$1" = "api" ] || exit 98
shift
method=GET
path=
while [ $# -gt 0 ]; do
	case "$1" in
	--method) method="$2"; shift 2 ;;
	-*) shift ;;
	*) path="$1"; shift ;;
	esac
done
if [ "${method}" = "GET" ]; then cat "${STUB_RELEASES}"; else echo "${method} ${path}" >>"${STUB_LOG}"; fi
STUB
	chmod +x "${stale_fixture}/bin/gh"
	# run_stale_step <releases json>: leaves the DELETE calls in the log.
	run_stale_step() {
		printf '%s\n' "$1" >"${stale_fixture}/releases.json"
		: >"${stale_fixture}/log"
		(cd "${stale_fixture}" && PATH="${stale_fixture}/bin:${PATH}" GITHUB_REPOSITORY="CodesWhat/portwing" \
			GITHUB_REF_NAME="v9.9.9" STUB_RELEASES="${stale_fixture}/releases.json" STUB_LOG="${stale_fixture}/log" \
			bash step.sh >/dev/null 2>&1)
	}
	bot='"author":{"login":"github-actions[bot]"}'
	other_tags="{\"id\":7,\"tag_name\":\"v9.9.8\",\"name\":\"v9.9.9\",\"draft\":true,${bot}},{\"id\":8,\"tag_name\":\"v9.9.9\",\"name\":\"v9.9.9\",\"draft\":false,${bot}}"
	if ! run_stale_step "[${other_tags}]" || [ -s "${stale_fixture}/log" ]; then
		echo "FAIL: the stale-draft cleanup must delete nothing when no draft carries this tag (another tag's draft sharing the title, and a published release, must survive)" >&2
		failures=$((failures + 1))
	fi
	if ! run_stale_step "[${other_tags},{\"id\":9,\"tag_name\":\"v9.9.9\",\"name\":\"v9.9.9\",\"draft\":true,${bot}}]" ||
		[ "$(cat "${stale_fixture}/log")" != "DELETE repos/CodesWhat/portwing/releases/9" ]; then
		echo "FAIL: the stale-draft cleanup must delete exactly the same-tag draft, by id" >&2
		failures=$((failures + 1))
	fi
	if run_stale_step "[{\"id\":9,\"tag_name\":\"v9.9.9\",\"draft\":true,${bot}},{\"id\":10,\"tag_name\":\"v9.9.9\",\"draft\":true,${bot}}]" ||
		[ -s "${stale_fixture}/log" ]; then
		echo "FAIL: the stale-draft cleanup must fail without deleting anything when more than one draft carries this tag" >&2
		failures=$((failures + 1))
	fi
	# A same-tag draft that github-actions[bot] did not author is a maintainer's
	# prepared release: stop the run and leave it, whether it stands alone or
	# next to a workflow draft.
	user='"author":{"login":"scttbnsn"}'
	if run_stale_step "[{\"id\":11,\"tag_name\":\"v9.9.9\",\"name\":\"Custom title\",\"draft\":true,${user}}]" ||
		[ -s "${stale_fixture}/log" ]; then
		echo "FAIL: the stale-draft cleanup must fail without deleting a same-tag draft that github-actions[bot] did not author" >&2
		failures=$((failures + 1))
	fi
	if run_stale_step "[{\"id\":9,\"tag_name\":\"v9.9.9\",\"draft\":true,${bot}},{\"id\":11,\"tag_name\":\"v9.9.9\",\"draft\":true,${user}}]" ||
		[ -s "${stale_fixture}/log" ]; then
		echo "FAIL: the stale-draft cleanup must delete nothing when a same-tag draft by another author sits next to a workflow draft" >&2
		failures=$((failures + 1))
	fi
	if run_stale_step '[{"id":11,"tag_name":"v9.9.9","draft":true}]' ||
		[ -s "${stale_fixture}/log" ]; then
		echo "FAIL: the stale-draft cleanup must treat a same-tag draft with no author as not its own" >&2
		failures=$((failures + 1))
	fi
	rm -rf "${stale_fixture}"
fi

# GitHub's concurrency `queue: max` is rejected by actionlint, and this workflow
# is a required check, so it must not carry the key. Nothing needs it: promote
# is grouped per ref so versions never evict each other, and promote-latest
# converges on the newest published stable release, so an evicted pending run
# there is harmless. RELEASING.md must say so.
if release_active="$(active_lines ".github/workflows/release.yml")" && grep -Eq '^[[:space:]]+queue:' <<<"${release_active}"; then
	echo "FAIL: release.yml must not use the concurrency queue key while actionlint rejects it" >&2
	failures=$((failures + 1))
fi
require_text "RELEASING.md" "converges on the newest published stable release" "RELEASING.md must document why an evicted promote-latest run is harmless"

# The docker stub shared by the tag and latest steps. It keeps one file per tag
# in $STUB_STATE holding the digest that tag resolves to: `imagetools create
# --tag <ref> <src>@<digest>` stores <digest> (or $STUB_STORE_DIGEST, to model a
# registry that resolves to the wrong bytes, or nothing when $STUB_NO_MOVE is
# set), `imagetools inspect <ref>` prints it, and every create is logged.
# shellcheck disable=SC2016 # stub source, written out verbatim.
docker_stub_body='#!/usr/bin/env bash
case "$3" in
create)
	shift 3
	printf "%s\n" "$*" >>"${STUB_LOG}"
	[ -z "${STUB_NO_MOVE:-}" ] || exit 0
	tagref="$2"
	src="$3"
	printf "%s" "${STUB_STORE_DIGEST:-${src#*@}}" >"${STUB_STATE}/${tagref##*:}"
	;;
inspect)
	f="${STUB_STATE}/${4##*:}"
	[ -f "${f}" ] || exit 1
	printf "\"%s\"\n" "$(cat "${f}")"
	;;
*) exit 98 ;;
esac'

# Promote publishes by id, after the version tag exists, and never decides
# `latest`. Run the publish step against a gh stub that serves and PATCHes one
# release (id 42) from a state file and fails any other call, so a listing of
# the other releases would fail the step.
if [ -n "${promote_job}" ]; then
	publish_run="$(workflow_step_run "${promote_job}" "Publish the GitHub release")"
	if [ -z "${publish_run}" ]; then
		echo 'FAIL: the promote job must have a "Publish the GitHub release" step with a run script' >&2
		failures=$((failures + 1))
	else
		publish_fixture="$(mktemp -d)"
		mkdir -p "${publish_fixture}/bin"
		printf '%s\n' "${publish_run}" >"${publish_fixture}/step.sh"
		cat >"${publish_fixture}/bin/gh" <<'STUB'
#!/usr/bin/env bash
# `gh api` stub: serves and PATCHes release $STUB_ID from $STUB_STATE.
set -euo pipefail
[ "$1" = "api" ] || exit 98
shift
method=GET
path=
patch=
while [ $# -gt 0 ]; do
	case "$1" in
	--method) method="$2"; shift 2 ;;
	-F | -f) patch="${patch} $2"; shift 2 ;;
	-H | --jq) shift 2 ;;
	-*) shift ;;
	*) path="$1"; shift ;;
	esac
done
echo "${method} ${path}${patch}" >>"${STUB_LOG}"
case "${path}" in
"repos/CodesWhat/portwing/releases/${STUB_ID}") ;;
*) echo "unexpected path ${path}" >&2; exit 97 ;;
esac
if [ "${method}" = "PATCH" ]; then
	jq '.draft = false' "${STUB_STATE}" >"${STUB_STATE}.tmp" && mv "${STUB_STATE}.tmp" "${STUB_STATE}"
fi
cat "${STUB_STATE}"
STUB
		chmod +x "${publish_fixture}/bin/gh"
		# run_publish_step <release id given to the step> <state json>
		run_publish_step() {
			printf '%s\n' "$2" >"${publish_fixture}/state.json"
			: >"${publish_fixture}/log"
			(cd "${publish_fixture}" && PATH="${publish_fixture}/bin:${PATH}" GITHUB_REPOSITORY="CodesWhat/portwing" \
				GITHUB_REF_NAME="${PUBLISH_REF:-v9.9.9}" RELEASE_ID="$1" STUB_ID=42 STUB_STATE="${publish_fixture}/state.json" \
				STUB_LOG="${publish_fixture}/log" bash step.sh >/dev/null 2>&1)
		}
		draft_state='{"id":42,"tag_name":"v9.9.9","draft":true}'
		if ! run_publish_step 42 "${draft_state}" ||
			[ "$(jq -r .draft "${publish_fixture}/state.json")" != "false" ] ||
			[ "$(grep -c '^PATCH ' "${publish_fixture}/log")" -ne 1 ]; then
			echo "FAIL: the publish step must PATCH the verified draft by id and succeed" >&2
			failures=$((failures + 1))
		fi
		if ! run_publish_step 42 "${draft_state}" ||
			! grep -qx 'PATCH repos/CodesWhat/portwing/releases/42 draft=false make_latest=false' "${publish_fixture}/log"; then
			echo "FAIL: the publish step must PATCH a stable release with make_latest=false, since promote-latest decides which release is latest" >&2
			failures=$((failures + 1))
		fi
		if ! PUBLISH_REF=v9.9.9-rc.1 run_publish_step 42 '{"id":42,"tag_name":"v9.9.9-rc.1","draft":true}' ||
			! grep -qx 'PATCH repos/CodesWhat/portwing/releases/42 draft=false' "${publish_fixture}/log"; then
			echo "FAIL: the publish step must PATCH a prerelease with draft=false and no make_latest override" >&2
			failures=$((failures + 1))
		fi
		if ! run_publish_step 42 '{"id":42,"tag_name":"v9.9.9","draft":false}' ||
			grep -q '^PATCH ' "${publish_fixture}/log"; then
			echo "FAIL: the publish step must treat an already-published release with the same id and tag as success, without another PATCH" >&2
			failures=$((failures + 1))
		fi
		if run_publish_step 42 '{"id":42,"tag_name":"v9.9.8","draft":true}'; then
			echo "FAIL: the publish step must fail when the verified release id belongs to a different tag" >&2
			failures=$((failures + 1))
		fi
		if run_publish_step "" "${draft_state}"; then
			echo "FAIL: the publish step must fail when verify-native-packages exported no release id" >&2
			failures=$((failures + 1))
		fi
		rm -rf "${publish_fixture}"
	fi
fi

# Each version promotes under its own per-ref group, so a third promotion can
# never displace a waiting one, and the version tag is created and verified
# before the release is published. Run the tag step against the docker stub.
if [ -n "${promote_job}" ]; then
	# shellcheck disable=SC2016 # Asserting the literal text of the workflow.
	require_block_text "${promote_job}" "group: \${{ format('release-promote-{0}', github.ref) }}" \
		"the promote job must group its concurrency per ref for every tag, so distinct versions never evict each other"
	require_block_text "${promote_job}" "cancel-in-progress: false" \
		"the promote job's concurrency group must queue, not cancel, a running promotion"
	promote_order="$(awk '/^      - name: / { sub(/^      - name: /, ""); print }' <<<"${promote_job}" | grep -nxF -e 'Tag the verified version' -e 'Publish the GitHub release' | cut -d: -f2 | tr '\n' '|')"
	if [ "${promote_order}" != "Tag the verified version|Publish the GitHub release|" ]; then
		echo "FAIL: the promote job must create and verify the version tag before it publishes the release (got: ${promote_order})" >&2
		failures=$((failures + 1))
	fi
	tag_run="$(workflow_step_run "${promote_job}" "Tag the verified version")"
	if [ -z "${tag_run}" ]; then
		echo 'FAIL: the promote job must have a "Tag the verified version" step with a run script' >&2
		failures=$((failures + 1))
	else
		tag_fixture="$(mktemp -d)"
		mkdir -p "${tag_fixture}/bin" "${tag_fixture}/state"
		printf '%s\n' "${tag_run}" >"${tag_fixture}/step.sh"
		printf '%s\n' "${docker_stub_body}" >"${tag_fixture}/bin/docker"
		chmod +x "${tag_fixture}/bin/docker"
		tag_digest="sha256:$(printf 'c%.0s' {1..64})"
		# run_tag_step <ref name> [digest]: prints the tags requested. Extra
		# environment (STUB_STORE_DIGEST, STUB_NO_MOVE) comes from the caller.
		run_tag_step() {
			: >"${tag_fixture}/log"
			rm -f "${tag_fixture}/state/"*
			(cd "${tag_fixture}" && PATH="${tag_fixture}/bin:${PATH}" GITHUB_REPOSITORY="CodesWhat/portwing" \
				GITHUB_REF_NAME="$1" DIGEST="${2-${tag_digest}}" STUB_STATE="${tag_fixture}/state" \
				STUB_LOG="${tag_fixture}/log" bash step.sh >/dev/null 2>&1) || return 1
			grep -o -- '--tag [^ ]*' "${tag_fixture}/log" | sed 's#--tag ghcr.io/codeswhat/portwing:##' | tr '\n' ' '
		}
		got="$(run_tag_step v9.9.1 || echo FAILED)"
		if [ "${got}" != "9.9.1 " ]; then
			echo "FAIL: a stable promotion must tag only its version and leave latest to promote-latest (got: ${got})" >&2
			failures=$((failures + 1))
		fi
		got="$(run_tag_step v9.12.0-rc.1 || echo FAILED)"
		if [ "${got}" != "9.12.0-rc.1 " ]; then
			echo "FAIL: a prerelease promotion must tag only its version (got: ${got})" >&2
			failures=$((failures + 1))
		fi
		if STUB_STORE_DIGEST="sha256:$(printf 'd%.0s' {1..64})" run_tag_step v9.9.1 >/dev/null; then
			echo "FAIL: the tag step must fail when the version tag resolves to a different digest" >&2
			failures=$((failures + 1))
		fi
		if STUB_NO_MOVE=1 run_tag_step v9.9.1 >/dev/null; then
			echo "FAIL: the tag step must fail when the version tag does not resolve after imagetools create" >&2
			failures=$((failures + 1))
		fi
		if run_tag_step v9.9.1 "" >/dev/null; then
			echo "FAIL: the tag step must fail when the release job produced no digest" >&2
			failures=$((failures + 1))
		fi
		rm -rf "${tag_fixture}"
	fi
fi

# promote-latest owns GitHub's latest release and the GHCR latest tag. It is
# stable-only, runs under its own coalescing group, and reconciles to the newest
# PUBLISHED stable release no matter which version triggered it, so an evicted
# pending run is harmless and a retry repairs both sides.
latest_job="$(workflow_job_block ".github/workflows/release.yml" "promote-latest")"
if [ -z "${latest_job}" ]; then
	echo "FAIL: release.yml must have a promote-latest job that moves latest after promote" >&2
	failures=$((failures + 1))
else
	require_block_text "${latest_job}" "environment: Production" \
		"the promote-latest job must run in the Production environment"
	require_block_text "${latest_job}" "group: release-latest" \
		"the promote-latest job must serialise every latest move in the release-latest concurrency group"
	require_block_text "${latest_job}" "cancel-in-progress: false" \
		"the promote-latest job's concurrency group must queue, not cancel, a running latest move"
	require_block_text "${latest_job}" "contents: write" \
		"the promote-latest job must be able to update the GitHub release"
	require_block_text "${latest_job}" "packages: write" \
		"the promote-latest job must be able to write the GHCR latest tag"
	require_block_text "${latest_job}" "docker/login-action" \
		"the promote-latest job must log in to GHCR"
	require_block_text "${latest_job}" "egress-policy: block" \
		"the promote-latest job must run under a blocking harden-runner policy"
	if ! grep -Fxq -- "promote" <<<"$(job_needs "${latest_job}")"; then
		echo "FAIL: the promote-latest job must depend on promote" >&2
		failures=$((failures + 1))
	fi
	latest_if="$(awk '
		/^    if:/ { in_if = 1 }
		in_if && !/^    if:/ && /^    [A-Za-z0-9_-]+:/ { exit }
		in_if { print }
	' <<<"${latest_job}" | tr '\n' ' ' | tr -s ' ')"
	require_block_text "${latest_if}" "needs.promote.result == 'success'" \
		"the promote-latest condition must require promote to succeed"
	require_block_text "${latest_if}" "!contains(github.ref_name, '-')" \
		"the promote-latest condition must keep prerelease versions away from latest"

	newest_run="$(workflow_step_run "${latest_job}" "Point GitHub latest at the newest published stable release")"
	image_run="$(workflow_step_run "${latest_job}" "Point the latest image tag at that release")"
	if [ -z "${newest_run}" ] || [ -z "${image_run}" ]; then
		echo "FAIL: the promote-latest job must have the GitHub latest step and the latest image tag step, each with a run script" >&2
		failures=$((failures + 1))
	else
		latest_fixture="$(mktemp -d)"
		mkdir -p "${latest_fixture}/bin" "${latest_fixture}/state"
		printf '%s\n' "${newest_run}" >"${latest_fixture}/newest.sh"
		printf '%s\n' "${image_run}" >"${latest_fixture}/image.sh"
		printf '%s\n' "${docker_stub_body}" >"${latest_fixture}/bin/docker"
		cat >"${latest_fixture}/bin/gh" <<'STUB'
#!/usr/bin/env bash
# `gh api` stub: serves the release list from $STUB_RELEASES. A PATCH with
# make_latest=true records that release's tag as GitHub's latest (unless
# $STUB_IGNORE_PATCH is set); `releases/latest` serves it.
set -euo pipefail
[ "$1" = "api" ] || exit 98
shift
method=GET
path=
patch=
jqexpr=
while [ $# -gt 0 ]; do
	case "$1" in
	--method) method="$2"; shift 2 ;;
	-F | -f) patch="${patch} $2"; shift 2 ;;
	--jq) jqexpr="$2"; shift 2 ;;
	-*) shift ;;
	*) path="$1"; shift ;;
	esac
done
echo "${method} ${path}${patch}" >>"${STUB_LOG}"
case "${method} ${path}" in
"GET repos/CodesWhat/portwing/releases?per_page=100") cat "${STUB_RELEASES}" ;;
"GET repos/CodesWhat/portwing/releases/latest")
	[ -f "${STUB_STATE}/github-latest" ] || exit 1
	printf '{"tag_name":"%s"}\n' "$(cat "${STUB_STATE}/github-latest")" | jq -r "${jqexpr:-.}"
	;;
PATCH*)
	[ -n "${STUB_IGNORE_PATCH:-}" ] || jq -r --arg id "${path##*/}" '.[] | select((.id | tostring) == $id) | .tag_name' "${STUB_RELEASES}" >"${STUB_STATE}/github-latest"
	;;
*) echo "unexpected call ${method} ${path}" >&2; exit 97 ;;
esac
STUB
		chmod +x "${latest_fixture}/bin/gh" "${latest_fixture}/bin/docker"
		# run_newest_step <triggering ref> <releases json>: output file has the step's outputs.
		run_newest_step() {
			printf '%s\n' "$2" >"${latest_fixture}/releases.json"
			: >"${latest_fixture}/log"
			: >"${latest_fixture}/out"
			rm -f "${latest_fixture}/state/"*
			(cd "${latest_fixture}" && PATH="${latest_fixture}/bin:${PATH}" GITHUB_REPOSITORY="CodesWhat/portwing" \
				GITHUB_REF_NAME="$1" STUB_RELEASES="${latest_fixture}/releases.json" STUB_STATE="${latest_fixture}/state" \
				STUB_LOG="${latest_fixture}/log" GITHUB_OUTPUT="${latest_fixture}/out" bash newest.sh >/dev/null 2>&1)
		}
		# A newer draft that never verified, an older published stable, a newer
		# prerelease and a stable line published out of order.
		rel_draft='{"id":50,"tag_name":"v9.10.1","draft":true,"prerelease":false}'
		rel_old='{"id":10,"tag_name":"v9.9.0","draft":false,"prerelease":false}'
		rel_patch='{"id":42,"tag_name":"v9.9.9","draft":false,"prerelease":false}'
		rel_rc='{"id":60,"tag_name":"v9.11.0-rc.1","draft":false,"prerelease":true}'
		rel_newer='{"id":43,"tag_name":"v9.10.0","draft":false,"prerelease":false}'
		if ! run_newest_step v9.9.9 "[${rel_draft},${rel_rc},${rel_patch},${rel_old}]" ||
			! grep -qx 'PATCH repos/CodesWhat/portwing/releases/42 make_latest=true' "${latest_fixture}/log" ||
			grep -q 'releases/50\|releases/60\|releases/10 ' "${latest_fixture}/log" ||
			[ "$(cat "${latest_fixture}/out")" != "version=9.9.9" ]; then
			echo "FAIL: promote-latest must reconcile to the newest published stable release, ignoring drafts and prereleases (an abandoned newer draft must not keep a verified patch off latest)" >&2
			failures=$((failures + 1))
		fi
		if ! run_newest_step v9.9.0 "[${rel_old},${rel_newer},${rel_patch}]" ||
			! grep -qx 'PATCH repos/CodesWhat/portwing/releases/43 make_latest=true' "${latest_fixture}/log" ||
			[ "$(cat "${latest_fixture}/out")" != "version=9.10.0" ]; then
			echo "FAIL: promote-latest must pick the highest published stable version, whichever version triggered the run" >&2
			failures=$((failures + 1))
		fi
		if run_newest_step v9.9.9 "[${rel_draft},${rel_rc}]"; then
			echo "FAIL: promote-latest must fail when no published stable release exists" >&2
			failures=$((failures + 1))
		fi
		if STUB_IGNORE_PATCH=1 run_newest_step v9.9.9 "[${rel_patch}]"; then
			echo "FAIL: promote-latest must fail when GitHub's latest release is not the one it just selected" >&2
			failures=$((failures + 1))
		fi
		# run_image_step <version> [version digest to preload]: prints the tags requested.
		run_image_step() {
			: >"${latest_fixture}/log"
			rm -f "${latest_fixture}/state/"*
			[ -z "${2:-}" ] || printf '%s' "$2" >"${latest_fixture}/state/$1"
			(cd "${latest_fixture}" && PATH="${latest_fixture}/bin:${PATH}" VERSION="$1" \
				STUB_STATE="${latest_fixture}/state" STUB_LOG="${latest_fixture}/log" bash image.sh >/dev/null 2>&1) || return 1
			cat "${latest_fixture}/log"
		}
		latest_digest="sha256:$(printf 'e%.0s' {1..64})"
		got="$(run_image_step 9.9.9 "${latest_digest}" || echo FAILED)"
		if [ "${got}" != "--tag ghcr.io/codeswhat/portwing:latest ghcr.io/codeswhat/portwing@${latest_digest}" ]; then
			echo "FAIL: promote-latest must copy the newest version's digest to the latest tag (got: ${got})" >&2
			failures=$((failures + 1))
		fi
		if run_image_step 9.9.9 "" >/dev/null; then
			echo "FAIL: promote-latest must fail when the newest version's image tag does not resolve" >&2
			failures=$((failures + 1))
		fi
		if STUB_NO_MOVE=1 run_image_step 9.9.9 "${latest_digest}" >/dev/null; then
			echo "FAIL: promote-latest must fail when the latest tag does not resolve after imagetools create" >&2
			failures=$((failures + 1))
		fi
		if STUB_STORE_DIGEST="sha256:$(printf 'f%.0s' {1..64})" run_image_step 9.9.9 "${latest_digest}" >/dev/null; then
			echo "FAIL: promote-latest must fail when the latest tag resolves to a different digest" >&2
			failures=$((failures + 1))
		fi
		if run_image_step "9.9.9-rc.1" "${latest_digest}" >/dev/null; then
			echo "FAIL: promote-latest must refuse a prerelease version for latest" >&2
			failures=$((failures + 1))
		fi
		rm -rf "${latest_fixture}"
	fi
fi

# The native-package check must see all six packages and their six bundles
# before it verifies anything. Run the download step against a gh stub that
# serves a draft with a configurable asset list.
native_job="$(workflow_job_block ".github/workflows/release.yml" "verify-native-packages")"
native_run="$(workflow_step_run "${native_job}" "Download native packages and signatures")"
if [ -z "${native_run}" ]; then
	echo 'FAIL: verify-native-packages must have a "Download native packages and signatures" step with a run script' >&2
	failures=$((failures + 1))
else
	native_fixture="$(mktemp -d)"
	mkdir -p "${native_fixture}/bin"
	printf '%s\n' "${native_run}" >"${native_fixture}/step.sh"
	cat >"${native_fixture}/bin/gh" <<'STUB'
#!/usr/bin/env bash
# `gh api` stub: one draft release (id 42) whose asset names come from $STUB_ASSETS.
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
	release="$(jq -Rn '[inputs | select(length > 0)] | to_entries | {id: 42, assets: map({id: (.key + 100), name: .value})}' <"${STUB_ASSETS}")"
	if [ -n "${expr}" ]; then jq -r "${expr}" <<<"${release}"; else echo "${release}"; fi ;;
*"/releases/assets/"*) echo "asset ${path##*/}" ;;
*) exit 97 ;;
esac
STUB
	chmod +x "${native_fixture}/bin/gh"
	# run_native_step <names to omit, space separated> [<extra asset names>]:
	# serves the full asset list minus the omitted names, plus the extras.
	run_native_step() {
		local omit=" $1 " format arch name extra
		: >"${native_fixture}/assets"
		for format in deb rpm; do
			for arch in amd64 arm64 armv7; do
				for name in "portwing_9.9.9_linux_${arch}.${format}" "portwing_9.9.9_linux_${arch}.${format}.bundle"; do
					case "${omit}" in *" ${name} "*) continue ;; esac
					echo "${name}" >>"${native_fixture}/assets"
				done
			done
		done
		for name in checksums.txt checksums.txt.bundle install-package.sh; do
			case "${omit}" in *" ${name} "*) continue ;; esac
			echo "${name}" >>"${native_fixture}/assets"
		done
		case "${omit}" in *" install-package.sh.bundle "*) ;; *) echo "install-package.sh.bundle" >>"${native_fixture}/assets" ;; esac
		for extra in ${2:-}; do echo "${extra}" >>"${native_fixture}/assets"; done
		rm -rf "${native_fixture}/packages"
		: >"${native_fixture}/out"
		(cd "${native_fixture}" && PATH="${native_fixture}/bin:${PATH}" GITHUB_REPOSITORY="CodesWhat/portwing" \
			GITHUB_REF_NAME="v9.9.9" GITHUB_OUTPUT="${native_fixture}/out" STUB_ASSETS="${native_fixture}/assets" \
			bash step.sh >/dev/null 2>&1)
	}
	if ! run_native_step "" ||
		[ "$(find "${native_fixture}/packages" -type f | wc -l | tr -d ' ')" -ne 16 ] ||
		[ ! -s "${native_fixture}/packages/install-package.sh" ] ||
		[ ! -s "${native_fixture}/packages/checksums.txt" ] ||
		[ ! -s "${native_fixture}/packages/checksums.txt.bundle" ] ||
		[ "$(cat "${native_fixture}/out")" != "release-id=42" ]; then
		echo "FAIL: the native-package download must fetch all twelve packages and bundles, the install script and its bundle, and checksums.txt and its bundle, and export the release id" >&2
		failures=$((failures + 1))
	fi
	if run_native_step "portwing_9.9.9_linux_arm64.deb"; then
		echo "FAIL: the native-package download must fail when the arm64 deb is missing" >&2
		failures=$((failures + 1))
	fi
	if run_native_step "portwing_9.9.9_linux_armv7.rpm.bundle"; then
		echo "FAIL: the native-package download must fail when a package's .bundle is missing" >&2
		failures=$((failures + 1))
	fi
	if run_native_step "install-package.sh.bundle"; then
		echo "FAIL: the native-package download must fail when the install script's .bundle is missing" >&2
		failures=$((failures + 1))
	fi
	for required_asset in install-package.sh checksums.txt checksums.txt.bundle; do
		if run_native_step "${required_asset}"; then
			echo "FAIL: the native-package download must fail when ${required_asset} is missing from the draft" >&2
			failures=$((failures + 1))
		fi
	done
	for extra_asset in portwing_9.9.9_linux_riscv64.deb extra.rpm portwing_9.9.9_linux_ppc64le.rpm.bundle portwing_9.9.9_linux_amd64.apk unrelated.bundle; do
		if run_native_step "" "${extra_asset}"; then
			echo "FAIL: the native-package download must fail when the draft carries an extra package or bundle asset (${extra_asset})" >&2
			failures=$((failures + 1))
		fi
	done
	if ! run_native_step "" "portwing_9.9.9_linux_amd64.tar.gz portwing_9.9.9_linux_amd64.tar.gz.cyclonedx.json checksums.txt.sigstore.json"; then
		echo "FAIL: the native-package download must ignore archives, SBOMs and the checksum signatures" >&2
		failures=$((failures + 1))
	fi
	rm -rf "${native_fixture}"
fi

# The installer is what users run, so the gate must verify it and run it. The
# verify step runs against a cosign stub that records its calls: the script and
# checksums.txt must each be checked against their own bundle with the exact
# tag-pinned signer, and a cosign failure must fail the step.
installer_verify_run="$(workflow_step_run "${native_job}" "Verify install script and checksums signatures")"
if [ -z "${installer_verify_run}" ]; then
	echo 'FAIL: verify-native-packages must have a "Verify install script and checksums signatures" step with a run script' >&2
	failures=$((failures + 1))
else
	installer_fixture="$(mktemp -d)"
	mkdir -p "${installer_fixture}/bin" "${installer_fixture}/packages"
	printf '%s\n' "${installer_verify_run}" >"${installer_fixture}/step.sh"
	# shellcheck disable=SC2016 # The stub body is written literally; it expands when it runs.
	printf '#!/bin/sh\necho "$*" >>"${COSIGN_LOG}"\n[ -z "${COSIGN_FAIL:-}" ]\n' >"${installer_fixture}/bin/cosign"
	chmod +x "${installer_fixture}/bin/cosign"
	# The step runs sha256sum on the Linux runner; macOS hosts only have shasum.
	if ! command -v sha256sum >/dev/null 2>&1; then
		printf '#!/bin/sh\nexec shasum -a 256 "$@"\n' >"${installer_fixture}/bin/sha256sum"
		chmod +x "${installer_fixture}/bin/sha256sum"
	fi
	printf '#!/bin/sh\necho "echo hi"\n' >"${installer_fixture}/packages/install-package.sh"
	installer_hash="$(shasum -a 256 "${installer_fixture}/packages/install-package.sh" | cut -d' ' -f1)"
	printf '%s  install-package.sh\n' "${installer_hash}" >"${installer_fixture}/packages/checksums.txt"
	run_installer_verify() {
		: >"${installer_fixture}/cosign.log"
		(cd "${installer_fixture}" && PATH="${installer_fixture}/bin:${PATH}" GITHUB_REF_NAME="v9.9.9" \
			COSIGN_LOG="${installer_fixture}/cosign.log" COSIGN_FAIL="${1:-}" bash step.sh >/dev/null 2>&1)
	}
	if ! run_installer_verify; then
		echo "FAIL: the install script verification must pass when cosign and the checksum line both pass" >&2
		failures=$((failures + 1))
	fi
	for verified_file in install-package.sh checksums.txt; do
		if ! grep -Fq -- "--bundle=packages/${verified_file}.bundle packages/${verified_file}" "${installer_fixture}/cosign.log" ||
			! grep -Fq -- "release.yml@refs/tags/v9.9.9" "${installer_fixture}/cosign.log"; then
			echo "FAIL: the install script verification must run cosign verify-blob on ${verified_file} with its bundle and the tag-pinned signer" >&2
			failures=$((failures + 1))
		fi
	done
	if run_installer_verify 1; then
		echo "FAIL: the install script verification must fail when cosign rejects a signature" >&2
		failures=$((failures + 1))
	fi
	printf '%s  install-package.sh\n' "$(printf 'a%.0s' {1..64})" >"${installer_fixture}/packages/checksums.txt"
	if run_installer_verify; then
		echo "FAIL: the install script verification must fail when checksums.txt has the wrong hash for install-package.sh" >&2
		failures=$((failures + 1))
	fi
	printf '%s  other-file\n' "${installer_hash}" >"${installer_fixture}/packages/checksums.txt"
	if run_installer_verify; then
		echo "FAIL: the install script verification must fail when checksums.txt does not list install-package.sh" >&2
		failures=$((failures + 1))
	fi
	rm -rf "${installer_fixture}"
fi

# The verified installer then runs in the same digest-pinned images as the
# direct package installs, with the verified script and packages mounted.
for installer_step in "Verify installer deb install" "Verify installer rpm install"; do
	installer_run="$(workflow_step_run "${native_job}" "${installer_step}")"
	if [ -z "${installer_run}" ]; then
		echo "FAIL: verify-native-packages must have a \"${installer_step}\" step with a run script" >&2
		failures=$((failures + 1))
		continue
	fi
	require_block_text "${installer_run}" "sh /installer/install-package.sh --from-dir /packages --skip-signature" \
		"${installer_step} must run the downloaded installer against the draft's packages"
	require_block_text "${installer_run}" "packages/install-package.sh:/installer/install-package.sh:ro" \
		"${installer_step} must mount the signature-verified script read-only"
	require_block_text "${installer_run}" "Checksum verified for portwing_" \
		"${installer_step} must assert the installer checked the package checksum"
	require_block_text "${installer_run}" "@sha256:" \
		"${installer_step} must use a digest-pinned image"
done

# `needs` alone does not stop promote: with !cancelled() in `if`, a job runs
# after a failed need unless the condition names that need's success. Every
# required result must be checked there, and the one tolerated skip is
# verify-published on a non-public repository.
if [ -n "${promote_job}" ]; then
	promote_if="$(awk '
		/^    if:/ { in_if = 1 }
		in_if && !/^    if:/ && /^    [A-Za-z0-9_-]+:/ { exit }
		in_if { print }
	' <<<"${promote_job}" | tr '\n' ' ' | tr -s ' ')"
	require_block_text "${promote_if}" '!cancelled()' \
		"the promote condition must keep !cancelled() so a cancelled run never publishes"
	for required_result in release grype-published-image verify-native-packages verify-published; do
		require_block_text "${promote_if}" "needs.${required_result}.result == 'success'" \
			"the promote condition must require needs.${required_result}.result == 'success' (needs alone does not stop promote after a failed scan)"
	done
	require_block_text "${promote_if}" "(needs.verify-published.result == 'skipped' && github.event.repository.visibility != 'public')" \
		"the promote condition must keep the private-repository skip exception, limited to verify-published on a non-public repository"
	skip_count="$(grep -o "== 'skipped'" <<<"${promote_if}" | grep -c . || true)"
	alternative_count="$(grep -o '||' <<<"${promote_if}" | grep -c . || true)"
	if [ "${skip_count}" -ne 1 ] || [ "${alternative_count}" -ne 1 ]; then
		echo "FAIL: the promote condition's skip exception must stay specific to verify-published (found ${skip_count} skipped checks and ${alternative_count} alternatives, want 1 and 1)" >&2
		failures=$((failures + 1))
	fi
fi

# release.yml must also not trigger an earlier job on promote's output, which
# would be a cycle and a way to publish before verifying.
release_job_block="$(workflow_job_block ".github/workflows/release.yml" "release")"
# shellcheck disable=SC2016 # Asserting the literal text of the workflow.
require_block_text "${release_job_block}" 'digest: ${{ steps.manifest-digest.outputs.digest }}' \
	"the release job must expose the pushed manifest digest as a job output"

# The digest comes from GoReleaser's dist/artifacts.json, never from re-resolving
# the mutable staging tag after the push: a tag moved by another writer would get
# genuine build provenance for the substituted image.
require_block_text "${release_job_block}" "dist/artifacts.json" \
	"the release job must take the image digest from GoReleaser's dist/artifacts.json"
if active_release_job="$(grep -vE '^[[:space:]]*#' <<<"${release_job_block}")" &&
	grep -Eq 'imagetools[[:space:]]+inspect|docker[[:space:]]+(manifest|pull)' <<<"${active_release_job}"; then
	echo "FAIL: the release job must not re-resolve the image from the registry; read the digest from dist/artifacts.json" >&2
	failures=$((failures + 1))
fi

# Run the digest step against fixture artifacts.json files, with a docker stub
# that fails if the step reaches for the registry at all.
digest_step_run="$(workflow_step_run "${release_job_block}" "Read container manifest digest")"
if [ -z "${digest_step_run}" ]; then
	echo "FAIL: the release job must have a "Read container manifest digest" step with a run script" >&2
	failures=$((failures + 1))
else
	digest_fixture="$(mktemp -d)"
	mkdir -p "${digest_fixture}/dist" "${digest_fixture}/bin"
	printf '#!/bin/sh\necho "docker must not be called" >&2\nexit 99\n' >"${digest_fixture}/bin/docker"
	chmod +x "${digest_fixture}/bin/docker"
	printf '%s\n' "${digest_step_run}" >"${digest_fixture}/step.sh"
	good_digest="sha256:$(printf 'a%.0s' {1..64})"
	other_digest="sha256:$(printf 'b%.0s' {1..64})"
	# run_digest_step <artifacts.json body>: prints the step's exit status and output.
	run_digest_step() {
		printf '%s\n' "$1" >"${digest_fixture}/dist/artifacts.json"
		: >"${digest_fixture}/out"
		(cd "${digest_fixture}" && PATH="${digest_fixture}/bin:${PATH}" GITHUB_REF_NAME="v9.9.9" \
			GITHUB_OUTPUT="${digest_fixture}/out" bash step.sh >/dev/null 2>&1)
	}
	staging_image="ghcr.io/codeswhat/portwing:staging-9.9.9"
	if ! run_digest_step "[{\"type\":\"Docker Image\",\"name\":\"ghcr.io/codeswhat/portwing:staging-0.0.1\",\"extra\":{\"Digest\":\"${other_digest}\"}},{\"type\":\"Docker Image\",\"name\":\"${staging_image}\",\"extra\":{\"Digest\":\"${good_digest}\"}}]" ||
		[ "$(cat "${digest_fixture}/out")" != "digest=${good_digest}" ]; then
		echo "FAIL: the manifest-digest step must output the artifacts.json digest of the matching staging image" >&2
		failures=$((failures + 1))
	fi
	if run_digest_step "[{\"type\":\"Docker Image\",\"name\":\"${staging_image}\",\"extra\":{\"Digest\":\"${good_digest}\"}},{\"type\":\"Docker Image\",\"name\":\"${staging_image}\",\"extra\":{\"Digest\":\"${other_digest}\"}}]"; then
		echo "FAIL: the manifest-digest step must fail when artifacts.json records two different digests for the staging image" >&2
		failures=$((failures + 1))
	fi
	if run_digest_step "[{\"type\":\"Docker Image\",\"name\":\"ghcr.io/codeswhat/portwing:staging-0.0.1\",\"extra\":{\"Digest\":\"${good_digest}\"}}]"; then
		echo "FAIL: the manifest-digest step must fail when artifacts.json has no digest for the staging image" >&2
		failures=$((failures + 1))
	fi
	if run_digest_step "[{\"type\":\"Docker Image\",\"name\":\"${staging_image}\",\"extra\":{\"Digest\":\"not-a-digest\"}}]"; then
		echo "FAIL: the manifest-digest step must fail on a malformed digest" >&2
		failures=$((failures + 1))
	fi
	rm -rf "${digest_fixture}"
fi

# No job except promote and promote-latest may touch a public image tag. Comment lines are ignored
# so explanations can name the tags.
while IFS= read -r job; do
	[ -n "${job}" ] || continue
	[ "${job}" = "promote" ] && continue
	[ "${job}" = "promote-latest" ] && continue
	job_text="$(workflow_job_block ".github/workflows/release.yml" "${job}" | grep -vE '^[[:space:]]*#' || true)"
	public_tag_refs="$(grep -oE 'ghcr\.io/codeswhat/portwing:[^[:space:]"]*' <<<"${job_text}" | grep -vE '^ghcr\.io/codeswhat/portwing:staging-' || true)"
	if [ -n "${public_tag_refs}" ]; then
		echo "FAIL: job ${job} must not resolve or pull a public image tag before promote; use the release job's digest output (found: ${public_tag_refs//$'\n'/, })" >&2
		failures=$((failures + 1))
	fi
	if grep -qE '(^|[^[:alnum:]_-])latest([^[:alnum:]_-]|$)' <<<"${job_text}"; then
		echo "FAIL: job ${job} must not mention the latest tag; only promote-latest moves it" >&2
		failures=$((failures + 1))
	fi
done <<<"${release_jobs}"

# The star chart is the hosted Star History embed (api.star-history.com/chart),
# anonymous, so there is no credential to manage and nothing to refresh. The
# warpchart.dev rejection stays: it was the prescribed replacement for three
# days and is retired org-wide, and a stale registry read could reinstate it.
reject_text_ci "README.md" "warpchart.dev" \
	"the README must not embed warpchart.dev; it was the prescribed replacement for three days and is retired org-wide"

star_section="$(awk '
	/id="star-history"/ { collecting = 1 }
	collecting { print; if ($0 == "---") exit }
' README.md)"
if [ -z "${star_section}" ]; then
	echo 'FAIL: the README must keep the star-history section (no id="star-history" heading found in README.md)' >&2
	failures=$((failures + 1))
fi
# One <picture> carrying a dark <source>, a light <source> and an <img> fallback,
# all on the hosted chart endpoint for this repository. Flattened to one line so
# the check survives reformatting; a <source> outside a <picture> is inert.
star_flat="$(printf '%s\n' "${star_section}" | tr '\n' ' ')"
picture_block="$(printf '%s\n' "${star_flat}" | sed -n 's/.*<picture>\(.*\)<\/picture>.*/\1/p')"
if [ -z "${picture_block}" ]; then
	echo "FAIL: the star-history section must wrap the chart in a <picture> element" >&2
	failures=$((failures + 1))
fi
chart_url='https://api\.star-history\.com/chart\?repos=CodesWhat/portwing&type=date&legend=top-left'
dark_source_pattern="<source[^>]*[[:space:]]media=\"\(prefers-color-scheme:[[:space:]]*dark\)\"[^>]*[[:space:]]srcset=\"${chart_url}&theme=dark\""
light_source_pattern="<source[^>]*[[:space:]]media=\"\(prefers-color-scheme:[[:space:]]*light\)\"[^>]*[[:space:]]srcset=\"${chart_url}\""
img_pattern="<img([[:space:]][^>]*)?[[:space:]]src=\"${chart_url}\""
if ! grep -Eq "${dark_source_pattern}" <<<"${picture_block}"; then
	echo "FAIL: the star-history <picture> needs a dark <source> (media prefers-color-scheme: dark) whose srcset is the api.star-history.com/chart URL for CodesWhat/portwing with theme=dark" >&2
	failures=$((failures + 1))
fi
if ! grep -Eq "${light_source_pattern}" <<<"${picture_block}"; then
	echo "FAIL: the star-history <picture> needs a light <source> (media prefers-color-scheme: light) whose srcset is the api.star-history.com/chart URL for CodesWhat/portwing" >&2
	failures=$((failures + 1))
fi
if ! grep -Eq "${img_pattern}" <<<"${picture_block}"; then
	echo "FAIL: the star-history <picture> needs an <img> whose src is the api.star-history.com/chart URL for CodesWhat/portwing" >&2
	failures=$((failures + 1))
fi
if ! grep -Eq '<a[[:space:]][^>]*href="https://www\.star-history\.com/\?repos=CodesWhat%2Fportwing[^"]*"' <<<"${star_flat}"; then
	echo "FAIL: the star-history chart must link to its star-history.com chart page" >&2
	failures=$((failures + 1))
fi
# A chart snippet generated for a private or authenticated setup carries a sealed
# or raw credential parameter; the anonymous form needs none, and a README is
# public. Matched on the parameter names rather than any one value.
if grep -Eiq '(sealed_token|[?&](access_)?token|github_pat_|ghp_|gho_)' <<<"${star_section}"; then
	echo "FAIL: the star-history section must not carry a credential parameter (the anonymous /chart URL needs none)" >&2
	failures=$((failures + 1))
fi

require_file "docs/content/docs/current/installation.mdx" "the documentation site must include native installation guidance"
require_file "NOTICE" "project identity must live outside the standard license text"
require_first_line "LICENSE" "MIT License" "LICENSE must begin with the standard MIT text"
require_text "LICENSE" "Copyright (c) 2026 CodesWhat" "LICENSE must carry the project copyright line"
require_sha256 "LICENSE" "6b374071d23cf6dd8f5272eba9afdec6271b1cf39f36dd23315426e07a73cf9c" "LICENSE must match the standard MIT text with the project copyright line byte for byte"
reject_text "LICENSE" "GNU AFFERO GENERAL PUBLIC LICENSE" "LICENSE must not carry the retired AGPL-3.0 text"
if [ -f "NOTICE" ]; then
	require_text "NOTICE" "Portwing - Lightweight Remote Docker Agent" "NOTICE must preserve the project identity"
	require_text "NOTICE" "Copyright (c) 2026 CodesWhat" "NOTICE must preserve the project copyright"
fi
if [ -f "docs/content/docs/current/installation.mdx" ]; then
	reject_text "docs/content/docs/current/installation.mdx" "brew install --cask" "Homebrew installation must not be documented"
	require_text "docs/content/docs/current/installation.mdx" "apt install" "deb installation must be documented"
	require_text "docs/content/docs/current/installation.mdx" "rpm --install" "rpm installation must be documented"
	require_text "docs/content/docs/current/installation.mdx" "Upgrade" "package upgrades must be documented"
	require_text "docs/content/docs/current/installation.mdx" "Uninstall" "package removal must be documented"
	require_text "docs/content/docs/current/installation.mdx" "portwing.service" "service expectations must be documented"
	require_text "docs/content/docs/current/installation.mdx" "checksums.txt" "artifact verification must be linked to package installation"
	require_verify_before_install "docs/content/docs/current/installation.mdx" '(apt install|rpm --install|rpm --upgrade)[[:space:]]+"?\./'
fi

reject_text "README.md" "brew install --cask" "the repository landing page must not advertise Homebrew installation"
require_text "README.md" "/docs/installation" "the repository landing page must link the full package guide"
# shellcheck disable=SC2016 # The documented shell command expands VERSION.
require_text "docs/content/docs/current/verification.mdx" 'release.yml@refs/tags/v${VERSION}' "public verification instructions must bind signatures to the selected tag"
reject_text "RELEASING.md" "HOMEBREW_TAP_TOKEN" "maintainer release docs must not name the retired tap publishing credential"
require_text "RELEASING.md" "verify-native-packages" "maintainer release docs must describe the native package gate"
reject_text "website/src/components/get-started.tsx" "codeswhat/tap/portwing" "the website must not advertise the Homebrew cask"
require_text "website/src/components/get-started.tsx" "apt install ./portwing_" "the website must advertise the deb package"
require_verify_first "README.md"
# shellcheck disable=SC2016 # The template placeholder is matched literally.
require_verify_first "website/src/components/get-started.tsx" '${SITE_CONFIG.version}'

# CI's config check and snapshot builds must run the GoReleaser that
# release.yml releases with, so every one of them names the same version.
goreleaser_action_versions() {
	active_lines "$1" | awk '
		/uses:[[:space:]]*["\047]?goreleaser\/goreleaser-action@/ { if (step) print "unpinned"; step = 1; next }
		step && /^[[:space:]]*-[[:space:]]/ { print "unpinned"; step = 0 }
		step && $1 == "version:" { gsub(/["\047]/, "", $2); print $2; step = 0 }
		END { if (step) print "unpinned" }
	'
}
release_goreleaser_versions="$(goreleaser_action_versions ".github/workflows/release.yml")"
ci_goreleaser_versions="$(goreleaser_action_versions ".github/workflows/ci-verify.yml")"
check_goreleaser_versions="$(
	active_lines "scripts/ci/go-release-check.sh" |
		sed -n 's|.*goreleaser/goreleaser/v2@\([^[:space:]]*\).*|\1|p'
)"
all_goreleaser_versions="$(printf '%s\n' "${release_goreleaser_versions}" "${ci_goreleaser_versions}" "${check_goreleaser_versions}" | sort -u)"
if [ -z "${release_goreleaser_versions}" ] || [ -z "${ci_goreleaser_versions}" ] || [ -z "${check_goreleaser_versions}" ] ||
	! [[ ${all_goreleaser_versions} =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
	echo "FAIL: GoReleaser versions must match in release.yml, ci-verify.yml and go-release-check.sh (found: ${all_goreleaser_versions//$'\n'/ })" >&2
	failures=$((failures + 1))
fi

require_text "scripts/ci/go-release-check.sh" "bash scripts/package-release-config-test.sh" "CI release adapter must enforce the package release contract"
require_text "scripts/ci/go-release-check.sh" "bash scripts/install-config-permissions-test.sh" "CI release adapter must enforce installer config permissions"
require_text "scripts/ci/go-release-check.sh" "bash scripts/standard-mode-bind-config-test.sh" "CI release adapter must enforce safe standard-mode publication"

required_ci_contexts=(
	"Go CI / Build & Test"
	"Go CI / Lint"
	"Go CI / Govulncheck"
	"Go CI / Workflow Security"
	"Go CI / Commit Message"
	"Go CI / GoReleaser Config"
	"Go CI / Qlty Check"
	"Security: Secrets"
	"Dependency Review"
	"CodeQL Analysis"
	"Security: Gosec SAST"
	"Security: Grype Dependency Scan (Go + npm)"
	"Release Contract"
	"Website Browser Checks"
)

for context in "${required_ci_contexts[@]}"; do
	require_text "scripts/apply-branch-protection.sh" "\"context\": \"${context}\"" "branch protection must require the reusable context ${context}"
done

retired_ci_contexts=(
	"🏗️ Build & Test"
	"🧹 Lint"
	"🔍 Govulncheck"
	"🔒 Workflow Security"
	"💬 Commit Message"
	"📦 GoReleaser Config"
)

for context in "${retired_ci_contexts[@]}"; do
	reject_text ".github/workflows/ci-verify.yml" "name: \"${context}\"" "workflow must not report the retired CI context ${context}"
	reject_text "scripts/apply-branch-protection.sh" "\"context\": \"${context}\"" "branch protection must not require the retired CI context ${context}"
done

# The X1 canary promoted; branch protection now requires only the reusable
# "Go CI / ..." contexts, so the plain-name bridge jobs that mirrored them
# were removed from the workflow, and the branch-protection IaC now targets
# the reusable contexts directly. Reject reintroduction of the retired
# plain-name contexts in both places.
retired_x1_bridge_contexts=(
	"Build & Test"
	"Lint"
	"Govulncheck"
	"Workflow Security"
	"Commit Message"
	"GoReleaser Config"
)

for context in "${retired_x1_bridge_contexts[@]}"; do
	reject_text ".github/workflows/ci-verify.yml" "name: \"${context}\"" "workflow must not reintroduce the retired X1 bridge context ${context}"
	reject_text "scripts/apply-branch-protection.sh" "\"context\": \"${context}\"" "branch protection must not reintroduce the retired X1 bridge context ${context}"
done

# The emoji-prefixed job names retired when CI converged on the house
# no-emoji standard. Renaming a job renames its check-run context, so
# reintroducing one of these silently stops producing a context the ruleset
# still requires, and every PR hangs waiting for a status that never arrives.
retired_emoji_ci_contexts=(
	"🔑 Security: Secrets"
	"📦 Dependency Review"
	"🔍 CodeQL Analysis"
	"🔐 Security: Gosec SAST"
	"📦 Security: Grype Dependency Scan (Go + npm)"
)

for context in "${retired_emoji_ci_contexts[@]}"; do
	reject_text ".github/workflows/ci-verify.yml" "name: \"${context}\"" "workflow must not report the retired emoji CI context ${context}"
	reject_text ".github/workflows/security-grype.yml" "name: \"${context}\"" "workflow must not report the retired emoji CI context ${context}"
	reject_text "scripts/apply-branch-protection.sh" "\"context\": \"${context}\"" "branch protection must not require the retired emoji CI context ${context}"
done

# govulncheck has exactly one gate: the required "Go CI / Govulncheck"
# context, which runs it at v1.7.0 via scripts/ci/go-govulncheck.sh. A second
# copy used to live in security-grype.yml pinned to v1.2.0 - an older tool on
# a non-required check, gating the same property twice. Reject its return.
reject_text ".github/workflows/security-grype.yml" "golang.org/x/vuln/cmd/govulncheck" \
	"security-grype.yml must not reintroduce a duplicate govulncheck gate (Go CI / Govulncheck is the required one)"

# The source-level half of the scanner-exclusion check must stay on a job that
# actually runs on pull requests. grype-image also calls the script, but with
# path arguments and under `if: github.event_name != 'pull_request'`, so it
# always skips on PRs. When the duplicate govulncheck job was retired this
# check moved to grype-deps; if it ever leaves, PRs silently stop verifying
# that the scoped Grype suppressions are not actually imported.
require_text ".github/workflows/security-grype.yml" "./scripts/verify-scanner-exclusions.sh" \
	"security-grype.yml must run the source-level scanner-exclusion check"
grype_deps_exclusion="$(
	perl -0777 -ne 'print "ok" if /^  grype-deps:.*?verify-scanner-exclusions\.sh/ms' \
		.github/workflows/security-grype.yml
)"
if [ -z "$grype_deps_exclusion" ]; then
	echo "FAIL: the scanner-exclusion check must live in the grype-deps job, which runs on pull requests" >&2
	failures=$((failures + 1))
fi

# Every image's Compose binary must match the recipe's dependency pin.
require_text "scripts/ci/verify-compose-containerd.sh" "go version -m" \
	"the Compose containerd check must read the module version from the binary's build info"
grype_image_block="$(awk '/^  grype-image:/ { in_job = 1; next } in_job && /^  [^[:space:]]/ { in_job = 0 } in_job { print }' \
	.github/workflows/security-grype.yml)"
compose_check_step="$(awk '
	/^      - name: / { in_step = ($0 ~ /Verify Compose embeds (the pinned containerd|patched compression dependency)/) }
	in_step { print }
' <<<"${grype_image_block}")"
compose_check_lines="$(awk '{ sub(/^[[:space:]]*/, ""); print }' <<<"${compose_check_step}")"
# shellcheck disable=SC2016 # Asserting the literal text of the workflow.
for expected_text in \
	'COMPOSE_DOCKERFILE: ${{ matrix.dockerfile }}' \
	'GOTOOLCHAIN: local' \
	'run: ./scripts/ci/verify-compose-containerd.sh /tmp/docker-compose "${COMPOSE_DOCKERFILE}"' \
	'run: ./scripts/ci/verify-compose-containerd.sh /tmp/docker-compose "${COMPOSE_DOCKERFILE}" github.com/klauspost/compress'; do
	if ! grep -Fxq -- "${expected_text}" <<<"${compose_check_lines}"; then
		echo "FAIL: security-grype.yml grype-image must verify the Compose containerd version (step is missing: ${expected_text})" >&2
		failures=$((failures + 1))
	fi
done

if grep -Eq '^[[:space:]]+if:' <<<"${compose_check_step}"; then
	echo "FAIL: Compose dependency verification must run on every source image platform" >&2
	failures=$((failures + 1))
fi
for image_platform in linux/amd64 linux/arm64 linux/arm/v7; do
	if ! grep -Fq "platform: ${image_platform}" <<<"${grype_image_block}"; then
		echo "FAIL: source image scan must include ${image_platform}" >&2
		failures=$((failures + 1))
	fi
done

# The check's own test runs nowhere unless something invokes it, so the
# Release Contract job and its local hook must keep doing so.
require_text ".github/workflows/ci-verify.yml" "run: bash scripts/compose-containerd-version-test.sh" \
	"the Release Contract job must run the Compose containerd check test"
require_text "lefthook.yml" "run: bash scripts/compose-containerd-version-test.sh" \
	"the pre-push hooks must run the Compose containerd check test"

# gosec runs with -no-fail on purpose (it has no severity cutoff and would
# otherwise fail on LOW-severity heuristics like G104). That makes the explicit
# severity-gate step the only thing standing between the required
# "Security: Gosec SAST" context and a permanent green. Delete the step while
# leaving -no-fail and the check silently becomes report-only, which is worse
# than not requiring it at all, because the ruleset still claims it gates.
require_text ".github/workflows/security-grype.yml" "args: -no-fail -fmt sarif -out gosec-results.sarif ./..." \
	"gosec must keep -no-fail; the severity-gate step decides the outcome, not gosec's own exit code"
require_text ".github/workflows/security-grype.yml" "Gate on gosec HIGH/MEDIUM findings" \
	"security-grype.yml must keep the explicit gosec severity gate; -no-fail alone makes the required check a no-op"
require_text ".github/workflows/security-grype.yml" 'select(.level == "error")' \
	"the gosec gate must filter SARIF results on level==\"error\" (gosec's MEDIUM/HIGH), not merely check the file exists"

# The house standard is no emoji anywhere in CI, not just in the job names
# that happen to be required contexts. Enforced over the whole workflow
# directory so run-name blocks and step output cannot drift back. perl rather
# than `grep -P`, which BSD grep does not reliably provide.
emoji_in_workflows="$(
	perl -CSD -ne 'print "$ARGV:$.\n" if /\p{Extended_Pictographic}/' .github/workflows/*.yml
)"
if [ -n "$emoji_in_workflows" ]; then
	echo "FAIL: CI workflows must not contain emoji (house standard). Offending lines:" >&2
	echo "$emoji_in_workflows" >&2
	failures=$((failures + 1))
fi

# The two security-grype.yml jobs above are required contexts, so that
# workflow must fire on every PR. A `paths:` or `paths-ignore:` filter under its pull_request
# trigger produces no check run at all on a PR it does not match, which wedges
# that PR forever. Gate expensive steps inside the job instead.
grype_pr_paths="$(
	perl -0777 -ne 'print "path-filtered" if /^  pull_request:\n(?:(?:    .*)?\n)*?    paths(?:-ignore)?:/m' \
		.github/workflows/security-grype.yml
)"
if [ -n "$grype_pr_paths" ]; then
	echo "FAIL: security-grype.yml must not path-filter its pull_request trigger; its jobs are required contexts" >&2
	failures=$((failures + 1))
fi

# "Website Browser Checks" is a required context too, so ci-verify.yml must
# fire on every PR: no `paths:` or `paths-ignore:` under pull_request, and the
# browser job's own `if:` must be exactly the schedule exclusion (a narrower
# condition would skip it on some PRs and wedge them at "Expected").
ci_verify_workflow="${CI_VERIFY_WORKFLOW:-.github/workflows/ci-verify.yml}"
ci_verify_pr_paths="$(
	perl -0777 -ne 'print "path-filtered" if /^  pull_request:\n(?:(?:    .*)?\n)*?    paths(?:-ignore)?:/m' \
		"${ci_verify_workflow}"
)"
if [ -n "$ci_verify_pr_paths" ]; then
	echo "FAIL: ci-verify.yml must not path-filter its pull_request trigger (paths or paths-ignore); Website Browser Checks is a required context" >&2
	failures=$((failures + 1))
fi
website_browser_if_lines="$(awk '
	/^  website-browser-checks:/ { in_job = 1; next }
	in_job && /^  [A-Za-z0-9_-]+:/ { in_job = 0 }
	in_job && /^    if:/ { print }
' "${ci_verify_workflow}")"
if [ "${website_browser_if_lines}" != "    if: github.event_name != 'schedule'" ]; then
	echo "FAIL: the website-browser-checks job in ci-verify.yml must have exactly one job-level 'if: github.event_name != 'schedule'' and no other condition (found: ${website_browser_if_lines:-none})" >&2
	failures=$((failures + 1))
fi

# A .gitleaksignore entry pinned to a working-tree fingerprint (file:rule:line)
# addresses a line number in the current tree. The PR Secrets check restores
# the ignore policy from the base ref before scanning, so any later commit
# that shifts that line number makes the pin stop matching and the same
# finding fails again — which is exactly the failure this check exists to
# rule out permanently, not repin around. A commit-pinned entry (SHA:file:...)
# doesn't have that problem: the SHA addresses an immutable blob, so it never
# drifts. Require every active line to be commit-pinned.
gitleaksignore_bad_entries="$(grep -vE '^[[:space:]]*(#|$)' .gitleaksignore |
	grep -vE '^[0-9a-f]{40}:' || true)"
if [ -n "${gitleaksignore_bad_entries}" ]; then
	echo "FAIL: .gitleaksignore entries must be commit-pinned (a 40-hex commit SHA followed by ':'), not a bare file:rule:line working-tree fingerprint; a line-pinned entry breaks the base-ref policy restore on promotion PRs once the pinned line shifts. Fix the flagged content instead of repinning. Offending line(s):" >&2
	echo "${gitleaksignore_bad_entries}" >&2
	failures=$((failures + 1))
fi

if [ "$failures" -ne 0 ]; then
	echo "${failures} package release contract check(s) failed" >&2
	exit 1
fi

echo "Package release contract checks passed."
