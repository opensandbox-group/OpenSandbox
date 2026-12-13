---
title: Versioning and Releases
description: Unified umbrella versioning for OpenSandbox — one X.Y.Z version shared across server/component images, Helm charts, CLI, and all SDKs.
---

# Versioning and Releases

Starting with **`1.1.0`** ([OSEP-0016](https://github.com/opensandbox-group/OpenSandbox/blob/main/oseps/0016-unified-umbrella-release-governance.md)), OpenSandbox ships as a **unified umbrella release**: every platform container image, in-repo Helm chart, `osb` CLI, and published language SDK carries the **exact same `X.Y.Z` version**, cut from one commit and pinned in a versioned Bill of Materials (`docs/releases/X.Y.Z.yaml`).

*(Why `1.1.0` instead of `1.0.0`? Historical per-component releases had already published `1.0.x` artifacts on immutable registries such as Maven Central and the Go module proxy, so unified numbering began at the next minor line `1.1.0`.)*

## Artifact Naming Convention

| Surface | Format (example for `1.3.0`) |
|---|---|
| **Git release tag** | `release-1.3.0` |
| **Platform container images** | `opensandbox/{server,execd,ingress,egress,image-committer,controller,task-executor,nodeagent,fsb-*}:release-1.3.0` |
| **Package registries (PyPI, npm, Maven, NuGet)** | `1.3.0` (bare SemVer) |
| **Go SDK module tag** | `sdks/sandbox/go/v1.3.0` (pointing to the same release commit) |
| **Helm charts** | Versioned in-repo under `manifests/charts/` at `git checkout release-1.3.0` (not published to an external chart registry) |

::: info Independent Sandbox Environment Images
User-workload images such as `opensandbox/code-interpreter` are selected at sandbox creation time rather than coupled to the control plane, and version independently in [opensandbox-group/sandbox-images](https://github.com/opensandbox-group/sandbox-images).
:::

## Release Cadence & Support Policy

- **Minor lines (`X.Y.0`)**: Cut roughly every two weeks. Release candidates (`X.Y.0-rc.N`) publish container images for cluster validation while holding registry packages until the stable `X.Y.0` cut.
- **Patch releases (`X.Y.Z`, `Z > 0`)**: Shipped on demand as full umbrella rebuilds — there are no single-component hotfix tags.
- **Support window**: Latest minor line (`X.Y.*`) only, with a one-shot `N-1` emergency backport exception reserved strictly for critical security fixes (CVSS ≥ 8.0 within 72 hours of disclosure).

See [Release Automation](/community/release-automation) for the release pipeline and [Release Verification](/community/release-verification) for digest and attestation checks.
