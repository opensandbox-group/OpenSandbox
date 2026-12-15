---
title: Opt-In Credential Vault At-Rest Encryption for Snapshot and Egress Persistence
authors:
  - "@Pangjiping"
  - "@fengcone"
creation-date: 2026-12-15
last-updated: 2026-12-15
status: draft
---

# OSEP-0038: Opt-In Credential Vault At-Rest Encryption for Snapshot and Egress Persistence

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
  - [Opt-in operating posture](#opt-in-operating-posture)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [1. Outer sealed envelope schema and AEAD envelope cryptography](#1-outer-sealed-envelope-schema-and-aead-envelope-cryptography)
  - [2. Canonical AAD construction and three-way scope separation](#2-canonical-aad-construction-and-three-way-scope-separation)
  - [3. Keyring configuration and zero-downtime hot-reload in Egress](#3-keyring-configuration-and-zero-downtime-hot-reload-in-egress)
  - [4. Wire-compatible Sandbox Actions protocol extension](#4-wire-compatible-sandbox-actions-protocol-extension)
  - [5. Fail-closed VAULT_IMPORT and crash-recovery hardening in fast-sandbox](#5-fail-closed-vault_import-and-crash-recovery-hardening-in-fast-sandbox)
  - [6. Symmetric checkpoint ownership verification on Native S3 restores](#6-symmetric-checkpoint-ownership-verification-on-native-s3-restores)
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

This OSEP introduces **opt-in, egress-owned AEAD envelope encryption** for Credential Vault persistence and snapshot transfers, paired with **fail-closed `VAULT_IMPORT` enforcement** in `fast-sandbox`:

1. **100% opt-in egress-side sealing with zero mode toggles**: When an operator mounts a keyring Secret (`OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE`), `components/egress` seals all local vault files and exported `vault.json` bundles in memory before a single byte hits host disk (`opensandbox.vault.sealed.v1`, AES-256-GCM envelope encryption with `kid` key rotation) while seamlessly dual-reading legacy unsealed v1 files during live enablement. Deployments without a keyring retain existing Plaintext v1 behavior with zero configuration or behavioral disruption.
2. **Opaque artifact pipeline + dual-scope AAD (`checkpoint` vs `template`)**: `fast-sandbox` and `fsb-vm` hold zero vault keys and perform zero format inspection on `vault.json`, preserving pure opaque-file transport. To support both instance-private pause checkpoints and seal-free template snapshot carry (`templateStateExport`), a capability-gated `SnapshotTransfer.Scope` (`"checkpoint"` | `"template"`) lets Egress bind checkpoint ciphertexts to `("checkpoint", namespace, sandboxUID)` and template ciphertexts to `("template", namespace)`, blocking cross-sandbox, cross-namespace, and cross-kind downgrade replays.
3. **Fail-closed `VAULT_IMPORT` with clean VMM rollback and crash-recovery isolation**: When a checkpoint or template manifest declares `platform.stateFiles["vault.json"]`, `fast-sandbox` (`directvm` and `fastlet/action`) transitions `StateKindVault` import failures—including missing files, SHA-256 mismatches, missing handler capabilities, key mismatches, and AAD authentication failures—from degraded log warnings to fail-closed boot abort (`rollbackPostLaunch`), preserving one-shot checkpoints while isolating single-sandbox failures during Fastlet restart recovery.

## Motivation

### Current plaintext exposure across pause and template snapshot pipelines

`fast-sandbox` treats `vault.json` as an opaque state file produced and consumed exclusively by the Pod-local `egress` Action Handler (`internal/fastlet/action/vault_transfer.go`). Because `components/egress` currently writes plaintext `VaultFile` v1 JSON (`{"v": 1, "incarnation": "...", "attachmentId": "...", "revision": ..., "vault": {"credentials": [...], "bindings": [...]}}`), pausing or snapshotting a sandbox with active credentials persists plaintext secrets across five storage boundaries:

- **Pod-local egress state volume**: `<OPENSANDBOX_EGRESS_VAULT_DIR>/<sandboxUid>.json` sits in plaintext on node disk unless the operator manually overrides `emptyDir.medium` to `Memory`.
- **Source-node snapshot staging**: During `VAULT_EXPORT`, Egress writes plaintext `vault.json` directly into the runtime staging directory on the shared `firecracker-state` hostPath volume (`internal/runtime/directvm/snapshot.go`).
- **Node-local artifact caches**: Both Native S3 image caches and OCI `fsb-vm` shared `.snapfiles` mounts materialize `vault.json` on source and target hosts (`cmd/fsb-vm/shared_snapfiles.go`, `cmd/fsb-vm/create.go`).
- **Shared remote checkpoint and template stores**: Native `firecracker-agent` uploads `vault.json` as a standalone S3 object (`<digest16>/vault.json`); OCI `fsb-vm pack` embeds `vault.json` inside the `snapfiles` ext4 layer for full snapshots/checkpoints (`cmd/fsb-vm/pack.go`) and directly inside the OCI image config JSON (`io.fast-sandbox.rootfs-only.v1.stateFiles["vault.json"]`) for `RootfsOnly` template snapshots (`internal/ocitemplate/rootfs_metadata.go`).
- **Target-node import handoff**: During OCI restore or clone boot, `firecrackerStateMover` stages a verified copy under `<stateRoot>/sandboxes/<uid>/state-import-*/vault.json` (`deliverStateBundle`) so the Egress container can read it across mount namespaces.

### Why OSEP-0022's deferred sealing sketch needs refinement

[OSEP-0022](0022-multi-sandbox-egress-control-plane.md#vault-sealing-deferred) included a placeholder table sketching future vault sealing as `{"v": 2, "kid", "alg": "A256GCM", "ct": ...}` with `AAD = sandbox.uid` and degraded restore on decryption failure. Three subsequent architectural evolutions require a dedicated, updated design before implementation:

1. **`VaultFileVersion2` (`"v": 2`) is already allocated**: `components/egress/pkg/credentialvault/vaultfile.go` subsequently claimed `"v": 2` (`vaultFileV2`) for strict Actions v2 lineage-aware vault state (`state`, `stateLineage`, `stateRevision`, `initializationId`). Overloading `"v": 2` for AEAD sealing would collide with `DecodeVaultFile` version discrimination and prevent sealing future v2 payloads.
2. **Template snapshots now carry `vault.json` (`Seal=false`)**: Seal-free template state carry (`HandlerStatus.TemplateStateExport`, `ExportTemplateState` / `ImportTemplateState`) allows reusable template snapshots to carry `vault.json` into fresh clone sandboxes whose `sandbox.uid` differs from the source sandbox. Binding every exported `vault.json` to `AAD = sourceSandbox.uid` would break 100% of template clones, whereas relaxing checkpoint AAD to omit `sandbox.uid` would permit cross-sandbox replay within a namespace. Furthermore, `ImportState` (checkpoint resume) and `ImportTemplateState` (template clone) currently send byte-identical `VAULT_IMPORT` envelopes (`Seal == nil`), leaving Egress unable to enforce distinct AAD contracts against cross-kind downgrade attacks.
3. **Degraded `VAULT_IMPORT` silently breaks resumed workloads and consumes one-shot checkpoints**: Currently, `directvm.Coordinator` logs `ImportVault` errors via `OnImportStateError` and transitions the sandbox to `Running`. When a resumed guest's restored RAM expects active egress credentials, silent vault loss causes opaque outbound authentication failures while `FastPath` / Controller observes `RuntimeStateReady` and clears the one-shot `Sandbox.status.runtime.checkpoint`, preventing retry after fixing a misconfigured key.

### Goals

- Encrypt `vault.json` at rest using authenticated envelope encryption (AES-256-GCM) inside `components/egress` whenever opt-in sealing is configured, ensuring zero plaintext credential bytes ever touch host staging directories, node caches, `OPENSANDBOX_EGRESS_VAULT_DIR`, S3, or OCI registries.
- Preserve **100% backward compatibility and opt-in activation**: deployments without a vault keyring continue operating with existing Plaintext v1 behavior, and existing deployments enabling a keyring mid-flight continue importing pre-existing Plaintext v1 checkpoints and templates without downtime or extra mode flags.
- Keep `fast-sandbox` and `fsb-vm` completely decoupled from vault key custody and ciphertext schema details (zero publish-side format sniffing; `vault.json` remains an opaque manifest-hashed file).
- Enforce distinct cryptographic scopes for local files (`local`), pause checkpoints (`checkpoint` bound to `(namespace, sandboxUID)`), and reusable templates (`template` bound to `(namespace)`), extending the Sandbox Actions protocol in a rolling-upgrade-safe, capability-gated manner.
- Support zero-downtime key rotation via `kid`-indexed Kubernetes `Secret` volume hot-reloading without restarting `Fastlet` / `Egress` Pods or terminating live microVMs, while structuring the envelope (`wrappedDek`) so external KMS wrappers can plug in cleanly later.
- Harden `fast-sandbox` `StateKindVault` imports to fail closed—eliminating silent capability skips, rolling back half-restored VMMs without consuming one-shot checkpoints, and isolating per-sandbox failures during Fastlet crash recovery.

### Non-Goals

- **Publish-side format sniffing in `fast-sandbox` or `fsb-vm`**: Neither `fast-sandbox` nor `fsb-vm` will parse `vault.json` to enforce encrypted formatting at publish time.
- **`STRICT_ENCRYPTED_ONLY` configuration toggles**: Adding a separate strict-import flag is intentionally omitted; `fast-sandbox` already pins `Sandbox.status.runtime.checkpoint.artifactDigest` (and template digests) in Kubernetes across `manifest.json` and `platform.stateFiles["vault.json"].sha256`, preventing storage-layer plaintext-downgrade attacks without etcd write access.
- **Encrypting guest RAM (`memory.snap`), root filesystems (`rootfs.ext4`), or non-secret `policy.json`**: Broader guest memory and disk artifact boundaries are tracked separately in [`opensandbox-group/fast-sandbox#195`](https://github.com/opensandbox-group/fast-sandbox/issues/195); `policy.json` contains non-secret desired network rules and retains its existing degrade-to-CRD-binding posture.
- **Snapshot state transfer on Strict Actions v2 (`sandbox.fast.io/actions/v2`)**: Actions v2 continues to reject snapshot transfer operations per [OSEP-0022](0022-multi-sandbox-egress-control-plane.md#strict-ownership-domain-actions-v2) until lineage-aware snapshot restore is specified.

## Requirements

- **R1 (Zero plaintext on disk when enabled)**: When a keyring is configured on Egress, `VAULT_EXPORT` and local `vaultPersistence` writes must serialize and AEAD-seal in process memory before writing via `AtomicPolicyFile`.
- **R2 (Opt-in zero-regression default)**: When no keyring is configured, Egress must read and write Plaintext v1 `VaultFile` identically to current releases; receiving a sealed envelope without a keyring must fail closed with a clear HTTP `400` / `409` diagnostic.
- **R3 (Replay and cross-kind downgrade resistance)**: A sealed checkpoint `vault.json` exported for `(ns-a, uid-1)` must fail AEAD authentication if imported by `(ns-a, uid-2)`, `(ns-b, uid-1)`, or through a template clone (`ImportTemplateState`). A sealed template `vault.json` exported in `ns-a` must import cleanly into any fresh clone `(ns-a, uid-clone)` while failing AEAD authentication in `ns-b`.
- **R4 (Bidirectional rolling-upgrade wire compatibility)**: New Fastlet with old Egress (`DisallowUnknownFields`-safe) and old Fastlet with new Egress must interoperate without HTTP `400` errors during independent rollouts.
- **R5 (Live key rotation without VM disruption)**: Rotating keys in the mounted Kubernetes `Secret` must take effect dynamically in running Egress containers without restarting `Fastlet` Pods.
- **R6 (Fail-closed `StateKindVault` import & crash-recovery safety)**: Whenever an artifact carries `vault.json`, any integrity, capability, or handler import failure on `StateKindVault` must abort sandbox creation/restoration cleanly (`rollbackPostLaunch`) without clearing `Sandbox.status.runtime.checkpoint` and without blocking pod-wide `Coordinator.Recover()` on Fastlet restart.

## Proposal

### End-to-end architecture and lifecycle flow

Cryptographic custody and envelope framing live strictly inside `components/egress`; `fast-sandbox` provides authoritative sandbox identity and transfer scope over the Pod-loopback Sandbox Actions channel, transports `vault.json` opaquely through staging/cache/S3/OCI, and enforces fail-closed lifecycle transitions on `VAULT_IMPORT`.

```mermaid
sequenceDiagram
    participant CP as "FastPath / Controller"
    participant FL as "Fastlet (directvm + action.Manager)"
    participant EG as "Egress Handler (Opt-In Keyring)"
    participant ST as "Staging / Cache / S3 / OCI"

    Note over CP,ST: PauseSandbox (scope = "checkpoint") or CreateSnapshot (scope = "template")
    CP->>FL: CreateSnapshot(kind=Checkpoint|Template)
    FL->>EG: GET /_fastlet/v1/actions/status (vaultTransfer, templateStateExport, scopedStateTransfer)
    FL->>EG: POST /_fastlet/v1/actions (VAULT_EXPORT, sandbox={uid,namespace}, snapshot={path, seal, scope})
    EG->>EG: Verify runtime fence, generate random 256-bit DEK, wrap with KEK[activeKid], AEAD-seal VaultFile with scope AAD
    EG->>ST: Atomic write sealed vault.json to stagingDir (0 plaintext bytes on disk)
    EG-->>FL: 200 OK (subject sealed if checkpoint; live if template)
    FL->>ST: Hash opaque vault.json into manifest.json platform.stateFiles & publish to S3 / OCI

    Note over CP,ST: ResumeSandbox (scope = "checkpoint") or Clone CreateSandbox (scope = "template")
    CP->>FL: CreateSandbox(identity={uid,namespace}, restore / templateImage)
    FL->>ST: Pull artifact, verify manifest owner & vault.json size + SHA-256
    FL->>FL: Restore / start Firecracker VMM (InstancePhaseStarting, PendingPlatformStateImport=true)
    FL->>EG: POST /_fastlet/v1/actions (VAULT_IMPORT, sandbox={uid,namespace}, snapshot={path, scope})
    alt Valid sealed envelope (matching kid + scope AAD) or legacy Plaintext v1
        EG->>EG: Unwrap DEK, open AEAD with caller-asserted scope AAD, re-stamp runtime fence
        EG-->>FL: 200 OK (re-sealed locally under activeKid)
        FL->>FL: Commit InstancePhaseRunning & reach data-plane-ready (consumes checkpoint on Resume)
    else Tamper / wrong kid / cross-sandbox or cross-kind AAD mismatch / missing capability
        EG-->>FL: 400 / 409 / 500 error
        FL->>FL: Fail-closed: rollbackPostLaunch (stop VMM, release slot/disk; preserve one-shot checkpoint)
        FL-->>CP: Runtime create/restore failed
    end
```

### Opt-in operating posture

Vault encryption introduces **one optional environment variable** (`OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE`) and **zero mode flags**:

| Egress Configuration | `VAULT_EXPORT` & Local Writes | `VAULT_IMPORT` & Local Reloads | Operational Impact |
|---|---|---|---|
| **Unconfigured (Default / Opt-Out)** | Writes Plaintext v1 `VaultFile` | Reads Plaintext v1 `VaultFile`; rejects `opensandbox.vault.sealed.v1` with `409 Conflict` (no keyring configured) | 100% identical to existing behavior; zero config changes for existing clusters, samples, or CI |
| **Keyring Configured (Opt-In)** | Always writes `opensandbox.vault.sealed.v1` sealed under `activeKid` | **Sealed envelope**: authenticates and decrypts via `keys[kid]` and expected scope AAD (fails closed on mismatch/tamper). **Plaintext v1**: imports seamlessly and re-seals on the next write/pause | Live clusters can enable encryption mid-flight without breaking already-paused sandboxes or existing templates |

### Notes/Constraints/Caveats

- **Why dual-reading Plaintext v1 under an active keyring does not permit storage-layer downgrade attacks**: In `fast-sandbox`, `PauseSandbox` records the immutable `artifactDigest` (covering `manifest.json` and `platform.stateFiles["vault.json"].sha256`, or the OCI `@sha256` manifest digest) inside Kubernetes `Sandbox.status.runtime.checkpoint`. On `ResumeSandbox`, `ArtifactStore` verifies `manifest.json` against `Restore.ArtifactDigest` and `firecrackerStateMover.importVerified` verifies `vault.json` against `platform.stateFiles["vault.json"].sha256` before invoking `VAULT_IMPORT`. An attacker with write access to S3 or OCI alone cannot swap a sealed `vault.json` for forged Plaintext v1 without breaking the Kubernetes-pinned SHA-256 hash chain.
- **Content-addressed artifact immutability**: Because S3 and OCI snapshot artifacts are content-addressed, key rotation never mutates existing remote `vault.json` blobs in place. Historical ciphertexts remain valid under retained decrypt keys in the keyring and automatically rotate to the new `activeKid` upon resume and subsequent re-pause.
- **In-memory and transient control-plane trust domain**: As established in [OSEP-0022](0022-multi-sandbox-egress-control-plane.md), sealing protects credentials **at rest** (host staging, local `emptyDir`, node caches, S3, OCI, and storage backups). Live Egress memory and authenticated control-plane relay `PUT`/`PATCH` requests remain in their existing runtime trust boundary.

### Risks and Mitigations

- **Cross-node `ResumeSandbox` race during key rotation**: If Pod A immediately encrypts with a newly added key `k2` before kubelet propagates the updated `Secret` volume to Pod B (~60–90s eventual consistency), cross-node resume onto Pod B will fail closed with `unknown kid "k2"`. *Mitigation*: Document and enforce a two-step rotation runbook (first distribute `k2` in `keys` while keeping `activeKid = k1`; flip `activeKid = k2` only after volume sync completes across the pool).
- **Base64 ciphertext expansion exceeding Egress bundle read cap**: Base64 encoding expands ciphertext by ~33% plus JSON framing. Currently `components/egress/fastsandbox_vault_snapshot.go` sets `maxVaultSnapshotBytes = credentialvault.MaxEncodedVaultFileBytes`, which would reject a sealed max-size vault bundle on import. *Mitigation*: Introduce `MaxSealedVaultBundleBytes` (`<= 4 MiB`, matching `fast-sandbox`'s `maxVaultBundleBytes = 4 << 20`) for sealed bundle reads while enforcing `MaxEncodedVaultFileBytes` on the decrypted plaintext `VaultFile`.
- **Fastlet Pod restart mid-restore (`InstancePhaseStarting` + `PendingPlatformStateImport`)**: During Fastlet startup, `SandboxManager.Recover` calls `m.runtime.Recover()` *before* `action.Manager.states` is populated by `RegisterDesired`, and returning an error from `m.runtime.Recover()` blocks the entire Fastlet Pod. *Mitigation*: Pass durable `SandboxIdentity` and fence metadata directly through `StateMover` so `VAULT_IMPORT` succeeds without pre-registered in-memory action state, and isolate per-sandbox `VAULT_IMPORT` failures during `Recover()` to terminal-fail only that sandbox rather than failing pod-wide recovery.

## Design Details

### 1. Outer sealed envelope schema and AEAD envelope cryptography

To stay orthogonal to `VaultFileVersion = 1` and `VaultFileVersion2 = 2` (`pkg/credentialvault/vaultfile.go`), sealing wraps the canonical `VaultFile` JSON bytes inside a distinct outer JSON envelope identified by `"format": "opensandbox.vault.sealed.v1"` (with no top-level `"v"` field):

```json
{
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

1. Serialize the inner `VaultFile` (`EncodeVaultFile` today; compatible with `EncodeVaultFileV2` in the future) and verify `len(plaintext) <= MaxEncodedVaultFileBytes`.
2. Snapshot the active key `(activeKid, kek)` from the live keyring.
3. Generate a cryptographically random 32-byte `DEK`, a 12-byte `dekNonce`, and a 12-byte payload `nonce` via `crypto/rand`.
4. Compute canonical `aad` (Section 2) over `(format, alg, activeKid, scope, namespace, sandboxUID)`.
5. Wrap `DEK` under `AES-256-GCM(kek, dekNonce, plaintext=DEK, aad=aad)` to produce `wrappedDek` (binding the wrapped DEK itself to the exact same AAD and `kid`).
6. Seal the `VaultFile` bytes under `AES-256-GCM(DEK, nonce, plaintext=vaultFileBytes, aad=aad)` to produce `ciphertext`, zeroing `DEK` in memory on return.
7. Encode the outer JSON deterministically with a trailing newline (`\n`).

**Opening procedure**:

1. Inspect the trimmed JSON top-level keys with a strict single-JSON decoder (`DisallowUnknownFields`). If `"format"` is absent and `"v"` is present, treat the payload as an unsealed `VaultFile` and delegate directly to `DecodeVaultFile`.
2. Validate `format == "opensandbox.vault.sealed.v1"` and `alg == "AES-256-GCM"`. If no keyring is configured on Egress, fail closed (`ErrVaultKeyringUnconfigured`).
3. Enforce caller-expected scope: when the caller supplies an explicit `expectedScope` (`"local"`, `"checkpoint"`, or `"template"`), `envelope.Scope` MUST equal `expectedScope`; if `expectedScope == ""` (legacy Fastlet compatibility during rolling upgrade; see Section 4), accept `"checkpoint"` or `"template"` from `envelope.Scope` and derive AAD strictly from that scope and the trusted `Envelope.Sandbox` identity.
4. Look up `kek, ok := keyring.Key(envelope.Kid)`; return `ErrUnknownVaultKeyID` if absent.
5. Recompute canonical `aad`, unwrap `DEK` using `(kek, dekNonce, wrappedDek, aad)`, open `ciphertext` using `(DEK, nonce, ciphertext, aad)`, enforce `len(plaintext) <= MaxEncodedVaultFileBytes`, and pass `plaintext` to `DecodeVaultFile`.

**Size ceiling adjustment**:

- Define `MaxSealedVaultBundleBytes = ((MaxEncodedVaultFileBytes + 16 + 2) / 3 * 4) + 4<<10` in `pkg/credentialvault`, and update `maxVaultSnapshotBytes` in `components/egress/fastsandbox_vault_snapshot.go` to `max(MaxEncodedVaultFileBytes, MaxSealedVaultBundleBytes)` (asserted at init/test time to remain strictly `<= 4 MiB`, matching `fast-sandbox` `maxVaultBundleBytes`).

### 2. Canonical AAD construction and three-way scope separation

Every sealed record binds an unambiguous, length-prefixed binary AAD tuple so variable-length strings can never shift across field boundaries:

```text
AAD = "osb-vault-aad-v1\x00"
   || u32be(len(format))     || format
   || u32be(len(alg))        || alg
   || u32be(len(kid))        || kid
   || u32be(len(scope))      || scope
   || u32be(len(namespace))  || namespace
   || u32be(len(sandboxUID)) || sandboxUID
```

Each persistence/transfer surface uses a dedicated `scope` value:

| Scope | Producer | Consumer | `namespace` in AAD | `sandboxUID` in AAD | Security Boundary Enforced |
|---|---|---|---|---|---|
| `"local"` | `vaultPersistence` write (`<VAULT_DIR>/<uid>.json`) | `rehydrateVaultReload` / `exportSourceImageLocked` on same Pod | `""` | `sandbox.uid` | Encrypts Pod-local `emptyDir` files on node disk; prevents raw local files from being transplanted across UIDs or injected directly as snapshot bundles |
| `"checkpoint"` | `VAULT_EXPORT` with `Scope="checkpoint"` (or legacy `Sealed()==true`) | `VAULT_IMPORT` with `Scope="checkpoint"` (`ResumeSandbox`) | `sandbox.namespace` | `sandbox.uid` | Binds pause checkpoints to the exact owning sandbox `(namespace, sandboxUID)`; rejects cross-sandbox, cross-namespace, and template-clone replay |
| `"template"` | `VAULT_EXPORT` with `Scope="template"` (requires `Seal=false`) | `VAULT_IMPORT` with `Scope="template"` (clone `CreateSandbox`) | `sandbox.namespace` | `""` | Allows fresh clone sandboxes (`cloneUID != sourceUID`) in the same tenant `namespace` to inherit template vault state while blocking cross-namespace theft and cross-kind checkpoint downgrade |

For `"checkpoint"` and `"template"` scopes when sealing is active, `strings.TrimSpace(env.Sandbox.Namespace)` MUST be non-empty; Egress rejects a blank namespace on sealed snapshot export/import with `400 Bad Request` rather than sealing under an empty tenant scope.

### 3. Keyring configuration and zero-downtime hot-reload in Egress

Operators opt in by mounting a Kubernetes `Secret` volume into the `egress` container of `SandboxPool.spec.fastletTemplate` and pointing `OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE` at the mounted JSON file:

```json
{
  "activeKid": "kek-2026-12",
  "keys": {
    "kek-2026-12": "base64-encoded-32-byte-aes-256-key",
    "kek-2026-09": "base64-encoded-32-byte-aes-256-key"
  }
}
```

**Validation and lifecycle rules**:

- **Keyring invariants**: `keys` must contain 1..32 entries; each `kid` must match `^[A-Za-z0-9._-]{1,64}$`; each decoded key must be exactly 32 bytes (256 bits); `activeKid` must exist in `keys`.
- **Startup fail-closed**: If `OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE` is set to a non-empty path, Egress loads and validates the file during startup. A missing, unreadable, or malformed keyring fails Egress startup immediately (never silently falling back to plaintext when the operator explicitly configured a keyring path).
- **Atomic hot-reload without Pod restart**: Kubernetes `Secret` volume updates atomically swap the `..data` symlink inside the mounted directory. Egress watches the parent directory (via `fsnotify` plus a lightweight mtime/inode check on cache read or 15s ticker), parses and validates the candidate keyring, and swaps an `atomic.Pointer[credentialvault.Keyring]`. If a live Secret edit introduces malformed JSON, Egress keeps the last-known-good keyring active, logs an error, and surfaces `vaultKeyringReloadError` on `/_fastlet/v1/actions/status` and `/healthz` so live sandboxes do not lose vault service mid-flight.
- **Status observability**: `StatusResponse` (`GET /_fastlet/v1/actions/status`) exposes non-sensitive metadata `vaultSealed: true` and `vaultActiveKid: "<activeKid>"` so operators and automated rotation runbooks can confirm when every pool Pod has picked up a newly distributed key.

### 4. Wire-compatible Sandbox Actions protocol extension

To let Fastlet declare authoritative transfer scope on both export and import without breaking older Egress images that reject unknown fields:

1. **Additive status capability (`StatusResponse` / `actionapi.HandlerStatus`)**:
   ```go
   type HandlerStatus struct {
       // ... existing fields ...
       ScopedStateTransfer bool   `json:"scopedStateTransfer,omitempty"`
       VaultSealed         bool   `json:"vaultSealed,omitempty"`
       VaultActiveKid      string `json:"vaultActiveKid,omitempty"`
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
   - In Egress `actionhandler.Envelope.ValidateVersion`, when `Snapshot.Scope != ""`, it must be `"checkpoint"` or `"template"`, and `Scope == "template"` on `VAULT_EXPORT` / `POLICY_EXPORT` requires `Seal != nil && !*Seal` (rejecting contradictory `scope="template"` + `seal=true` with `400`).
   - In Fastlet `internal/fastlet/action/vault_transfer.go`, `invokeStateTransfer` and `invokeTemplateTransfer` already probe `m.caller.Status(...)` before `Invoke`. Fastlet populates `invocation.Snapshot.Scope = "checkpoint"` (in `invokeStateTransfer`) or `"template"` (in `invokeTemplateTransfer`) **if and only if `status.ScopedStateTransfer` is `true`**. Against older Egress builds (`ScopedStateTransfer == false`), `Scope` remains `""` (`omitempty`), producing the exact legacy wire payload.

### 5. Fail-closed VAULT_IMPORT and crash-recovery hardening in fast-sandbox

`fast-sandbox` tightens `StateKindVault` import handling across four layers while leaving `StateKindPolicy` degrade-to-CRD-binding behavior intact:

1. **No silent skips on `OperationVaultImport`**:
   In `internal/fastlet/action/vault_transfer.go`, `invokeStateTransfer` currently returns `nil` when `vaultHandler == ""`, when the Pool does not declare the handler, or when `!status.VaultTransfer` (and `invokeTemplateTransfer` returns `nil` when `vaultHandler == ""` or undeclared). That skip posture remains valid for **Export** (a pool without vault capability simply exports no `vault.json`), but for **Import** (`OperationVaultImport`)—which is invoked only when the artifact manifest or bundle carries `vault.json`—missing handler configuration or `!status.VaultTransfer` (or `!status.TemplateStateExport` on `ImportTemplateState`) must return a descriptive error instead of `nil`. Likewise, in `directvm.Coordinator.completePendingPlatformStateImport`, if `files[StateKindVault] != ""` and `c.stateMover == nil`, it must return an error rather than silently clearing `PendingPlatformStateImport`.
2. **Decoupling `StateMover` from in-memory `action.Manager.states` for crash recovery**:
   Extend `StateMover` (or introduce an optional `IdentityStateMover` / context carrier populated by `directvm.Coordinator` from the durable `InstanceRecord.Config.Identity` and `InstanceRecord.Allocation.Network`) carrying `(SandboxUID, Name, Namespace, FastletPodUID, RuntimeInstanceID, InstanceGeneration, AssignmentAttempt, RouteGeneration, AttachmentID)`. When `action.Manager.stateInvocation` runs during Fastlet startup `Recover()` before `RegisterDesired` has populated `m.states[sandboxUID]`, it builds the fenced request envelope from this durable runtime identity rather than failing with `"has no registered Action state"`.
3. **Fail-closed `StateKindVault` in `directvm` boot and retry**:
   Update `Coordinator.completePendingPlatformStateImport` and `importPlatformStateWith` (`internal/runtime/directvm/coordinator.go`) to return `error`:
   - If `importFn` fails for `runtimecontract.StateKindVault`, return the error immediately.
   - If `importFn` fails for `runtimecontract.StateKindPolicy`, invoke `c.onImportStateError(sandboxUID, kind, err)` and continue, preserving the existing bootstrap-binding fallback.
   - In `Coordinator.createFreshLocked` (`internal/runtime/directvm/lifecycle.go` Step 8), on error from `completePendingPlatformStateImport`, execute `c.rollbackPostLaunch(ctx, record, res.networkNotified)` to stop the restored VMM, release network/disk/cgroup allocations, and return the error before `InstancePhaseRunning`. Because `FastPath` (`internal/controlplane/fastpath/sandbox_state.go`) and the Sandbox controller (`internal/controlplane/reconciler/sandbox_pause.go`) clear `Sandbox.status.runtime.checkpoint` only upon observing `RuntimeStateReady`, the one-shot checkpoint remains intact for operator remediation and retry.
   - In `Coordinator.ensureExistingLocked`, if replaying pending import on an `InstancePhaseStarting` attempt fails, invoke `c.rollbackPostLaunch(ctx, existing, false)` and return the error.
4. **Per-sandbox failure isolation during Fastlet startup `Recover()` and `ReconcileSandbox()`**:
   - In `internal/runtime/directvm/recovery.go` (`adoptVerifiedRunningLocked`), if `completePendingPlatformStateImport` returns an error for a recovering `Starting` sandbox, do **not** return an error from `Coordinator.Recover()` (which would block startup recovery for the entire Fastlet Pod in `SandboxManager.Recover`). Instead, tear down that individual VM via `teardownRecord` and commit the record as `InstancePhaseTerminalFailed` (or fenced `RecoveryRequired` if exit is unconfirmed) with the vault import error message so the control plane observes `RuntimeFailed` for that sandbox alone while sibling sandboxes on the Pod recover normally.
   - Apply the same terminal-failure convergence in `finalizeReconciledSandboxLocked`.

### 6. Symmetric checkpoint ownership verification on Native S3 restores

In `internal/runtime/firecracker/artifact_store_oci.go` (`validateOCIResumeOwner` in `oci_checkpoint.go`), OCI checkpoint restores already verify that `manifest.Platform.Checkpoint` is non-nil on restore and matches `(config.Identity.SandboxUID, config.Identity.Namespace)`, and reject booting a checkpoint manifest as a normal template image (`config.Desired.Restore == nil && owner != nil`). Update `loadAndValidateNativeManifest` / `validateNativeManifestConstraints` in `internal/runtime/firecracker/artifact_store_native.go` to enforce the exact same ownership check against `config.Identity`, ensuring Native S3 and OCI providers share identical pre-launch ownership guarantees before `VAULT_IMPORT` even runs.

## Test Plan

- **Egress unit tests (`components/egress`)**:
  - `pkg/credentialvault`: AEAD seal/open round-trip for `VaultFile` v1; tamper rejection on every field (`format`, `alg`, `kid`, `scope`, `wrappedDek`, `dekNonce`, `nonce`, `ciphertext`); AAD rejection across mismatched `scope` (`local` vs `checkpoint` vs `template`), mismatched `namespace`, and mismatched `sandboxUID`; plain v1 passthrough when unsealed; fail-closed rejection when sealed input arrives without a keyring; size-cap enforcement at `MaxEncodedVaultFileBytes` (inner) and `MaxSealedVaultBundleBytes` (outer).
  - Keyring watcher: startup rejection on invalid keyring path/schema; live atomic symlink rotation (`k1` -> add `k2` -> flip `activeKid=k2` -> decrypt both `k1` and `k2` -> retire `k1`); preservation of last-known-good keyring and `vaultKeyringReloadError` surfacing on malformed live update.
  - `fastsandbox_vault_snapshot_test.go` & `fastsandbox_vault_persist_test.go`: sealed local persistence across Egress restart (`rehydrateVaultReload`); sealed `VAULT_EXPORT` / `VAULT_IMPORT` round-trip for both `checkpoint` (`Seal=nil`, `Scope="checkpoint"`) and `template` (`Seal=false`, `Scope="template"` into a fresh `cloneUID` in the same `namespace`); `400`/`409` rejection on cross-sandbox checkpoint replay, cross-namespace template clone, and cross-kind downgrade (`checkpoint` bundle imported with `Scope="template"`).
- **`fast-sandbox` unit tests**:
  - `internal/fastlet/action/vault_transfer_test.go`: `Scope` gating on `HandlerStatus.ScopedStateTransfer` (omitted when `false`, `"checkpoint"` / `"template"` when `true`); `OperationVaultImport` error when handler is undeclared or `vaultTransfer == false`; fallback envelope construction from durable `SandboxIdentity` when `m.states[uid]` is unpopulated.
  - `internal/runtime/directvm/lifecycle_test.go` & `recovery_test.go`: `StateKindVault` import failure aborts `EnsureSandbox`, runs `rollbackPostLaunch` (VMM stopped, network slot and disk released), and leaves `StateKindPolicy` failure in degraded-but-running posture; Fastlet restart `Recover()` with `PendingPlatformStateImport=true` succeeds using durable record identity, and a `StateKindVault` failure during `Recover()` transitions only that sandbox to `TerminalFailed` without failing `Coordinator.Recover()`.
  - `internal/runtime/firecracker/artifact_store_test.go`: Native S3 restore rejects mismatched `manifest.Platform.Checkpoint` `(Namespace, SandboxUID)` and rejects booting a checkpoint manifest without `Desired.Restore`.
- **End-to-end integration tests (`scripts/fast-sandbox-env` / Kind + Firecracker)**:
  - Opt-in encrypted pool: create sandbox with active Credential Vault -> `PauseSandbox` -> assert staged/cached/stored `vault.json` contains no plaintext secret substrings -> cross-Pod `ResumeSandbox` -> verify outbound credential injection succeeds.
  - Template carry: `CreateSandboxSnapshot` on sandbox with active Vault -> clone new sandbox in same namespace (succeeds) -> attempt tampered/cross-sandbox import (fails closed without consuming original pause checkpoint).
  - Live key rotation: pause under `k1` -> pre-distribute `k2` and flip `activeKid=k2` via Secret patch (verify zero microVM restarts) -> resume `k1` checkpoint -> re-pause and assert `kid == "k2"`.
  - Opt-out regression: run existing `pool-firecracker-egress.yaml` E2E suite without keyring Secret unchanged.

## Drawbacks

- **Two-repository coordination for full cross-kind protection**: While Egress sealing works immediately on upgrades, full caller-asserted `Scope` enforcement (`checkpoint` vs `template` on `VAULT_IMPORT`) requires both updated Egress and updated Fastlet binaries.
- **Operational discipline during static Secret key rotation**: Without an external KMS, operators rotating static Kubernetes `Secret` keys must wait for kubelet volume propagation (~60–90s) between adding a new key to `keys` and switching `activeKid`, and must retain old decrypt keys for the lifetime of active paused checkpoints (`--max-paused-retention`) and long-lived Vault-bearing templates.

## Alternatives

- **Alternative 1: Encrypt `vault.json` inside `fast-sandbox` (`firecrackerStateMover`) instead of Egress**:
  Rejected. Under the Sandbox Actions file-handoff contract (`SnapshotTransfer.Path`), Egress writes `vault.json` to the shared `firecracker-state` hostPath volume before Fastlet regains control, and `deliverStateBundle` writes a temporary file back to disk before Egress imports it. Encrypting in Fastlet would still spill transient plaintext onto node disk (unless every pool added dedicated `tmpfs` handoff mounts), would leave `<OPENSANDBOX_EGRESS_VAULT_DIR>/<uid>.json` unencrypted, and would force `Fastlet` containers to hold vault KEK credentials, violating the principle that vault secret bytes never cross the runtime driver process.
- **Alternative 2: Add publish-side encrypted-envelope format sniffing in `fast-sandbox` and `fsb-vm pack`**:
  Rejected. Inspecting `vault.json` JSON headers inside `snapshot_driver` / `ArtifactStore` / `fsb-vm` couples the runtime and CLI layers to Egress's internal persistence schema and complicates opt-in plaintext deployments without adding meaningful security once Egress startup fails closed on a configured keyring.
- **Alternative 3: Introduce a `STRICT_ENCRYPTED_ONLY` toggle on Egress**:
  Rejected as unnecessary configuration surface. Because Kubernetes `Sandbox.status.runtime.checkpoint.artifactDigest` (and template snapshot digests) already pin the SHA-256 chain through `manifest.json` to `platform.stateFiles["vault.json"].sha256`, an S3/OCI storage attacker cannot downgrade a sealed artifact to forged plaintext v1, while unconditionally dual-reading legacy v1 makes mid-flight opt-in seamless.
- **Alternative 4: Forbid `StateKindVault` in reusable Template Snapshots (`ExportTemplateState`)**:
  Rejected. Existing workflows use seal-free template state carry (`templateStateExport`) to seed pre-configured credential vault bindings across same-tenant template clones; dual-scope AAD (`checkpoint` vs `template`) preserves this capability safely without weakening per-sandbox replay protection on `PauseSandbox` checkpoints.

## Infrastructure Needed

- No new external services, controllers, or third-party Go dependencies are required (`AES-256-GCM` uses Go's standard library `crypto/aes` and `crypto/cipher`; directory watching reuses existing `fsnotify` or standard polling).
- Helm chart (`manifests/charts/fast-sandbox` / pool templates) and sample manifests (`pool-firecracker-egress.yaml`) gain optional Secret mount wiring examples for `OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE`, recommending Kubernetes Secret encryption at rest (KMS provider in API server) for clusters opting into sealed pools.

## Upgrade & Migration Strategy

### Component version compatibility matrix

| Fastlet Version | Egress Version | Keyring Configured? | Behavior |
|---|---|---|---|
| Old | Old | N/A | Existing Plaintext v1 export/import; degraded import errors |
| **New** | Old | N/A | Fastlet sees `scopedStateTransfer=false`, omits `Snapshot.Scope`; byte-identical v1 wire protocol; integrity/handler errors on `VAULT_IMPORT` fail closed |
| Old | **New** | No (Default) | 100% Plaintext v1; zero behavioral change |
| Old | **New** | Yes (Opt-In) | Egress seals exports inferring scope from `Sealed()` (`true` -> `checkpoint`, `false` -> `template`) and opens imports using authenticated `envelope.Scope` + `Sandbox` identity; legacy v1 checkpoints continue importing |
| **New** | **New** | No (Default) | 100% Plaintext v1 with `Snapshot.Scope` carried and `VAULT_IMPORT` fail-closed on missing/corrupt bundles |
| **New** | **New** | Yes (Opt-In) | Full protection: AEAD sealing at rest, caller-asserted `Snapshot.Scope` + AAD enforcement, dual-read of pre-existing Plaintext v1 artifacts, and fail-closed `VAULT_IMPORT` rollback |

### Zero-downtime key rotation procedure

1. **Initial opt-in enablement**: Create a pool-scoped Kubernetes `Secret` containing `keyring.json` (`activeKid: "k1"`, `keys: {"k1": "<32B-base64>"}`), mount it read-only into the `egress` container in `SandboxPool.spec.fastletTemplate`, and set `OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE`. New Pods seal all exports and local files under `k1`; pre-existing Plaintext v1 paused sandboxes and templates continue to resume/clone and re-seal lazily under `k1` on their next pause.
2. **Step 1 of rotation (Pre-distribute new decrypt key)**: Patch the `Secret` to add `"k2"` under `keys` while keeping `"activeKid": "k1"`. Wait until kubelet syncs the projected volume across all pool Pods (verifiable via logs/status without restarting any Pod or microVM). Every Pod can now decrypt `k2`, preventing cross-node resume failures once `k2` activates.
3. **Step 2 of rotation (Activate new seal key)**: Patch the `Secret` to set `"activeKid": "k2"` (`keys` retains both `"k1"` and `"k2"`). All new `VAULT_EXPORT` and local writes immediately seal under `k2`, while paused checkpoints and templates sealed under `k1` continue opening seamlessly.
4. **Step 3 of rotation (Retire old key)**: Remove `"k1"` from `keys` once `--max-paused-retention` has elapsed and any long-lived Vault-bearing template snapshots created under `k1` have been refreshed or retired.
5. **Opt-out / emergency rollback**: To disable sealing, keep the keyring mounted while draining/resuming sealed checkpoints (or do not remove `OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE` until no active sealed checkpoints remain, as unconfigured Egress intentionally fails closed on sealed bundles rather than silently dropping credentials).
