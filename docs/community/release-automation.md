---
title: Release Automation
description: How OpenSandbox umbrella releases are prepared, built, BOM-pinned, and published across container and package registries.
---

# Release Automation

Every OpenSandbox release is produced by a single umbrella workflow (`.github/workflows/release-umbrella.yml`) so all 14+ platform container images, in-repo Helm charts, the `osb` CLI, and all five language SDKs ship atomically at one `X.Y.Z` version. See [Versioning](/community/versioning) for naming and support rules.

## 1. Branch Preparation

On the target `release-X.Y` branch, bump all chart, image, and package manifests in one commit and author the release notes:

```bash
# Rewrite all manifests to the target version (for RCs, use e.g. 1.3.0-rc.1)
manifests/release/create-umbrella-release.sh --version 1.3.0 --bump-only

# Write release notes (used verbatim for the GitHub Release body)
cp docs/releases/TEMPLATE.md docs/releases/1.3.0.md
$EDITOR docs/releases/1.3.0.md
git push
```

## 2. Umbrella Workflow Pipeline

Trigger `.github/workflows/release-umbrella.yml` against the release branch:

```bash
gh workflow run release-umbrella.yml --ref release-1.3 -f version=1.3.0 -f dry_run=false
```

| Stage | Behavior |
|---|---|
| **1. Preflight & Scan** | Verifies commit reachability, `docs/releases/<version>.md` presence, and repo-wide version consistency |
| **2. Build** | Builds and pushes platform images (`opensandbox/*:release-X.Y.Z` on Docker Hub, GHCR, and ACR) and builds all SDK/CLI packages as held workflow artifacts |
| **3. Release BOM** | Pins immutable image digests into `docs/releases/<version>.yaml` via an automated BOM PR merged onto the release branch |
| **4. Publish** *(stable only)* | Publishes held packages in parallel to PyPI, npm, Maven Central, and NuGet (skipped for `-rc.N` pre-releases and `dry_run=true` rehearsals) |
| **5. Tag & Release** | Mints `release-X.Y.Z` (and `sdks/sandbox/go/vX.Y.Z` for stable releases) on the merged BOM commit and publishes the GitHub Release |

- **Dry runs (`dry_run=true`)**: Builds single-arch images locally (`--load`, no registry push) and exercises package builds and BOM generation without minting tags or publishing packages.
- **Idempotent retries & rollback**: Registry publish steps skip versions already live on an upstream index. If a partial registry failure requires revocation, file a P0 release incident first and revoke/yank per ecosystem policy (Maven Central releases are permanent and can only be deprecated; NuGet/npm allow unlisting/unpublishing within 72 hours; PyPI requires manual yanking).
- **Emergency `N-1` CVE backports**: Qualifying CVSS ≥ 8.0 fixes land on `main` first, cherry-pick onto `release-X.(Y-1)`, and run the full `release-umbrella.yml` workflow at `X.(Y-1).Z`.
