#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Print the Gremlins --exclude-files pattern that scopes one leg of the
# split ./internal/docker mutation run to its share of the package's files.
#
# Gremlins reruns the whole package's tests for every mutant, so the compose
# stack's ~9,000 production lines turned one leg into a 2 hour job that the
# 120 minute timeout cancelled (run 48967838968: 1,463 mutants decided, still
# running). The package is measured in four legs instead. All four run the
# same tests; they differ in which files get mutants.
#
#   docker                  everything that isn't compose*.go
#   docker-compose          compose.go and the files that decide what a request
#                           may do: guard, host, load, project, registry config
#                           and trust
#   docker-compose-txn      the transaction journal's core: compose_txn.go,
#                           compose_txn_fd.go and compose_txn_guard.go
#   docker-compose-runtime  the rest of what runs an update: the displaced
#                           entries and retained operations
#                           (compose_txn_displaced*, compose_txn_retain), the
#                           sandbox, the process group, the pinned stack
#                           directory and the no-replace rename
#
# One category is mutated by no leg: compose_integration_hooks.go is built only
# with the integration tag, so the unit tests Gremlins runs can't reach a mutant
# in it, and each one would count against mutator coverage.
#
# The legs are defined here, by file, rather than by a pattern in the workflow,
# so the gating matrix and the advisory matrix can't drift apart. A production
# file in neither a leg nor that category is an error, not a silent hole: a leg that skipped it
# would pass with the file never mutated. scripts/mutation-config.test.mjs runs
# this against the real directory and checks every file lands in exactly one leg.
#
# Usage: mutation-exclude-files.sh <leg> [directory]
#
# Prints one RE2 pattern (no commas: Gremlins splits the flag on them) matching
# the files the leg must NOT mutate. Gremlins matches it unanchored against the
# file's path, hence the (^|/) prefix.

set -euo pipefail
export LC_ALL=C

leg="${1:-}"
dir="${2:-internal/docker}"

case "${leg}" in
docker | docker-compose | docker-compose-txn | docker-compose-runtime) ;;
*)
	echo "mutation-exclude-files: unknown leg '${leg}' (want docker, docker-compose, docker-compose-txn or docker-compose-runtime)" >&2
	exit 1
	;;
esac

if [ ! -d "${dir}" ]; then
	echo "mutation-exclude-files: ${dir} is not a directory" >&2
	exit 1
fi

# The leg a production file belongs to.
leg_of() {
	case "$1" in
	# Built only with -tags integration: no leg.
	compose_integration_hooks.go)
		echo integration-only
		;;
	compose.go | compose_guard.go | compose_host.go | \
		compose_label.go | compose_load.go | compose_project.go | compose_registry_config.go | compose_trust.go)
		echo docker-compose
		;;
	compose_txn.go | compose_txn_fd.go | compose_txn_guard.go)
		echo docker-compose-txn
		;;
	compose_txn*.go | compose_sandbox*.go | compose_procgroup*.go | compose_pin*.go | compose_rename_noreplace*.go)
		echo docker-compose-runtime
		;;
	compose*.go)
		echo unassigned
		;;
	*)
		echo docker
		;;
	esac
}

excluded=""
for path in "${dir}"/*.go; do
	[ -e "${path}" ] || continue
	file="${path##*/}"
	case "${file}" in
	*_test.go) continue ;;
	esac
	owner="$(leg_of "${file}")"
	if [ "${owner}" = "unassigned" ]; then
		echo "mutation-exclude-files: ${file} belongs to no leg; add it to leg_of in scripts/ci/mutation-exclude-files.sh" >&2
		exit 1
	fi
	[ "${owner}" = "${leg}" ] && continue
	excluded="${excluded:+${excluded}|}${file//./[.]}"
done

if [ -z "${excluded}" ]; then
	echo "mutation-exclude-files: nothing to exclude for ${leg} in ${dir}; the split is not doing anything" >&2
	exit 1
fi

printf '(^|/)(%s)$\n' "${excluded}"
