#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Runs the repo's shell contract scripts (scripts/*-test.sh) under the
# interpreter that invokes this script, and refuses to run unless that
# interpreter is bash 3.2, the macOS system bash. The scripts are written for
# it ("${arr[@]+...}" expansions, no associative arrays or mapfile), but
# nothing else exercises them there: `bash -n` only catches syntax, and the
# CI runners ship bash 5.
#
# Meant to run inside a bash:3.2 container (see ci-bash32.yml), where bash is
# a 3.2.57 build. The caller supplies git, jq, yq, GNU grep/sed/awk and
# coreutils; this script only verifies the interpreter and drives the loop.
#
# Scripts that need a toolchain the container doesn't carry, or that fail
# identically under bash 5 there (a tool difference, not a bash 3.2 one), are
# named in SKIPPED below with the reason. Every other *-test.sh runs, so a new script
# is covered by default and has to be added to the skip list on purpose.
set -euo pipefail

if [ "${BASH_VERSINFO[0]}" != "3" ] || [ "${BASH_VERSINFO[1]}" != "2" ]; then
	echo "FAIL: expected bash 3.2, running bash ${BASH_VERSION}" >&2
	exit 1
fi

# One path per line: <script>  <reason>
SKIPPED="
scripts/fuzz-replay-script-test.sh needs the Go toolchain to build a fixture package
scripts/go-direct-deps-test.sh needs the Go toolchain
scripts/cflite-initialize-test.sh needs a C compiler
scripts/fuzz-score-script-test.sh needs the Go toolchain to score a real target
scripts/cflite-config-test-test.sh fails the same way under bash 5 in this container: the fixture editor's awk differs from the runner's
scripts/check-grype-waiver-expiry-test.sh fails the same way under bash 5 in this container: yq prints a literal backslash-t for the entry query
scripts/security-grype-config-test-test.sh fails intermittently under bash 5 as well as 3.2 in this container, on its own fixture edits
"

is_skipped() {
	local line
	while IFS= read -r line; do
		[ -n "${line}" ] || continue
		[ "${line%% *}" = "$1" ] && return 0
	done <<<"${SKIPPED}"
	return 1
}

echo "Running shell contract scripts under bash ${BASH_VERSION}"

failed=0
ran=0
skipped=0
for script in scripts/*-test.sh; do
	if is_skipped "${script}"; then
		echo "SKIP ${script}"
		skipped=$((skipped + 1))
		continue
	fi
	ran=$((ran + 1))
	log="$(mktemp)"
	# Several of these scripts (and the nested ones the -test-test scripts
	# drive) pipe into `grep -q` under pipefail, so a fast writer can lose the
	# race to SIGPIPE and the script fails with no useful output, under any
	# bash. That race is not a bash 3.2 finding. A real incompatibility fails
	# every time, so a failing script gets up to two more attempts and a pass
	# after one is reported, not hidden.
	attempt=1
	while :; do
		status=0
		bash "${script}" >"${log}" 2>&1 || status=$?
		[ "${status}" -ne 0 ] && [ "${attempt}" -lt 3 ] || break
		attempt=$((attempt + 1))
	done
	if [ "${status}" -eq 0 ]; then
		if [ "${attempt}" -gt 1 ]; then
			echo "PASS ${script} (attempt ${attempt}; earlier attempts failed)"
			echo "::warning file=${script}::needed ${attempt} attempts under bash ${BASH_VERSION}; a pipefail/SIGPIPE race is the usual cause"
		else
			echo "PASS ${script}"
		fi
	else
		echo "FAIL ${script} (exit ${status})"
		sed 's/^/    /' "${log}"
		failed=$((failed + 1))
	fi
	rm -f "${log}"
done

echo "${ran} ran, ${skipped} skipped, ${failed} failed"
if [ "${ran}" -eq 0 ]; then
	echo "FAIL: no contract scripts found; run from the repository root" >&2
	exit 1
fi
[ "${failed}" -eq 0 ]
