# Releasing Portwing

## Before tagging

1. **Clean tree on `main`**

   ```sh
   git status            # must be clean
   git log --oneline -3  # confirm HEAD is what you intend to tag
   ```

2. **Go checks**

   ```sh
   gofmt -l . | grep -v '^.claude/' || true   # must print nothing
   go vet ./...
   go test -race ./...
   golangci-lint run
   ```

3. **Vulnerability scan** — zero reachable vulnerabilities required before tagging

   ```sh
   # Install once: go install golang.org/x/vuln/cmd/govulncheck@latest
   govulncheck ./...
   ```

4. **Release pipeline dry-run**

   ```sh
   goreleaser check
   goreleaser release --snapshot --clean --skip=sign,docker,publish,sbom
   ```

   The snapshot must produce the Linux archives, Linux `deb`/`rpm`
   packages, and `checksums.txt` under `dist/`. There are no macOS archives
   and no Homebrew cask.

5. **Update CHANGELOG.md**

   - Rename `## [Unreleased]` → `## [v<version>] - <YYYY-MM-DD>`
   - Add a fresh empty `## [Unreleased]` block above it
   - Bump the pinned `ghcr.io/codeswhat/portwing:<version>` image in every file under `examples/` (the four Compose files, `observability/docker-compose.yml`, and both `kubernetes/` manifests); the release contract fails if any is stale or uses `latest`
   - `release-cut.yml` validates that a non-empty CHANGELOG entry exists for the computed tag before pushing it; the cut fails if this step is skipped

6. **No source version bump needed** — the binary's version is injected at build time via GoReleaser ldflags (`-X github.com/codeswhat/portwing/internal/protocol.AgentVersion={{.Version}}`). `AgentVersion` in `internal/protocol/version.go` must stay a `var`: `-X` silently does nothing to a `const`.

7. **Lefthook pre-push** — runs automatically on `git push`. Full suites run in CI, not here; the hook runs only what the push changed. Sequence: clean-tree → release contract (`scripts/package-release-config-test.sh`), native package gate test (`scripts/release-native-packages-test.sh`), docs archive contract (`scripts/docs-archive-config-test.sh`) and the changed-package helper test → lint and test (-race) on the changed Go packages only → Qlty → govulncheck (only when `go.mod` or `go.sum` changed) → actionlint → zizmor → web (`npm run check:web`, only when `website/`, `docs/`, `analytics/` or the npm manifests changed). GoReleaser, fuzz smoke and the full race run are left to CI. The push is blocked if any step fails. Pre-push runs no GoReleaser snapshot and builds no container image; see [Release build before tagging](#release-build-before-tagging).

---

## Required checks and the promotion order

`scripts/apply-branch-protection.sh` declares 15 required check contexts for
`main`. Until it's applied to the live ruleset, `Website Browser Checks` is
declared but not yet enforced. Seven are `Go CI / ...`, produced by
the caller job's name in `ci-verify.yml` plus a job name inside the upstream
reusable workflow. Seven are this repo's own jobs: `Security: Secrets`,
`Dependency Review`, `CodeQL Analysis`, `Security: Gosec SAST`,
`Security: Grype Dependency Scan (Go + npm)`, `Release Contract`, and
`Website Browser Checks`.
The remaining context is Codecov's `codecov/patch`.

Two rules keep this from wedging the repo:

**A required check must report on every PR shape.** A path-filtered workflow
produces no check run at all on a PR it doesn't match, and GitHub waits
forever for a status that never arrives. That's why `security-grype.yml`
has no `paths:` filter on its `pull_request` trigger. To make those jobs
cheaper, gate the expensive steps inside the job, never the workflow
trigger. A job that always skips (`Security: Grype Container Scan` carries
`if: github.event_name != 'pull_request'`) must never be required, because
a skipped check is not a passing one.

**The dependency scan hard-gates what ships and scopes the web toolchain.**
Inside `Security: Grype Dependency Scan (Go + npm)`, the Go step scans the
repo with npm content excluded (`.grype-shipped.yaml` layered on
`.grype.yaml`) and fails every PR at HIGH. The npm step scans a copy of the
root `package-lock.json` and fails only when the PR diff (computed inside the
job, never a workflow path filter) touches a `package.json` or
`package-lock.json`, or when the run is scheduled or manual. Otherwise its
findings are a warning. Qlty's osv-scanner excludes `package-lock.json` the
same way. Expiring npm waivers live in `.grype.yaml`.

**Renaming a job renames its check-run context**, so a rename and the
ruleset update have to be sequenced. The promotion PR cannot merge before
the PATCH, because GitHub reads workflow files from the head branch: the PR
posts only the new names while the ruleset still demands the old ones, which
sit at "Expected" forever. So the order is:

1. Confirm the promotion PR is green on all the *new* context names.
2. Confirm no other PR targets `main`
   (`gh pr list --base main --state open`). This is the load-bearing check.
   Any such PR still runs the old workflow files from its own head branch
   and keeps posting the old names, so flipping the ruleset wedges it.
   Rebase or close it first.
3. `bash scripts/apply-branch-protection.sh`
4. Merge the promotion PR immediately, so the window where `main` requires
   names nothing on `main` yet produces stays as short as possible.

Read the effective ruleset back afterward rather than trusting the PATCH's
200. The script prints it.

## Release documentation and compatibility

Prepare release changes through a reviewed PR into the active dev branch.
Promote that branch to `main` immediately before a cut; `main` is not an
independent target for release-preparation commits.

- Keep shipped changelog sections intact and new work under Unreleased until
  assigning its release. README highlights, API descriptions and current docs,
  including comparison tables, must distinguish the published release from
  later development work.
- Word the current-release statements so they stay true before and after
  publication, because the prep commit is what gets released. README.md and
  ROADMAP.md say "The current release line is `vX.Y.Z`" and point to GitHub
  Releases for what's published; COMPATIBILITY.md, `website/public/llms.txt`
  and the website FAQ use the same neutral wording. Don't write "currently",
  "is prepared" or "prepared on dev" there. The package-release contract
  requires the README and ROADMAP literal.
- Record feature-specific peer minimums in [COMPATIBILITY.md](COMPATIBILITY.md).
  For managed rotation, replace the matching-development-build requirement
  only when supporting Portwing and Drydock tags exist. An unchanged wire
  compatibility level does not prove support for an additive feature.
- Record the exact candidate artifacts, peer versions and successful hosted
  matrix runs. Earlier candidate evidence does not carry forward to a new
  build. Keep manual overlapping-key/SIGHUP tests distinct from verification
  of controller-assisted rotation when that feature enters a release.
- Update [SECURITY.md](SECURITY.md) with the release metadata. Archiving a docs
  line does not end its support window; the 0.9 line retired at the v1.0 GA.
  Leave frozen archives unchanged and fix current guidance separately.

## Cutting a docs archive

Do this in the prep PR for a new minor or major line (v0.9 to v1.0, say),
never for a patch. The old line's docs get frozen as `docs/content/docs/vX.Y/`
and `current/` moves on to the new line. Layout and rules:
`docs/content/README.md`.

1. Make sure the old line is finished. The archive comes from its **last** tag,
   so the final patch has to be tagged and fetched (`git fetch --tags`).
2. Retitle `docs/content/docs/current/meta.json` to the new line. The cut
   refuses to archive the line `current/` still names.
3. Cut it from that tag:

   ```sh
   npm run docs:archive -- vX.Y.Z   # the old line's last tag
   ```

   This reads `docs/content/docs/current` from the tag with git (never your
   working tree), writes `docs/content/docs/vX.Y/`, adds the entry to
   `docs/content/archive-provenance.json`, and lists `vX.Y` in
   `docs/content/docs/meta.json` after `current`.
4. Run `bash scripts/docs-archive-config-test.sh` after committing the new
   directory and the provenance entry together. The same contract runs in
   `Release Contract`, `release-cut`, and pre-push; once the changelog's
   previous release is on an older line than `current/`, it fails until that
   line's archive exists.

Never edit a file under an archived `vX.Y/`. A correction goes in `current/`;
an archive that no longer matches its tag fails the contract.

## Before promoting: open code-scanning alerts

`main`'s ruleset has a CodeQL `code_scanning` rule (alerts threshold `errors`,
security threshold `high_or_higher`). It blocks a promotion PR that is green and
approved when an open alert at that severity exists, and the required checks
won't show why. Check the promotion PR before approving it.

CodeQL files its PR analyses under `refs/pull/<n>/merge`, not `/head`, with
`commit_sha` set to the PR's current `merge_commit_sha`. First confirm an
analysis exists for exactly that commit. If none matches, the scan hasn't run
on what you're merging, so stop and wait for it rather than treating the empty
alert list as clean. Then count open alerts at high, critical or error, and
approve only at 0:

```sh
set -euo pipefail
n=<promotion PR number>
mc=$(gh api "repos/CodesWhat/portwing/pulls/$n" --jq .merge_commit_sha)
analysis=$(gh api --paginate "repos/CodesWhat/portwing/code-scanning/analyses?tool_name=CodeQL&ref=refs/pull/$n/merge" \
  --jq ".[] | select(.commit_sha == \"$mc\") | .id")
[ -n "$analysis" ] || { echo "no CodeQL analysis for $mc, stop" >&2; exit 1; }
alerts=$(gh api --paginate "repos/CodesWhat/portwing/code-scanning/alerts?tool_name=CodeQL&ref=refs/pull/$n/merge&state=open" \
  --jq '.[] | select(.rule.security_severity_level == "high" or .rule.security_severity_level == "critical" or .rule.severity == "error") | .number')
echo "open high/critical/error alerts: $(printf '%s' "$alerts" | grep -c . || true)"   # must be 0
```

Fix real alerts on the dev branch and let the scan rerun. Dismiss a verified
false positive with a reason that names the sanitizer or check. Never change
or loosen the rule to get a promotion through.

When a quality-report run needs a retry, rerun all jobs, not only the failed
ones. `quality-report-aggregate` counts artifacts from the current attempt
only, so a failed-jobs rerun leaves it short of the reports the earlier attempt
already uploaded.

## Release build before tagging

A tag is permanent: on 2026-11-27 a patch was tagged, then GoReleaser failed in
the Compose build stage of `Dockerfile.release` on missing `go.sum` entries,
which left a tag with no GitHub release and no images. The lefthook pre-push
hook runs no snapshot and builds no image, and the `Go CI / GoReleaser Config`
check only validates config. The pre-tag build runs in CI, on the promotion PR
(`dev/v1.0` into `main`), and the PR must be green on both jobs before you
dispatch `release-cut.yml`:

1. **`Image: Compose Stage Build`** (`ci-verify.yml`) builds the
   `compose-builder` stage of `Dockerfile.release`, `Dockerfile` and
   `Dockerfile.armv7` for all three platforms (`linux/amd64`, `linux/arm64`,
   `linux/arm/v7`) in ONE `buildx` invocation each, on a freshly created
   docker-container builder. That's how GoReleaser runs it: the stage runs on
   `$BUILDPLATFORM`, so the three platform RUNs execute concurrently against
   one cold module cache, and that is what broke the 2026-11-27 release. On a
   PR into `main` the path gate is forced open, so it builds whatever the
   promotion changes. On PRs into `dev/**` it still builds only when the
   Dockerfiles, `go.mod`, `go.sum`, `.goreleaser.yml` or `ci-verify.yml`
   change.
2. **`Release: GoReleaser Snapshot`** (`ci-verify.yml`, PRs into `main` only)
   runs `goreleaser release --snapshot --clean --skip=docker,sbom,sign,publish`
   at the version `release.yml` pins: the before hooks, every build target,
   archives, packages and checksums, against the `.goreleaser.yml` being
   promoted. It skips the container image because the `rootfs` stage runs apk
   on the target platform, which needs QEMU for arm64 and armv7, and the stage
   that actually broke is covered by job 1. It also skips signing, publishing
   and the archive SBOMs. The multi-arch image is only built by `release.yml`.

Both are advisory, not required contexts, and must not be added to the ruleset:
a required check that doesn't run on a PR shape blocks it forever. Read their
results before you dispatch; a green promotion PR without them is not a green
release build.

The NAS is the fallback when CI is unavailable or you need the full
snapshot including the image. Run it on the promotion head:

1. Snapshot the full pipeline the way `release.yml` runs it, minus publish and
   signing:

   ```sh
   goreleaser release --snapshot --clean --skip=sign,publish,sbom
   ```

2. Build the `compose-builder` stage for all three platforms in ONE `buildx`
   invocation on a freshly created docker-container builder. A sequential
   per-platform build, or any build on a warm cache, passes even with the
   2026-11-27 bug, and a repeat build can reuse the cached RUN layer. Never
   `--no-cache`, and one build at a time on the NAS. Create the builder inside
   `--exec`: a plain `nas-docker.sh buildx create` binds to a relay socket that
   closes when the command ends.

   ```sh
   bash ~/scripts/nas-docker.sh --exec bash -c 'docker buildx create --name pw-pretag --driver docker-container && docker buildx build --builder pw-pretag --platform linux/amd64,linux/arm64,linux/arm/v7 --target compose-builder --output type=cacheonly -f Dockerfile.release .; rc=$?; docker buildx rm pw-pretag; exit $rc'
   ```

   The NAS has no QEMU, so the full arm images can't be built there either. The
   stage-level build is the accepted check for those arches.
3. If the NAS builder isn't available, build the `compose-builder` stage in a
   fresh `golang` container for each architecture. That misses the
   concurrent-cache condition from step 2.

Dispatch `release-cut.yml` only after the CI jobs (or the NAS fallback) pass. The release-cut workflow
doesn't build images, so a break in the image build only shows up after the tag.

## Cutting the tag

**Preferred path: use the `release-cut` workflow.**

Go to **Actions → Release: Cut** → **Run workflow** on `main`. The workflow:

- Polls until `ci-verify.yml` has a successful run on HEAD, for up to about 45 minutes (the job limit is 60)
- Computes the next semver from Conventional Commit history (`feat` = minor, anything else = patch, `!` in the commit subject = major; a `BREAKING CHANGE` footer alone does not trigger a major bump today). Tolerates a legacy leading emoji from pre-migration history, so old commits still compute correctly.
- Validates the CHANGELOG entry is non-empty for the computed tag
- Creates and pushes an annotated tag using the repo bot identity

For a release candidate, pass an explicit version such as `1.12.0-rc.1`.
Use that exact version in the newest dated changelog heading and the current
release references. The same checks run before the tag is pushed. GoReleaser
marks it as a prerelease and leaves the stable container `latest` tag
unchanged. Label its compatibility row `release candidate`
instead of the stable `release metadata` label. Keep publication status linked
to GitHub Releases rather than asserting that prepared channels already moved.
The scheduled main-release monitor
(`main-is-released.yml`) tracks stable tags only; to cut a future prerelease
through `main`, re-add `allow-prerelease: true` to its `with:` block for that
stage and remove it again when the stable release follows.

This requires the **`RELEASE_PAT`** secret in the main-only **`Release`**
environment (fine-grained PAT, Contents: read/write on this repo). Tags pushed with the default `GITHUB_TOKEN` do not
trigger downstream workflows, so without the PAT the tag would never fire
`release.yml`.

**The pushed tag is a plain annotated tag, not GPG/SSH-signed.** That's a
deliberate choice, not a gap: GitHub's `required_signatures` rule can't verify
a tag object minted by Actions without bolting on real key management, and the
Cosign artifact chain below — identity-pinned to `release.yml@refs/tags/<tag>`
and verified in-workflow — is already the signature of record for everything
the tag points at. A tag-protection ruleset on `refs/tags/v*` (deletion,
update, and non-fast-forward blocked, no bypass actors, deliberately no
`required_signatures`) enforces this at the platform level; see
CodesWhat/drydock#759 for the house rationale this repo follows. That ruleset
is a repo-settings change, not a workflow change, so it lands separately from
this file.

A second active ruleset restricts creation of `refs/tags/v*` to the maintainer
identity used by the release-cut workflow. `release.yml` then proves that the
tag resolves to a commit on `origin/main` and that the exact commit passed
`ci-verify.yml` before the privileged job can enter the protected `Production`
environment. Production accepts only `v*` tags and proceeds automatically after
those checks pass, without a manual environment approval. Administrators cannot
bypass its protection rules. Keep the source-verification job read-only and
outside the environment so untrusted tag content cannot receive publish
permissions before those checks pass.

**Manual path** (if you need to override the computed version):

```sh
git tag -a v<version> -m "release: v<version>"
git push origin v<version>
```

`release.yml` fires on any `v*` tag push.

---

## After tagging

### Reconcile the dev branch

Do this as soon as the tag verifies, before anything else merges to the dev
branch:

```bash
git fetch origin
git push origin origin/main:dev/v1.0
gh workflow run main-is-released.yml --ref main -f require_tree_parity=true
```

The pre-push hook lets this push through from any checkout, because
`origin/main` is already on a remote-tracking ref and adds no new code. A commit
that exists only locally and is not `HEAD` is still refused.

A promotion is a two-parent merge, so `main` gains a merge commit the dev
branch doesn't have. The daily `Release: Main Is Released` run checks that every
commit on `main` is an ancestor of the dev branch, and it stays red until dev
is fast-forwarded, even though the trees are identical. If something already
merged to dev, the push is no longer a fast-forward. Open a PR to dev with
`git merge -s ours origin/main` instead, and after it merges run the workflow
without `require_tree_parity`, because the dev tree has moved on from `main`.

### Website deployment settings

The `getportwing` Vercel project tracks `main` for production and must have
preview deployments disabled in its project settings
(`previewDeploymentsDisabled: true`). Keep the main-only rule in `vercel.json`
too. The project setting covers orphan branches such as `clusterfuzzlite-corpus`
and `quality-history`, which have no `vercel.json`. Without it, corpus uploads
start failing npm builds and consume the deployment quota needed for releases.

After promoting `main`, verify the Vercel GitHub status and the live home and
installation pages. For CLI deployment recovery, use the explicit
`--scope codeswhat` team scope. A successful local build alone does not verify
the Git-backed deployment or update its GitHub status.

### Published artifacts

`release.yml` runs on the tag push. It publishes after verification, not before:

- GoReleaser creates the GitHub release as a **draft** and pushes the image only under a **staging tag** (`staging-<version>`, not a semver tag, so nothing watching tags picks it up). The release job reads the multi-arch index digest GoReleaser recorded for that push from `dist/artifacts.json` (it never re-resolves the mutable staging tag) and exposes it as the job output `digest`.
- Every later job takes that digest from `needs.release.outputs.digest` and addresses the image as `ghcr.io/codeswhat/portwing@<digest>`. Nothing re-resolves a tag between the push and the promotion.
- The last jobs, **promote** and **promote-latest**, run in the Production environment. **promote** `needs:` the release, `grype-published-image`, `verify-published` and `verify-native-packages` jobs. It adds the public `<version>` tag to the verified digest with `docker buildx imagetools create` and checks the tag resolves to that digest, and only then undrafts the release, so the version a release announces is always pullable. A stable release is undrafted with `make_latest=false`; a prerelease needs no override. The release it undrafts is the one `verify-native-packages` checked: that job exports the draft's id and promote reads and PATCHes that id. It also exports a fingerprint of the draft's assets (id, name, state and size of each), and promote compares it with the draft right before the PATCH. A draft whose files changed after the check is not published. A rerun after the PATCH already landed finds the same id published under the same tag and treats it as success.
- **promote-latest** runs after a successful stable promote only (a `-rc.N` version never reaches it) and owns both `latest` pointers. It looks at the newest *published* stable release (not a draft, not a prerelease, tag `vX.Y.Z`, highest by version sort), whichever version triggered the run, then sets GitHub's latest release to it with `make_latest=true` and copies that version's image digest to `ghcr.io/codeswhat/portwing:latest`, checking that each side resolves as intended. Because it converges on the newest published stable release instead of acting on its own version, an older patch published after a newer line never rolls `latest` back, an abandoned newer draft never keeps a verified patch off `latest`, and re-running the job after any failure repairs both GitHub and GHCR.
- Each version promotes under its own per-ref concurrency group, so two versions never evict each other and a verified release is never stranded as a draft by a third promotion. Only `latest` is serialised, in the `release-latest` group. GitHub keeps one pending run per group, so a pending promote-latest run can be displaced; that is harmless because the surviving run converges on the newest published stable release and a retry repairs the rest. GitHub's concurrency `queue: max` is not used: actionlint 1.7.x rejects the key and `release.yml` is a required check (the contract test rejects an active `queue:` key so this is a decision, not an accident).
- `verify-native-packages` only passes a draft whose assets are exactly the full set of 23: `checksums.txt` with `.bundle` and `.sigstore.json`, `install-package.sh` with its `.bundle`, and for each of `amd64`, `arm64` and `armv7` the deb, rpm, their `.bundle` files, the archive and its SBOM. Anything extra, missing, duplicated or not fully uploaded fails the job. Published releases are immutable, so this is the last point where the draft can be fixed.
- The release job deletes a stale draft for the same tag by id before GoReleaser runs (`replace_existing_draft` is off because GoReleaser matches drafts by title). It deletes only a draft authored by `github-actions[bot]`, a previous workflow output. A same-tag draft by anyone else is a maintainer's prepared release: the job stops with an error telling you to remove or rename it. More than one workflow draft for the tag also fails.
- cosign signatures and attestations are keyed to the digest, so they apply unchanged to the tags promote adds.
- If a gate before promote fails, the result is a draft release and a staging tag, and nothing a user could pull by version or `latest`. Fix forward with a new patch tag. To retry after a transient failure, re-run the failed jobs: promote is idempotent. If the version tag already moved but the undraft failed, re-run promote. If promote says the draft's files changed after they were verified, re-running failed jobs won't help, because it reuses the old check. By then the image's version tag is already public, though `latest` hasn't moved. If the draft's files are right, re-run the Verify Native Packages job itself (GitHub runs the jobs that depend on it again too), which keeps the same image. Re-running all jobs builds everything again from the tag, and can point the public version tag at a new image digest. If promote succeeded but `latest` is wrong on GitHub or GHCR, re-run promote-latest.
- `scripts/package-release-config-test.sh` asserts `draft: true`, the staging-only image tag, that promote exists and needs every other job, that the version tag is created before the release is published, that promote-latest reconciles to the newest published stable release, that promote's `if` requires the success of the release, Grype, native-package and published-image jobs (the only tolerated skip is verify-published on a non-public repo), and that no job before promote names a public image tag. It also runs the digest, tag and publish steps against stubs. `scripts/release-native-packages-test.sh` runs the `verify-native-packages` download, package signature and checksum steps against stubs.

1. **GoReleaser** — builds the Linux binaries, archives, native Linux packages, and checksums; keyless-signs each `deb`/`rpm` and the checksum manifest (`checksums.txt.bundle`, plus a `checksums.txt.sigstore.json` copy that OpenSSF Scorecard recognises); builds and pushes the multi-arch container image to `ghcr.io/codeswhat/portwing` under the staging tag; cosign keyless-signs the images (`docker_signs`); attaches everything to the draft GitHub release. Every cosign signer runs through `flock` on one lock file, so only one cosign process runs at a time (concurrent runs race on `~/.sigstore` and can fail with `failed to persist metadata`); builds stay parallel
2. **Attestations** — SLSA Build L2 provenance for every checksummed release asset (archives, native packages, and per-archive SBOMs) and for the container manifest (`gh attestation verify <asset> --repo CodesWhat/portwing`)
3. **grype-published-image** — scans the pushed manifest by digest with Grype, once per published platform (`linux/amd64`, `linux/arm64`, `linux/arm/v7`), using `.grype.yaml` for suppressions. This checks what users actually pull at release time; `security-grype.yml` also rescans the latest published release and builds source images for all three platforms. Unlike `verify-published` this job is **not** gated on repository visibility; only its SARIF upload is, so the gate keeps working if the repo ever goes private.

   The gate is per platform, and the matrix's `gate:` field is the single source of truth:

   | Platform | Gate |
   |---|---|
   | `linux/amd64` | fails the release on HIGH and above |
   | `linux/arm64` | fails the release on HIGH and above |
   | `linux/arm/v7` | fails the release on HIGH and above |

   Every leg uploads SARIF to the Security tab while the repo is public.
   Private repositories need GHAS for code-scanning uploads; the scan and
   failure gate still run without it, with findings retained in the job log.

   **Static runtime on every platform.** The images retain Alpine 3.24 release
   metadata and CA certificates alongside static binaries. Docker CLI 29.10.2
   is an official per-architecture download pinned by SHA256 and built with Go
   1.27.5. Compose is built from checksum-pinned upstream 5.8.1 source with
   containerd 2.4.3, x/net 0.65.0, compression 1.20.5, OpenTelemetry 1.48.0
   and Go 1.27.5. It identifies itself as `v5.8.1-portwing.2` and runs
   directly or as a CLI plugin.
   The recipes omit glibc packages and BusyBox. Image health checks use
   `portwing healthcheck` for HTTP/TLS probes, with HTTPS pinned to the
   configured `TLS_CERT` leaf. Source-image checks verify static linkage,
   hardened execution and the actual linked dependency versions.
   The static Docker CLI does not embed a complete Go module inventory, so a
   scanner result is not a complete audit of its dependencies.
   The release job scans the actual published image and gates all three
   platforms equally. `scripts/package-release-config-test.sh` asserts the
   platform list and thresholds.
4. **verify-published** — pulls the image by digest and runs the exact `cosign verify` / `gh attestation verify` commands an operator would run. Skipped while the repo is private (Sigstore public-ledger verification requires a public repo); it activates automatically when the repo goes public.
5. **verify-native-packages**: downloads every asset from the draft release (it fails unless the draft holds exactly the 23 expected assets, all fully uploaded), verifies every package's Sigstore bundle and `checksums.txt` against both of its bundles, checks every file listed in `checksums.txt` and that it lists all packages, archives, SBOMs and the install script, installs the `amd64` deb and rpm in digest-pinned clean distribution containers, checks the systemd unit, and runs `portwing version`.
6. **promote** — only after jobs 3 to 5 pass: tags the verified digest as `<version>`, then publishes the draft release. **promote-latest** (stable only) then moves `latest`.

**Verify the release:**

- GitHub Actions: the `release.yml` run is green
- The `promote` job ran and the release is no longer a draft
- `gh api repos/CodesWhat/portwing/releases/tags/v<version> --jq .immutable` prints `true`, and `gh release verify v<version> -R CodesWhat/portwing` passes
- GHCR image exists: `docker pull ghcr.io/codeswhat/portwing:<version>`
- The release page has archives and native packages for every supported platform, each package has a `.bundle`, and `checksums.txt` lists them and has both `checksums.txt.bundle` and `checksums.txt.sigstore.json`
- `portwing version` (or `GET /api/v1/version`) on the new image reports the tagged version, not `0.1.0` — this catches ldflags injection regressions

**Local image builds.** The from-source Dockerfiles keep Go build and module caches in BuildKit cache mounts, which never enter image layers. Lanes run NAS image builds one at a time, never with `--no-cache`, and never prune the NAS.

---

## If something goes wrong

Releases are immutable from v1.12.0 on. Once one is published, its files and tag can't be changed, so a missing or broken file needs a new version. The release notes can still be edited. Don't turn the setting off to repair a release.

Do not delete the bad release or the tag — that breaks `go install` version pinning and any existing image digests. Instead:

1. Revert the offending commit on `main`: `git revert <sha>`
2. Tag a patch release following the normal process
3. Edit the bad release on GitHub: prepend a warning to the release notes and link to the patched version (e.g. *"⚠️ This release contains a known issue — upgrade to v<patch>."*)
