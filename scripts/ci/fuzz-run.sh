#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
set -euo pipefail

# Shared retry/classify engine for a single `go test -fuzz` target. Owns the
# two crash-message phrases and the -fuzztime boundary-flake retry so
# lefthook.yml, scripts/ci/go-fuzz.sh, quality-fuzz-nightly.yml and
# quality-fuzz-monthly.yml each become a call into this script instead of
# reimplementing the loop four times. See PW-5.10.
#
# Usage: fuzz-run.sh <pkg> <target> <fuzztime>
#
# Env:
#   FUZZ_RETRIES      total attempts before giving up on a boundary flake
#                      (default 2, matching every current caller). Must be a
#                      positive integer from 1 to 100; an unset/empty value
#                      falls back to the default instead of failing, but 0, a
#                      negative number, anything non-numeric, or anything
#                      above 100 (including a digit string too large for
#                      bash's own integer ops) is a misconfiguration and is
#                      rejected up front as kind=error, status=2 — never
#                      silently treated as "no attempts" and reported as
#                      kind=flake
#   FUZZ_TIMEOUT      passed as `go test -timeout`; the flag is omitted when
#                      this is unset, so `go test`'s own default applies
#   FUZZ_PARALLEL     passed as `go test -parallel`; omitted when unset
#   FUZZ_MINIMIZE_TIME passed as `go test -fuzzminimizetime`; 5s when unset,
#                      omitted when set to empty. Go's 60s default lets one
#                      new input pin a worker at 0 execs/s for a minute.
#   FUZZ_OUTPUT_FILE  appended with `kind=`, `reason=` (crash only) and
#                      `status=` lines — point this at $GITHUB_OUTPUT to wire
#                      the classification straight into a workflow step's
#                      outputs
#   FUZZ_LOG_FILE     appended with every attempt's raw `go test` output
#   FUZZ_ATTEMPT_HOOK command invoked with the attempt number as $1 after
#                      each failed attempt, before it is classified — used by
#                      go-fuzz.sh to snapshot the corpus per attempt
#
# Exit codes: 0 pass, 1 crash, 2 error, 3 flake after retries exhausted,
# 4 killed by SIGTERM (a lost runner or a job timeout, not a code failure).

pkg="${1:?usage: fuzz-run.sh <pkg> <target> <fuzztime>}"
target="${2:?usage: fuzz-run.sh <pkg> <target> <fuzztime>}"
fuzztime="${3:?usage: fuzz-run.sh <pkg> <target> <fuzztime>}"

retries="${FUZZ_RETRIES:-2}"

annotate_prefix=""
warn_prefix=""
if [ "${GITHUB_ACTIONS:-}" = "true" ]; then
	annotate_prefix="::error::"
	warn_prefix="::warning::"
fi

emit() {
	if [ -n "${FUZZ_OUTPUT_FILE:-}" ]; then
		if ! echo "$1" >>"${FUZZ_OUTPUT_FILE}"; then
			echo "${annotate_prefix}${target}: FUZZ_OUTPUT_FILE could not be updated." >&2
			exit 2
		fi
	fi
}

runner_error() {
	echo "${annotate_prefix}${target}: $1" >&2
	emit "kind=error"
	emit "status=2"
	exit 2
}

reject_retries() {
	emit "kind=error"
	emit "status=2"
	echo "${annotate_prefix}FUZZ_RETRIES must be a positive integer between 1 and 100, got '${retries}'." >&2
	exit 2
}

# Validate before anything is created (mktemp/trap) or attempted: a
# malformed FUZZ_RETRIES (0, negative, non-numeric) used to skip the while
# loop's body entirely and fall straight through to the kind=flake tail
# with rc still unset, which either misreported a configuration error as a
# flake or aborted on the unbound variable depending on the bash build.
case "${retries}" in
'' | *[!0-9]*)
	reject_retries
	;;
esac
# Bound the digit count before any arithmetic comparison touches it: a
# huge digit string (e.g. 999999999999999999999999999) passes the
# digits-only check above but overflows bash's integer ops, and
# `[ "${retries}" -lt 1 ]` then fails with "integer expression expected"
# instead of returning true or false. An `if` condition is exempt from
# `set -e`, so that failure is silently treated as false, the value slips
# through unvalidated, and the same overflow later makes the while loop's
# own `-le` comparison behave the same way — skipping the loop body and
# leaving `rc` unset for the kind=flake tail under `set -u`. Three digits
# (max 999) keeps every later comparison safely inside any shell's native
# integer range.
if [ "${#retries}" -gt 3 ]; then
	reject_retries
fi
if [ "${retries}" -lt 1 ] || [ "${retries}" -gt 100 ]; then
	reject_retries
fi

if ! attempt_log="$(mktemp)"; then
	runner_error "could not create the attempt log."
fi
# `$?` at the moment the trap fires is this script's own pending exit code
# (0-4, from whichever `exit N` triggered it) — capture and re-exit with it
# explicitly. Cleanup runs with errexit still active in the trap's own
# context, so a bare `rm -rf "${attempt_log}"` that fails (e.g. its parent
# directory lost write permission) would abort the trap right there and
# let rm's own exit status silently replace the one being preserved; `||
# true` keeps a failed cleanup from ever touching the exit code.
# shellcheck disable=SC2154 # exit_code is assigned inside the trap string itself.
trap 'exit_code=$?; rm -rf "${attempt_log}" || true; exit "${exit_code}"' EXIT

go_test_args=(-run='^$' -fuzz="^${target}\$" -fuzztime="${fuzztime}")
if [ -n "${FUZZ_TIMEOUT:-}" ]; then
	go_test_args+=(-timeout="${FUZZ_TIMEOUT}")
fi
if [ -n "${FUZZ_PARALLEL:-}" ]; then
	go_test_args+=(-parallel="${FUZZ_PARALLEL}")
fi
fuzz_minimize_time="${FUZZ_MINIMIZE_TIME-5s}"
if [ -n "${fuzz_minimize_time}" ]; then
	go_test_args+=(-fuzzminimizetime="${fuzz_minimize_time}")
fi
go_test_args+=("${pkg}")

attempt=1
while [ "${attempt}" -le "${retries}" ]; do
	# Capture both sides of the pipe: `go test`'s own exit code (rc, driving
	# every classification below) and tee's (tee_rc). The old
	# `... | tee ... || rc=...` only ever saw the pipeline's overall status,
	# so tee losing its write (a full disk, an unwritable attempt-log path)
	# silently discarded the attempt's output and this loop classified
	# whatever was left as if `go test` had run cleanly.
	set +e
	go test "${go_test_args[@]}" 2>&1 | tee "${attempt_log}"
	pipe_status=("${PIPESTATUS[@]}")
	set -e
	rc="${pipe_status[0]}"
	tee_rc="${pipe_status[1]}"

	if [ "${tee_rc}" -ne 0 ]; then
		emit "kind=error"
		emit "status=2"
		echo "${annotate_prefix}${target}: tee to the attempt log failed (exit ${tee_rc}); cannot classify this attempt's output." >&2
		exit 2
	fi

	if [ -n "${FUZZ_LOG_FILE:-}" ]; then
		if ! cat "${attempt_log}" >>"${FUZZ_LOG_FILE}"; then
			runner_error "FUZZ_LOG_FILE could not be updated."
		fi
	fi

	if [ "${rc}" -eq 0 ]; then
		emit "kind=pass"
		emit "status=0"
		exit 0
	fi

	if [ -n "${FUZZ_ATTEMPT_HOOK:-}" ]; then
		if ! "${FUZZ_ATTEMPT_HOOK}" "${attempt}"; then
			runner_error "FUZZ_ATTEMPT_HOOK failed; the attempt could not be retained."
		fi
	fi

	if grep -q "Failing input written to testdata" "${attempt_log}"; then
		emit "kind=crash"
		emit "reason=first-discovery"
		emit "status=${rc}"
		echo "${annotate_prefix}${target} found a crashing input (matched 'Failing input written to testdata') — commit it to the seed corpus and fix the regression." >&2
		exit 1
	fi

	# The committed seed corpus already holds a crasher from a prior run, so
	# Go re-tests it before generating anything new and never reaches the
	# "Failing input written" path above. Same finding, different message.
	if grep -q "failure while testing seed corpus entry" "${attempt_log}"; then
		emit "kind=crash"
		emit "reason=seed-regression"
		emit "status=${rc}"
		echo "${annotate_prefix}${target}'s committed seed corpus is failing (matched 'failure while testing seed corpus entry') — a previously-fixed crash has regressed." >&2
		exit 1
	fi

	# Killed by a signal, not a test failure. Checked after the crash phrases
	# so a real finding can never be reclassified, and before the flake/error
	# check below so a SIGTERM'd `go test` stops being labelled a code
	# regression. 137 is deliberately not matched here: it is ambiguous
	# between a teardown escalating to SIGKILL and the kernel OOM-killing a
	# fuzz target that ate the runner's memory, and the second one is a real
	# finding.
	if [ "${rc}" -eq 143 ]; then
		emit "kind=infra"
		emit "status=${rc}"
		echo "${annotate_prefix}${target}: killed by SIGTERM (exit 143), not a code failure." >&2
		exit 4
	fi

	if ! grep -q "context deadline exceeded" "${attempt_log}"; then
		emit "kind=error"
		emit "status=${rc}"
		echo "${annotate_prefix}${target} failed for a non-flake reason (exit ${rc})." >&2
		exit 2
	fi

	if [ "${attempt}" -lt "${retries}" ]; then
		echo "${warn_prefix}${target}: known -fuzztime boundary flake on attempt ${attempt}/${retries}." >&2
	fi
	attempt=$((attempt + 1))
done

emit "kind=flake"
emit "status=${rc}"
echo "${annotate_prefix}${target} hit the boundary flake on all ${retries} attempts." >&2
exit 3
