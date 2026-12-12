---
title: Release Automation
description: How OpenSandbox releases work — one umbrella release, one tag, every artifact.
---

# Release Automation

OpenSandbox ships as a **unified umbrella release** (OSEP-0016): every artifact of a release — platform images, Helm charts (in-repo), CLI, and all SDKs — carries the same `X.Y.Z`, driven by a single workflow. Per-component and per-SDK release entry points have been removed; the umbrella is the only release path. See [Versioning](/community/versioning) for naming and cadence.

## Release Preparation (manual, on the release branch)

```bash
# 1. one-command bump: chart versions, image references, SDK versions,
#    and dependency ranges rewritten to the target version in one commit
manifests/release/create-umbrella-release.sh --version 1.1.0 --bump-only

# 2. hand-author the release notes (copy docs/releases/TEMPLATE.md),
#    then push
cp docs/releases/TEMPLATE.md docs/releases/1.1.0.md
$EDITOR docs/releases/1.1.0.md
git push
```

## Prereleases (rc)

An rc is always cut on the **line-birth version** (`X.Y.0-rc.N` — there is no `X.Y.Z-rc` for `Z > 0`). It validates that the platform deploys and the fan-out runs: images are published, **all packages are held (not published)**, and only the umbrella tag is minted (marked `--prerelease` on GitHub). rc runs skip the `release` environment gate; the BOM PR merges immediately when a ruleset bypass is configured, or waits up to 90 minutes for one code-owner approval when the release-branch ruleset requires review.

```bash
# 1. bump (channel=rc is derived from the suffix)
manifests/release/create-umbrella-release.sh --version 1.1.0-rc.1 --bump-only

# 2. notes, then push
cp docs/releases/TEMPLATE.md docs/releases/1.1.0-rc.1.md
$EDITOR docs/releases/1.1.0-rc.1.md
git push

# 3. dispatch
gh workflow run release-umbrella.yml \
  --ref release-1.1 \
  -f version=1.1.0-rc.1 -f dry_run=false
```

Repeat with `-rc.2`, `-rc.3`, … as fixes land — every rc is a full rebuild and previous rc artifacts stay frozen in the registries. The stable release of the line (`1.1.0`, no suffix) then publishes packages for real.

## Release Execution (workflow)

Dispatch `.github/workflows/release-umbrella.yml` on the target branch (`--ref <release-branch>`, inputs `version` and `dry_run=false`; `channel` is derived from the version suffix). Stable releases require a release approver other than the triggerer to approve the `release` environment; rc releases and dry runs skip the environment gate. The workflow then runs:

| Stage | What happens |
|---|---|
| preflight | commit reachability + notes presence (`docs/releases/<version>.md`) |
| scan | version-consistency scan (release-blocking) |
| build | 14 images built under run-scoped staging tags. Each job saves its build SHA, UTC build date and image digests before promotion |
| BOM | `metadata.gitCommit` records the OpenSandbox checkout used by the image builds. The four spec hashes are computed from that checkout and the image digests are pinned into `docs/releases/<version>.yaml`, pushed to a `release/<version>` branch; the workflow opens a PR to the release branch and merges it (`C_bom`) as soon as mergeable, waiting up to 90 minutes when the branch ruleset requires a code-owner approval |
| publish | after verifying the merged BOM and Git tag targets, promote the recorded image digests to `release-X.Y.Z` on Docker Hub, GHCR and ACR. Stable package publication starts after image promotion succeeds |
| tag | `release-X.Y.Z` + `sdks/sandbox/go/vX.Y.Z` minted on the merged PR commit `C_bom` (Go tag for stable releases only). The GitHub Release uses the notes and BOM from that commit |

A failed release never mints its git tag or GitHub Release, so the release feed never shows a partial release; dispatch a dry run (`dry_run=true`) to keep the fan-out healthy between release windows.

The merged release tree must match the build checkout everywhere except the versioned BOM. A retry renders the complete expected BOM again, using the latest UTC build date in the image records, and verifies the exact bytes. If the branch acquired source changes before the BOM merged, dispatch a release from the intended new source.

Historical BOM verification reads its templates, specifications and version inputs from the build commit. It requires the complete image digest map and remains available after newer releases. Before publication, an untagged ordinary release must still be newer than every published umbrella version. The approved N−1 emergency procedure below checks the patch version against its own line. A retry can reuse an existing umbrella tag that points to the verified BOM commit. Umbrella runs queue across versions so this check also holds while packages and tags are being published.

Build records are retained for 14 days. Retry the original run after an interruption. A retry before the record was saved can rebuild staging images. After the record is saved it can finish missing release tags by digest. Existing tags on every mirror must match the record. A conflicting tag or an existing image without a build record stops the release before package publication.

### Dry runs

`dry_run=true` exercises everything except publishing: images are built **locally** (single-arch, `--load` — no registry push, no credentials needed), packages are built and held as workflow artifacts, the BOM lands on the release branch through the BOM PR (one code-owner approval, as on any change to a protected branch) with local image IDs standing in for registry digests, and no git tags are minted. To rehearse a release in a fork, prepare the release branch (bump + notes) and dispatch the workflow with `dry_run=true` — the `UMBRELLA_PUBLISH_ENABLED` variable does not need to exist there. The fork must enable **Allow GitHub Actions to create and approve pull requests** (Settings → Actions → General → Workflow permissions); `pull-requests: write` in the workflow alone cannot override that setting being off.

## Release Artifacts

- `docs/releases/<version>.yaml` — BOM, authoritative for image digests
- `docs/releases/<version>.md` — hand-authored release notes (mirrored to the GitHub Release)
- container images: `opensandbox/<component>:release-X.Y.Z` on Docker Hub, GHCR, and ACR
- packages: PyPI (server, CLI, 3 SDKs), npm (2), Maven Central (5 Kotlin/JVM coordinates), NuGet (2) — all at the umbrella version
- Helm charts: **not published**; they ship in-repo at the release tag

## Release Runbook

### Publish and rollback

Registry legs (PyPI, npm, NuGet, Maven Central) run in parallel and independently — there is no cross-ecosystem ordering. Publish steps are idempotent: a version already visible on its registry is skipped, so re-runs never collide with registry immutability (a released Maven version is immutable; the `sandbox-bom` POM's presence on Central is the skip marker). A successful upload is not re-verified against the public index — registries' simple indexes can lag an upload by minutes. On a failure, remediate already-published legs:

| Ecosystem | Revocation |
|---|---|
| Maven Central | not released if its leg failed; after release, immutable — deprecate only |
| NuGet | `dotnet nuget delete <pkg> <version>` (72 h), else unlist |
| npm | `npm unpublish <pkg>@<version>` (72 h), else `npm deprecate` |
| PyPI | manual yank via project settings (no scriptable API) |
| images | On each affected mirror, unlink only `release-X.Y.Z` using a tag-only operation supported by that registry. Preserve the staging tag and its manifest or multi-platform index. |

Always file a P0 release incident with the run link before remediating. Global mirror caches may retain revoked artifacts; revocation is authoritative upstream only.

For image rollback, take the expected digest from the saved build record for each affected image. Before unlinking its release tag, verify that the original staging tag or a protected backup resolves to that digest. Use a tested tag-only operation such as [regctl tag delete](https://regclient.org/cli/regctl/tag/delete/) where supported. Deleting a manifest or a package version by digest can remove the content behind every alias. After unlinking the tag, verify that `crane manifest "$target_repo@$digest"` still succeeds on that mirror.

If the recorded manifest was removed, restore it from a surviving mirror or protected backup before retrying. With `source_repo` and `target_repo` set to the fully qualified repositories for the same image, and `staging_tag` set to its original run-scoped tag, copy the complete image by digest, including all platforms:

```bash
crane copy "$source_repo@$digest" "$target_repo:$staging_tag"
test "$(crane digest "$target_repo:$staging_tag")" = "$digest"
crane manifest "$target_repo@$digest" >/dev/null
```

Repeat the check on every affected mirror. After unlinking any release image tag, select **Re-run all jobs** on the original run so the BOM job restores the tags before packages publish. **Re-run failed jobs** can resume publication when all release tags still match the verified BOM. If the successful promotion step was skipped, each retried publisher rechecks all three mirrors and stops on a missing or different digest. If no copy survives, a new build needs a new release version.

### N-1 emergency backport (CVSS ≥ 8.0, ≤ 72 h, one-shot per line)

1. Land the fix on `main` through normal PR review. In the backport release notes, link the CVE, give its score and disclosure time, and explain the status of the current-line fix. The stable release approver checks the CVSS threshold, 72-hour window and lack of an available current-line fix.
2. Cherry-pick the fix to the immediately preceding minor release branch, bump its stable patch version above every existing tag on that line, and commit its release notes.
3. Dispatch the umbrella workflow on that branch with the CVE identifier in `emergency_backport_cve`. For example, if `1.4.0` has shipped and `1.3.1` is the latest tag on its line, use `--ref release-1.3 -f version=1.3.2 -f emergency_backport_cve=CVE-YYYY-NNNN -f dry_run=false`, substituting the actual advisory ID.
4. The umbrella tag records the CVE in an `Emergency-Backport` trailer. This consumes the one emergency release for that line. Retry the same version with the same CVE. npm uses `backport-X.Y` and GitHub leaves the current release marked as Latest.

Anything that is not a qualifying CVE waits for the next line birth.

### Staging cleanup

Registry administrators must configure a tag-retention policy or a scheduled tag-only cleanup for the umbrella image repositories on Docker Hub, GHCR and ACR. Apply it to successful, failed and interrupted pushes. Select only tags matching `^staging-[0-9a-f]{40}-[0-9]+$` and expire them after the 14-day retry window. Measure age from the tag push, independently of the image creation date. Retain tags needed by an active retry or unexpired build record. GitHub Actions artifact retention only controls the build records.

Remove each eligible staging tag by name. Preserve every `release-*` tag, the manifest or index it resolves to, and all referenced platform manifests and blobs. Where a native policy deletes entire versions, use a scheduled tag-only operation and leave shared versions intact. Validate the policy on a digest shared by a staging and release tag: after cleanup the staging tag should be absent and the release tag should still resolve to the original digest. Garbage collection may then reclaim content with no remaining references.

## Legacy Releases

Historical per-component tags (`server/v0.2.3`, `docker/execd/v1.1.0`, …) are frozen and keep resolving forever. Verification instructions for those older artifacts (and their workflow identities) are in [Release Verification](/community/release-verification).
