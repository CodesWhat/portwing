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
	mkdir -p "$dir/internal/a" "$dir/internal/b/testdata" "$dir/internal/gone" "$dir/internal/banner"
	git_q -C "$dir" init -q -b dev/v1.0
	printf 'module example.invalid/m\n\ngo 1.22\n' >"$dir/go.mod"
	: >"$dir/go.sum"
	printf 'package a\n' >"$dir/internal/a/a.go"
	printf 'package b\n' >"$dir/internal/b/b.go"
	printf 'x\n' >"$dir/internal/b/testdata/in.txt"
	printf 'package gone\n' >"$dir/internal/gone/g.go"
	printf 'package banner\n' >"$dir/internal/banner/banner.go"
	printf 'art\n' >"$dir/internal/banner/portwing.ans"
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

# A deleted package can't be loaded, but a surviving importer may no longer
# compile, so the whole module runs.
repo="$(new_repo deleted)"
git_q -C "$repo" rm -q -r internal/gone
printf 'package a\n' >"$repo/internal/a/extra.go"
git_q -C "$repo" add -A
git_q -C "$repo" commit -q -m "delete gone, add to a"
expect "deleted package" "$repo" "./..."

repo="$(new_repo deleted-only)"
git_q -C "$repo" rm -q -r internal/gone
git_q -C "$repo" commit -q -m "delete gone"
expect "deleted package only" "$repo" "./..."

# The embedded banner asset belongs to its package.
repo="$(new_repo banner-asset)"
printf 'new art\n' >"$repo/internal/banner/portwing.ans"
git_q -C "$repo" commit -q -am "banner art"
expect "banner asset" "$repo" "./internal/banner"

# A push of a commit that isn't HEAD would be scoped from the wrong tree, so it
# widens to the whole module; a push of HEAD itself keeps the scoped list.
repo="$(new_repo foreign-source)"
printf 'package a\n\nvar X = 1\n' >"$repo/internal/a/a.go"
git_q -C "$repo" commit -q -am "change a"
head_sha="$(git -C "$repo" rev-parse HEAD)"
base_sha="$(git -C "$repo" rev-parse HEAD~1)"
printf 'push\nsource %s\n' "$head_sha" >"$repo/.git/portwing-prepush-scope"
expect "pushing HEAD" "$repo" "./internal/a"
printf 'push\nsource %s\n' "$base_sha" >"$repo/.git/portwing-prepush-scope"
expect "pushing another commit" "$repo" "./..."
printf 'push\nsource %s\nsource %s\n' "$head_sha" "$base_sha" >"$repo/.git/portwing-prepush-scope"
expect "pushing HEAD and another commit" "$repo" "./..."
printf 'push\nsource 0123456789abcdef0123456789abcdef01234567\n' >"$repo/.git/portwing-prepush-scope"
expect "pushing an unresolvable commit" "$repo" "./..."
printf 'push\nsource %s\n' "$base_sha" >"$repo/.git/portwing-prepush-scope"
expect "--files with another commit pushed" "$repo" "$(git -C "$repo" ls-files)" --files
printf 'delete\n' >"$repo/.git/portwing-prepush-scope"
expect "delete-only scope record" "$repo" "./internal/a"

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

# prepush-scope.sh records the pushed commits for the helper, and a
# delete-only push as such.
scope_script="$(cd "$(dirname "$0")" && pwd)/prepush-scope.sh"
repo="$(new_repo scope-record)"
zero="0000000000000000000000000000000000000000"
sha="$(git -C "$repo" rev-parse HEAD)"
(cd "$repo" && printf 'refs/heads/feature %s refs/heads/feature %s\n' "$sha" "$zero" | bash "$scope_script" >/dev/null)
if [ "$(cat "$repo/.git/portwing-prepush-scope")" != "$(printf 'push\nsource %s' "$sha")" ]; then
	fail "prepush-scope record: got [$(cat "$repo/.git/portwing-prepush-scope")]"
fi
(cd "$repo" && printf '(delete) %s refs/heads/old %s\n' "$zero" "$sha" | bash "$scope_script" >/dev/null)
if [ "$(cat "$repo/.git/portwing-prepush-scope")" != "delete" ]; then
	fail "prepush-scope delete-only record: got [$(cat "$repo/.git/portwing-prepush-scope")]"
fi

# A non-delete push whose source commit is not HEAD is refused before any check
# runs, with a message telling the user to check the branch out. Nothing is
# recorded for it.
repo="$(new_repo scope-foreign)"
printf 'package a\n\nvar X = 1\n' >"$repo/internal/a/a.go"
git_q -C "$repo" commit -q -am "change a"
printf 'package b\n\nvar Y = 1\n' >"$repo/internal/b/b.go"
git_q -C "$repo" commit -q -am "change b"
head_sha="$(git -C "$repo" rev-parse HEAD)"
# A local commit no remote-tracking ref contains, and the base commit that
# origin/dev/v1.0 already holds.
other_sha="$(git -C "$repo" rev-parse HEAD~1)"
remote_sha="$(git -C "$repo" rev-parse origin/dev/v1.0)"
rm -f "$repo/.git/portwing-prepush-scope"
# Prints only what the script writes to stderr; the exit status is the script's.
push_scope() { (cd "$repo" && printf '%s\n' "$@" | { bash "$scope_script" >/dev/null; } 2>&1); }
if out="$(push_scope "refs/heads/other $other_sha refs/heads/other $zero")"; then
	fail "prepush-scope accepted a push whose source is not HEAD"
elif ! grep -qi "check out" <<<"$out"; then
	fail "prepush-scope refusal does not tell the user to check the branch out: [$out]"
fi
if [ -e "$repo/.git/portwing-prepush-scope" ]; then
	fail "prepush-scope recorded a refused push"
fi
if push_scope "refs/heads/feature $head_sha refs/heads/feature $zero" "refs/heads/other $other_sha refs/heads/other $zero" >/dev/null; then
	fail "prepush-scope accepted a push of HEAD together with another commit"
fi
if push_scope "refs/heads/ghost 0123456789abcdef0123456789abcdef01234567 refs/heads/ghost $zero" >/dev/null; then
	fail "prepush-scope accepted a push of an unresolvable commit"
fi
if ! push_scope "refs/heads/feature $head_sha refs/heads/feature $zero" "(delete) $zero refs/heads/old $other_sha" >/dev/null; then
	fail "prepush-scope refused a push of HEAD alongside a branch delete"
fi

# The runbook's "git push origin origin/main:dev/v1.0" sends a commit that is
# not HEAD but is already on a remote-tracking ref. It adds no new code, so it
# passes and, alone, skips the heavy checks like a delete-only push.
git_q -C "$repo" update-ref refs/remotes/origin/main "$remote_sha"
rm -f "$repo/.git/portwing-prepush-scope"
if ! push_scope "refs/remotes/origin/main $remote_sha refs/heads/dev/v1.0 $remote_sha" >/dev/null; then
	fail "prepush-scope refused a push of a commit already on a remote-tracking ref"
elif [ "$(cat "$repo/.git/portwing-prepush-scope")" != "delete" ]; then
	fail "prepush-scope remote-only push record: got [$(cat "$repo/.git/portwing-prepush-scope")]"
fi
# Mixed with HEAD, only HEAD is recorded and checked.
if ! push_scope "refs/heads/feature $head_sha refs/heads/feature $zero" "refs/remotes/origin/main $remote_sha refs/heads/dev/v1.0 $remote_sha" >/dev/null; then
	fail "prepush-scope refused HEAD pushed together with a commit already on a remote"
elif [ "$(cat "$repo/.git/portwing-prepush-scope")" != "$(printf 'push\nsource %s' "$head_sha")" ]; then
	fail "prepush-scope mixed push record: got [$(cat "$repo/.git/portwing-prepush-scope")]"
fi
# A local-only commit stays refused next to one that is on a remote.
if push_scope "refs/remotes/origin/main $remote_sha refs/heads/dev/v1.0 $remote_sha" "refs/heads/other $other_sha refs/heads/other $zero" >/dev/null; then
	fail "prepush-scope accepted a local-only commit pushed alongside a remote-reachable one"
fi

if [ "$failures" -ne 0 ]; then
	echo "${failures} changed-go-packages check(s) failed" >&2
	exit 1
fi
echo "changed-go-packages checks passed."
