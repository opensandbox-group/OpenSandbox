---
title: Fast Sandbox Templates
description: Architecture of template-backed microVMs — two-layer catalog persistence, immutable golden-image compilation, and S3 vs. OverlayBD artifact formats.
---

# Templates

Templates shift workload preparation from sandbox creation time to an asynchronous build step. Because image layers, guest kernel wiring, `execd`, entrypoint, and machine shape are compiled upfront into an immutable golden image, creating a sandbox with `templateId` expresses pure runtime intent (who, which template, TTL, optional runtime env, and network policy) and rejects per-request container mutations (`image`, `entrypoint`, `volumes`). Near-end `runtime-init` is **opt-in via `extensions["bootstrap.execd.runtime-init"] = "enable"`** (omit to disable): when enabled (or when passing `env`), the selected pool must declare a `runtime-init` action handler, and missing or unknown capability (including after a pool-read RBAC `403`) returns `400 INVALID_PARAMETER`.

::: warning Template runtime initialization (opt-in)
Set `extensions["bootstrap.execd.runtime-init"] = "enable"` to attach a `runtime-init` binding after egress on template or snapshot creates. Without it, template creates and unauthenticated legacy snapshot restores skip `runtime-init`, pool capability checks, and token minting. Passing `env` to a template/snapshot create or restoring an authenticated snapshot without `bootstrap.execd.runtime-init = "enable"` returns HTTP 400. The pool must declare `runtime-init` on `sandbox.data-plane-ready`, using near-end `curl` with the payload on stdin, and the guest must already support `/internal/init`. High-level SDK template-create APIs accept optional per-create env; pool capability validation remains server-side.

The binding uses the new sandbox's `request_id`, `generation: 1`, `entrypointPolicy: "keep"`, `preserveRuntimeState: false`, and `envs: request.env or {}`. `OPENSANDBOX_ID` is derived from the binding's new sandbox identity. `keep` does not restart the prewarmed entrypoint: runtime env and the derived ID apply only to new standard `/command` and bash/PTY `/session` invocations subsequently started by execd, not existing processes, restored old sessions, or `bwrap` isolated sessions (which read from the execd process environment via `os.Environ()` / `os.LookupEnv`). Full initialization with `preserveRuntimeState: false` resets old sessions. Deferred-template classification/startup and ordinary image creation are unchanged; KVM E2E acceptance is not claimed.
:::

When `[execd].auth_signing_key_file` is configured, each template create mints a new token verifier once and persists it in the same FastPath create intent: `accessTokenHash` contains `sha256:<digest>` for guest authentication, while `accessTokenVerifier` contains `sha256:<kid>:<nonce>:<digest>` for server-side token derivation. Ordinary binding input contains no plaintext token. `GetEndpoint(44772)` reads that binding in the current namespace and returns `X-EXECD-ACCESS-TOKEN` alongside any ingress routing header; other ports receive no execd credential. Without signing configuration, new bindings omit both token fields; existing env-only bindings remain unauthenticated. A token-bearing binding with missing signing configuration, an unavailable key, or inconsistent verifier metadata fails closed. Server proxy access to execd is unavailable when signing is configured.

Pause/resume retains the same sandbox identity, persisted verifier, and guest-memory token; the server sends only the resume intent and does not mint or rebind a token. Retain old signing keys for the lifetime of their sandboxes.

For `snapshotId` creates, both Full and RootfsOnly snapshots use a new sandbox identity and, when signing is configured, a newly minted token. Every Full and RootfsOnly create attaches a runtime-init binding after egress, even without env or signing, using `entrypointPolicy: "keep"` and `preserveRuntimeState: true`: Full clones retain restored processes, sessions, and hooks; ordinary RootfsOnly guests retain their freshly cold-started workloads without a second entrypoint launch or hook execution. RootfsOnly still starts from its captured on-disk startup configuration, not the request's command/env. Deferred cold boot and changing the entrypoint's initial env are not supported by this binding-only path.

New fast-sandbox snapshots persist the source's declared runtime env and whether execd authentication was enabled in internal restore metadata, without copying the source token or verifier. Restore merges caller-supplied env over the captured runtime env; omitted or empty env inherits the captured values. Existing processes and restored old sessions keep their original env and identity; merged values and `OPENSANDBOX_ID` derived from the new binding apply only to new standard `/command` and bash/PTY `/session` invocations (not `bwrap` isolated sessions, which read from the execd process environment). Restore does not require the source Sandbox CR to remain present. A source with execd authentication requires signing configuration on restore and cannot silently become unauthenticated.

When `extensions["bootstrap.execd.runtime-init"] = "enable"` is enabled, every snapshot create requires the default pool's `runtime-init` handler; missing or unknown capability, including after a pool-read RBAC `403`, returns HTTP 400. `snapshotId` still cannot select `extensions.poolRef`. Captured runtime env `{}` is known-empty and permits an identity-only binding when no overrides or signing are configured. Captured runtime env `None` (absent legacy metadata) is unknown and returns HTTP 400 when `bootstrap.execd.runtime-init` is enabled, with guidance to capture a new snapshot: runtime-init replaces runtime env, so substituting `{}` would silently clear unknown restored values. Unauthenticated legacy snapshots may still be restored without `bootstrap.execd.runtime-init`. Authenticated snapshots require `bootstrap.execd.runtime-init = "enable"` (and signing configuration, else HTTP 503).

The near-end handler still requires `EXECD_INIT_AUTH=false`: enabling init authentication also requires credential-aware retries after an initialization response is lost and recovery handling for interrupted initialization. This is distinct from authentication of ordinary execd APIs, which becomes active after the token hash is bound. Keep `/internal/init` inaccessible through external ingress and do not expose the sandbox before initialization completes. Before using template or snapshot creation, operators must upgrade the pool handler support and ensure guests support `/internal/init`. Deployment configuration and `manifests/third-party/fast-sandbox.commit` remain unchanged in this increment, so current deployments must prepare these prerequisites themselves.

## Two-Layer Catalog Design

A template is represented across two coordinated layers:

1. **Server catalog (SQLite / PostgreSQL)**: Owns public template IDs, tenant ownership, and API visibility so clients manage templates under the exact same authentication and multi-tenancy model as sandboxes.
2. **`SandboxTemplate` CR (`sandbox.fast.io`)**: Drives the asynchronous cluster build job and publishes build status and content-addressed artifact digests back to the server via Kubernetes watches.

## What a Golden-Image Build Produces

Rather than copying an OCI tarball verbatim, the template builder compiles a boot-ready microVM artifact:

- **Pre-wired guest init and `execd`**: Injects the guest PID 1 init (readiness and heartbeat signaling) and `execd` (acting as workload subreaper when `execd_run_as_init` is enabled, plus optional [in-sandbox hardening](/guides/privilege-reduction) configs baked into the image).
- **Fixed workload & machine profile**: Captures the business entrypoint, static environment variables, guest kernel reference, and default vCPU/memory shape.
- **Immutable content-addressed output**: Publishes either **native** artifacts to S3-compatible object storage or **OverlayBD** block-streaming images to an OCI registry (see [OCI Templates](/guides/oci-templates)), recording immutable manifest digests on the CR.

## Versioning and Pool Interaction

Updating or rebuilding a template produces a new immutable artifact digest without disturbing running sandboxes. At creation time, capacity is drawn from a `SandboxPool`: `LegacySlot` pools enforce a uniform pool-wide VM size, whereas [Resource-Aware](/guides/resource-aware-scheduling) pools apply each template's recorded machine limits while deriving host resource requests from the pool's overcommit ratios. Per-sandbox overrides are limited to intent: identity, TTL, metadata, network policy, optional runtime env, and an optional pool reference (see [Scheduling](/architecture/fast-sandbox/scheduling)). See [OCI template setup](/guides/oci-templates) for deployment and usage.
