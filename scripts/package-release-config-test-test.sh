#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
set -euo pipefail

# The cases are split across this many shards, run side by side. Each shard is
# this script with its own fixture: it applies every mutation in order, but runs
# the contract only for its own share of the cases.
jobs="${PACKAGE_RELEASE_TEST_JOBS:-4}"
if ! [[ ${jobs} =~ ^[1-9][0-9]*$ ]]; then
	echo "FAIL: PACKAGE_RELEASE_TEST_JOBS must be a positive integer, got: ${jobs}" >&2
	exit 1
fi

if [ -z "${PACKAGE_RELEASE_TEST_SHARD:-}" ]; then
	results="$(mktemp -d)"
	shard_pids=()
	# shellcheck disable=SC2317,SC2329 # Runs from the EXIT trap.
	stop_shards() {
		local pid
		# Each shard leads its own process group, so this takes its children too.
		for pid in ${shard_pids[@]+"${shard_pids[@]}"}; do
			kill -TERM -- "-${pid}" 2>/dev/null || true
			wait "${pid}" 2>/dev/null || true
		done
		rm -rf "${results}"
	}
	trap stop_shards EXIT
	trap 'exit 129' HUP
	trap 'exit 130' INT
	trap 'exit 143' TERM

	for ((shard = 0; shard < jobs; shard++)); do
		set -m
		PACKAGE_RELEASE_TEST_SHARD="${shard}" PACKAGE_RELEASE_TEST_RESULT="${results}/${shard}" \
			"${BASH}" "$0" >"${results}/${shard}.log" 2>&1 &
		shard_pids[shard]=$!
		set +m
	done

	failed=0
	total=''
	ran=0
	# Each log is printed only here, so output from shards never mixes.
	for ((shard = 0; shard < jobs; shard++)); do
		status=0
		wait "${shard_pids[shard]}" || status=$?
		if [ "${status}" -ne 0 ] || [ ! -f "${results}/${shard}.count" ]; then
			failed=1
			echo "FAIL: shard ${shard} of ${jobs} exited ${status}; last case it started:" >&2
			cat "${results}/${shard}.current" >&2 2>/dev/null || echo "(none)" >&2
			cat "${results}/${shard}.log" >&2
			continue
		fi
		read -r shard_total shard_ran <"${results}/${shard}.count"
		if [ -n "${total}" ] && [ "${shard_total}" -ne "${total}" ]; then
			echo "FAIL: shard ${shard} saw ${shard_total} cases, another saw ${total}" >&2
			failed=1
		fi
		total="${shard_total}"
		ran=$((ran + shard_ran))
	done
	shard_pids=()
	[ "${failed}" -eq 0 ] || exit 1
	if [ "${ran}" -eq 0 ] || [ "${ran}" -ne "${total}" ]; then
		echo "FAIL: ${ran} cases ran, ${total} were launched" >&2
		exit 1
	fi
	echo "Package release contract self-tests passed (${ran} cases)."
	exit 0
fi

shard="${PACKAGE_RELEASE_TEST_SHARD}"
result="${PACKAGE_RELEASE_TEST_RESULT}"
case_number=0
cases_ran=0

fixture="$(mktemp -d)"
trap 'rm -rf "${fixture}"' EXIT
trap 'exit 143' TERM

heading_pattern='^## \[v[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?\] - [0-9]{4}-[0-9]{2}-[0-9]{2}$'
release_version="$(
	grep -E "${heading_pattern}" CHANGELOG.md |
		sed -n '1{s/^## \[v\([^]]*\)\].*/\1/p;}' || true
)"
if [ -z "${release_version}" ]; then
	echo "FAIL: could not derive release version from CHANGELOG.md" >&2
	exit 1
fi

previous_version="$(
	grep -E "${heading_pattern}" CHANGELOG.md |
		sed -n '2{s/^## \[v\([^]]*\)\].*/\1/p;}' || true
)"
if [ -z "${previous_version}" ]; then
	echo "FAIL: could not derive previous version from CHANGELOG.md" >&2
	exit 1
fi

restore_release_workflows() {
	cp .github/workflows/release.yml "${fixture}/.github/workflows/"
	cp .github/workflows/release-cut.yml "${fixture}/.github/workflows/"
}

restore_grype_workflow() {
	cp .github/workflows/security-grype.yml "${fixture}/.github/workflows/"
}

git archive HEAD | tar -x -C "${fixture}"
cp scripts/package-release-config-test.sh "${fixture}/scripts/"
cp scripts/verify-scanner-exclusions.sh "${fixture}/scripts/"
cp README.md COMPATIBILITY.md ROADMAP.md "${fixture}/"
cp website/public/llms.txt "${fixture}/website/public/"
cp website/src/app/data/faq.ts "${fixture}/website/src/app/data/"
cp .dockerignore .grype.yaml Dockerfile Dockerfile.dev Dockerfile.armv7 Dockerfile.release "${fixture}/"
cp api/openapi.yaml "${fixture}/api/"
cp examples/observability/docker-compose.yml "${fixture}/examples/observability/"
cp examples/kubernetes/observability-standard.yaml "${fixture}/examples/kubernetes/"
cp docs/content/docs/current/installation.mdx "${fixture}/docs/content/docs/current/"
cp website/src/components/get-started.tsx "${fixture}/website/src/components/"
cp docs/content/docs/current/api-reference.mdx "${fixture}/docs/content/docs/current/"
cp docs/content/docs/current/standalone-mode.mdx "${fixture}/docs/content/docs/current/"
cp docs/content/docs/current/observability.mdx "${fixture}/docs/content/docs/current/"
cp docs/content/docs/current/security-model.mdx "${fixture}/docs/content/docs/current/"
mkdir -p "${fixture}/scripts/ci"
cp scripts/ci/go-release-check.sh "${fixture}/scripts/ci/"
cp scripts/ci/verify-compose-containerd.sh "${fixture}/scripts/ci/"
restore_release_workflows
restore_grype_workflow
cp .goreleaser.yml "${fixture}/"
git -C "${fixture}" init -q
# Background maintenance could still be writing while the exit trap deletes this.
git -C "${fixture}" config gc.auto 0
git -C "${fixture}" config maintenance.auto false
git -C "${fixture}" add .
git -C "${fixture}" -c user.email=test@example.com -c user.name=test commit -q -m 'fixture commit'

# Counts every case, and runs the contract for the ones this shard owns. A
# "failure" case must exit non-zero and print the expected line; a "success"
# case must exit zero.
run_case() {
	local want="$1"
	local expected="$2"
	local headline="$3"
	local output
	local status=0

	case_number=$((case_number + 1))
	[ $((case_number % jobs)) -eq "${shard}" ] || return 0
	printf 'case %s: %s\n' "${case_number}" "${headline}" >"${result}.current"

	output="$(cd "${fixture}" && bash scripts/package-release-config-test.sh 2>&1)" || status=$?
	if [ "${want}" = "success" ]; then
		[ "${status}" -eq 0 ] || status=failed
	# A status of 128 or more means the contract was killed, not that it failed.
	elif [ "${status}" -eq 0 ] || [ "${status}" -ge 128 ] || ! grep -Fq "${expected}" <<<"${output}"; then
		status=failed
	fi
	if [ "${status}" = "failed" ]; then
		echo "${headline}" >&2
		echo "${output}" >&2
		exit 1
	fi
	cases_ran=$((cases_ran + 1))
}

expect_release_contract_failure() {
	run_case failure "$1" "FAIL: $2"
}

expect_release_contract_success() {
	run_case success "" "FAIL: $1"
}

# A full checkout with no release tags can only be a broken clone, so the
# guard must fail loudly there instead of passing vacuously. Exercise that
# shape before the fixture is tagged at all.
expect_release_contract_failure \
	"FAIL: no release tags found in a full checkout" \
	"the package release contract must reject a full checkout with no release tags at all"

# A depth-1 clone carries no tags either, and the org's reusable GoReleaser
# gate runs the script from one. That shape must pass with a visible SKIP
# line, not fail every PR and not pass silently.
if [ "${shard}" -eq 0 ]; then
	shallow="$(mktemp -d)"
	git clone -q --depth 1 "file://${fixture}" "${shallow}/repo" 2>/dev/null
	set +e
	shallow_output="$(cd "${shallow}/repo" && bash scripts/package-release-config-test.sh 2>&1)"
	shallow_status=$?
	set -e
	rm -rf "${shallow}"
	if [ "${shallow_status}" -ne 0 ] || ! grep -Fq "SKIP: shallow checkout carries no release tags" <<<"${shallow_output}"; then
		echo "FAIL: a shallow checkout must skip the tag-heading check with a SKIP line and pass" >&2
		echo "${shallow_output}" >&2
		exit 1
	fi
fi

git -C "${fixture}" tag "v${release_version}"
case "${release_version}" in
*-rc.*)
	stable_version="$(grep -E '^## \[v[0-9]+\.[0-9]+\.[0-9]+\] - ' CHANGELOG.md |
		sed -n '1{s/^## \[v\([0-9.]*\)\].*/\1/p;}' || true)"
	git -C "${fixture}" tag "v${stable_version}"
	;;
esac

for filter in paths paths-ignore; do
	awk -v filter="${filter}" '
		{ print }
		/^  pull_request:/ { print "    " filter ": [\"docs/**\"]" }
	' .github/workflows/security-grype.yml >"${fixture}/.github/workflows/security-grype.yml"
	expect_release_contract_failure \
		"FAIL: security-grype.yml must not path-filter its pull_request trigger" \
		"required scanner checks must reject pull_request ${filter}"
	restore_grype_workflow
done

# A timestamp on a different build cannot replace the Portwing binary pin.
awk '
	/^    mod_timestamp:/ { next }
	/^archives:/ {
		print "  - id: other"
		print "    mod_timestamp: \"{{ .CommitTimestamp }}\""
		print ""
	}
	{ print }
' .goreleaser.yml >"${fixture}/.goreleaser.yml"
expect_release_contract_failure \
	"release binaries must be byte-reproducible" \
	"a different build must not satisfy the Portwing binary timestamp pin"
cp .goreleaser.yml "${fixture}/.goreleaser.yml"

# Dropping the Scorecard-recognised signature name (or the legacy .bundle one
# that the install script and docs reference) must fail the contract.
sed 's/\.sigstore\.json"/.dropped"/' .goreleaser.yml >"${fixture}/.goreleaser.yml"
expect_release_contract_failure \
	"checksums.txt must also carry a Scorecard-recognised .sigstore.json signature" \
	"removing the .sigstore.json signature must fail"
# shellcheck disable=SC2016 # sed pattern for the literal GoReleaser template
sed 's/signature: "\${artifact}\.bundle"/signature: "${artifact}.dropped"/' .goreleaser.yml >"${fixture}/.goreleaser.yml"
expect_release_contract_failure \
	"checksums and packages must keep their .bundle cosign signatures" \
	"removing the .bundle signatures must fail"
cp .goreleaser.yml "${fixture}/.goreleaser.yml"

# Re-adding the Homebrew cask, the tap credential, darwin builds or the
# Verify Homebrew job must fail the contract.
printf '\nhomebrew_casks:\n  - name: portwing\n' | cat .goreleaser.yml - >"${fixture}/.goreleaser.yml"
expect_release_contract_failure \
	"GoReleaser must not publish a Homebrew cask" \
	"restoring homebrew_casks must fail"
sed 's/^      - linux$/      - linux\
      - darwin/' .goreleaser.yml >"${fixture}/.goreleaser.yml"
if cmp -s .goreleaser.yml "${fixture}/.goreleaser.yml"; then
	echo "FAIL: the darwin goos mutation changed nothing" >&2
	exit 1
fi
expect_release_contract_failure \
	"GoReleaser must build linux binaries only" \
	"restoring a darwin build must fail"
cp .goreleaser.yml "${fixture}/.goreleaser.yml"
printf '\n  verify-homebrew:\n    name: "Verify Homebrew"\n    runs-on: macos-26\n' | cat .github/workflows/release.yml - >"${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"the release must not carry a Verify Homebrew job" \
	"restoring the Verify Homebrew job must fail"
restore_release_workflows

for recipe in Dockerfile Dockerfile.armv7 Dockerfile.release; do
	compression_pin="$(grep -Eo 'github[.]com/klauspost/compress@v[0-9.]+' "${recipe}")"
	cp "${recipe}" "${fixture}/${recipe}"
	sed -i.bak 's/compress@v[0-9.]*/compress@v1.19.2/' "${fixture}/${recipe}"
	printf '\n# was %s\n' "${compression_pin}" >>"${fixture}/${recipe}"
	expect_release_contract_failure "Compose must build with patched compression" "A stale compression comment must not hide a downgrade"
	cp "${recipe}" "${fixture}/${recipe}"
	sed -i.bak -e 's/compress@v[0-9.]*/compress@v1.19.2/' \
		-e "s|WORKDIR /compose|WORKDIR /compose # was ${compression_pin}|" "${fixture}/${recipe}"
	expect_release_contract_failure "Compose must build with patched compression" "An inline compression comment must not hide a downgrade"
	cp "${recipe}" "${fixture}/${recipe}"
	printf '\nRUN go get %s\n' "${compression_pin}" >>"${fixture}/${recipe}"
	expect_release_contract_failure "Compose must build with patched compression" "A duplicate active compression pin must fail"
	cp "${recipe}" "${fixture}/${recipe}"
done

compatibility_version_backup="${fixture}/COMPATIBILITY.md.version-backup"
cp "${fixture}/COMPATIBILITY.md" "${compatibility_version_backup}"
python3 - "${fixture}/COMPATIBILITY.md" "${release_version}" <<'PYCASE'
from pathlib import Path
import sys
path = Path(sys.argv[1])
path.write_text(path.read_text().replace(
    f"| v{sys.argv[2]} (", "| v0.0.0 (", 1))
PYCASE
expect_release_contract_failure \
	"the compatibility matrix must identify the release metadata" \
	"prepared metadata must still reject a mismatched compatibility version"
mv "${compatibility_version_backup}" "${fixture}/COMPATIBILITY.md"

for recipe in Dockerfile Dockerfile.dev Dockerfile.armv7 Dockerfile.release; do
	sed 's/install -d -m 0700 -o 65532 -g 65532/install -d -m 0755 -o 65532 -g 65532/g' "${recipe}" >"${fixture}/${recipe}"
	expect_release_contract_failure \
		"rotation storage must be private and owned by the runtime user" \
		"shared credential directories in ${recipe} must fail the image contract"
	cp "${recipe}" "${fixture}/${recipe}"
done

# Local credentials must stay out of the build context and the image layers.
for recipe in Dockerfile Dockerfile.dev Dockerfile.armv7; do
	sed 's@^COPY cmd/ ./cmd/$@COPY . .@' "${recipe}" >"${fixture}/${recipe}"
	expect_release_contract_failure \
		"must copy only the cmd source tree" \
		"a broad COPY in ${recipe} must fail the image contract"
	cp "${recipe}" "${fixture}/${recipe}"
done
sed 's@^COPY --from=builder /portwing /portwing$@COPY --from=builder /src /src@' Dockerfile.dev >"${fixture}/Dockerfile.dev"
expect_release_contract_failure \
	"the development image must carry only the built binary" \
	"copying the source tree into the development image must fail the image contract"
cp Dockerfile.dev "${fixture}/Dockerfile.dev"

sed '/^\*$/d' .dockerignore >"${fixture}/.dockerignore"
expect_release_contract_failure \
	".dockerignore must deny everything by default" \
	"a .dockerignore without the deny-all rule must fail the image contract"
{
	cat .dockerignore
	printf '!.env\n'
} >"${fixture}/.dockerignore"
expect_release_contract_failure \
	".dockerignore allows a path outside the build allowlist" \
	"allowing an extra path through .dockerignore must fail the image contract"
sed '/^!internal\/banner\/portwing[.]ans$/d' .dockerignore >"${fixture}/.dockerignore"
expect_release_contract_failure \
	".dockerignore must allow internal/banner/portwing.ans" \
	"dropping the embedded banner from the allowlist must fail the image contract"
sed '/^\*\*\/[.]env$/d' .dockerignore >"${fixture}/.dockerignore"
expect_release_contract_failure \
	".dockerignore must re-exclude local credential and state files" \
	"dropping the credential re-exclusions must fail the image contract"
cp .dockerignore "${fixture}/.dockerignore"

# A healthcheck in a build stage cannot protect the final scratch image.
for recipe in Dockerfile Dockerfile.release; do
	for docker_arch in x86_64 aarch64 armhf; do
		cp "${recipe}" "${fixture}/${recipe}"
		sed -i.bak "s@stable/${docker_arch}/@unverified/${docker_arch}/@" "${fixture}/${recipe}"
		expect_release_contract_failure "must checksum-pin official static Docker for ${docker_arch}" "Missing static client for ${docker_arch} must fail"
	done
	cp "${recipe}" "${fixture}/${recipe}"
	printf '\nFROM cgr.dev/chainguard/wolfi-base:latest AS regression\n' >>"${fixture}/${recipe}"
	expect_release_contract_failure "runtime must not depend on glibc packages" "Restoring glibc runtime packages must fail"
	cp "${recipe}" "${fixture}/${recipe}"
done

for recipe in Dockerfile Dockerfile.armv7 Dockerfile.release; do
	awk '
		/^FROM / && !inserted {
			print
			print "HEALTHCHECK CMD [\"/usr/bin/portwing\", \"healthcheck\"]"
			inserted = 1
			next
		}
		/^HEALTHCHECK / { getline; next }
		{ print }
	' "${recipe}" >"${fixture}/${recipe}"
	expect_release_contract_failure \
		"${recipe} must use the shell-free Portwing healthcheck" \
		"a build-stage healthcheck must not satisfy the final runtime contract"
	cp "${recipe}" "${fixture}/${recipe}"
done

# A bare final-stage CMD is not a healthcheck: without the HEALTHCHECK
# instruction the image runs the probe as its default command and has no probe.
for recipe in Dockerfile Dockerfile.armv7 Dockerfile.release; do
	awk '
		/^HEALTHCHECK / { getline; print "CMD [\"/usr/bin/portwing\", \"healthcheck\"]"; next }
		{ print }
	' "${recipe}" >"${fixture}/${recipe}"
	if cmp -s "${recipe}" "${fixture}/${recipe}"; then
		echo "FAIL: the bare-CMD mutation of ${recipe} changed nothing" >&2
		exit 1
	fi
	expect_release_contract_failure \
		"${recipe} must use the shell-free Portwing healthcheck" \
		"a bare final-stage CMD must not satisfy the healthcheck contract"
	cp "${recipe}" "${fixture}/${recipe}"
done

# Docker uses the last HEALTHCHECK instruction in a stage, including NONE.
for recipe in Dockerfile Dockerfile.armv7 Dockerfile.release; do
	for instruction in 'HEALTHCHECK NONE' 'Healthcheck NONE' 'healthcheck NONE'; do
		cp "${recipe}" "${fixture}/${recipe}"
		printf '\n%s\n' "${instruction}" >>"${fixture}/${recipe}"
		expect_release_contract_failure \
			"${recipe} must use the shell-free Portwing healthcheck" \
			"a later ${instruction} must disable the probe contract"
	done
	cp "${recipe}" "${fixture}/${recipe}"
done

observability_example="examples/observability/docker-compose.yml"
sed -i.bak 's#test: \["CMD", "/usr/bin/portwing", "healthcheck"\]#test: ["CMD-SHELL", "wget -q --spider http://localhost:3000/health"]#' "${fixture}/${observability_example}"
expect_release_contract_failure \
	"the observability example must use the shell-free Portwing healthcheck" \
	"a wget healthcheck override must not survive in the observability example"
cp "${observability_example}" "${fixture}/${observability_example}"

# Every example that runs the Portwing image must pin the current release:
# `latest` silently moves, and a wrong version is a forgotten bump.
for example_file in \
	examples/docker-compose.edge.yml \
	examples/docker-compose.edge-with-exec.yml \
	examples/docker-compose.standard.yml \
	examples/docker-compose.with-sockguard.yml \
	examples/kubernetes/edge.yaml \
	examples/kubernetes/standard.yaml \
	examples/observability/docker-compose.yml; do
	mkdir -p "$(dirname "${fixture}/${example_file}")"
	cp "${example_file}" "${fixture}/${example_file}"
	sed -i.bak "s#ghcr.io/codeswhat/portwing:${release_version}#ghcr.io/codeswhat/portwing:latest#" "${fixture}/${example_file}"
	rm -f "${fixture}/${example_file}.bak"
	expect_release_contract_failure \
		"the example ${example_file} must pin the current release" \
		"an example set back to latest must fail: ${example_file}"
	sed -i.bak "s#ghcr.io/codeswhat/portwing:latest#ghcr.io/codeswhat/portwing:0.0.1#" "${fixture}/${example_file}"
	rm -f "${fixture}/${example_file}.bak"
	expect_release_contract_failure \
		"active release examples must use ${release_version}" \
		"an example pinned to a wrong version must fail: ${example_file}"
	cp "${example_file}" "${fixture}/${example_file}"
	for image_suffix in "" ":${release_version}-debug"; do
		python3 - "${fixture}/${example_file}" "${release_version}" "${image_suffix}" <<'PY_CASE'
import pathlib, sys
p = pathlib.Path(sys.argv[1])
expected = "ghcr.io/codeswhat/portwing:" + sys.argv[2]
s = p.read_text().replace(expected, "ghcr.io/codeswhat/portwing" + sys.argv[3])
p.write_text("# " + expected + "\n" + s)
PY_CASE
		expect_release_contract_failure \
			"active Portwing images must use ghcr.io/codeswhat/portwing:${release_version}" \
			"a commented correct image must not hide an untagged or suffixed active image: ${example_file}"
		cp "${example_file}" "${fixture}/${example_file}"
	done
done

expect_release_contract_success \
	"complete package release fixture must pass"

sed 's/GRYPE_VERSION: "0.122.1"/GRYPE_VERSION: "0.118.0"/' \
	"${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: release Grype version must match anchore/scan-action@v7.4.3's Grype v0.122.1" \
	"the package release contract must reject a Grype version that disagrees with scan-action v7.4.3"
restore_release_workflows

sed 's#https://github.com/anchore/grype/.github/workflows/release.yaml@refs/heads/main#https://github.com/anchore/grype/.github/workflows/release.yaml@refs/heads/release#' \
	"${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: release Grype checksum verification must use the exact Anchore Grype release workflow identity" \
	"the package release contract must reject a near-miss Grype signing identity"
restore_release_workflows

sed '/--bundle "[$][{]sums[}][.]sigstore[.]json"/d' \
	"${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: release Grype checksums must be verified with their published Sigstore bundle" \
	"the package release contract must require the Grype checksum bundle"
restore_release_workflows

# The three fixtures below cover the ways a substring check passes while the
# value the tool actually reads is wrong: a stale comment carrying the expected
# text, a duplicate key that YAML resolves to the later value, and an extra
# scanner lane beside two correct ones.
awk '
	!changed && $1 == "GRYPE_VERSION:" {
		print "  # was GRYPE_VERSION: \"0.122.1\""
		print "  GRYPE_VERSION: \"0.110.0\""
		changed = 1
		next
	}
	{ print }
	END { if (!changed) exit 1 }
' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: release Grype version must match anchore/scan-action@v7.4.3's Grype v0.122.1" \
	"the package release contract must reject a stale comment standing in for the active Grype version"
restore_release_workflows

awk '
	!changed && $1 == "GRYPE_VERSION:" {
		print
		print "  GRYPE_VERSION: \"0.110.0\""
		changed = 1
		next
	}
	{ print }
	END { if (!changed) exit 1 }
' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: release Grype version must match anchore/scan-action@v7.4.3's Grype v0.122.1" \
	"the package release contract must reject a duplicate GRYPE_VERSION assignment"
restore_release_workflows

awk '
	!changed && $1 == "uses:" && $2 ~ /^anchore\/scan-action@/ {
		print
		indent = $0
		sub(/[^[:space:]].*$/, "", indent)
		print indent "uses: anchore/scan-action@0000000000000000000000000000000000000000  # v7.0.0"
		changed = 1
		next
	}
	{ print }
	END { if (!changed) exit 1 }
' "${fixture}/.github/workflows/security-grype.yml" >"${fixture}/.github/workflows/security-grype.yml.tmp"
mv "${fixture}/.github/workflows/security-grype.yml.tmp" "${fixture}/.github/workflows/security-grype.yml"
expect_release_contract_failure \
	"FAIL: security-grype.yml must use anchore/scan-action v7.4.3 at the reviewed pin in all three scanner lanes" \
	"the package release contract must reject an extra scan-action pinned outside the reviewed version"
restore_grype_workflow

sed '/verify-compose-containerd.sh \/tmp\/docker-compose/d' \
	"${fixture}/.github/workflows/security-grype.yml" >"${fixture}/.github/workflows/security-grype.yml.tmp"
mv "${fixture}/.github/workflows/security-grype.yml.tmp" "${fixture}/.github/workflows/security-grype.yml"
expect_release_contract_failure \
	"FAIL: security-grype.yml grype-image must verify the Compose containerd version" \
	"the package release contract must reject a grype-image job that stops verifying the embedded containerd version"
restore_grype_workflow

sed '/run: bash scripts\/compose-containerd-version-test.sh/d' \
	"${fixture}/.github/workflows/ci-verify.yml" >"${fixture}/.github/workflows/ci-verify.yml.tmp"
mv "${fixture}/.github/workflows/ci-verify.yml.tmp" "${fixture}/.github/workflows/ci-verify.yml"
expect_release_contract_failure \
	"FAIL: the Release Contract job must run the Compose containerd check test" \
	"the package release contract must reject a Release Contract job that stops running the Compose containerd test"
git -C "${fixture}" checkout -q -- .github/workflows/ci-verify.yml

sed '/run: bash scripts\/compose-containerd-version-test.sh/d' \
	"${fixture}/lefthook.yml" >"${fixture}/lefthook.yml.tmp"
mv "${fixture}/lefthook.yml.tmp" "${fixture}/lefthook.yml"
expect_release_contract_failure \
	"FAIL: the pre-push hooks must run the Compose containerd check test" \
	"the package release contract must reject a lefthook config that stops running the Compose containerd test"
git -C "${fixture}" checkout -q -- lefthook.yml

sed '/bash scripts\/package-release-config-test.sh/d' \
	"${fixture}/scripts/ci/go-release-check.sh" >"${fixture}/scripts/ci/go-release-check.sh.tmp"
mv "${fixture}/scripts/ci/go-release-check.sh.tmp" "${fixture}/scripts/ci/go-release-check.sh"
expect_release_contract_failure \
	"FAIL: CI release adapter must enforce the package release contract" \
	"package release contract must reject a disconnected CI adapter"
cp scripts/ci/go-release-check.sh "${fixture}/scripts/ci/"
cp scripts/ci/verify-compose-containerd.sh "${fixture}/scripts/ci/"

# One GoReleaser version everywhere: drift in any of the three files fails, and
# so does an action step left to float.
for mutation in \
	'.github/workflows/release.yml|s/version: "v2\.[0-9.]*"/version: "v2.0.0"/' \
	'.github/workflows/ci-verify.yml|s/version: "v2\.[0-9.]*"/version: "v2.0.0"/' \
	'.github/workflows/ci-verify.yml|/version: "v2\.[0-9.]*"/d' \
	'scripts/ci/go-release-check.sh|s|goreleaser/v2@v[0-9.]*|goreleaser/v2@v2.0.0|'; do
	target="${mutation%%|*}"
	sed "${mutation#*|}" "${fixture}/${target}" >"${fixture}/${target}.tmp"
	mv "${fixture}/${target}.tmp" "${fixture}/${target}"
	expect_release_contract_failure \
		"FAIL: GoReleaser versions must match" \
		"the package release contract must reject GoReleaser version drift: ${mutation}"
	git -C "${fixture}" checkout -q -- "${target}"
done

# A quoted action reference is still a GoReleaser step, so its version counts.
for quote in '"' "'"; do
	printf '      - uses: %sgoreleaser/goreleaser-action@v0%s\n        with:\n          version: "v2.0.0"\n' \
		"${quote}" "${quote}" >>"${fixture}/.github/workflows/ci-verify.yml"
	expect_release_contract_failure \
		"FAIL: GoReleaser versions must match" \
		"the package release contract must compare the version of a quoted GoReleaser action (${quote})"
	git -C "${fixture}" checkout -q -- .github/workflows/ci-verify.yml
done

sed 's/workflow-file: ci-verify.yml/workflow-file: other.yml/' \
	"${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the release prerequisite must query ci-verify.yml" \
	"the package release contract must reject a prerequisite that does not verify ci-verify.yml"
restore_release_workflows

awk '
	/target_sha=.*git rev-parse/ && !changed {
		sub(/\^\{commit\}/, "")
		changed = 1
	}
	{ print }
	END { if (!changed) exit 1 }
' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
# shellcheck disable=SC2016 # Matching the validator's literal workflow diagnostic.
expect_release_contract_failure \
	'FAIL: the release prerequisite must resolve the pushed tag to a commit with git rev-parse "${GITHUB_REF}^{commit}"' \
	"the package release contract must reject a prerequisite that does not peel an annotated tag to its commit"
restore_release_workflows

sed '/git merge-base --is-ancestor.*origin\/main/s#origin/main#origin/not-main#' \
	"${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: release.yml must have a read-only prerequisite job that proves the tag commit is on origin/main and passed ci-verify.yml" \
	"the package release contract must reject a prerequisite that does not prove the tag commit is on origin/main"
restore_release_workflows

sed 's#target-sha: ${{ steps.target.outputs.sha }}#target-sha: ${{ github.sha }}#' \
	"${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the release prerequisite must query CI for the exact commit resolved from the pushed tag" \
	"the package release contract must reject a CI query that bypasses the peeled tag output"
restore_release_workflows

sed 's/actions: read/actions: write/' \
	"${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the release prerequisite must be unprivileged" \
	"the package release contract must reject write access in the release prerequisite"
restore_release_workflows

awk '
	$0 == "  release:" { in_release = 1 }
	in_release && /^    needs:/ && !removed { removed = 1; next }
	in_release && $0 != "  release:" && /^  [A-Za-z0-9_-]+:[[:space:]]*$/ { in_release = 0 }
	{ print }
	END { if (!removed) exit 1 }
' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the privileged release job must depend on the read-only release prerequisite" \
	"the package release contract must reject a publish job disconnected from the prerequisite"
restore_release_workflows

sed 's/environment: Production/environment: Preview/' \
	"${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the privileged release job must use the Production environment" \
	"the package release contract must reject a publish job outside the Production environment"
restore_release_workflows

sed '/git merge-base --is-ancestor.*origin\/main/s#origin/main#origin/not-main#' \
	"${fixture}/.github/workflows/release-cut.yml" >"${fixture}/.github/workflows/release-cut.yml.tmp"
mv "${fixture}/.github/workflows/release-cut.yml.tmp" "${fixture}/.github/workflows/release-cut.yml"
expect_release_contract_failure \
	"FAIL: release-cut.yml must prove TARGET_SHA is on origin/main before creating the release tag" \
	"the package release contract must reject a release cut that can tag a commit outside origin/main"
restore_release_workflows

obs_tls="${fixture}/examples/kubernetes/observability-standard.yaml"
cp "${obs_tls}" "${obs_tls}.backup"
sed '/^            items:$/,/^                path: tls.crt$/d' "${obs_tls}.backup" >"${obs_tls}"
if cmp -s "${obs_tls}" "${obs_tls}.backup"; then
	echo "FAIL: the observability TLS mutation did not change the fixture" >&2
	exit 1
fi
expect_release_contract_failure \
	"FAIL: the example Prometheus must receive only the public TLS certificate, never the server private key" \
	"the package release contract must reject an observability example that mounts the whole TLS secret"
cp "${obs_tls}.backup" "${obs_tls}"
sed 's/key: tls.crt/key: tls.key/; s/path: tls.crt/path: tls.key/' "${obs_tls}.backup" >"${obs_tls}"
expect_release_contract_failure \
	"FAIL: the example Prometheus must receive only the public TLS certificate, never the server private key" \
	"the package release contract must reject an observability example that projects the private key"
mv "${obs_tls}.backup" "${obs_tls}"

# Native package examples must verify the publisher before they install as
# root. Each mutation keeps the verify command but breaks the ordering or the
# `&&` gate in one place, so a docs edit that only reorders lines is caught.
verify_failure="FAIL: native package examples must verify the publisher before installing"
install_mdx="${fixture}/docs/content/docs/current/installation.mdx"
cp "${install_mdx}" "${install_mdx}.backup"

mutate_install_mdx() {
	local description="$1"
	local before="$2"
	local after="$3"
	local section="${4:-}"

	python3 - "${install_mdx}.backup" "${install_mdx}" "${before}" "${after}" "${section}" <<'PY'
from pathlib import Path
import sys

src, dst, before, after, section = sys.argv[1:6]
text = Path(src).read_text()
start = text.index(section) if section else 0
head, tail = text[:start], text[start:]
if before not in tail:
    sys.exit("mutation target not found: " + before)
Path(dst).write_text(head + tail.replace(before, after, 1))
PY
	if cmp -s "${install_mdx}" "${install_mdx}.backup"; then
		echo "FAIL: the install mutation did not change the fixture (${description})" >&2
		exit 1
	fi
	expect_release_contract_failure "${verify_failure}" "${description}"
}

# shellcheck disable=SC2016 # The documented shell command expands PKG.
{
	mutate_install_mdx \
		"the package release contract must reject a deb install line placed above its cosign verify" \
		'cosign verify-blob \
' \
		'sudo apt install "./${PKG}"
cosign verify-blob \
' \
		"## Debian and Ubuntu"
	mutate_install_mdx \
		"the package release contract must reject an install that is not gated on the verify" \
		'  && sudo rpm --install "./${PKG}"' \
		'  ; sudo rpm --install "./${PKG}"' \
		"## Fedora, RHEL"
	mutate_install_mdx \
		"the package release contract must reject an Upgrade install that is not gated on the verify" \
		'  "${PKG}" \
  && sudo apt install "./${PKG}" \
  && sudo systemctl restart portwing.service' \
		'  "${PKG}"
sudo apt install "./${PKG}"
sudo systemctl restart portwing.service' \
		"## Upgrade"
	mutate_install_mdx \
		"the package release contract must reject an Upgrade install that drops the verify" \
		'  && sudo rpm --upgrade "./${PKG}"' \
		'  ; sudo rpm --upgrade "./${PKG}"' \
		"## Upgrade"
}
mv "${install_mdx}.backup" "${install_mdx}"

for flat_file in README.md website/src/components/get-started.tsx; do
	flat_path="${fixture}/${flat_file}"
	cp "${flat_path}" "${flat_path}.backup"
	python3 - "${flat_path}" <<'PY'
from pathlib import Path
import sys

path = Path(sys.argv[1])
text = path.read_text()
marker = "cosign verify-blob"
at = text.index(marker)
line_start = text.rfind("\n", 0, at) + 1
path.write_text(text[:line_start] + "sudo apt install ./portwing_0.0.0_linux_amd64.deb\n" + text[line_start:])
PY
	expect_release_contract_failure \
		"${verify_failure} (${flat_file}" \
		"the package release contract must reject ${flat_file} installing before it verifies"
	mv "${flat_path}.backup" "${flat_path}"
done

prefix_version="${release_version}0"
readme_prefix_backup="${fixture}/README.md.prefix-version-backup"
cp "${fixture}/README.md" "${readme_prefix_backup}"

awk -v from="portwing_${release_version}_" -v to="portwing_${prefix_version}_" '
	!changed && index($0, from) {
		sub(from, to)
		changed = 1
	}
	{ print }
	END { if (!changed) exit 1 }
' "${fixture}/README.md" >"${fixture}/README.md.tmp"
mv "${fixture}/README.md.tmp" "${fixture}/README.md"

expect_release_contract_failure \
	"FAIL: README release commands and asset names must use ${release_version}:" \
	"prefix version ${prefix_version} must not match current version ${release_version}, and the stale README diagnostic must name it"
mv "${readme_prefix_backup}" "${fixture}/README.md"

expect_stale_release_example_failure() {
	local file="$1"
	local injected_line="$2"
	local backup="${fixture}/${file}.release-example-backup"

	cp "${fixture}/${file}" "${backup}"
	printf '%s\n' "${injected_line}" >>"${fixture}/${file}"
	expect_release_contract_failure \
		"FAIL: active release examples must use ${release_version}" \
		"the package release contract must reject a stale release example in ${file}"
	mv "${backup}" "${fixture}/${file}"
}

expect_stale_release_example_failure "api/openapi.yaml" $'        agentVersion:\n          example: "0.0.1"'
expect_stale_release_example_failure "api/openapi.yaml" '        data: {"type":"dd:ack","data":{"version":"0.0.1"}}'
expect_stale_release_example_failure "docs/content/docs/current/api-reference.mdx" '{"version":"0.0.1"}'
expect_stale_release_example_failure "docs/content/docs/current/standalone-mode.mdx" '{"agentVersion":"0.0.1"}'
expect_stale_release_example_failure "docs/content/docs/current/observability.mdx" 'portwing_build_info{version="0.0.1"} 1'
expect_stale_release_example_failure "docs/content/docs/current/security-model.mdx" 'VERSION=0.0.1'

# Every example that runs Portwing must mount /data/credentials for the agent
# ID and signature locks; a missing or commented-out mount must fail.
for mount_example in examples/docker-compose.standard.yml examples/kubernetes/edge.yaml; do
	mount_backup="${fixture}/${mount_example}.mount-backup"
	cp "${fixture}/${mount_example}" "${mount_backup}"
	sed -i.bak 's#/data/credentials#/data/other#' "${fixture}/${mount_example}"
	rm -f "${fixture}/${mount_example}.bak"
	expect_release_contract_failure \
		"FAIL: every Portwing service in ${mount_example} must mount /data/credentials" \
		"the package release contract must reject an example without the /data/credentials mount (${mount_example})"
	mv "${mount_backup}" "${fixture}/${mount_example}"
done

# A near-match destination must not satisfy the mount check, in Compose or
# Kubernetes.
for mount_example in examples/docker-compose.standard.yml examples/kubernetes/edge.yaml; do
	mount_backup="${fixture}/${mount_example}.mount-backup"
	cp "${fixture}/${mount_example}" "${mount_backup}"
	sed -i.bak 's#/data/credentials#/data/credentials-backup#' "${fixture}/${mount_example}"
	rm -f "${fixture}/${mount_example}.bak"
	expect_release_contract_failure \
		"FAIL: every Portwing service in ${mount_example} must mount /data/credentials" \
		"the package release contract must reject a /data/credentials-backup mount (${mount_example})"
	mv "${mount_backup}" "${fixture}/${mount_example}"
done

# A mount on another service must not satisfy the check for Portwing: move the
# credentials volume from the portwing service to the sockguard service.
mount_example="examples/docker-compose.with-sockguard.yml"
mount_backup="${fixture}/${mount_example}.mount-backup"
cp "${fixture}/${mount_example}" "${mount_backup}"
if [ "$(grep -c '^      - sockguard-socket:/var/run/sockguard$' "${fixture}/${mount_example}")" -ne 1 ]; then
	echo "FAIL: expected exactly one sockguard-socket anchor line in ${mount_example}" >&2
	exit 1
fi
sed -i.bak \
	-e '/portwing-state:\/data\/credentials/d' \
	-e '/^      - sockguard-socket:\/var\/run\/sockguard$/a\
      - portwing-state:/data/credentials' \
	"${fixture}/${mount_example}"
rm -f "${fixture}/${mount_example}.bak"
if [ "$(grep -Fc 'portwing-state:/data/credentials' "${fixture}/${mount_example}")" -ne 1 ]; then
	echo "FAIL: could not move the credentials mount to the sockguard service (${mount_example})" >&2
	exit 1
fi
expect_release_contract_failure \
	"FAIL: every Portwing service in ${mount_example} must mount /data/credentials (missing on: portwing)" \
	"the package release contract must reject a credentials mount that sits on another service (${mount_example})"
mv "${mount_backup}" "${fixture}/${mount_example}"

docs_meta_backup="${fixture}/docs/content/docs/current/meta.json.title-backup"
cp "${fixture}/docs/content/docs/current/meta.json" "${docs_meta_backup}"
sed -i.bak 's/"title": "v[0-9.]*"/"title": "v0.0"/' "${fixture}/docs/content/docs/current/meta.json"
rm -f "${fixture}/docs/content/docs/current/meta.json.bak"
expect_release_contract_failure \
	"FAIL: docs/content/docs/current/meta.json title must be v" \
	"the package release contract must reject a docs version title that does not match the release minor"
mv "${docs_meta_backup}" "${fixture}/docs/content/docs/current/meta.json"

gitleaksignore_backup="${fixture}/.gitleaksignore.backup"
cp "${fixture}/.gitleaksignore" "${gitleaksignore_backup}"
printf '%s\n' "website/src/components/cli-demo.tsx:private-key:508" >>"${fixture}/.gitleaksignore"
expect_release_contract_failure \
	"FAIL: .gitleaksignore entries must be commit-pinned" \
	"the package release contract must reject a line-pinned .gitleaksignore working-tree fingerprint"
mv "${gitleaksignore_backup}" "${fixture}/.gitleaksignore"

# Plain previous-version references still fail outside historical evidence.
compatibility_backup="${fixture}/COMPATIBILITY.md.evidence-backup"
cp "${fixture}/COMPATIBILITY.md" "${compatibility_backup}"
printf '\nThe exact v%s artifacts passed the hosted matrix on 2026-10-16:\n' "${previous_version}" >>"${fixture}/COMPATIBILITY.md"
printf '| v%s | v1.6.1 | v2.2.10 | PASS / PASS / PASS | Matrix run |\n' "${previous_version}" >>"${fixture}/COMPATIBILITY.md"
expect_release_contract_success \
	"published matrix evidence must retain the version actually tested"
# The previous version's RC evidence is exempt in COMPATIBILITY.md only.
printf '\nThe exact v%s-rc.1 artifacts passed the hosted matrix on 2026-10-16:\n' "${previous_version}" >>"${fixture}/COMPATIBILITY.md"
printf '| v%s-rc.1 | v1.6.1 | v2.2.10 | PASS / PASS / PASS | Matrix run |\n' "${previous_version}" >>"${fixture}/COMPATIBILITY.md"
expect_release_contract_success \
	"previous-version RC matrix evidence must be accepted in COMPATIBILITY.md"
releasing_rc_backup="${fixture}/RELEASING.md.rc-backup"
cp "${fixture}/RELEASING.md" "${releasing_rc_backup}"
printf '\nCandidate v%s-rc.1 notes.\n' "${previous_version}" >>"${fixture}/RELEASING.md"
expect_release_contract_failure \
	"FAIL: stale references to v${previous_version} remain outside the changelog" \
	"the RC evidence exemption must not apply outside COMPATIBILITY.md"
mv "${releasing_rc_backup}" "${fixture}/RELEASING.md"
printf '\nStale reference to v%s.\n' "${previous_version}" >>"${fixture}/COMPATIBILITY.md"
expect_release_contract_failure \
	"FAIL: stale references to v${previous_version} remain outside the changelog" \
	"the evidence exemption must not hide a stale reference elsewhere in COMPATIBILITY.md"
mv "${compatibility_backup}" "${fixture}/COMPATIBILITY.md"

# Peer versions that share the previous release number are exempt, but only as
# the exact Drydock rc.11 minimum, Drydock matrix rows and the Sockguard run
# link. A Portwing literal of the previous version must still fail, even on a
# line that also carries an exempt peer reference.
releasing_peer_backup="${fixture}/RELEASING.md.peer-backup"
cp "${fixture}/RELEASING.md" "${releasing_peer_backup}"
{
	printf '\nUse Drydock \140v%s-rc.11+\140 for the full watcher/update contract.\n' "${previous_version}"
	printf '| v1.0.0-rc.1 | v%s | v2.2.10 | PASS / PASS / PASS | Matrix run |\n' "${previous_version}"
	printf 'Drydock v%s and Sockguard [v%s](https://github.com/CodesWhat/sockguard/actions/runs/1) passed.\n' "${previous_version}" "${previous_version}"
} >>"${fixture}/RELEASING.md"
expect_release_contract_success \
	"Drydock and Sockguard peer references to the previous version must be accepted"
printf 'The current release line is \140v%s\140.\n' "${previous_version}" >>"${fixture}/RELEASING.md"
expect_release_contract_failure \
	"FAIL: stale references to v${previous_version} remain outside the changelog" \
	"a Portwing previous-version literal must fail despite the peer-version exemption"
cp "${releasing_peer_backup}" "${fixture}/RELEASING.md"
printf 'Drydock \140v%s-rc.11+\140 with portwing:%s.\n' "${previous_version}" "${previous_version}" >>"${fixture}/RELEASING.md"
expect_release_contract_failure \
	"FAIL: stale references to v${previous_version} remain outside the changelog" \
	"an exempt peer reference must not hide a stale Portwing image tag on the same line"
mv "${releasing_peer_backup}" "${fixture}/RELEASING.md"

watchtower_guide="${fixture}/docs/content/docs/current/competitive-landscape.mdx"
watchtower_backup="${watchtower_guide}.peer-backup"
cp "${watchtower_guide}" "${watchtower_backup}"
printf '\n[Watchtower v%s](https://github.com/containrrr/watchtower/releases/tag/v%s).\n' "${previous_version}" "${previous_version}" >>"${watchtower_guide}"
expect_release_contract_success \
	"Watchtower comparison evidence must keep its own release version"
printf 'Watchtower v%s and Portwing v%s.\n' "${previous_version}" "${previous_version}" >>"${watchtower_guide}"
expect_release_contract_failure \
	"FAIL: stale references to v${previous_version} remain outside the changelog" \
	"a Watchtower version must not hide a stale Portwing version on the same line"
mv "${watchtower_backup}" "${watchtower_guide}"

releasing_stale_backup="${fixture}/RELEASING.md.stale-version-backup"
cp "${fixture}/RELEASING.md" "${releasing_stale_backup}"
printf '\nStale reference to v%s.\n' "${previous_version}" >>"${fixture}/RELEASING.md"
expect_release_contract_failure \
	"FAIL: stale references to v${previous_version} remain outside the changelog" \
	"the package release contract must reject a plain stale previous-version literal in a non-README markdown file"
mv "${releasing_stale_backup}" "${fixture}/RELEASING.md"

# The exact "since v<previous>" phrase in README.md is the one exempted
# shape; it must not fail on its own.
readme_since_backup="${fixture}/README.md.since-phrase-backup"
cp "${fixture}/README.md" "${readme_since_backup}"
printf '\nNo changes since v%s.\n' "${previous_version}" >>"${fixture}/README.md"
expect_release_contract_success \
	"a 'since v<previous>' phrase in README.md must not fail the stale-version check"
mv "${readme_since_backup}" "${fixture}/README.md"

# The same "since v<previous>" phrase outside README.md is not exempt; the
# exemption is scoped by file, not just by phrase.
releasing_since_backup="${fixture}/RELEASING.md.since-phrase-backup"
cp "${fixture}/RELEASING.md" "${releasing_since_backup}"
printf '\nNo changes since v%s.\n' "${previous_version}" >>"${fixture}/RELEASING.md"
expect_release_contract_failure \
	"FAIL: stale references to v${previous_version} remain outside the changelog" \
	"the package release contract must reject the 'since v<previous>' phrase outside README.md"
mv "${releasing_since_backup}" "${fixture}/RELEASING.md"

# Docs archives (docs/content/docs/vX.Y/) are frozen copies of older releases
# and name old versions on purpose, so the stale-version grep skips them. The
# same literal in current/ is still a forgotten bump and must still fail. The
# files are staged because git grep only searches tracked paths.
archive_stale_dir="${fixture}/docs/content/docs/v0.0"
mkdir -p "${archive_stale_dir}"
printf 'Installed with VERSION=%s in this release.\n' "${previous_version}" >"${archive_stale_dir}/index.mdx"
git -C "${fixture}" add docs/content/docs/v0.0
expect_release_contract_success \
	"a previous-version literal inside docs/content/docs/vX.Y/ must not fail the stale-version check"
current_stale_file="${fixture}/docs/content/docs/current/stale-probe.mdx"
cp "${archive_stale_dir}/index.mdx" "${current_stale_file}"
git -C "${fixture}" add docs/content/docs/current/stale-probe.mdx
expect_release_contract_failure \
	"FAIL: stale references to v${previous_version} remain outside the changelog" \
	"the package release contract must still reject a previous-version literal in docs/content/docs/current/"
git -C "${fixture}" rm -rfq --cached docs/content/docs/v0.0 docs/content/docs/current/stale-probe.mdx
rm -rf "${archive_stale_dir}" "${current_stale_file}"

# The CHANGELOG-vs-tag guard only sees tags the checkout actually has, so
# exercising it needs a real tag in the fixture repo. It guards against
# portwing#283: a prep PR renamed the v0.9.12 heading to v0.9.13 instead of
# inserting a fresh section, leaving the already-tagged v0.9.12 release with
# no matching heading. "v${release_version}" stays tagged for the whole
# fixture lifetime and always has a matching heading, so adding a second tag
# with no heading is what isolates the failure below.
git -C "${fixture}" tag v0.0.1
expect_release_contract_failure \
	"FAIL: CHANGELOG.md has no '## [vX.Y.Z] - YYYY-MM-DD' heading for tag(s): v0.0.1" \
	"the package release contract must reject a git tag with no matching CHANGELOG.md heading"
git -C "${fixture}" tag -d v0.0.1 >/dev/null

# A heading-shaped substring that is not anchored at the start of the line -
# prose referencing the old heading text, or the same text sitting inside a
# code fence - must not satisfy the guard either.
changelog_decoy_backup="${fixture}/CHANGELOG.md.decoy-backup"
cp "${fixture}/CHANGELOG.md" "${changelog_decoy_backup}"
# shellcheck disable=SC2016 # The backticks are a literal Markdown code span, not command substitution.
printf '%s\n' 'not a real heading: `## [v0.0.2] - 2099-01-01`' >>"${fixture}/CHANGELOG.md"
git -C "${fixture}" tag v0.0.2
expect_release_contract_failure \
	"FAIL: CHANGELOG.md has no '## [vX.Y.Z] - YYYY-MM-DD' heading for tag(s): v0.0.2" \
	"the package release contract must reject a heading-shaped substring that is not anchored at the start of the line"
git -C "${fixture}" tag -d v0.0.2 >/dev/null
mv "${changelog_decoy_backup}" "${fixture}/CHANGELOG.md"

sed '/name: Verify Compose embeds the pinned containerd/a\
        if: false
' "${fixture}/.github/workflows/security-grype.yml" >"${fixture}/.github/workflows/security-grype.yml.tmp"
mv "${fixture}/.github/workflows/security-grype.yml.tmp" "${fixture}/.github/workflows/security-grype.yml"
expect_release_contract_failure "Compose dependency verification must run on every source image platform" "A conditional dependency check must fail"
restore_grype_workflow

# The MIT license text is pinned by hash and must carry the project copyright
# line; a retired AGPL text or an edited copyright line must both fail.
cp LICENSE "${fixture}/LICENSE"
printf '\nGNU AFFERO GENERAL PUBLIC LICENSE\n' >>"${fixture}/LICENSE"
expect_release_contract_failure "LICENSE must not carry the retired AGPL-3.0 text" "A LICENSE carrying the retired AGPL-3.0 text must fail"
cp LICENSE "${fixture}/LICENSE"
sed -i.bak 's/Copyright (c) 2026 CodesWhat/Copyright (c) 2026 Someone Else/' "${fixture}/LICENSE"
expect_release_contract_failure "LICENSE must carry the project copyright line" "A LICENSE without the project copyright line must fail"
cp LICENSE "${fixture}/LICENSE"
rm -f "${fixture}/LICENSE.bak"

for recipe in Dockerfile Dockerfile.armv7 Dockerfile.release; do
	cp "${recipe}" "${fixture}/${recipe}"
	sed -i.bak 's/--checksum=sha256:[0-9a-f]*/--checksum=sha256:short/' "${fixture}/${recipe}"
	expect_release_contract_failure "ARM Docker assets must use official versioned URLs and SHA256 checksums" "ARM downloads without a full checksum must fail"
	cp "${recipe}" "${fixture}/${recipe}"
	sed -i.bak 's/ alpine-release/ /' "${fixture}/${recipe}"
	expect_release_contract_failure "ARM rootfs must retain Alpine distro metadata" "Missing ARM distro metadata must fail"
	cp "${recipe}" "${fixture}/${recipe}"
	sed -i.bak 's/compress@v[0-9.]*/compress@v1.19.2/' "${fixture}/${recipe}"
	expect_release_contract_failure "Compose must build with patched compression" "A vulnerable Compose compression dependency must fail"
	cp "${recipe}" "${fixture}/${recipe}"
	sed -i.bak 's/containerd\/v2@v[0-9.]*/containerd\/v2@v2.3.4/' "${fixture}/${recipe}"
	expect_release_contract_failure "Compose must build with patched containerd" "A vulnerable Compose dependency must fail"
	cp "${recipe}" "${fixture}/${recipe}"
done

# Publish-after-verify: each mutation below undoes one half of the ordering and
# must trip its own check.
restore_goreleaser_config() {
	cp .goreleaser.yml "${fixture}/"
}

sed 's/^  draft: true$/  draft: false/' "${fixture}/.goreleaser.yml" >"${fixture}/.goreleaser.yml.tmp"
mv "${fixture}/.goreleaser.yml.tmp" "${fixture}/.goreleaser.yml"
expect_release_contract_failure \
	"FAIL: GoReleaser must create the GitHub release as a draft" \
	"the package release contract must reject a GoReleaser release that is published before verification"
restore_goreleaser_config

sed 's/^  replace_existing_draft: false$/  replace_existing_draft: true/' "${fixture}/.goreleaser.yml" >"${fixture}/.goreleaser.yml.tmp"
mv "${fixture}/.goreleaser.yml.tmp" "${fixture}/.goreleaser.yml"
expect_release_contract_failure \
	"FAIL: GoReleaser must not replace drafts by title" \
	"the package release contract must reject title-based draft replacement, which can delete another tag's draft"
restore_goreleaser_config

# The same-tag draft cleanup, the tag-before-publish ordering, the promote-latest
# reconciliation and the queue key each need a mutation that trips only their
# own check.
python3 - "${fixture}/.github/workflows/release.yml" <<'PY'
import re
import sys

path = sys.argv[1]
text = open(path).read()
start = text.index("      # A rerun after a later job failed rebuilds")
end = text.index("      - name: Run GoReleaser")
open(path, "w").write(text[:start] + text[end:])
PY
expect_release_contract_failure \
	'FAIL: the release job must have a "Remove a stale draft for this tag" step' \
	"the package release contract must reject a release job with no same-tag draft cleanup"
restore_release_workflows

# shellcheck disable=SC2016 # sed pattern for the literal workflow jq expression.
sed '/Remove a stale draft for this tag/,/Run GoReleaser/ s/\.draft and \.tag_name == \$tag/.draft/' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the stale-draft cleanup must delete nothing when no draft carries this tag" \
	"the package release contract must reject a cleanup that deletes another tag's draft"
restore_release_workflows

# shellcheck disable=SC2016 # sed pattern for the literal workflow awk program.
sed '/Remove a stale draft for this tag/,/Run GoReleaser/ s/NF \&\& \$2 != "github-actions\[bot\]"/0/' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the stale-draft cleanup must fail without deleting a same-tag draft that github-actions[bot] did not author" \
	"the package release contract must reject a cleanup that deletes a maintainer's same-tag draft"
restore_release_workflows

sed '/Remove a stale draft for this tag/,/Run GoReleaser/ s/-gt 1 \]/-gt 5 ]/' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the stale-draft cleanup must fail without deleting anything when more than one draft carries this tag" \
	"the package release contract must reject a cleanup that guesses between several same-tag drafts"
restore_release_workflows

# shellcheck disable=SC2016 # sed pattern for the literal workflow text.
sed 's/\*) patch_args+=(-f make_latest=false) ;;/*) ;;/' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the publish step must PATCH a stable release with make_latest=false" \
	"the package release contract must reject publishing a stable release without make_latest=false"
restore_release_workflows

# promote-latest must reconcile to published releases only: counting drafts
# lets an abandoned newer draft keep a verified patch off latest.
sed 's/select((\.draft | not) and (\.prerelease | not)/select((.prerelease | not)/' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: promote-latest must reconcile to the newest published stable release, ignoring drafts and prereleases" \
	"the package release contract must reject a latest job that reads drafts"
restore_release_workflows

sed '/Point GitHub latest at the newest published stable release/,/Point the latest image tag/ s/sort -V | tail -n 1/sort | tail -n 1/' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: promote-latest must pick the highest published stable version" \
	"the package release contract must reject a latest job that sorts versions lexically"
restore_release_workflows

sed "s/ \&\& !contains(github.ref_name, '-') }}\$/ }}/" "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the promote-latest condition must keep prerelease versions away from latest" \
	"the package release contract must reject a latest job that runs for prereleases"
restore_release_workflows

# Swap the version-tag step and the publish step. The mutated order is asserted
# before the contract runs, so this exercises Publish, Tag and not a duplicate.
python3 - "${fixture}/.github/workflows/release.yml" <<'PY'
import sys

path = sys.argv[1]
text = open(path).read()
tag_start = text.index("      # `imagetools create` copies the index server-side")
publish_start = text.index("      # Publishes the draft that verify-native-packages checked")
job_end = text.index("  # Moves GitHub's \"latest\" release and the GHCR `latest` tag")
tag_block = text[tag_start:publish_start]
publish_block = text[publish_start:job_end]
mutated = text[:tag_start] + publish_block + tag_block + text[job_end:]
names = [line for line in mutated.splitlines() if line.startswith("      - name: ")]
assert names.count("      - name: Tag the verified version") == 1, names
assert names.count("      - name: Publish the GitHub release") == 1, names
assert mutated.index("      - name: Publish the GitHub release") < mutated.index("      - name: Tag the verified version"), "swap did not put Publish before Tag"
open(path, "w").write(mutated)
PY
expect_release_contract_failure \
	"FAIL: the promote job must create and verify the version tag before it publishes the release (got: Publish the GitHub release|Tag the verified version|)" \
	"the package release contract must reject publishing the release before the version tag exists"
restore_release_workflows

sed 's/^      cancel-in-progress: false$/      cancel-in-progress: false\n      queue: max/' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: release.yml must not use the concurrency queue key" \
	"the package release contract must reject a queue key that actionlint does not accept"
restore_release_workflows

sed 's/converges on the newest published stable release/is eventually consistent/' "${fixture}/RELEASING.md" >"${fixture}/RELEASING.md.tmp"
mv "${fixture}/RELEASING.md.tmp" "${fixture}/RELEASING.md"
expect_release_contract_failure \
	"FAIL: RELEASING.md must document why an evicted promote-latest run is harmless" \
	"the package release contract must reject release docs that drop the latest reconciliation rationale"
cp RELEASING.md "${fixture}/RELEASING.md"

sed 's/^      - "staging-{{ .Version }}"$/      - "{{ .Version }}"/' "${fixture}/.goreleaser.yml" >"${fixture}/.goreleaser.yml.tmp"
mv "${fixture}/.goreleaser.yml.tmp" "${fixture}/.goreleaser.yml"
expect_release_contract_failure \
	"FAIL: dockers_v2 must push only the staging-{{ .Version }} tag" \
	"the package release contract must reject GoReleaser pushing the public version tag before verification"
restore_goreleaser_config

awk '
	/^  promote:$/ { skip = 1; next }
	skip && /^  [A-Za-z0-9_-]+:[[:space:]]*$/ { skip = 0 }
	!skip { print }
' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: release.yml must have a promote job" \
	"the package release contract must reject a release workflow with no promote job"
restore_release_workflows

sed '/^      - grype-published-image$/d' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the promote job must depend on grype-published-image" \
	"the package release contract must reject a promote job that does not wait for the Grype gate"
restore_release_workflows

sed '/^      - verify-native-packages$/d' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the promote job must depend on verify-native-packages" \
	"the package release contract must reject a promote job that does not wait for package verification"
restore_release_workflows

# shellcheck disable=SC2016 # literal workflow text to rewrite, not a shell expansion
sed 's#docker pull "ghcr.io/codeswhat/portwing@${DIGEST}"#docker pull "ghcr.io/codeswhat/portwing:${GITHUB_REF_NAME\#v}"#' \
	"${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: job verify-published must not resolve or pull a public image tag before promote" \
	"the package release contract must reject a verify job that re-resolves the version tag"
restore_release_workflows

sed 's#docker buildx imagetools create#docker buildx imagetools inspect#' \
	"${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the promote job must add the public tags to the verified digest" \
	"the package release contract must reject a promote job that no longer tags the verified digest"
restore_release_workflows

sed 's/draft=false/draft=true/' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the promote job must undraft the GitHub release" \
	"the package release contract must reject a promote job that never undrafts the release"
restore_release_workflows

sed 's#dist/artifacts.json#dist/other.json#g' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the release job must take the image digest from GoReleaser's dist/artifacts.json" \
	"the package release contract must reject a release job that stops reading the digest from artifacts.json"
restore_release_workflows

# shellcheck disable=SC2016 # literal workflow text to rewrite, not a shell expansion
awk '
	{ print }
	$0 == "          VERSION=\"${GITHUB_REF_NAME#v}\"" { print "          docker buildx imagetools inspect \"ghcr.io/codeswhat/portwing:staging-${VERSION}\" >/dev/null" }
' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the release job must not re-resolve the image from the registry" \
	"the package release contract must reject a release job that re-resolves the staging tag"
restore_release_workflows

sed 's#needs.verify-native-packages.outputs.release-id#needs.release.outputs.digest#' \
	"${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the promote job must publish the release id that verify-native-packages verified" \
	"the package release contract must reject a promote job that stops using the verified release id"
restore_release_workflows

sed 's#^            exit 0$#            exit 1#' \
	"${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the publish step must treat an already-published release with the same id and tag as success" \
	"the package release contract must reject a publish step that fails a rerun after the release was already published"
restore_release_workflows

# The draft is compared with what verify-native-packages saw: dropping the
# comparison, either end of the output wiring or one copy of the shared line
# must fail.
while IFS='|' read -r mutation expected description; do
	sed "${mutation}" "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
	mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
	expect_release_contract_failure "FAIL: ${expected}" "the package release contract must reject ${description}"
	restore_release_workflows
done <<'CASES'
s/if \[ "${fingerprint}" != "${ASSETS_FINGERPRINT}" \]; then/if false; then/|the publish step must refuse a draft with a replaced asset|a publish step that never compares the draft's assets
/^      assets-fingerprint: /d|verify-native-packages must export the fingerprint|a verify job that drops the fingerprint output
/^          ASSETS_FINGERPRINT: /d|the promote job must compare the draft with the asset fingerprint|a publish step that is not given the fingerprint
/ASSETS_FINGERPRINT.*exit 1; }$/,$ s/sort_by(\.id)/sort_by(.name)/|the publish step must fingerprint the draft's assets with the same line|fingerprint lines that drift apart
CASES

# shellcheck disable=SC2016 # sed pattern for the literal workflow expression.
sed "s#format('release-promote-{0}', github.ref)#'release-promote-stable'#" \
	"${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the promote job must group its concurrency per ref for every tag" \
	"the package release contract must reject a promote group shared across versions, which evicts a waiting promotion"
restore_release_workflows

# Each success condition in promote.if is load-bearing: with !cancelled() present,
# `needs` alone would let promote run after a failed need.
for required_result in release grype-published-image verify-native-packages verify-published; do
	if [ "${required_result}" = "verify-published" ]; then
		sed "/^      (needs.verify-published.result == 'success' ||\$/d" \
			"${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
	else
		sed "/^      needs.${required_result}.result == 'success' &&\$/d" \
			"${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
	fi
	mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
	expect_release_contract_failure \
		"FAIL: the promote condition must require needs.${required_result}.result == 'success'" \
		"the package release contract must reject a promote condition that no longer requires ${required_result} to succeed"
	restore_release_workflows
done

sed 's/\${{ !cancelled() &&$/${{ /' "${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the promote condition must keep !cancelled()" \
	"the package release contract must reject a promote condition without !cancelled()"
restore_release_workflows

sed "s/(needs.verify-published.result == 'skipped' && github.event.repository.visibility != 'public')/(needs.verify-published.result == 'skipped' || needs.grype-published-image.result == 'skipped')/" \
	"${fixture}/.github/workflows/release.yml" >"${fixture}/.github/workflows/release.yml.tmp"
mv "${fixture}/.github/workflows/release.yml.tmp" "${fixture}/.github/workflows/release.yml"
expect_release_contract_failure \
	"FAIL: the promote condition must keep the private-repository skip exception, limited to verify-published" \
	"the package release contract must reject a promote condition that tolerates a skipped scan"
restore_release_workflows

release_major="${release_version%%.*}"
rc_version="$((10#${release_major} + 1)).0.0-rc.1"
python3 - "${fixture}" "${release_version}" "${rc_version}" <<'PY'
import json
from pathlib import Path
import subprocess
import sys

root = Path(sys.argv[1])
current, candidate = sys.argv[2:]
paths = subprocess.check_output([
    "git", "-C", str(root), "grep", "-l", "-F", "--", current, "--",
    "*.md", "*.mdx", "*.ts", "*.tsx", "*.yaml", "*.yml", "*.txt",
    ":(exclude)CHANGELOG.md", ":(exclude)scripts/**",
    ":(exclude)docs/content/docs/v[0-9]*",
], text=True).splitlines()
for name in paths:
    path = root / name
    path.write_text(path.read_text().replace(current, candidate))
meta_path = root / "docs/content/docs/current/meta.json"
meta = json.loads(meta_path.read_text())
meta["title"] = "v" + ".".join(candidate.split(".")[:2])
meta_path.write_text(json.dumps(meta, indent=2) + "\n")
compatibility = root / "COMPATIBILITY.md"
compatibility.write_text(compatibility.read_text().replace(
    f"v{candidate} (release metadata)", f"v{candidate} (release candidate)"))
changelog = root / "CHANGELOG.md"
entry = f"## [Unreleased]\n\n## [v{candidate}] - 2026-10-15\n\n- Release candidate."
changelog.write_text(changelog.read_text().replace("## [Unreleased]", entry, 1))
PY
expect_release_contract_success \
	"consistent RC metadata must pass the package release contract"

rc_example="${fixture}/examples/docker-compose.edge.yml"
cp "${rc_example}" "${fixture}/rc-example"
for stale_rc in "${rc_version%1}2" "${rc_version}.extra" "${rc_version%%-rc.*}"; do
	python3 - "${rc_example}" "${rc_version}" "${stale_rc}" <<'PY'
from pathlib import Path
import sys

path = Path(sys.argv[1])
path.write_text(path.read_text().replace(sys.argv[2], sys.argv[3]))
PY
	expect_release_contract_failure \
		"active release examples must use ${rc_version}" \
		"an RC release must reject mismatched image version ${stale_rc}"
	cp "${fixture}/rc-example" "${rc_example}"
done

# Every cosign signer goes through the shared lock: unwrapping any one of the
# five must fail, as must a signer pointed at its own lock.
restore_goreleaser_config
for signer in 1 2 3 4 5; do
	awk -v signer="${signer}" '
		/cmd: flock$/ && ++seen == signer { sub(/flock$/, "cosign") }
		{ print }
	' .goreleaser.yml >"${fixture}/.goreleaser.yml"
	expect_release_contract_failure \
		"FAIL: every cosign signer must run through the shared lock" \
		"the package release contract must reject unlocked cosign signer ${signer}"
done
awk '/portwing-cosign\.lock"$/ && ++seen == 2 { sub(/cosign\.lock/, "other.lock") } { print }' \
	.goreleaser.yml >"${fixture}/.goreleaser.yml"
expect_release_contract_failure \
	"FAIL: every cosign signer must run through the shared lock" \
	"the package release contract must reject a signer holding a different lock"

# Re-indenting the signer lists (still valid YAML) must not hide an unlocked one.
for indent in 0 4; do
	awk -v indent="${indent}" '
		/^[^[:space:]#]/ { in_signers = ($0 ~ /^(signs|docker_signs):/) }
		in_signers && /cmd: flock$/ && !unlocked++ { sub(/flock$/, "cosign") }
		in_signers && /^  / { $0 = (indent == 0) ? substr($0, 3) : "  " $0 }
		{ print }
	' .goreleaser.yml >"${fixture}/.goreleaser.yml"
	expect_release_contract_failure \
		"FAIL: every cosign signer must run through the shared lock" \
		"the package release contract must reject an unlocked signer in a list indented by ${indent}"
done
awk '
	/^  - id: checksums-sigstore$/ { skip = 1; next }
	skip && /^  [-#]/ { skip = 0 }
	!skip { print }
' .goreleaser.yml >"${fixture}/.goreleaser.yml"
expect_release_contract_failure \
	"expected exactly 4 signs and 1 docker_signs entries" \
	"the package release contract must reject a deleted signer"
awk '
	/^docker_signs:$/ { skip = 1; next }
	skip && /^[^[:space:]#]/ { skip = 0 }
	!skip { print }
' .goreleaser.yml >"${fixture}/.goreleaser.yml"
expect_release_contract_failure \
	"expected exactly 4 signs and 1 docker_signs entries" \
	"the package release contract must reject a deleted docker_signs"
for verb in sign-blob sign; do
	awk -v line="      - \"${verb}\"" '$0 == line && !dropped++ { next } { print }' \
		.goreleaser.yml >"${fixture}/.goreleaser.yml"
	expect_release_contract_failure \
		"FAIL: every cosign signer must run through the shared lock" \
		"the package release contract must reject a signer without its ${verb} verb"
done
restore_goreleaser_config

# The cut's CI wait is long enough and fits inside its job limit.
for mutation in 's/max-attempts: "180"/max-attempts: "76"/' 's/timeout-minutes: 60/timeout-minutes: 50/'; do
	sed "${mutation}" .github/workflows/release-cut.yml >"${fixture}/.github/workflows/release-cut.yml"
	expect_release_contract_failure \
		"FAIL: release-cut.yml must wait at least 45 minutes for CI" \
		"the package release contract must reject ${mutation}"
done
restore_release_workflows

printf '%s %s\n' "${case_number}" "${cases_ran}" >"${result}.count"
