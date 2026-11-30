#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# First lefthook pre-push command. git feeds the hook one line per ref on stdin
# ("<local ref> <local sha> <remote ref> <remote sha>"), and lefthook hands that
# stdin to a single command, so this one records whether the push only deletes
# refs. The heavy commands skip when it did, since there is nothing to check.
#
# Every check after this one runs against the checked-out tree, so a push whose
# source commit is not HEAD would be validated against the wrong code: a broken
# commit on the pushed branch could pass against a healthy HEAD. Such a push is
# refused here, before any check runs, with a message to check the branch out.
# The exception is a source commit that is already reachable from a remote-
# tracking ref (the runbook's "git push origin origin/main:dev/v1.0"): it adds
# no new code, so there is nothing for the checks to validate and it is let
# through without being recorded. A push made only of such commits skips the
# heavy checks like a delete-only push.
#
# For any other push it also records each pushed commit as a "source <sha>"
# line, which scripts/ci/changed-go-packages.sh re-checks against HEAD.
set -euo pipefail

state="$(git rev-parse --git-dir)/portwing-prepush-scope"
zero="0000000000000000000000000000000000000000"
lines=0
non_delete=0
new_code=0
sources=""
foreign=""
head="$(git rev-parse --verify --quiet 'HEAD^{commit}' || true)"
while read -r local_ref local_sha _ _; do
	lines=$((lines + 1))
	case "$local_sha" in
	"" | "$zero" | 0000000000000000000000000000000000000000000000000000000000000000) ;;
	*)
		non_delete=1
		resolved="$(git rev-parse --verify --quiet "${local_sha}^{commit}" 2>/dev/null || true)"
		if [ -n "$head" ] && [ "$resolved" = "$head" ]; then
			new_code=1
			sources+="source ${local_sha}"$'\n'
		elif [ -n "$resolved" ] && [ -n "$(git for-each-ref --count=1 --format=x --contains "$resolved" refs/remotes)" ]; then
			# Already on a remote: this push adds no new code.
			:
		else
			new_code=1
			sources+="source ${local_sha}"$'\n'
			foreign+="  ${local_ref} (${local_sha})"$'\n'
		fi
		;;
	esac
done

if [ -n "$foreign" ]; then
	{
		echo "Refusing to push: the pre-push checks run against the checked-out tree,"
		echo "and this push sends a commit that is not HEAD:"
		printf '%s' "$foreign"
		echo "Check out the branch you are pushing (git switch <branch>), then push again."
	} >&2
	exit 1
fi

if [ "$lines" -gt 0 ] && [ "$non_delete" -eq 0 ]; then
	echo delete >"$state"
	echo "Delete-only push: skipping the heavy pre-push checks."
elif [ "$new_code" -eq 0 ]; then
	echo delete >"$state"
	echo "Push of commits already on a remote: skipping the heavy pre-push checks."
else
	{
		echo push
		printf '%s' "$sources"
	} >"$state"
fi
