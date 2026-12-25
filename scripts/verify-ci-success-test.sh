#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Runs the CI wait step of .github/actions/verify-ci-success against stub curl
# and sleep commands: transient API failures keep polling, permanent ones stop
# the wait, and no failed request ever counts as success.
set -euo pipefail

test_root="$(mktemp -d)"
trap 'rm -rf "${test_root}"' EXIT
mkdir -p "${test_root}/bin"

yq eval -r '.runs.steps[] | select(.name == "Wait for successful branch CI on target SHA") | .run' \
	.github/actions/verify-ci-success/action.yml >"${test_root}/step.sh"
if ! grep -Fq 'workflow_runs' "${test_root}/step.sh"; then
	echo "FAIL: could not extract the CI wait step from the verify-ci-success action" >&2
	exit 1
fi

# Each plan line answers one call, and the last line repeats:
#   <status, or "net"> <success|failed|truncated|-> [response header]
cat >"${test_root}/bin/curl" <<'STUB'
#!/usr/bin/env bash
headers=""
out=""
format=""
fail=0
while [ "$#" -gt 0 ]; do
	case "$1" in
	-D) headers="$2"; shift ;;
	-o) out="$2"; shift ;;
	-w) format="$2"; shift ;;
	-H | --max-time) shift ;;
	-f*) fail=1 ;;
	esac
	shift
done
echo call >>"${STUB_DIR}/calls"
call="$(grep -c . "${STUB_DIR}/calls")"
line="$(sed -n "${call}p" "${STUB_DIR}/plan")"
[ -n "${line}" ] || line="$(sed -n '$p' "${STUB_DIR}/plan")"
read -r status kind header <<<"${line}"
if [ "${status}" = net ]; then
	[ -z "${format}" ] || printf '000'
	echo "curl: (7) Failed to connect" >&2
	exit 7
fi
case "${kind}" in
success) body='{"workflow_runs":[{"status":"completed","conclusion":"success","head_branch":"main"}]}' ;;
failed) body='{"workflow_runs":[{"status":"completed","conclusion":"failure","head_branch":"main"}]}' ;;
truncated) body='{"workflow_runs":[' ;;
*) body='{"message":"error"}' ;;
esac
[ -z "${headers}" ] || printf 'HTTP/2 %s\r\n%s\r\n\r\n' "${status}" "${header}" >"${headers}"
if [ "${fail}" -eq 1 ] && [ "${status}" -ge 400 ]; then
	exit 22
fi
if [ -n "${out}" ]; then
	printf '%s' "${body}" >"${out}"
else
	printf '%s' "${body}"
fi
[ -z "${format}" ] || printf '%s' "${status}"
STUB
printf '#!/bin/sh\nexit 0\n' >"${test_root}/bin/sleep"
chmod +x "${test_root}/bin/curl" "${test_root}/bin/sleep"

failures=0

# check <description> <pass|fail> <calls> <output text> <plan line>...
check() {
	local description="$1"
	local expected="$2"
	local expected_calls="$3"
	local text="$4"
	local output
	local result=pass
	local calls
	shift 4

	printf '%s\n' "$@" >"${test_root}/plan"
	: >"${test_root}/calls"
	output="$(PATH="${test_root}/bin:${PATH}" STUB_DIR="${test_root}" \
		GITHUB_API_URL=https://api.invalid GITHUB_REPOSITORY=example/repo \
		GH_TOKEN=stub CI_WORKFLOW_ID=1 CI_WORKFLOW_NAME=CI TARGET_SHA=abc MAX_ATTEMPTS=3 \
		bash "${test_root}/step.sh" 2>&1)" || result=fail
	calls="$(grep -c . "${test_root}/calls" || true)"
	if [ "${result}" != "${expected}" ] || [ "${calls}" -ne "${expected_calls}" ] ||
		! grep -Fq -- "${text}" <<<"${output}"; then
		echo "FAIL: ${description} (wanted ${expected} after ${expected_calls} calls with '${text}', got ${result} after ${calls})" >&2
		echo "${output}" >&2
		failures=$((failures + 1))
	fi
}

found="Found successful CI push run"

check "a 5xx is retried" pass 2 "HTTP 502" "502 -" "200 success"
check "a network error is retried" pass 2 "network error (curl exit 7)" "net -" "200 success"
check "a truncated body is retried" pass 2 "unreadable response" "200 truncated" "200 success"
check "a 429 is retried" pass 2 "HTTP 429" "429 -" "200 success"
check "a primary rate limit 403 is retried" pass 2 "rate limited" "403 - x-ratelimit-remaining: 0" "200 success"
check "a secondary rate limit 403 is retried" pass 2 "rate limited" "403 - Retry-After: 60" "200 success"
check "persistent errors run out of attempts" fail 3 "Last poll failed: HTTP 503" "503 -"
check "persistent network errors run out of attempts" fail 3 "Timed out" "net -"
check "a 401 stops the wait" fail 1 "::error::HTTP 401" "401 -" "200 success"
check "a permission 403 stops the wait" fail 1 "::error::HTTP 403" "403 - x-ratelimit-remaining: 4999" "200 success"
check "a 404 stops the wait" fail 1 "::error::HTTP 404" "404 -" "200 success"
check "another client error stops the wait" fail 1 "Unexpected HTTP 422" "422 -" "200 success"
check "an error response listing a success is not success" fail 3 "Timed out" "500 success"
check "a successful run is found" pass 1 "${found}" "200 success"
check "completed runs without success stop the wait" fail 1 "completed without success" "200 failed"

if [ "${failures}" -ne 0 ]; then
	exit 1
fi
echo "verify-ci-success action tests passed."
