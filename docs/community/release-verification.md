---
title: Release Verification
description: Verify OpenSandbox umbrella release image digests and legacy Sigstore/PGP release signatures.
---

# Release Verification

Verification methods depend on whether an artifact comes from the **unified umbrella release pipeline (`release-1.1.0+`)** or a **historical pre-umbrella per-component release**.

## Current Umbrella Releases (`release-1.1.0+`)

::: warning Current Signing & Provenance Status
The unified umbrella workflows (`release-umbrella.yml` and `release-packages.yml`) currently publish digest-pinned Release BOMs and PGP-signed Maven Central artifacts, **not** Cosign keyless container signatures or GitHub Actions build-provenance attestations ([Issue #2463](https://github.com/opensandbox-group/OpenSandbox/issues/2463) tracks adding Sigstore/provenance signing to the umbrella pipeline). Do not treat legacy `publish-*.yml` workflow identities below as applicable to umbrella releases.
:::

- **Container image digest pinning**: Match deployed `opensandbox/<component>:release-X.Y.Z` digests against the authoritative Release BOM committed at [`docs/releases/X.Y.Z.yaml`](https://github.com/opensandbox-group/OpenSandbox/tree/main/docs/releases) (note that `metadata.gitCommit` records the build commit immediately preceding the BOM commit).
- **Maven Central (`com.alibaba.opensandbox:*`)**: Verify the published `.asc` detached PGP signature alongside each `.jar` / `.pom` artifact using `gpg --verify`.
- **Standalone `opensandbox/code-interpreter` images**: Newer releases are built from [opensandbox-group/sandbox-images](https://github.com/opensandbox-group/sandbox-images) under its `release.yml` workflow identity — follow that repository's verification instructions.

---

## Legacy Per-Component Releases (Pre-`1.1.0`) {#signing-model}

Historical per-component releases (`server/v0.x`, `docker/execd/v1.0.x`, `helm/...`, etc.) were signed with keyless GitHub Actions OIDC (Sigstore / `gh attestation`) and Maven OpenPGP.

### Legacy trust roots and workflow identities {#trust-roots-and-keys}

- **OIDC Issuer**: `https://token.actions.githubusercontent.com`
- **Repository**: `opensandbox-group/OpenSandbox` (or `alibaba/OpenSandbox` for releases published prior to the GitHub organization move)
- **Signer workflows**: `.github/workflows/publish-components.yml`, `publish-server.yml`, `publish-cli.yml`, `publish-python-sdks.yml`, `publish-js-sdks.yml`, `publish-csharp-sdks.yml`, `publish-helm-chart.yml`, and `release-generic.yml`.

```bash
REPOSITORY="opensandbox-group/OpenSandbox" # use "alibaba/OpenSandbox" for pre-migration tags
WORKFLOW_REPOSITORY_URL="https://github.com/${REPOSITORY}"
```

### Verify legacy source archives {#verify-source-releases}

For historical releases prior to August 2026 that attached `opensandbox-<tag>.tar.gz` and `SHA256SUMS`:

```bash
TAG="server/v0.1.13"
SAFE_TAG="${TAG//\//-}"

gh release download "$TAG" --repo "$REPOSITORY" --pattern "opensandbox-${SAFE_TAG}.tar.gz" --pattern "SHA256SUMS"
sha256sum -c SHA256SUMS
gh attestation verify "opensandbox-${SAFE_TAG}.tar.gz" --repo "$REPOSITORY" \
  --signer-workflow "${REPOSITORY}/.github/workflows/release-generic.yml"
```

### Verify legacy container images {#verify-container-images}

Resolve the immutable manifest digest first, then verify with `cosign` and `gh attestation`:

```bash
IMAGE="docker.io/opensandbox/execd"
TAG="v1.0.15"
DIGEST="$(docker buildx imagetools inspect "${IMAGE}:${TAG}" --format '{{.Manifest.Digest}}')"
IMAGE_REF="${IMAGE}@${DIGEST}"

cosign verify "$IMAGE_REF" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp "^${WORKFLOW_REPOSITORY_URL}/.github/workflows/publish-components.yml@refs/tags/(docker|k8s)/[^/]+/v?[0-9].*$"

gh attestation verify "oci://${IMAGE_REF}" --repo "$REPOSITORY" --bundle-from-oci \
  --signer-workflow "${REPOSITORY}/.github/workflows/publish-components.yml"
```

*(For legacy `server/v0.x` images, substitute `publish-server.yml` and `refs/tags/server/v[0-9].*`.)*

### Verify legacy packages & Maven PGP signatures {#verify-packages}

```bash
# Legacy PyPI / npm / NuGet / Helm package attestations (substitute matching publish-*.yml workflow and tag)
python -m pip download opensandbox-server==0.1.13 --no-deps
gh attestation verify opensandbox_server-0.1.13*.whl --repo "$REPOSITORY" \
  --signer-workflow "${REPOSITORY}/.github/workflows/publish-server.yml" \
  --source-ref refs/tags/server/v0.1.13

# Maven Central OpenPGP verification (applies to both legacy and current releases)
curl -LO https://repo1.maven.org/maven2/com/alibaba/opensandbox/sandbox/1.0.10/sandbox-1.0.10.jar
curl -LO https://repo1.maven.org/maven2/com/alibaba/opensandbox/sandbox/1.0.10/sandbox-1.0.10.jar.asc
KEY_ID="$(gpg --list-packets sandbox-1.0.10.jar.asc | awk '/keyid/ { print $NF; exit }')"
gpg --keyserver hkps://keys.openpgp.org --recv-keys "$KEY_ID"
gpg --verify sandbox-1.0.10.jar.asc sandbox-1.0.10.jar
```
