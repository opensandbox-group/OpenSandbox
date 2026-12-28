---
title: Credential Vault At-Rest Encryption for Snapshot and Egress Persistence
authors:
  - "@Pangjiping"
  - "@fengcone"
creation-date: 2026-12-15
last-updated: 2026-12-28
status: implemented
---

# OSEP-0040: Credential Vault At-Rest Encryption for Snapshot and Egress Persistence

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Current plaintext exposure across pause and template snapshot pipelines](#current-plaintext-exposure-across-pause-and-template-snapshot-pipelines)
  - [Why OSEP-0022's deferred sealing sketch needs refinement](#why-osep-0022s-deferred-sealing-sketch-needs-refinement)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Requirements](#requirements)
- [Proposal](#proposal)
  - [End-to-end architecture and lifecycle flow](#end-to-end-architecture-and-lifecycle-flow)
  - [Operating posture](#operating-posture)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [1. Outer sealed envelope schema and AEAD envelope cryptography](#1-outer-sealed-envelope-schema-and-aead-envelope-cryptography)
  - [2. Canonical AAD construction and three-way scope separation](#2-canonical-aad-construction-and-three-way-scope-separation)
  - [3. Keyring configuration, zero-downtime hot-reload, and Egress state-machine invariants](#3-keyring-configuration-zero-downtime-hot-reload-and-egress-state-machine-invariants)
  - [4. Wire-compatible Sandbox Actions protocol extension](#4-wire-compatible-sandbox-actions-protocol-extension)
  - [5. Fail-closed VAULT_IMPORT and crash-recovery hardening in fast-sandbox](#5-fail-closed-vault_import-and-crash-recovery-hardening-in-fast-sandbox)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
  - [Component version compatibility matrix](#component-version-compatibility-matrix)
  - [Zero-downtime key rotation procedure](#zero-downtime-key-rotation-procedure)
<!-- /toc -->

## Summary

Under [OSEP-0022](0022-multi-sandbox-egress-control-plane.md), the Fast Sandbox (`fsb`) egress control plane persists per-subject [OSEP-0012](0012-credential-vault.md) Credential Vault state locally under `OPENSANDBOX_EGRESS_VAULT_DIR` and transfers it across `PauseSandbox` / `ResumeSandbox` and reusable template snapshots as `vault.json` via the Sandbox Actions `VAULT_EXPORT` / `VAULT_IMPORT` hooks. Today, `vault.json` rides in **Plaintext v1** (`VaultFile` v1 JSON), exposing active tenant credentials at rest across node-local staging directories, node snapshot caches, shared S3 object stores, and OCI registries (`snapfiles` images and `RootfsOnly` image config blobs) whenever a sandbox with an active Vault is paused or snapshotted ([`opensandbox-group/fast-sandbox#456`](https://github.com/opensandbox-group/fast-sandbox/issues/456)).

This OSEP introduces **egress-owned AEAD envelope encryption** for Credential Vault persistence and snapshot transfers, paired with **fail-closed `VAULT_IMPORT` enforcement** in `fast-sandbox`:

1. **Egress-side AEAD sealing with dual-read compatibility**: When a keyring Secret (`OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE`) is mounted, `components/egress` seals local vault files and exported `vault.json` bundles in memory before writing to disk (`opensandbox.vault.sealed.v1`, AES-256-GCM envelope encryption with `kid` key rotation) while continuing to read legacy unsealed v1 files during live enablement. Pools without a keyring retain existing v1 behavior unchanged.
2. **Opaque artifact pipeline + scoped AAD (`local`, `checkpoint`, `template`)**: `fast-sandbox` and `fsb-vm` hold no vault keys and continue transporting `vault.json` as an opaque, manifest-hashed file. A capability-gated `SnapshotTransfer.Scope` (`"checkpoint"` | `"template"`) lets Egress bind pause checkpoints to `("checkpoint", sandboxUID)` and reusable template exports (`templateStateExport`) to `("template", "")` under the pool keyring, blocking cross-sandbox and cross-kind downgrade replays.
3. **Fail-closed `VAULT_IMPORT` ahead of VMM launch/thaw with crash-recovery isolation**: When a checkpoint or template manifest declares `platform.stateFiles["vault.json"]`, `fast-sandbox` (`directvm` and `fastlet/action`) transitions `StateKindVault` import failures—including missing files, SHA-256 mismatches, missing handler capabilities, key mismatches, and AAD authentication failures—from degraded log warnings to fail-closed boot abort before VMM launch/thaw (`rollbackPreLaunch`, avoiding RWO volume thaw/re-pause conflicts), preserving one-shot checkpoints, updating control-plane resume projection so terminal failures surface as `RuntimeFailed` rather than looping in `RuntimeResuming`, and isolating single-sandbox failures during Fastlet restart recovery.

## Motivation

### Current plaintext exposure across pause and template snapshot pipelines

`fast-sandbox` treats `vault.json` as an opaque state file produced and consumed exclusively by the Pod-local `egress` Action Handler (`internal/fastlet/action/vault_transfer.go`). Because `components/egress` currently writes plaintext `VaultFile` v1 JSON (`{"v": 1, "incarnation": "...", "attachmentId": "...", "revision": ..., "vault": {"credentials": [...], "bindings": [...]}}`), pausing or snapshotting a sandbox with active credentials persists plaintext secrets across five storage boundaries:

- **Pod-local egress state volume**: `<OPENSANDBOX_EGRESS_VAULT_DIR>/<sandboxUid>.json` sits in plaintext on node disk unless the operator manually overrides `emptyDir.medium` to `Memory`.
- **Source-node snapshot staging**: During `VAULT_EXPORT`, Egress writes plaintext `vault.json` directly into the runtime staging directory on the shared `firecracker-state` hostPath volume (`internal/runtime/directvm/snapshot.go`).
- **Node-local artifact caches**: Both Native S3 image caches and OCI `fsb-vm` shared `.snapfiles` mounts materialize `vault.json` on source and target hosts (`cmd/fsb-vm/shared_snapfiles.go`, `cmd/fsb-vm/create.go`).
- **Shared remote checkpoint and template stores**: Native `firecracker-agent` uploads `vault.json` as a standalone S3 object (`<digest16>/vault.json`); OCI `fsb-vm pack` embeds `vault.json` inside the `snapfiles` ext4 layer for full snapshots/checkpoints (`cmd/fsb-vm/pack.go`) and directly inside the OCI image config JSON (`io.fast-sandbox.rootfs-only.v1.stateFiles["vault.json"]`) for `RootfsOnly` template snapshots (`internal/ocitemplate/rootfs_metadata.go`).
- **Target-node import handoff**: During OCI restore or clone boot, `firecrackerStateMover` stages a verified copy under `<stateRoot>/sandboxes/<uid>/state-import-*/vault.json` (`deliverStateBundle`) so the Egress container can read it across mount namespaces.

### Why OSEP-0022's deferred sealing sketch needs refinement

[OSEP-0022](0022-multi-sandbox-egress-control-plane.md#vault-sealing-deferred) included a placeholder table sketching future vault sealing as `{"v": <TBD>, "kid", "alg": "A256GCM", "ct": ...}` with `AAD = sandbox.uid` and degraded restore on decryption failure. Three subsequent architectural evolutions require a dedicated, updated design before implementation:

1. **Rollback-safe envelope versioning (`"v": 2` + `"format"`)**: In existing `components/egress/pkg/credentialvault/vaultfile.go`, older Egress builds only return `ErrUnsupportedFileVersion` (preserving local files on disk rather than deleting them via `quarantineVaultFile`) when a top-level `"v" > 1` is present. Omitting top-level `"v"` would cause an emergency rollback to an older Egress image to misclassify sealed `<uid>.json` files as corrupt v1 and delete them. Conversely, the retired experimental strict-writer `"v": 2` format noted in `vaultfile.go` was never deployed in production, so pairing `"v": 2` with an explicit `"format": "opensandbox.vault.sealed.v1"` gives clean sequential versioning, triggers `ErrUnsupportedFileVersion` on older Egress rollbacks, and keeps bare `"v": 2` test fixtures without `"format"` rejected as `ErrUnsupportedFileVersion`.
2. **Template snapshots now carry `vault.json` (`Seal=false`)**: Seal-free template state carry (`HandlerStatus.TemplateStateExport`, `ExportTemplateState` / `ImportTemplateState`) allows reusable template snapshots to carry `vault.json` into fresh clone sandboxes whose `sandbox.uid` differs from the source sandbox. Binding every exported `vault.json` to `AAD = sourceSandbox.uid` would break 100% of template clones, whereas relaxing checkpoint AAD to omit `sandbox.uid` would permit cross-sandbox replay within the same pool. Furthermore, `ImportState` (checkpoint resume) and `ImportTemplateState` (template clone) currently send byte-identical `VAULT_IMPORT` envelopes (`Seal == nil`), leaving Egress unable to enforce distinct AAD contracts against cross-kind downgrade attacks.
3. **Degraded `VAULT_IMPORT` silently breaks resumed workloads and consumes one-shot checkpoints**: Currently, `directvm.Coordinator` logs `ImportVault` errors via `OnImportStateError` and transitions the sandbox to `Running`. When a resumed guest's restored RAM expects active egress credentials, silent vault loss causes opaque outbound authentication failures while `FastPath` / Controller observes `RuntimeStateReady` and clears the one-shot `Sandbox.status.runtime.checkpoint`, preventing retry after fixing a misconfigured key.

### Goals

- Encrypt `vault.json` at rest using authenticated envelope encryption (AES-256-GCM) inside `components/egress` when a keyring is configured, ensuring no plaintext credential bytes touch host staging directories, node caches, `OPENSANDBOX_EGRESS_VAULT_DIR`, S3, or OCI registries.
- Preserve backward compatibility: pools without a keyring continue operating with existing v1 behavior, and live pools enabling a keyring continue importing pre-existing v1 checkpoints and templates without downtime.
- Keep `fast-sandbox` and `fsb-vm` decoupled from vault key custody and ciphertext framing (`vault.json` remains an opaque manifest-hashed state file).
- Enforce distinct cryptographic scopes for local files (`local` bound to `sandboxUID`), pause checkpoints (`checkpoint` bound to `sandboxUID`), and reusable templates (`template` isolated by pool keyring and scope tag), extending the Sandbox Actions protocol in a rolling-upgrade-safe, capability-gated manner.
- Support zero-downtime key rotation via `kid`-indexed Kubernetes `Secret` volume hot-reloading without restarting `Fastlet` / `Egress` Pods or terminating live microVMs, while structuring the envelope (`wrappedDek`) so external KMS wrappers can plug in cleanly in the future.
- Harden `fast-sandbox` `StateKindVault` imports to fail closed—eliminating silent capability skips, rolling back half-restored VMMs without consuming one-shot checkpoints, and isolating per-sandbox failures during Fastlet crash recovery.

### Non-Goals

- **Encrypting guest RAM (`memory.snap`), root filesystems (`rootfs.ext4`), or non-secret `policy.json`**: Broader guest memory and disk artifact boundaries are tracked separately in [`opensandbox-group/fast-sandbox#195`](https://github.com/opensandbox-group/fast-sandbox/issues/195); `policy.json` contains non-secret desired network rules and retains its existing degrade-to-CRD-binding posture.
- **External Cloud KMS RPC integration in Phase 1**: Phase 1 ships self-contained Kubernetes `Secret` keyring custody; the two-tier DEK/KEK envelope (`alg` + `wrappedDek`) reserves a clean seam for external KMS `Wrap`/`Unwrap` providers without changing the on-disk format.
- **Snapshot-deletion cache/store purging**: Active eviction of node-local image caches or remote S3/OCI objects upon `snapshot delete` (which affects retention of legacy unsealed v1 snapshots) is tracked separately from at-rest encryption; for sealed snapshots, node caches hold only ciphertext and key retirement provides cryptographic erasure independent of cache GC timing.
- **Post-migration strict mode and Fastlet/Pool plaintext guardrails (Phase 2)**: Disabling legacy Plaintext v1 dual-read once a cluster finishes migrating, as well as adding a Pool-level Fastlet guardrail (e.g., `requireVaultSealed` asserting `status.VaultSealed == true` before exporting `vault.json` to prevent accidental plaintext publication if a keyring mount is misconfigured), are deferred to a follow-up phase once Phase 1 encryption and rollout workflows stabilize.

## Requirements

- **R1 (Zero plaintext on disk when enabled)**: When a keyring is configured on Egress, `VAULT_EXPORT` and local `vaultPersistence` writes must serialize and AEAD-seal in process memory before writing via `AtomicPolicyFile`.
- **R2 (Backward-compatible default)**: When no keyring is configured, Egress must read and write Plaintext v1 `VaultFile` identically to current releases; receiving a sealed envelope without a keyring must fail closed with a clear HTTP `409 Conflict` diagnostic.
- **R3 (Replay and cross-kind downgrade resistance)**: A sealed checkpoint `vault.json` exported for `uid-1` must fail AEAD authentication if imported by `uid-2` or through a template clone (`ImportTemplateState`). A sealed template `vault.json` must import cleanly into any fresh clone `uid-clone` on a pool sharing the keyring while failing AEAD authentication on pools with different keyrings or if replayed as a checkpoint.
- **R4 (Bidirectional rolling-upgrade wire compatibility)**: New Fastlet with old Egress and old Fastlet with new Egress must interoperate without HTTP `400` errors during independent rollouts, gating `SnapshotTransfer.Scope` behind `HandlerStatus.ScopedStateTransfer` so Fastlet knows whether the peer actually enforces `Scope`.
- **R5 (Live key rotation without VM disruption)**: Rotating keys in the mounted Kubernetes `Secret` must take effect dynamically in running Egress containers without restarting `Fastlet` Pods.
- **R6 (Fail-closed `StateKindVault` import & crash-recovery safety)**: Whenever an artifact carries `vault.json`, any integrity, capability, or handler import failure on `StateKindVault` must abort sandbox creation/restoration cleanly before VMM launch/thaw (`rollbackPreLaunch`) without clearing `Sandbox.status.runtime.checkpoint`, surface terminal resume failures as `RuntimeFailed` in the control plane, and isolate per-sandbox failures during Fastlet crash recovery without blocking pod-wide `Coordinator.Recover()`.

## Proposal

### End-to-end architecture and lifecycle flow

Cryptographic custody and envelope framing live strictly inside `components/egress`; `fast-sandbox` provides authoritative sandbox identity and transfer scope over the Pod-loopback Sandbox Actions channel, transports `vault.json` opaquely through staging/cache/S3/OCI, and enforces fail-closed lifecycle transitions on `VAULT_IMPORT`.

```mermaid
sequenceDiagram
    participant CP as FastPath / Controller
    participant FL as Fastlet (directvm + action.Manager)
    participant EG as Egress Handler (Keyring)
    participant ST as Staging / Cache / S3 / OCI

    Note over CP,ST: PauseSandbox (scope=checkpoint) or CreateSnapshot (scope=template)
    CP->>FL: CreateSnapshot(Checkpoint or Template)
    FL->>EG: GET /_fastlet/v1/actions/status (vaultTransfer, templateStateExport, scopedStateTransfer)
    FL->>EG: POST /_fastlet/v1/actions (VAULT_EXPORT with uid, path, seal, scope)
    EG->>EG: Verify runtime fence, generate 256-bit DEK, wrap under KEK[activeKid], AEAD-seal VaultFile with scope AAD
    EG->>ST: Atomic write sealed vault.json to stagingDir (0 plaintext bytes on disk)
    EG-->>FL: 200 OK (subject sealed on checkpoint, kept live on template)
    FL->>ST: Record vault.json SHA-256 in manifest.json platform.stateFiles and publish to S3 / OCI

    Note over CP,ST: ResumeSandbox (scope=checkpoint) or Clone CreateSandbox (scope=template)
    CP->>FL: CreateSandbox(uid, restore or templateImage)
    FL->>ST: Pull artifact, verify manifest owner (UID + Namespace) and vault.json size + SHA-256
    FL->>FL: Prepare network/disks (skip early SET_BINDING when platform state is carried)
    FL->>EG: POST /_fastlet/v1/actions (VAULT_IMPORT with uid, path, scope; land-for-next-registration)
    alt Valid sealed envelope (matching kid + scope AAD) or legacy Plaintext v1
        EG->>EG: Unwrap DEK, open AEAD with caller-asserted scope AAD, re-stamp runtime fence
        EG-->>FL: 200 OK (re-sealed locally under activeKid)
        FL->>FL: Restore or start Firecracker VMM, deliver SET_BINDING, commit InstancePhaseRunning (consumes checkpoint on Resume)
    else Tamper, wrong kid, cross-sandbox or cross-kind AAD mismatch, or missing capability
        EG-->>FL: 400 / 409 / 500 error
        FL->>FL: Fail-closed rollbackPreLaunch (no VMM thaw, re-pause checkpoint volumes, preserve one-shot checkpoint)
        FL-->>CP: Runtime create or restore failed (checkpoint stays intact in Paused/Resuming for retry)
    end
```

### Operating posture

Sealing is activated by setting `OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE` on the `egress` container:

| Egress Configuration | `VAULT_EXPORT` & Local Writes | `VAULT_IMPORT` & Local Reloads | Operational Impact |
|---|---|---|---|
| **Unconfigured (Default)** | Writes Plaintext v1 `VaultFile` | Reads Plaintext v1 `VaultFile`; rejects `opensandbox.vault.sealed.v1` with `409 Conflict` (no keyring configured) | Identical to existing behavior; no configuration changes required for existing clusters, samples, or CI |
| **Keyring Configured** | Writes `opensandbox.vault.sealed.v1` sealed under `activeKid` | **Sealed envelope**: authenticates and decrypts via `keys[kid]` and expected scope AAD (fails closed on mismatch/tamper). **Plaintext v1**: imports seamlessly and re-seals on the next write/pause | Live clusters can enable sealing without breaking already-paused sandboxes or existing templates |

### Notes/Constraints/Caveats

- **Artifact digest integrity across dual-read migration**: In `fast-sandbox`, `PauseSandbox` records the immutable `artifactDigest` (covering `manifest.json` and `platform.stateFiles["vault.json"].sha256`, or the OCI `@sha256` manifest digest) inside Kubernetes `Sandbox.status.runtime.checkpoint`. On `ResumeSandbox`, `ArtifactStore` verifies `manifest.json` against `Restore.ArtifactDigest` and `firecrackerStateMover.importVerified` verifies `vault.json` against `platform.stateFiles["vault.json"].sha256` before invoking `VAULT_IMPORT`. Consequently, an attacker with write access to S3 or OCI alone cannot swap a sealed `vault.json` for forged Plaintext v1 without breaking the Kubernetes-pinned SHA-256 hash chain.
- **Content-addressed artifact immutability**: Because S3 and OCI snapshot artifacts are content-addressed, key rotation never mutates existing remote `vault.json` blobs in place. Historical ciphertexts remain valid under retained decrypt keys in the keyring and automatically rotate to the new `activeKid` upon resume and subsequent re-pause.
- **In-memory and transient control-plane trust domain**: As established in [OSEP-0022](0022-multi-sandbox-egress-control-plane.md), sealing protects credentials **at rest** (host staging, local `emptyDir`, node caches, S3, OCI, and storage backups). Live Egress memory and authenticated control-plane relay `PUT`/`PATCH` requests remain in their existing runtime trust boundary.

### Risks and Mitigations

- **Cross-node `ResumeSandbox` race during key rotation**: If Pod A immediately encrypts with a newly added key `k2` before kubelet propagates the updated `Secret` volume to Pod B (~60–90s eventual consistency), cross-node resume onto Pod B will fail closed with `unknown kid "k2"`. *Mitigation*: Document and enforce a two-step rotation runbook (first distribute `k2` in `keys` while keeping `activeKid = k1`; flip `activeKid = k2` only after volume sync completes across the pool).
- **Base64 ciphertext expansion exceeding Egress bundle read cap**: Base64 encoding expands ciphertext by ~33% plus JSON framing. Currently `components/egress/internal/fastsandbox/vault_snapshot.go` sets `maxVaultSnapshotBytes = credentialvault.MaxEncodedVaultFileBytes`, which would reject a sealed max-size vault bundle on import. *Mitigation*: Introduce `MaxSealedVaultBundleBytes` (`<= 4 MiB`, matching `fast-sandbox`'s `maxVaultBundleBytes = 4 << 20`) for sealed bundle reads while enforcing `MaxEncodedVaultFileBytes` on the decrypted plaintext `VaultFile`.
- **Fastlet Pod restart mid-restore (`InstancePhaseStarting` + `PendingPlatformStateImport`)**: During Fastlet startup, `SandboxManager.Recover` calls `m.runtime.Recover()` *before* `action.Manager.states` is populated by `RegisterDesired`, and returning an error from `m.runtime.Recover()` blocks the entire Fastlet Pod. *Mitigation*: Pass durable `SandboxIdentity` and fence metadata directly through `StateMover` so `VAULT_IMPORT` succeeds without pre-registered in-memory action state, and isolate per-sandbox `VAULT_IMPORT` failures during `Recover()` to terminal-fail only that sandbox rather than failing pod-wide recovery.

## Design Details

### 1. Outer sealed envelope schema and AEAD envelope cryptography

Sealing wraps the canonical `VaultFile` v1 JSON bytes inside a versioned outer JSON envelope identified by `"v": 2` and `"format": "opensandbox.vault.sealed.v1"`. Carrying top-level `"v": 2` guarantees rollback safety: older Egress builds whose `DecodeVaultFile` only checks top-level `"v" > 1` return `ErrUnsupportedFileVersion` and preserve sealed `<VAULT_DIR>/<uid>.json` files on disk instead of deleting them via `quarantineVaultFile` (the retired experimental strict-writer `"v": 2` sketch previously noted in `vaultfile.go` was never deployed in production, and bare `"v": 2` files without `"format"` continue to fail with `ErrUnsupportedFileVersion`):

```json
{
  "v": 2,
  "format": "opensandbox.vault.sealed.v1",
  "alg": "AES-256-GCM",
  "kid": "pool-kek-2026-12",
  "scope": "checkpoint",
  "wrappedDek": "<base64-std-nopad(48-byte AES-256-GCM ciphertext+tag of 32-byte DEK)>",
  "dekNonce": "<base64-std-nopad(12-byte random GCM nonce)>",
  "nonce": "<base64-std-nopad(12-byte random GCM nonce)>",
  "ciphertext": "<base64-std-nopad(AES-256-GCM ciphertext+tag of canonical VaultFile JSON)>"
}
```

**Sealing procedure (`pkg/credentialvault/seal.go`)**:

1. Serialize the inner `VaultFile` (`EncodeVaultFile`) and verify `len(plaintext) <= MaxEncodedVaultFileBytes`.
2. Snapshot the active key `(activeKid, kek)` from the live keyring.
3. Generate a cryptographically random 32-byte `DEK`, a 12-byte `dekNonce`, and a 12-byte payload `nonce` via `crypto/rand`.
4. Compute canonical `aad` (Section 2) over `(v=2, format, alg, activeKid, scope, sandboxUID)`.
5. Wrap `DEK` under `AES-256-GCM(kek, dekNonce, plaintext=DEK, aad=aad)` to produce `wrappedDek` (binding the wrapped DEK itself to the exact same AAD, envelope version, and `kid`).
6. Seal the `VaultFile` bytes under `AES-256-GCM(DEK, nonce, plaintext=vaultFileBytes, aad=aad)` to produce `ciphertext`, zeroing the `DEK` byte slice on return (best-effort in Go, as `aes.NewCipher` retains expanded round keys on the heap until GC).
7. Encode the outer JSON deterministically with a trailing newline (`\n`).

**Opening procedure**:

1. Perform strict single-JSON-object inspection of top-level keys (rejecting duplicate top-level keys and any trailing non-whitespace tokens after the JSON object):
   - If `"format"` is absent, treat the payload as an unsealed `VaultFile` and delegate directly to `DecodeVaultFile` (which accepts `"v": 1` and returns `ErrUnsupportedFileVersion` for any `"v" > 1` without `"format"`).
   - If `"format"` is present alongside `"v": 1`, reject as malformed (`ErrVaultDecryptFailed` / invalid envelope, never silently falling back to Plaintext v1).
   - If `"format"` is a non-empty string other than `"opensandbox.vault.sealed.v1"` (for example, a future `"opensandbox.vault.sealed.v2"`), return `ErrUnsupportedVaultFormat` so the file is preserved on disk rather than quarantined.
2. Decode with `DisallowUnknownFields`, validating `v == 2`, `format == "opensandbox.vault.sealed.v1"`, and `alg == "AES-256-GCM"`. If no keyring is configured on Egress, fail closed (`ErrVaultKeyringUnconfigured`).
3. Enforce caller-expected scope: when the caller supplies an explicit `expectedScope` (`"local"`, `"checkpoint"`, or `"template"`), `envelope.Scope` MUST equal `expectedScope` (else `ErrVaultScopeMismatch`); if `expectedScope == ""` (legacy Fastlet compatibility during rolling upgrade; see Section 4), accept `"checkpoint"` or `"template"` from `envelope.Scope` and derive AAD strictly from that scope and the trusted `Envelope.Sandbox` identity.
4. Look up `kek, ok := keyring.Key(envelope.Kid)`; return `ErrUnknownVaultKeyID` if absent (Egress action/reload paths force one immediate keyring refresh before failing so a just-swapped kubelet Secret symlink is never missed).
5. Recompute canonical `aad`, unwrap `DEK` using `(kek, dekNonce, wrappedDek, aad)`, open `ciphertext` using `(DEK, nonce, ciphertext, aad)` (returning `ErrVaultDecryptFailed` on any authentication failure), enforce `len(plaintext) <= MaxEncodedVaultFileBytes`, and pass `plaintext` to `DecodeVaultFile`.

**Size ceiling adjustment**:

- Define `MaxSealedVaultBundleBytes = ((MaxEncodedVaultFileBytes + 16 + 2) / 3 * 4) + 4<<10` in `pkg/credentialvault`, and update `maxVaultSnapshotBytes` in `components/egress/internal/fastsandbox/vault_snapshot.go` to `max(MaxEncodedVaultFileBytes, MaxSealedVaultBundleBytes)` (asserted at init/test time to remain strictly `<= 4 MiB`, matching `fast-sandbox` `maxVaultBundleBytes`).

### 2. Canonical AAD construction and three-way scope separation

Every sealed record binds an unambiguous, length-prefixed binary AAD tuple (including the fixed-width envelope version `v`) so variable-length strings can never shift across field boundaries:

```text
AAD = "osb-vault-aad-v1\x00"
   || u32be(v)
   || u32be(len(format))     || format
   || u32be(len(alg))        || alg
   || u32be(len(kid))        || kid
   || u32be(len(scope))      || scope
   || u32be(len(sandboxUID)) || sandboxUID
```

`sandbox.uid` is globally unique and mandatory on every Sandbox Actions envelope (`actionhandler.Envelope.Validate` in `components/egress/pkg/fastsandbox/actionhandler/actionhandler.go`). Each persistence and transfer surface binds a dedicated `scope` value:

| Scope | Producer | Consumer | `sandboxUID` in AAD | Security Boundary Enforced |
|---|---|---|---|---|
| `"local"` | `vaultPersistence` write (`<VAULT_DIR>/<uid>.json`) | `rehydrateVaultReload` / `exportSourceImage` on same Pod | `sandbox.uid` | Encrypts Pod-local `emptyDir` files on node disk; prevents raw local files from being transplanted across UIDs or injected directly as snapshot bundles |
| `"checkpoint"` | `VAULT_EXPORT` with `Scope="checkpoint"` (or legacy `Sealed()==true`) | `VAULT_IMPORT` with `Scope="checkpoint"` (`ResumeSandbox`) | `sandbox.uid` | Binds pause checkpoints to the exact owning `sandbox.uid`; rejects cross-sandbox replay and template-clone replay |
| `"template"` | `VAULT_EXPORT` with `Scope="template"` (requires `Seal=false`) | `VAULT_IMPORT` with `Scope="template"` (clone `CreateSandbox`) | `""` | Allows fresh clone sandboxes (`cloneUID != sourceUID`) on pools sharing the pool keyring to inherit template vault state while pool-scoped keyrings isolate pools/tenants and `"template"` scope blocks cross-kind checkpoint downgrade |

### 3. Keyring configuration, zero-downtime hot-reload, and Egress state-machine invariants

Operators opt in by mounting a read-only Kubernetes `Secret` directory volume (`defaultMode: 0400`, **never** `subPath`, which breaks atomic kubelet symlink updates) into the `egress` container of `SandboxPool.spec.fastletTemplate` and pointing `OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE` at the mounted JSON file:

```json
{
  "activeKid": "kek-2026-12",
  "keys": {
    "kek-2026-12": "base64-encoded-32-byte-aes-256-key",
    "kek-2026-09": "base64-encoded-32-byte-aes-256-key"
  }
}
```

**Validation, hot-reload, and Egress persistence/export invariants**:

- **Keyring loading & invariants**: Keyring file size is capped at `64 KiB`; `keys` must contain 1..32 entries; each `kid` must match `^[A-Za-z0-9._-]{1,64}$`; each key value accepts standard padded base64 (matching `openssl rand -base64 32`, distinct from `base64-std-nopad` on sealed envelopes) and must decode to exactly 32 bytes (256 bits); `activeKid` must exist in `keys`.
- **Startup fail-closed & `VAULT_DIR` interaction**: If `OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE` is set to a non-empty path, Egress loads and validates the file during startup; a missing, unreadable, or malformed keyring fails startup immediately (never silently falling back to plaintext). If `OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE` is set while `OPENSANDBOX_EGRESS_VAULT_DIR` is unset, startup still validates the keyring and surfaces `vaultActiveKid`/`vaultKeyIds` on status, while `vaultSealed` stays `false` (no vault persistence or transfer is active).
- **Atomic hot-reload without Pod restart**: Kubernetes `Secret` volume updates atomically swap the `..data` symlink inside the mounted directory. Egress uses standard-library stat/symlink polling (capturing the file/symlink signature before reading at startup, on a 15s ticker, on status/vault access, and on unknown-`kid` decrypt misses), parses and validates the candidate keyring, and swaps an `atomic.Pointer[credentialvault.Keyring]`. On deterministic parse/validation errors, Egress keeps the last-known-good keyring active, caches the failed signature to avoid repeated re-parsing, and surfaces `vaultKeyringReloadError`; on transient filesystem I/O errors (e.g., temporary `ENOENT`/`EACCES`), Egress does **not** cache the failed signature so the next poll retries automatically.
- **`/healthz` stability on live reload error**: When `vaultKeyringReloadError != ""`, `/healthz` MUST remain **HTTP `200 OK`** (and `StatusResponse.Ready` MUST remain `true`) while reporting `vaultKeyringReloadError` in the JSON body. Returning `503` from `/healthz` would cause kubelet liveness probes to restart Egress Pods into startup fail-closed and turn a bad Secret edit into a pool-wide outage.
- **Proactive local re-seal & hot-reload self-healing**:
  - When `activeKid` changes, Egress asynchronously re-seals unsealed, healthy live subjects' local `<VAULT_DIR>/<uid>.json` files under the latest `s.currentVaultKeyring()` (re-read inside each per-subject commit lock so rapid `k1 -> k2 -> k3` rotations can never downgrade a file back to `k2`, and skipping sealed or actively exporting subjects).
  - Similarly, when `rehydrateVaultReload` loads an unsealed subject from an older `kid` (e.g., pre-registration `VAULT_IMPORT` followed by key rotation, or restart after rotation) or from legacy Plaintext v1 under an active keyring, it schedules an async per-subject re-seal under `activeKid`.
  - If a subsequent keyring hot-reload adds back a previously missing `kid` (or corrects key material), Egress re-attempts `rehydrateVaultReload` for degraded `ErrUnknownVaultKeyID` / `ErrVaultDecryptFailed` subjects so they self-heal in place without requiring an Egress restart.
- **`applyVaultExport` & `exportSourceImage` invariants (`vault_snapshot.go`)**:
  - Because local files bind `scope="local"` while exported bundles bind `scope="checkpoint"` or `"template"`, `exportSourceImage` opens the local file and re-seals it under the target export scope in memory (never copying raw `"local"` ciphertext verbatim into the bundle).
  - If a live local file still holds a retired `kid` (`ErrUnknownVaultKeyID`) while the subject's in-memory `Store` is healthy for the exact fence, `exportSourceImage` falls back to the in-memory `Store` and seals under `activeKid`. All other sealed-open errors (`ErrVaultKeyringUnconfigured`, `ErrVaultDecryptFailed`, `ErrVaultScopeMismatch`, `ErrUnsupportedVaultFormat`, `ErrUnsupportedFileVersion`, or `ErrUnknownVaultKeyID` without a healthy live `Store`) MUST fail closed with HTTP `409 Conflict` rather than falling into the legacy corrupt-v1 empty-export `200 OK` path.
  - Phase 3 of `applyVaultExport` guards against concurrent relay mutations without racing background local re-seals (comparing the decoded `(Incarnation, AttachmentID, Revision)` and/or excluding in-flight export subjects from background re-seal).
- **Preserved-file & retired-`kid` state machine**:
  - Unreadable sealed files (`ErrUnknownVaultKeyID`, `ErrVaultDecryptFailed`, `ErrVaultScopeMismatch`, `ErrVaultKeyringUnconfigured`, `ErrUnsupportedVaultFormat`, `ErrUnsupportedFileVersion`) are **always preserved on disk** on restart (`rehydrateVaultReload`) and never deleted via `quarantineVaultFile`; reads, writes, and active interception fail closed (`503`), and `VAULT_EXPORT`/`VAULT_IMPORT` fail closed (`409` / `503`).
  - For sealed-decode failures (`ErrUnknownVaultKeyID`, `ErrVaultDecryptFailed`, `ErrVaultScopeMismatch`), a distinct purge-escape flag separate from strict `vaultStateUnknown` permits explicit `DELETE /vault`, `REMOVE_BINDING`, changed-fence rebind, and stale-IP takeover so broken or retired keys never wedge teardown or IP-slot reuse (while unknown schema versions and unconfigured-keyring sealed files keep full lifecycle-purge protection).
- **Status observability**: `StatusResponse` (`GET /_fastlet/v1/actions/status`) exposes non-sensitive metadata:
  - `vaultSealed: true` (when both a keyring and `OPENSANDBOX_EGRESS_VAULT_DIR` are configured),
  - `vaultActiveKid: "<activeKid>"`,
  - sorted `vaultKeyIds: ["<kid>", ...]` (all loaded decrypt key IDs, used as the Step 1 activation barrier),
  - sorted `vaultLocalKeyIds: ["<kid>", ...]` (unique `kid`s—or `"plaintext"` for legacy v1—currently persisted in live local `<VAULT_DIR>/<uid>.json` files on this Pod, providing a deterministic machine-readable Step 3 retirement barrier),
  - `vaultKeyringReloadError` (empty when cleanly synced).

### 4. Wire-compatible Sandbox Actions protocol extension

To let Fastlet declare authoritative transfer scope on both export and import and know whether the peer Egress build actually enforces `Scope` (note that `actionhandler.ParseEnvelope` currently uses plain `json.Unmarshal` without `DisallowUnknownFields`, while capability gating ensures strict behavioral negotiation and protects any future strict decoder):

1. **Additive status capability (`StatusResponse` / `actionapi.HandlerStatus`)**:
   ```go
   type HandlerStatus struct {
       // ... existing fields ...
       ScopedStateTransfer     bool     `json:"scopedStateTransfer,omitempty"`
       VaultSealed             bool     `json:"vaultSealed,omitempty"`
       VaultActiveKid          string   `json:"vaultActiveKid,omitempty"`
       VaultKeyIDs             []string `json:"vaultKeyIds,omitempty"`
       VaultLocalKeyIds        []string `json:"vaultLocalKeyIds,omitempty"`
       VaultKeyringReloadError string   `json:"vaultKeyringReloadError,omitempty"`
   }
   ```
   Egress sets `ScopedStateTransfer: true` unconditionally on new builds. Fastlet decodes `/_fastlet/v1/actions/status` with standard `json.Unmarshal`, so older Fastlets safely ignore the new keys.
2. **Capability-gated `SnapshotTransfer.Scope`**:
   ```go
   const (
       SnapshotScopeCheckpoint = "checkpoint"
       SnapshotScopeTemplate   = "template"
   )

   type SnapshotTransfer struct {
       Path  string `json:"path"`
       Seal  *bool  `json:"seal,omitempty"`
       Scope string `json:"scope,omitempty"`
   }
   ```
   - In Egress `actionhandler.Envelope.Validate` (`components/egress/pkg/fastsandbox/actionhandler/actionhandler.go`), when `Snapshot.Scope != ""`, it must be `"checkpoint"` or `"template"`. On `VAULT_EXPORT` / `POLICY_EXPORT`, `Scope == "template"` requires `Seal != nil && !*Seal` and `Scope == "checkpoint"` rejects `Seal != nil && !*Seal` (rejecting both contradictory combinations—`scope="template"` + `seal=true` and `scope="checkpoint"` + `seal=false`—with HTTP `400`).
   - **HTTP error & retry semantics**: On `VAULT_EXPORT`, `ErrUnknownVaultKeyID` (after one immediate keyring refresh), `ErrVaultKeyringUnconfigured`, `ErrVaultDecryptFailed`, `ErrVaultScopeMismatch`, and `ErrUnsupportedVaultFormat` / `ErrUnsupportedFileVersion` return **HTTP `409 Conflict`**. On `VAULT_IMPORT`, `ErrUnknownVaultKeyID` (after one immediate keyring refresh) and `ErrVaultKeyringUnconfigured` return **HTTP `409 Conflict`**, while `ErrVaultDecryptFailed`, `ErrVaultScopeMismatch`, and `ErrUnsupportedVaultFormat` / `ErrUnsupportedFileVersion` return **HTTP `400 Bad Request`** (all `4xx` responses are deterministic failures; Fastlet fails closed without retrying endlessly). On relay `GET`/`PUT`/`PATCH` for a post-restart subject degraded by a preserved unreadable file, Egress returns **HTTP `503 Service Unavailable`** until the key is restored or the vault is explicitly deleted.
   - In Fastlet `internal/fastlet/action/vault_transfer.go`, `invokeStateTransfer` and `invokeTemplateTransfer` already probe `m.caller.Status(...)` before `Invoke`. Fastlet populates `invocation.Snapshot.Scope = "checkpoint"` (in `invokeStateTransfer`) or `"template"` (in `invokeTemplateTransfer`) **if and only if `status.ScopedStateTransfer` is `true`**. Against older Egress builds (`ScopedStateTransfer == false`), `Scope` remains `""` (`omitempty`), producing the exact legacy wire payload.

### 5. Fail-closed VAULT_IMPORT and crash-recovery hardening in fast-sandbox

`fast-sandbox` tightens `StateKindVault` import handling across four layers while leaving `StateKindPolicy` degrade-to-CRD-binding behavior intact:

1. **No silent skips on `OperationVaultImport`**:
   In `internal/fastlet/action/vault_transfer.go`, `invokeStateTransfer` currently returns `nil` when `vaultHandler == ""`, when the Pool does not declare the handler, or when `!status.VaultTransfer` (and `invokeTemplateTransfer` returns `nil` when `vaultHandler == ""` or undeclared). That skip posture remains valid for **Export** (a pool without vault capability simply exports no `vault.json`), but for **Import** (`OperationVaultImport`)—which is invoked only when the artifact manifest or bundle carries `vault.json`—missing handler configuration or `!status.VaultTransfer` (and for `invokeTemplateTransfer` on `StateKindVault`, requiring **both** `status.VaultTransfer && status.TemplateStateExport`, since Egress reports `TemplateStateExport: true` unconditionally) must return a descriptive error instead of `nil`. Likewise, in `directvm.Coordinator.completePendingPlatformStateImport`, if `files[StateKindVault] != ""` and either `c.stateMover == nil` or (`!isRestore` and `c.stateMover` does not implement `TemplateStateMover`), it must return an error rather than silently clearing `PendingPlatformStateImport`.
2. **Decoupling `StateMover` from in-memory `action.Manager.states` for crash recovery**:
   Propagate the durable runtime identity and fence `(SandboxUID, FastletPodUID, RuntimeInstanceID, InstanceGeneration, AssignmentAttempt, RouteGeneration, AttachmentID)` from `directvm.Coordinator` (populated from durable `InstanceRecord.Config.Identity` and `InstanceRecord.Allocation.Network`) via a **context carrier** (following the `CreateHooksFromContext` pattern rather than an optional `IdentityStateMover` interface, so wrapper types such as `firecrackerStateMover` / `firecrackerTemplateStateMover` in `internal/runtime/firecracker/backend.go` cannot accidentally mask it). When `action.Manager.stateInvocation` runs during Fastlet startup `Recover()` before `RegisterDesired` has populated `m.states[sandboxUID]`, it builds the fenced request envelope from this context-carried durable identity rather than failing with `"has no registered Action state"`.
3. **Fail-closed `StateKindVault` ahead of VMM launch/thaw in `directvm` (`lifecycle.go`)**:
   Because `prepareNetworkLocked` (`internal/runtime/directvm/lifecycle.go`) already skips early `SET_BINDING` whenever carried platform state is present (relying on Egress's `land-for-next-registration` semantics), `VAULT_IMPORT` does not require a running VMM.
   - Update `Coordinator.completePendingPlatformStateImport` and `importPlatformStateWith` (`internal/runtime/directvm/coordinator.go`) to return `error`: fail immediately on `runtimecontract.StateKindVault` errors, while logging `c.onImportStateError(sandboxUID, kind, err)` and continuing on `runtimecontract.StateKindPolicy` errors.
   - In `Coordinator.createFreshLocked` (`lifecycle.go`), execute `StateKindVault` import while `Phase` on disk is still `InstancePhasePreparing`—**before** committing `InstancePhaseStarting` or calling `VMM.Restore` / `VMM.Start` (`launchAndVerifyLocked`)—so both direct vault import failures (`rollbackPreLaunch`) and a Fastlet crash mid-RPC (`recoverPreparingLocked`) cleanly release network/disk allocations and re-pause checkpoint volume handles (including RWO volumes) without ever thawing guest vCPUs or risking T0-RAM vs. T1-disk divergence.
   - In `Coordinator.ensureExistingLocked` (for recovering `InstancePhaseStarting` attempts whose VMM was already launched before a crash), if replaying `completePendingPlatformStateImport` fails, execute `c.rollbackPostLaunch(ctx, existing, false, true, false, preservePausedAfterLaunch)` (respecting `!hasRWOVolume(existing.Volumes)`) and return the error.
4. **Per-sandbox failure isolation during Fastlet startup `Recover()` and control-plane resume projection**:
   - **Transient vs. permanent errors in `Recover()` (`internal/runtime/directvm/recovery.go`)**: During a concurrent Fastlet + Egress Pod restart, `adoptVerifiedRunningLocked` may invoke `VAULT_IMPORT` before Egress has bound its loopback listener (`connection refused`, `503 Service Unavailable`, or request timeout). Transient transport/readiness errors MUST NOT tear down healthy recovering VMs; instead keep the attempt fenced (`holdFencedAttemptLocked` with `PendingPlatformStateImport=true`) for `ReconcileSandbox` retry. Reserve immediate `teardownRecord` + `InstancePhaseTerminalFailed` (or fenced `RecoveryRequired` if VMM exit is unconfirmed) strictly for deterministic/permanent failures (`400`/`404`/`409`, SHA-256 mismatch, unknown `kid`, AEAD/AAD failure, missing capability), never returning a pod-fatal error from `Coordinator.Recover()`.
   - Apply the same transient-vs-permanent convergence in `finalizeReconciledSandboxLocked`.
   - **Control-plane `RuntimeResuming` projection fix**: Update both `projectResumeFromCheckpoint` (`internal/controlplane/reconciler/sandbox_pause.go`) and `projectFastPathResumeStatus` (`internal/controlplane/fastpath/sandbox_state.go`) so that when `observed.Runtime.State == fastletapi.RuntimeStateFailed`, the control plane projects `RuntimeFailed` (with the failure reason/message) instead of unconditionally overwriting it back to `RuntimeResuming`, and clears `status.Runtime.Checkpoint` (canceling any `Publishing` upload) to stay consistent with `CheckpointActive() == false` on `RuntimeFailed` (pre-launch `EnsureSandbox` / `VAULT_IMPORT` failures return an RPC error rather than `RuntimeStateFailed`, leaving the checkpoint intact in `RuntimePaused`/`RuntimeResuming` for remediation and retry).
   - Align Native S3 checkpoint restore validation (`loadAndValidateNativeManifest` in `internal/runtime/firecracker/artifact_store_native.go`) with OCI (`validateOCIResumeOwner` in `oci_checkpoint.go`) so `manifest.Platform.Checkpoint` ownership is verified on both **`SandboxUID` and `Namespace`** prior to VMM restore across both artifact providers.

## Test Plan

- **Egress unit tests (`components/egress`)**:
  - `pkg/credentialvault`: AEAD seal/open round-trip for `VaultFile` v1; tamper rejection on every field (`format`, `alg`, `kid`, `scope`, `wrappedDek`, `dekNonce`, `nonce`, `ciphertext`); AAD rejection across mismatched `scope` (`local` vs `checkpoint` vs `template`) and mismatched `sandboxUID`; plain v1 passthrough when unsealed; fail-closed rejection when sealed input arrives without a keyring; size-cap enforcement at `MaxEncodedVaultFileBytes` (inner) and `MaxSealedVaultBundleBytes` (outer).
  - Keyring watcher: startup rejection on invalid keyring path/schema; live atomic symlink rotation (`k1` -> add `k2` -> flip `activeKid=k2` -> decrypt both `k1` and `k2` -> retire `k1`); preservation of last-known-good keyring and `vaultKeyringReloadError` surfacing on malformed live update.
  - `internal/fastsandbox/vault_snapshot_test.go` & `internal/fastsandbox/vault_persist_test.go`: sealed local persistence across Egress restart (`rehydrateVaultReload`); sealed `VAULT_EXPORT` / `VAULT_IMPORT` round-trip for both `checkpoint` (`Seal=nil`, `Scope="checkpoint"`) and `template` (`Seal=false`, `Scope="template"` into a fresh `cloneUID`); `400`/`409` rejection on cross-sandbox checkpoint replay, mismatched pool key on template clone, and cross-kind downgrade (`checkpoint` bundle imported with `Scope="template"`).
- **`fast-sandbox` unit tests**:
  - `internal/fastlet/action/vault_transfer_test.go`: `Scope` gating on `HandlerStatus.ScopedStateTransfer` (omitted when `false`, `"checkpoint"` / `"template"` when `true`); `OperationVaultImport` error when handler is undeclared or `vaultTransfer == false`; fallback envelope construction from durable `SandboxIdentity` when `m.states[uid]` is unpopulated.
  - `internal/runtime/directvm/lifecycle_test.go` & `recovery_test.go`: `StateKindVault` import runs ahead of VMM launch/thaw so failure aborts `EnsureSandbox` via `rollbackPreLaunch` (no VMM thaw, RWO checkpoint volumes re-paused cleanly, network slot and disk released), leaving `StateKindPolicy` failure in degraded-but-running posture; Fastlet restart `Recover()` with `PendingPlatformStateImport=true` succeeds using context-carried durable identity, keeps transient Egress errors (`connection refused` / `503` / timeout) fenced for retry, and transitions permanent `StateKindVault` failures to `TerminalFailed` without failing `Coordinator.Recover()`.
  - `internal/controlplane/reconciler` & `internal/controlplane/fastpath`: resume projection surfaces `RuntimeStateFailed` as `RuntimeFailed` (instead of overwriting back to `RuntimeResuming`) and clears `status.Runtime.Checkpoint` (canceling any `Publishing` upload) to match `CheckpointActive()`.
  - `internal/runtime/firecracker/artifact_store_test.go`: Native S3 restore rejects mismatched `manifest.Platform.Checkpoint` (`SandboxUID` and `Namespace`) and rejects booting a checkpoint manifest without `Desired.Restore`.
- **End-to-end integration tests (`scripts/fast-sandbox-env` / Kind + Firecracker)**:
  - Sealed pool round-trip: create sandbox with active Credential Vault -> `PauseSandbox` -> assert staged/cached/stored `vault.json` contains no plaintext secret substrings -> cross-Pod `ResumeSandbox` -> verify outbound credential injection succeeds.
  - Template carry: `CreateSandboxSnapshot` on sandbox with active Vault -> clone new sandbox on the same pool (succeeds) -> attempt tampered/cross-sandbox/wrong-key import (fails closed without consuming original pause checkpoint).
  - Live key rotation: pause under `k1` -> pre-distribute `k2` and flip `activeKid=k2` via Secret patch (verify zero microVM restarts) -> resume `k1` checkpoint -> re-pause and assert `kid == "k2"`.
  - Default unsealed regression: run existing `pool-firecracker-egress.yaml` E2E suite without keyring Secret unchanged.

## Drawbacks

- **Two-repository coordination for full cross-kind protection**: While Egress sealing works immediately on upgrades, full caller-asserted `Scope` enforcement (`checkpoint` vs `template` on `VAULT_IMPORT`) requires both updated Egress and updated Fastlet binaries.
- **Operational discipline during static Secret key rotation**: Without an external KMS, operators rotating static Kubernetes `Secret` keys must wait for kubelet volume propagation (~60–90s) between adding a new key to `keys` and switching `activeKid`, and must retain old decrypt keys for the lifetime of active paused checkpoints (`--max-paused-retention`) and long-lived Vault-bearing templates.

## Alternatives

- **Alternative 1: Encrypt `vault.json` inside `fast-sandbox` (`firecrackerStateMover`) instead of Egress**:
  Rejected. Under the Sandbox Actions file-handoff contract (`SnapshotTransfer.Path`), Egress writes `vault.json` to the shared `firecracker-state` hostPath volume before Fastlet regains control, and `deliverStateBundle` writes a temporary file back to disk before Egress imports it. Encrypting in Fastlet would spill transient plaintext onto node disk (unless every pool added dedicated `tmpfs` handoff mounts), would leave `<OPENSANDBOX_EGRESS_VAULT_DIR>/<uid>.json` unencrypted, and would require `Fastlet` containers to hold vault KEK credentials, breaking the boundary that vault secret bytes never cross the runtime driver process.
- **Alternative 2: Single-scope `AAD = sandbox.uid` without `SnapshotTransfer.Scope`**:
  Rejected. Binding every exported `vault.json` unconditionally to `sandbox.uid` prevents fresh template clones (`cloneUID != sourceUID`) from opening template-borne vault state (`templateStateExport`), whereas omitting `sandbox.uid` on pause checkpoints weakens per-sandbox replay isolation. Carrying an explicit, capability-gated `SnapshotTransfer.Scope` (`checkpoint` vs `template`) lets Egress enforce exact per-sandbox binding on checkpoints and pool-keyring scoping on templates while blocking cross-kind downgrade attacks.
- **Alternative 3: Direct KEK encryption instead of two-tier DEK/KEK envelope encryption**:
  Rejected. Generating a fresh 256-bit random DEK per seal operation limits direct KEK invocations to small key-wrap operations, improves AES-GCM nonce-collision safety margins across high-churn pools under a long-lived `kid`, and keeps the `opensandbox.vault.sealed.v1` envelope directly extensible to external KMS `Wrap`/`Unwrap` providers.

## Infrastructure Needed

- No new external services, controllers, or third-party Go dependencies are required (`AES-256-GCM` uses Go's standard library `crypto/aes` and `crypto/cipher`; keyring watching uses standard-library stat/symlink/mtime polling with no `fsnotify` dependency).
- Helm chart (`manifests/charts/fast-sandbox` / pool templates) and sample manifests (`pool-firecracker-egress.yaml`) gain optional Secret mount wiring examples for `OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE`, recommending Kubernetes Secret encryption at rest (KMS provider in API server) for clusters opting into sealed pools.

## Upgrade & Migration Strategy

### Component version compatibility matrix

| Fastlet Version | Egress Version | Keyring Configured? | Behavior |
|---|---|---|---|
| Old | Old | N/A | Existing Plaintext v1 export/import; degraded import errors |
| **New** | Old | N/A | Fastlet sees `scopedStateTransfer=false`, omits `Snapshot.Scope`; byte-identical v1 wire protocol; integrity/handler errors on `VAULT_IMPORT` fail closed |
| Old | **New** | No (Default) | 100% Plaintext v1; zero behavioral change |
| Old | **New** | Yes | Egress seals exports inferring scope from `Sealed()` (`true` -> `checkpoint`, `false` -> `template`) and opens imports using authenticated `envelope.Scope` + `Sandbox` identity; legacy v1 checkpoints continue importing |
| **New** | **New** | No (Default) | 100% Plaintext v1 with `Snapshot.Scope` carried and `VAULT_IMPORT` fail-closed on missing/corrupt bundles |
| **New** | **New** | Yes | Full protection: AEAD sealing at rest, caller-asserted `Snapshot.Scope` + AAD enforcement, dual-read of pre-existing Plaintext v1 artifacts, and fail-closed `VAULT_IMPORT` rollback |

### Zero-downtime key rotation procedure

1. **Initial enablement (two-phase rollout)**:
   - **Phase A — Upgrade all readers before enabling sealed writes**: Roll out sealing-capable Egress (and fail-closed Fastlet) across every Pod in the pool while keeping `OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE` unset. Until every Pod in the pool reports `scopedStateTransfer: true` on `/_fastlet/v1/actions/status`, all Pods continue writing Plaintext v1 so a newly upgraded Pod can never publish a sealed checkpoint that lands on an older Egress Pod whose `DecodeVaultFile` rejects sealed envelopes with HTTP `400` (which older Fastlets would degrade to `Running` and consume).
   - **Phase B — Mount keyring and activate sealing**: Once the entire pool runs sealing-capable Egress, create a pool-scoped Kubernetes `Secret` containing `keyring.json` (`activeKid: "k1"`, `keys: {"k1": "<32B-base64>"}`), mount it read-only into the `egress` container in `SandboxPool.spec.fastletTemplate`, and set `OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE`. Pods now seal all exports and local files under `k1`; pre-existing Plaintext v1 paused sandboxes and templates continue to resume/clone and re-seal under `k1` on import, write, or pause.
2. **Step 1 of rotation (Pre-distribute new decrypt key)**: Patch the `Secret` to add `"k2"` under `keys` while keeping `"activeKid": "k1"`. Wait until every pool Pod's `/_fastlet/v1/actions/status` reports `"k2"` in `vaultKeyIds` with empty `vaultKeyringReloadError` (no Pod or microVM restarts required). Using `vaultKeyIds` as the pool-wide activation barrier guarantees every Pod can decrypt `k2` before any Pod starts sealing with it.
3. **Step 2 of rotation (Activate new seal key)**: Patch the `Secret` to set `"activeKid": "k2"` (`keys` retains both `"k1"` and `"k2"`). All new `VAULT_EXPORT` and local writes immediately seal under `k2`, Egress asynchronously re-seals live subjects' local `<VAULT_DIR>/<uid>.json` files under `k2`, and paused checkpoints/templates sealed under `k1` continue opening seamlessly.
4. **Step 3 of rotation (Retire old key)**: Remove `"k1"` from `keys` only after:
   - (a) every pool Pod reports `vaultActiveKid == "k2"`, empty `vaultKeyringReloadError`, and `"k1"` absent from `vaultLocalKeyIds` (confirming all live local `<VAULT_DIR>/<uid>.json` files have completed re-sealing off `"k1"`),
   - (b) no active paused `Sandbox` CRs remain whose checkpoints were created under `"k1"` (note that `--max-paused-retention` defaults to `0`/uncapped in `fast-sandbox/cmd/controller/main.go`, so operators should either configure a finite retention window or verify all paused checkpoints postdate Step 2 activation), and
   - (c) any long-lived Vault-bearing template `SandboxSnapshot` CRs created before Step 2 activation (identified by `metadata.creationTimestamp`, as immutable template manifests do not currently expose `kid` metadata) have been refreshed or retired.
5. **Disabling / emergency rollback**: Keep the keyring mounted while draining/resuming sealed checkpoints (do not remove `OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE` while active sealed checkpoints remain, as unconfigured Egress fails closed on sealed bundles rather than silently dropping credentials).
