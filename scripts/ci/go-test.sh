#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
set -euo pipefail

module_directory="${MODULE_DIRECTORY:-.}"
case "${module_directory}" in
/* | *..*)
	echo "invalid MODULE_DIRECTORY: ${module_directory}" >&2
	exit 2
	;;
esac

repository_root="$(pwd -P)"
artifact_directory="${repository_root}/artifacts/go-test"
rm -rf "${artifact_directory}"
mkdir -p "${artifact_directory}"
cd "${module_directory}"

go mod verify

if ! tidy_diff="$(go mod tidy -diff 2>&1)"; then
	echo "go.mod/go.sum are not tidy; run 'go mod tidy' and commit:" >&2
	echo "${tidy_diff}" >&2
	exit 1
fi

format_diff="$(gofmt -l .)"
if [ -n "${format_diff}" ]; then
	echo "gofmt differences found; run 'gofmt -w .' and commit:" >&2
	echo "${format_diff}" >&2
	exit 1
fi

go vet ./...
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "${artifact_directory}/portwing" ./cmd/portwing

package_list="$(go list ./internal/... ./cmd/...)"
packages=()
while IFS= read -r package; do
	[ -n "${package}" ] || continue
	case "${package}" in
	*/internal/banner/gen) continue ;;
	esac
	packages+=("${package}")
done <<<"${package_list}"
if [ "${#packages[@]}" -eq 0 ]; then
	echo "go list returned no testable packages" >&2
	exit 1
fi

coverage_file="${artifact_directory}/coverage.out"
go test -race -shuffle=on -covermode=atomic -coverprofile="${coverage_file}" ${packages[@]+"${packages[@]}"}

# Run every benchmark once, without timing it. The monthly benchmark run is the
# only other place they run, and one broken benchmark stops its comparison.
go test -run='^$' -bench=. -benchtime=1x ${packages[@]+"${packages[@]}"}

# The 97.6% floor comes from the reported 98.61% main coverage minus one
# point, rounded down to a tenth. The exact dev build measured 99.2% in run
# 50938527390. Keep COVERAGE.md and ci-adapters.test.mjs in step with this value.
COVERAGE_MIN="${COVERAGE_MIN:-97.6}"
if [[ ! ${COVERAGE_MIN} =~ ^[0-9]+([.][0-9]+)?$ ]]; then
	echo "COVERAGE_MIN must be a non-negative decimal percentage" >&2
	exit 2
fi
total="$(go tool cover -func="${coverage_file}" | awk '/^total:/ { print $3 }' | tr -d '%')"
echo "Total statement coverage: ${total}% (floor ${COVERAGE_MIN}%)"
awk -v total="${total}" -v minimum="${COVERAGE_MIN}" 'BEGIN { exit (total + 0 >= minimum + 0) ? 0 : 1 }' || {
	echo "coverage ${total}% is below the ${COVERAGE_MIN}% floor" >&2
	exit 1
}
