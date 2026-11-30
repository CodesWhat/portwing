#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Scopes the lefthook pre-push gate to what a push changes.
#
#   changed-go-packages.sh [remote]            Go packages to test and lint
#   changed-go-packages.sh --files [remote]    every changed file, one per line
#
# The base is the merge-base of HEAD with the push target: <remote>/dev/v1.0 by
# default, <remote>/main when HEAD descends from main without dev (a hotfix
# cut from main). `origin` stands in when <remote> has no such ref. A brand-new
# branch needs no special case, because the merge-base does not depend on the
# branch existing on the remote. PREPUSH_BASE overrides the base ref.
#
# Packages are printed as ./relative/dir, one per line, for every directory with
# a changed .go file or a changed testdata/ file beneath it. A change to go.mod,
# go.sum or .golangci.yml prints ./... instead, because those alter what every
# package builds or is judged against.
#
# A directory that held a changed .go file but has none left (a deleted
# package) prints ./... too: `go test` cannot load it, but a surviving importer
# may no longer compile, and only the whole module shows that. The embedded
# banner asset (internal/banner/*.ans) counts as a change to its package.
#
# The list is scoped from HEAD, so a push of any other local commit would be
# checked against the wrong tree. scripts/ci/prepush-scope.sh refuses such a push
# and records the pushed commits in the git dir; should one that differs from
# HEAD be recorded anyway, the whole module is printed.
#
# With no usable base ref the whole module is printed: failing toward the full
# run is safe, failing toward nothing is not.
set -euo pipefail

mode=packages
if [ "${1:-}" = "--files" ]; then
	mode=files
	shift
fi
remote="${1:-origin}"

ref_exists() { git rev-parse --verify --quiet "$1^{commit}" >/dev/null; }

pick_base() {
	if [ -n "${PREPUSH_BASE:-}" ]; then
		ref_exists "$PREPUSH_BASE" && git merge-base HEAD "$PREPUSH_BASE"
		return
	fi
	local dev_base="" main_base="" r
	for r in "$remote" origin; do
		if [ -z "$dev_base" ] && ref_exists "refs/remotes/$r/dev/v1.0"; then
			dev_base="$(git merge-base HEAD "refs/remotes/$r/dev/v1.0" 2>/dev/null || true)"
		fi
		if [ -z "$main_base" ] && ref_exists "refs/remotes/$r/main"; then
			main_base="$(git merge-base HEAD "refs/remotes/$r/main" 2>/dev/null || true)"
		fi
	done
	if [ -n "$dev_base" ] && [ -n "$main_base" ]; then
		# Prefer main only when its merge-base is strictly closer to HEAD.
		if [ "$dev_base" != "$main_base" ] && git merge-base --is-ancestor "$dev_base" "$main_base"; then
			echo "$main_base"
		else
			echo "$dev_base"
		fi
	elif [ -n "$dev_base" ]; then
		echo "$dev_base"
	elif [ -n "$main_base" ]; then
		echo "$main_base"
	fi
}

# True when the pre-push scope step recorded a pushed commit that is not HEAD.
# A recorded commit that cannot be resolved counts as different.
foreign_source() {
	local state head key sha resolved
	state="$(git rev-parse --git-dir)/portwing-prepush-scope"
	[ -f "$state" ] || return 1
	head="$(git rev-parse --verify --quiet 'HEAD^{commit}' || true)"
	while read -r key sha; do
		[ "$key" = source ] || continue
		resolved="$(git rev-parse --verify --quiet "${sha}^{commit}" 2>/dev/null || true)"
		[ -n "$head" ] && [ "$resolved" = "$head" ] || return 0
	done <"$state"
	return 1
}

base="$(pick_base || true)"
if [ -z "$base" ] || foreign_source; then
	if [ "$mode" = files ]; then
		git ls-files
	else
		echo "./..."
	fi
	exit 0
fi

changed="$(git diff --name-only --no-renames "$base" HEAD)"

if [ "$mode" = files ]; then
	[ -n "$changed" ] && printf '%s\n' "$changed"
	exit 0
fi

if grep -Eq '^(go\.mod|go\.sum|\.golangci\.ya?ml)$' <<<"$changed"; then
	echo "./..."
	exit 0
fi

dirs=""
while IFS= read -r file; do
	[ -n "$file" ] || continue
	dir=""
	case "$file" in
	testdata/*) dir="." ;;
	*/testdata/*) dir="${file%%/testdata/*}" ;;
	*.go) dir="$(dirname "$file")" ;;
	internal/banner/*.ans) dir="internal/banner" ;;
	esac
	[ -n "$dir" ] || continue
	dirs+="${dir}"$'\n'
done <<<"$changed"

[ -n "$dirs" ] || exit 0

root="$(git rev-parse --show-toplevel)"
pkgs=""
while IFS= read -r dir; do
	[ -n "$dir" ] || continue
	if ! compgen -G "${root}/${dir}/*.go" >/dev/null; then
		# No .go files left: the package was deleted, and its importers can't be
		# named from here.
		echo "./..."
		exit 0
	fi
	if [ "$dir" = "." ]; then pkgs+=$'.\n'; else pkgs+="./${dir}"$'\n'; fi
done < <(printf '%s' "$dirs" | sort -u)
printf '%s' "$pkgs"
