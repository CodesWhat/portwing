#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Tests scripts/ci/changed-go-packages.sh against throwaway git repos.
set -euo pipefail

# A git hook (lefthook runs this on pre-push) exports GIT_DIR, GIT_INDEX_FILE and
# friends; inherited, they would point every fixture repo at the real one.
while IFS= read -r name; do unset "$name"; done < <(env | sed -n 's/^\(GIT_[A-Za-z_]*\)=.*/\1/p')

script="$(cd "$(dirname "$0")" && pwd)/changed-go-packages.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failures=0

fail() {
	echo "FAIL: $1" >&2
	failures=$((failures + 1))
}

git_q() { git -c user.name=t -c user.email=t@example.invalid -c commit.gpgsign=false "$@"; }

# Builds a repo with a base commit, an origin/dev/v1.0 ref on it, and a feature
# branch checked out. Prints the repo path.
new_repo() {
	local dir="$tmp/$1"
	mkdir -p "$dir/internal/a" "$dir/internal/b/testdata" "$dir/internal/gone"
	git_q -C "$dir" init -q -b dev/v1.0
	printf 'module example.invalid/m\n\ngo 1.22\n' >"$dir/go.mod"
	: >"$dir/go.sum"
	printf 'package a\n' >"$dir/internal/a/a.go"
	printf 'package b\n' >"$dir/internal/b/b.go"
	printf 'x\n' >"$dir/internal/b/testdata/in.txt"
	printf 'package gone\n' >"$dir/internal/gone/g.go"
	printf '# docs\n' >"$dir/README.md"
	git_q -C "$dir" add -A
	git_q -C "$dir" commit -q -m base
	git_q -C "$dir" update-ref refs/remotes/origin/dev/v1.0 HEAD
	git_q -C "$dir" checkout -q -b feature
	echo "$dir"
}

expect() {
	local label="$1" dir="$2" want="$3"
	shift 3
	local got
	got="$(cd "$dir" && bash "$script" "$@")"
	if [ "$got" != "$want" ]; then
		fail "$label: want [$want], got [$got]"
	fi
}

# One package changed.
repo="$(new_repo one-package)"
printf 'package a\n\nvar X = 1\n' >"$repo/internal/a/a.go"
git_q -C "$repo" commit -q -am "change a"
expect "one package" "$repo" "./internal/a"

# testdata-only change counts for the owning package; two changes sort and dedupe.
repo="$(new_repo testdata)"
printf 'y\n' >"$repo/internal/b/testdata/in.txt"
printf 'package a\n\nvar X = 1\n' >"$repo/internal/a/a.go"
printf 'package a\n\nvar Y = 1\n' >"$repo/internal/a/a2.go"
git_q -C "$repo" add -A
git_q -C "$repo" commit -q -m "testdata and a"
expect "testdata plus package" "$repo" "$(printf './internal/a\n./internal/b')"

# go.mod change widens to the whole module.
repo="$(new_repo gomod)"
printf 'module example.invalid/m\n\ngo 1.23\n' >"$repo/go.mod"
git_q -C "$repo" commit -q -am "bump go"
expect "go.mod" "$repo" "./..."

# go.sum change widens too.
repo="$(new_repo gosum)"
printf 'h1:x\n' >"$repo/go.sum"
git_q -C "$repo" commit -q -am "sum"
expect "go.sum" "$repo" "./..."

# No Go changes prints nothing.
repo="$(new_repo nogo)"
printf '# more\n' >>"$repo/README.md"
git_q -C "$repo" commit -q -am "docs"
expect "no go changes" "$repo" ""

# A deleted package is dropped, a package that only lost a file is kept.
repo="$(new_repo deleted)"
git_q -C "$repo" rm -q -r internal/gone
printf 'package a\n' >"$repo/internal/a/extra.go"
git_q -C "$repo" add -A
git_q -C "$repo" commit -q -m "delete gone, add to a"
expect "deleted package" "$repo" "./internal/a"

repo="$(new_repo deleted-only)"
git_q -C "$repo" rm -q -r internal/gone
git_q -C "$repo" commit -q -m "delete gone"
expect "deleted package only" "$repo" ""

# --files lists every changed file, Go or not.
repo="$(new_repo files)"
printf '# more\n' >>"$repo/README.md"
git_q -C "$repo" commit -q -am "docs"
expect "--files" "$repo" "README.md" --files

# No base ref at all fails toward the full module.
repo="$(new_repo nobase)"
git_q -C "$repo" update-ref -d refs/remotes/origin/dev/v1.0
expect "no base ref" "$repo" "./..."

# HEAD descending from main but not dev uses main as the base.
repo="$(new_repo hotfix)"
git_q -C "$repo" checkout -q -b main
printf 'package a\n\nvar M = 1\n' >"$repo/internal/a/a.go"
git_q -C "$repo" commit -q -am "main moves"
git_q -C "$repo" update-ref refs/remotes/origin/main HEAD
git_q -C "$repo" checkout -q -b hotfix
printf 'package b\n\nvar H = 1\n' >"$repo/internal/b/b.go"
git_q -C "$repo" commit -q -am "hotfix b"
expect "main-based branch" "$repo" "./internal/b"

if [ "$failures" -ne 0 ]; then
	echo "${failures} changed-go-packages check(s) failed" >&2
	exit 1
fi
echo "changed-go-packages checks passed."
