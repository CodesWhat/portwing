#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# First lefthook pre-push command. git feeds the hook one line per ref on stdin
# ("<local ref> <local sha> <remote ref> <remote sha>"), and lefthook hands that
# stdin to a single command, so this one records whether the push only deletes
# refs. The heavy commands skip when it did, since there is nothing to check.
#
# For any other push it also records each pushed commit as a "source <sha>"
# line. scripts/ci/changed-go-packages.sh scopes its package list from HEAD, so
# it uses those lines to notice a push of some branch other than the checked-out
# one and widen to the whole module instead of checking nothing.
set -euo pipefail

state="$(git rev-parse --git-dir)/portwing-prepush-scope"
zero="0000000000000000000000000000000000000000"
lines=0
non_delete=0
sources=""
while read -r _ local_sha _ _; do
	lines=$((lines + 1))
	case "$local_sha" in
	"" | "$zero" | 0000000000000000000000000000000000000000000000000000000000000000) ;;
	*)
		non_delete=1
		sources+="source ${local_sha}"$'\n'
		;;
	esac
done

if [ "$lines" -gt 0 ] && [ "$non_delete" -eq 0 ]; then
	echo delete >"$state"
	echo "Delete-only push: skipping the heavy pre-push checks."
else
	{
		echo push
		printf '%s' "$sources"
	} >"$state"
fi
