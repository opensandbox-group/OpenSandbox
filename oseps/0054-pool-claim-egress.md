---
title: Per-Claim Egress Policy and Token for Pooled BatchSandboxes
authors:
  - "@noxlys"
creation-date: 2026-12-21
last-updated: 2026-12-23
status: draft
---

# OSEP-0054: Per-Claim Egress Policy and Token for Pooled BatchSandboxes

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Requirements](#requirements)
- [Proposal](#proposal)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Pool opt-in and validation](#pool-opt-in-and-validation)
  - [Server admission and annotations](#server-admission-and-annotations)
  - [Controller claim ordering](#controller-claim-ordering)
  - [Sidecar claim endpoint](#sidecar-claim-endpoint)
  - [Policy replacement and readback](#policy-replacement-and-readback)
  - [Release and recycle](#release-and-recycle)
  - [Bootstrap secret and RBAC](#bootstrap-secret-and-rbac)
  - [Existing API proxy behavior](#existing-api-proxy-behavior)
  - [Compatibility and unsupported combinations](#compatibility-and-unsupported-combinations)
  - [Observability](#observability)
  - [Implementation plan](#implementation-plan)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

Let a sandbox claimed from a Kubernetes `Pool` (`extensions.poolRef`) receive its own `networkPolicy` and its own egress sidecar token. Opted-in Pools start their template egress sidecar with a pool bootstrap credential and a claim mode; when the controller assigns a Pod to a BatchSandbox, it calls an authenticated `PUT /claim` on the sidecar to install the claim's policy and rotate the sidecar to a per-claim token **before** the BatchSandbox is reported `Running`. Existing lifecycle API routes keep working because the server already proxies them with the token stored in the BatchSandbox annotation.

## Motivation

A sandbox claimed from a Pool cannot get its own egress policy or egress sidecar token, so pooled sandboxes running untrusted code share one template policy and one token. Issue [#3230](https://github.com/opensandbox-group/OpenSandbox/issues/3230) documents the current behavior:

- `poolRef` combined with `networkPolicy` returns `400` in `server/opensandbox_server/services/k8s/batchsandbox_provider.py` (`validate_create_request` and the create path); `credentialProxy.enabled` is rejected the same way.
- The egress token and the `opensandbox.io/egress-auth-token` annotation are minted only when the request has a `networkPolicy` (`server/opensandbox_server/services/k8s/create_helpers.py`). A sidecar baked into a Pool template takes `OPENSANDBOX_EGRESS_TOKEN` from the template, so every Pod shares it.
- The sidecar's initial policy is baked into the template environment (`OPENSANDBOX_EGRESS_RULES`) at Pod creation, and pre-created Pods cannot receive per-claim environment variables.
- Without a per-sandbox annotation, `GET/PATCH/DELETE /sandboxes/{id}/networkpolicy` proxies without an egress auth header and the sidecar returns `401`. `docs/guides/network-security.md` tells users that Pool workloads reject per-request `networkPolicy` and must bake sidecar controls into the Pool template.

The result is that pooled sandboxes cannot isolate egress policy or control-plane credentials per claim, which blocks multi-tenant Pools and safe reuse of warm Pods across callers. The Pool template still owns the sidecar image, resource limits, and bootstrap wiring; only the claim's policy and token need to change per claim.

### Goals

- Support `extensions.poolRef` with a per-claim `networkPolicy` and a per-claim egress sidecar token on opted-in Pools.
- Apply the claim policy and rotate the sidecar token before the BatchSandbox is reported `Running`, and fail the claim if the sidecar cannot confirm both.
- Ensure a recycled Pod never serves a new claim with the previous claim's policy or token.
- Keep non-opted-in Pools, template-mode sandboxes, and the lifecycle API contract unchanged.
- Keep the pool bootstrap credential and per-claim tokens out of workload-visible environment variables and logs.
- Fit the existing controller allocation and annotation flow without adding new Pool/BatchSandbox CRD fields or a new CRD.

### Non-Goals

- Per-claim `credentialProxy` (MITM) enablement or Forward-mode Pools in v1; those combinations stay rejected or unsupported as documented below.
- Recycle strategies other than `Delete` (default) in v1; `Restart` and `Noop` recycling need an explicit reset step and are deferred.
- Fast Sandbox pools or non-Kubernetes runtimes.
- Multi-tenant isolation between sandboxes that share one Pod (each pooled BatchSandbox claims its own Pod in v1).
- Changing the sidecar image, template policy format, or `Pool`/`BatchSandbox` CRD schemas.
- Pause/resume or snapshot behavior for pooled sandboxes.

## Requirements

| ID | Requirement |
|---|---|
| R1 | A Pool opts in with metadata annotation `opensandbox.io/egress-per-claim: "true"` and `opensandbox.io/egress-bootstrap-secret: <secret-name>`. Opted-in Pool templates include an egress sidecar configured for claim mode (see [Pool opt-in and validation](#pool-opt-in-and-validation)). |
| R2 | For an opted-in Pool, the server accepts `extensions.poolRef` with `networkPolicy` and writes the canonical policy and a fresh per-claim egress token to the BatchSandbox annotations. For a Pool that is not opted in, the existing `400` is preserved. |
| R3 | Every claim gets a fresh random egress token distinct from the pool bootstrap token and from every other claim. The token is stored in the existing `opensandbox.io/egress-auth-token` annotation so endpoint resolution and the existing server proxy keep working. |
| R4 | After allocating Pod(s) to a BatchSandbox and before reporting it `Running`, the controller calls `PUT /claim` on each allocated Pod's egress sidecar with the pool bootstrap credential. The call installs the claim policy (when requested) and rotates the token, and returns only after both are confirmed. |
| R5 | The sidecar rejects protected policy and vault API calls with the bootstrap token after a successful claim, accepts the per-claim token, and treats idempotent retries for the same claim as success while rejecting a different claim with `409`. |
| R6 | If the claim call fails or times out, the controller retries with backoff and does not mark the BatchSandbox `Running`; after the retry budget the claim fails, the allocated Pod is released, and the failure is surfaced on the BatchSandbox and to the server caller. The retry budget (first-failure time and attempt count) is persisted on the BatchSandbox so a controller restart does not reset it. |
| R7 | Claim policy replaces the template policy for that claim (PUT semantics), not merges with it. When the request omits `networkPolicy`, the sidecar keeps its template policy and only rotates to the per-claim token. |
| R8 | In v1, opted-in Pools require `recycleStrategy.type: Delete`, `restartPolicy: Never`, `shareProcessNamespace: false`, `hostPID: false`, and no `CAP_NET_RAW` on workload containers (or a TLS-protected claim hop) in the Pool template. Released Pods are deleted and replaced with fresh Pods that start from the bootstrap credential and template policy. |
| R9 | The controller reads the bootstrap token from the referenced Secret using the uncached API reader and namespace-scoped RBAC limited to `get` on that Secret; it does not gain cluster-wide Secret permissions. |
| R10 | Existing `GET/PATCH/DELETE /sandboxes/{id}/networkpolicy` and `/sandboxes/{id}/credential-vault` routes work for claimed Pool sandboxes using the per-claim token annotation. |
| R11 | The claim call bypasses environment HTTP proxies and does not follow redirects. It has a bounded timeout and never logs tokens. |
| R12 | Non-opted-in Pools, template-mode sandboxes, and existing Pool behavior are unchanged. No CRD schema change is required. |
| R13 | Claim application and failure are observable through BatchSandbox events/conditions, structured logs, and metrics. v1 reuses the existing `Ready` condition with claim-specific reasons and does not add a new condition type, so the shipped CRD condition enum is unchanged. |

## Proposal

```text
Pool template (pre-warmed Pod)
  sidecar env: OPENSANDBOX_EGRESS_TOKEN = pool bootstrap secret
               OPENSANDBOX_EGRESS_POOL_CLAIM = "true"
               OPENSANDBOX_EGRESS_RULES = template policy
        │
        │  controller allocates Pod to BatchSandbox
        ▼
BatchSandbox annotations (written by server at create)
  opensandbox.io/egress-auth-token = per-claim token
  opensandbox.io/claim-egress-policy = canonical claim policy JSON (when requested)
  opensandbox.io/claim-egress-id = claim identity (sandbox UID)
        │
        │  controller: PUT http://<podIP>:18080/claim
        │  OPENSANDBOX-EGRESS-AUTH: <pool bootstrap token>
        ▼
sidecar: apply claim policy → readback → rotate token to per-claim token
         → reject bootstrap token on protected APIs → return 200
        │
        ▼
controller marks BatchSandbox Running; server/caller can use the sandbox
```

1. **Pool opt-in.** The Pool template's egress sidecar runs with `OPENSANDBOX_EGRESS_POOL_CLAIM=true` and its `OPENSANDBOX_EGRESS_TOKEN` sourced from the bootstrap Secret. On startup it serves `/healthz` and `/claim`; protected `/policy` and `/credential-vault` requests require the bootstrap token until the first successful claim.
2. **Server create.** When the request carries `extensions.poolRef` and `networkPolicy`, the server validates that the Pool is opted in, mints a per-claim egress token, and stores the token and claim policy on the BatchSandbox annotations (see [Server admission and annotations](#server-admission-and-annotations)). If the request has no `networkPolicy` on an opted-in Pool, the server still mints a per-claim token so claims never share the bootstrap credential, and omits the policy annotation so the template policy is kept.
3. **Controller claim.** After `allocator` assigns Pod(s), the controller persists `alloc-status`, calls `PUT /claim` on each allocated Pod's sidecar, and only then allows initial task dispatch and updates the BatchSandbox to `Running`. The call carries the claim identity, the per-claim token, and the claim policy (if any). The sidecar applies the policy, reads it back, rotates the token, and returns success only when both steps are confirmed.
4. **Steady state.** The server proxy uses the per-claim token from the annotation for `/networkpolicy` and `/credential-vault` calls; callers never see the bootstrap token. The sidecar accepts only the per-claim token on protected routes.
5. **Release.** When the BatchSandbox is deleted, the controller releases the Pod; with the `Delete` recycle strategy the Pod is deleted and the Pool creates a fresh Pod from the template (bootstrap token, template policy). The next claim starts clean.

### Notes/Constraints/Caveats

- **One claim per Pod lifecycle.** The per-claim state lives in the sidecar process. `Delete` recycling replaces the Pod, so there is no stale state to reset. `Restart` and `Noop` recycling would restart or reuse the same sidecar process and are therefore out of scope for v1; an opted-in Pool with another recycle strategy is rejected or reported as not ready.
- **Policy before traffic and before tasks.** The controller applies the claim binding before marking the BatchSandbox `Running` and before initial task dispatch: `alloc-status` is persisted, then `/claim` is confirmed, then the first task is dispatched and status/endpoints are published. Deletion-time task cleanup is not gated on `/claim`. The server's create wait returns only after `Running`, so callers do not observe a sandbox whose policy is still the template policy. This matters because pooled creates always attach a `taskTemplate` and `BatchSandboxReconciler.Reconcile` runs `reconcileTasks` before `persistRuntimeView`; the claim barrier must therefore gate `reconcileTasks` as well as the `Running` transition.
- **No CRD schema changes.** Opt-in and bootstrap Secret references use Pool metadata annotations; claim data uses BatchSandbox annotations. The existing `PoolSpec.Template` and `BatchSandboxSpec` stay unchanged. The controller does not add a `ClaimEgressReady` condition type: the shipped `BatchSandboxConditionType` enum only allows `Ready`, `Progressing`, `Paused`, `PauseFailed`, `ResumeFailed`, `PodFailed`, and `PoolAllocationPending`, so v1 reports claim state through events (`ClaimEgressApplied`, `ClaimEgressFailed`) and the existing `Ready` condition with claim-specific reasons (`ClaimEgressPending`, `ClaimEgressFailed`).
- **Bootstrap credential trust.** The bootstrap token is a pool-wide credential delivered to the sidecar through the Pod template. It only authorizes `/claim` and pre-claim protected calls; after claim it is rejected on protected APIs. Anyone who can call a pre-claim Pod IP:18080 with the bootstrap token could claim it, so the Pod network and the bootstrap Secret must be scoped to the tenant. Claim-mode Pods also require PID namespace isolation (`shareProcessNamespace: false`, `hostPID: false`) so the workload cannot read the sidecar's environment through `/proc`; a shared PID namespace would expose the bootstrap token and allow a peer workload to pre-claim another Pool Pod with an attacker-chosen token and policy. Because the claim hop is plain HTTP on the Pod network, a workload container with `CAP_NET_RAW` could also sniff the plaintext `/claim` request (bootstrap bearer and per-claim token) from the shared network namespace and then call the sidecar's protected policy or vault APIs; v1 therefore requires workload containers without `CAP_NET_RAW` (validated with the other R8 template constraints), or a TLS-protected claim hop once available.
- **Auto-assigned claims.** `extensions.poolRef: "*"` selects the concrete Pool in the controller after the server creates the BatchSandbox, so the server cannot know whether the chosen Pool is opted in. With `networkPolicy`, `"*"` is rejected in v1. Without `networkPolicy`, the controller creates the per-claim token and claim identity after selecting an opted-in Pool (see [Controller claim ordering](#controller-claim-ordering)); if the selected Pool is not opted in, existing behavior applies.
- **Internal hop is HTTP on the Pod network in v1.** The controller-to-sidecar `/claim` call uses the Pod IP and the existing egress HTTP port. TLS on that hop can be layered later without changing the claim payload.
- **No policy annotation when omitted.** If a caller claims an opted-in Pool without `networkPolicy`, the sidecar keeps the Pool template's baked policy and rotates only the token. This preserves template-only egress controls while still giving each claim a distinct token.
- **Credential Vault.** The per-claim token also authenticates `/credential-vault` calls through the existing server proxy; per-claim `credentialProxy.enabled` toggling remains unsupported in v1.

### Risks and Mitigations

- **Stale policy or token on a reused Pod.** v1 requires `Delete` recycling so every claim receives a fresh Pod. The controller also treats a claim as incomplete until `/claim` returns success; a released Pod with a failed claim is deleted, not returned to the pool.
- **Policy applied after the caller starts using the sandbox.** The controller waits for `/claim` on every allocated Pod before setting `Running`. If the call fails, the claim is not reported `Running`.
- **Cross-claim token leakage.** Tokens are random per claim and stored on the BatchSandbox annotation; the bootstrap token is rejected on protected APIs after claim. Tokens are never placed in the workload container environment and are not logged.
- **Concurrent policy writes during claim.** `/claim` holds the sidecar policy/vault mutation mutex while applying the policy and rotating the token, so an ordinary `/policy` write cannot interleave. After claim, the server proxy uses the new token and normal serialization applies.
- **Bootstrap Secret access.** The controller reads the bootstrap Secret with a namespace-scoped Role granting `get` on the named Secret only, via the uncached API reader. It does not list Secrets or gain cluster-wide Secret access.
- **Claim timeout or controller restart.** `/claim` is idempotent for the same claim identity. The controller always authenticates `/claim` with the bootstrap token; the sidecar accepts that token for a same-`claimId` retry even after rotation and returns success without reapplying, so a retry recovers whether the earlier attempt failed before or after the sidecar committed. A different `claimId` still returns `409`.
- **Policy size.** The policy annotation must stay within Kubernetes annotation limits; the server validates the canonical policy size and rule count before creating the BatchSandbox.
- **Mixed-revision Pods during a rolling opt-in upgrade.** Pool reconciliation runs `computeSchedule`/`applySchedule` before `updatePool`, and the allocator selects unallocated `Ready` Pods without checking the template revision. During a rolling upgrade of an existing Pool to opt-in claim mode, a new claim could be assigned an older pre-warmed Pod whose sidecar does not support `/claim`. v1 requires a drained cutover (or only opting in Pools whose Pods already run a claim-capable sidecar) until revision-gated allocation is added; rotating the bootstrap Secret likewise requires refreshing the Pool's Pods because the Secret value is not part of the template hash.

## Design Details

### Pool opt-in and validation

Pool metadata annotations:

| Annotation | Required | Meaning |
|---|---|---|
| `opensandbox.io/egress-per-claim` | yes, value `"true"` | Enables per-claim egress binding for Pods from this Pool. |
| `opensandbox.io/egress-bootstrap-secret` | yes | Name of a Secret in the Pool namespace holding the pool bootstrap token under key `token`. |

Pool template requirements for an opted-in Pool:

- The template includes the egress sidecar container with `OPENSANDBOX_EGRESS_POOL_CLAIM=true`.
- The sidecar's `OPENSANDBOX_EGRESS_TOKEN` comes from the bootstrap Secret (`valueFrom.secretKeyRef` on the named Secret and key `token`), not a literal shared value.
- `spec.template.spec.restartPolicy` is `Never`, and `spec.recycleStrategy.type` is `Delete` (the default).
- `spec.template.spec.shareProcessNamespace` is `false` (or unset) and `spec.template.spec.hostPID` is `false` (or unset), so the workload container cannot read the sidecar's `/proc/<pid>/environ` and recover the pool bootstrap token. A template that needs a shared PID namespace must wait for a per-Pod bootstrap credential or a different claim boundary.
- Workload containers do not add `CAP_NET_RAW` (or the claim hop is TLS-protected), so the workload cannot sniff the plaintext `/claim` request and its bootstrap/per-claim tokens from the shared Pod network namespace.
- Before opting in an existing Pool, drain or recreate its pre-warmed Pods so none of them predate the claim-capable sidecar (see [Upgrade & Migration Strategy](#upgrade--migration-strategy)); rotating the bootstrap Secret requires refreshing the Pool's Pods as well.
- The sidecar image supports the `/claim` endpoint (version check is documented in upgrade notes).

The server validates these requirements when a request uses the opted-in Pool with `networkPolicy` (and on any `poolRef` claim to an opted-in Pool when minting a token). For auto-assigned claims (`poolRef: "*"` without `networkPolicy`), where the concrete Pool is only known in the controller, the controller enforces the same R8 template constraints before minting a claim binding and fails the claim with an Event if they are not met. The Pool controller may also emit a warning Event for a misconfigured opted-in Pool so operators see the problem before creating sandboxes. Missing or malformed opt-in configuration returns `400 INVALID_PARAMETER` with an actionable message; a non-opted-in Pool keeps the existing `400` that `networkPolicy cannot be used together with extensions.poolRef`.

### Server admission and annotations

In `batchsandbox_provider.py`:

- `validate_create_request` reads the referenced Pool when `extensions.poolRef` is set (the existing `_ensure_pool_ref_exists` path already fetches it). If `networkPolicy` is present and the Pool is opted in, accept it; if the Pool is not opted in, keep the existing `400`. Auto-assigned pools (`extensions.poolRef: "*"`) choose the Pool in the controller after create, so `networkPolicy` with `"*"` is rejected with an actionable `400` in v1; callers name the opted-in Pool explicitly. Without `networkPolicy`, `"*"` remains allowed and the controller creates the claim binding if the selected Pool is opted in.
- `credentialProxy.enabled` with `poolRef` remains rejected in v1.
- When creating an opted-in Pool claim, `create_helpers.py` mints `egress_auth_token = egress_token_factory()` and writes:
  - `opensandbox.io/egress-auth-token`: the per-claim token (existing key, consumed by `endpoint_resolver.py` and the server proxy).
  - `opensandbox.io/claim-egress-policy`: canonical JSON of `networkPolicy` (only when the request supplies one).
  - `opensandbox.io/claim-egress-id`: a stable claim identity (for example the BatchSandbox UID or name) used for idempotent `/claim` retries.
- For an opted-in Pool without `networkPolicy`, the server still mints the per-claim token and sets `egress-auth-token` and `claim-egress-id`, omitting `claim-egress-policy`.
- The annotations are written in the same create/patch path as existing sandbox annotations so a failed create does not leave a claimed Pod without a BatchSandbox.

### Controller claim ordering

In the BatchSandbox controller's pool allocation path:

The ordering is explicit: persist `alloc-status` -> confirm `/claim` -> first task dispatch -> status/endpoint publication.

1. Allocate Pod(s) through the existing `allocator` and persist `sandbox.opensandbox.io/alloc-status` as today. For an auto-assigned BatchSandbox (`poolRef: "*"` before assignment), the concrete Pool is known after `assignPool`.
2. If the selected Pool is opted in and the BatchSandbox has no `claim-egress-id` (the auto-assigned, no-`networkPolicy` path), the controller first validates the same R8 template constraints (bootstrap Secret annotation, `shareProcessNamespace: false`, `hostPID: false`, `restartPolicy: Never`, `recycleStrategy.type: Delete`, no `CAP_NET_RAW` on workload containers, sidecar claim mode env) before minting anything. If validation fails, the claim fails with an event and the Pod is released rather than claiming with a host-visible bootstrap credential. Otherwise generate a fresh per-claim token and claim identity and patch the `opensandbox.io/egress-auth-token`, `opensandbox.io/claim-egress-id`, and (if present) `opensandbox.io/claim-egress-policy` annotations before calling `/claim`.
3. If the BatchSandbox has `claim-egress-id`, resolve the bootstrap token from the Pool's `egress-bootstrap-secret` Secret using the uncached `APIReader`.
4. For each allocated Pod, call `PUT http://<podIP>:18080/claim` with the `OPENSANDBOX-EGRESS-AUTH` header carrying the bootstrap token and the JSON body described below. The controller keeps using the bootstrap credential for `/claim` retries; the sidecar accepts it for the same `claimId` whether or not it already committed. The request uses a dedicated HTTP client with proxy bypass, no redirect following, and a bounded timeout (for example 5 seconds).
5. Only after every allocated Pod returns 200, allow the initial task dispatch (`reconcileTasks` for the newly allocated Pods) and update the BatchSandbox status as today so it becomes `Running` and its endpoint is published. Deletion-time task cleanup does not wait for `/claim`.
6. On failure, record an event (`ClaimEgressFailed`) and set the existing `Ready` condition to `False` with reason `ClaimEgressFailed` (message carries the pod and error), and retry with backoff while the BatchSandbox is still Pending. The first-failure timestamp and attempt count are persisted on the BatchSandbox annotations (`opensandbox.io/claim-egress-first-failure`, `opensandbox.io/claim-egress-attempts`) so the budget survives controller restarts; they are cleared on success or release. After the retry budget, mark the claim failed, release the allocated Pod(s) through the existing release path so they are recycled/deleted, and let the server report the failure to the caller.
7. If the controller restarts mid-claim, it repeats steps 2–5 idempotently using the annotations on the BatchSandbox and the bootstrap credential; a sidecar that already applied the claim accepts the same-`claimId` retry and returns the current binding without reapplying. If the controller restarts between retry exhaustion and Pod release, the persisted first-failure/attempt annotations make the next reconcile release the Pod without restarting the budget.

The controller must not mutate the Pod template (pre-created Pods cannot receive new env vars). The claim identity and policy travel only in the `/claim` request body. In `BatchSandboxReconciler.Reconcile`, `reconcileTasks` currently runs before `persistRuntimeView`; for a claimed pooled sandbox it must not dispatch tasks for newly allocated Pods until step 5 has confirmed the claim (including after a controller restart).

### Sidecar claim endpoint

Add a route on the sidecar HTTP policy server:

```text
PUT /claim
OPENSANDBOX-EGRESS-AUTH: <bootstrap token before first claim; per-claim token for idempotent retries>
Content-Type: application/json
```

Request body:

```json
{
  "claimId": "sandbox-uid-or-name",
  "token": "<per-claim egress token>",
  "policy": { "defaultAction": "deny", "egress": [ ... ] }
}
```

`policy` is optional; when omitted the sidecar keeps its current (template) policy.

Sidecar behavior:

- `/claim` uses the same `OPENSANDBOX-EGRESS-AUTH` header as the existing sidecar policy/vault APIs and server proxy calls, so header handling stays consistent across the sidecar.
- In claim mode (`OPENSANDBOX_EGRESS_POOL_CLAIM=true`), the sidecar starts with `claimState = unclaimed`, the bootstrap token as the active token, and the template policy (from `OPENSANDBOX_EGRESS_RULES` or policy file) loaded.
- `PUT /claim` acquires the policy/vault mutation mutex.
  - If unclaimed and the bearer token equals the bootstrap token: validate `claimId` and `token` (non-empty, token distinct from bootstrap), validate the policy when present (existing policy validation and rule limit), apply the policy with PUT/replace semantics and read it back, set the active token to the per-claim token and `claimState = claimed(claimId)`, then return 200.
  - If already claimed with the same `claimId`: accept either the per-claim token or the bootstrap token (for a retry after a lost response), do not reapply the policy if the claim identity matches, and return 200 with the current binding. If the supplied `token` differs from the recorded token for the same `claimId`, return `409` (conflicting retry). The bootstrap token is accepted on `/claim` for same-`claimId` retries only; protected `/policy` and `/credential-vault` calls still require the per-claim token.
  - If already claimed with a different `claimId`: return `409 Conflict`.
  - Invalid policy returns `400`; missing/invalid credentials return `401`; unsupported body returns `400`.
- After a successful claim, protected `/policy` and `/credential-vault` requests accept only the per-claim token; the bootstrap token returns `401`. `/claim` remains reachable for idempotent retries as above. `/healthz` stays unauthenticated.
- Response body: `{ "claimId": "...", "status": "ready", "policyApplied": true|false }`. The sidecar returns only after the policy commit and readback succeed.
- The claim state is process-local. It is reset by Pod deletion (Delete recycle) or sidecar restart. A restarted sidecar in a claimed Pod starts unclaimed with the bootstrap token; the controller treats a Pod whose main container restarted as not ready for reuse under `restartPolicy: Never` (a restarted Pod is terminal), so this is consistent with v1 constraints.

### Policy replacement and readback

- `PUT /claim` applies the claim policy with the same replace semantics as the sidecar's internal `PUT /policy`: the request policy becomes the effective policy for the sandbox; template allow rules do not remain unless included in the claim policy. This is independent of the public lifecycle API: #4004 removed the public runtime `PUT /sandboxes/{id}/networkpolicy` route (leaving `GET`/`PATCH`/`DELETE`), while the sidecar still handles the internal `PUT /policy` that `/claim` uses.
- `/claim` relies on the existing policy apply path (`ApplyStatic()` or `ApplyStaticComputingEstablishedDrops()` when nftables is enabled) and reads back the proxy's published effective policy through the same state that `GET /policy` returns. It does not add a new kernel-table verification step; `VerifyTable()` remains scoped to quarantine fencing. DNS-only mode uses the same apply/readback path on the proxy policy state.
- If apply fails, or apply succeeds but the readback does not match the requested policy, the sidecar returns `500` with a stable error and does not commit the claim (state stays unclaimed, or the error reports that the policy was applied but unconfirmed); the controller retries and the idempotent PUT re-applies the same policy.
- On claim, the vault starts empty on a fresh Pod; the sidecar still clears any residual vault state before reporting ready so a future non-Delete recycle cannot leak credentials.

### Release and recycle

- `recycleStrategy.type: Delete` (the default) deletes a released Pod and the Pool creates a fresh Pod from the template. Fresh Pods start with the bootstrap token, template policy, and an empty vault; the next claim applies its own policy and token.
- The controller requires `restartPolicy: Never` for opted-in Pool templates so a container restart does not leave a claimed Pod running with a reset sidecar state.
- `Restart` and `Noop` recycle strategies are rejected for opted-in Pools in v1 (validation error or Pool condition). A later extension can add `POST /reset` to return the sidecar to bootstrap state before the Pod rejoins the pool.
- On release, the controller clears the claim annotations on the BatchSandbox as part of its existing release bookkeeping if needed; a deleted BatchSandbox's annotations disappear with it.

### Bootstrap secret and RBAC

- The bootstrap Secret lives in the Pool namespace with key `token` (random 32-byte value). The Pool template references it through `secretKeyRef` for the sidecar's `OPENSANDBOX_EGRESS_TOKEN`.
- The controller reads the Secret with the uncached API reader (so a stale cache cannot authenticate with a rotated value) and only needs `get` on that Secret name in that namespace. The chart's controller RBAC adds a namespaced Role/RoleBinding for opted-in namespaces (or documents the required Role); it does not grant cluster-wide Secret listing.
- Rotating the bootstrap Secret requires recreating the Pool Pods (or updating the template) so the sidecar and controller read the same value.

### Existing API proxy behavior

`endpoint_resolver.py` already reads `opensandbox.io/egress-auth-token` from the workload/BatchSandbox and attaches the `OPENSANDBOX-EGRESS-AUTH` header (the existing egress auth header used by the proxy and sidecar, not `Authorization: Bearer`) to port 18080 endpoints. Because the server writes the per-claim token to that annotation, the existing `/sandboxes/{id}/networkpolicy` (`GET`/`PATCH`/`DELETE`) and `/sandboxes/{id}/credential-vault` proxy routes work without code changes to their request/response shapes. Direct access to the sidecar endpoint returned by `GetEndpoint(18080)` also receives the per-claim token in its headers.

### Compatibility and unsupported combinations

- Non-opted-in Pools keep the current behavior: `networkPolicy` with `poolRef` returns `400`, and the template token/policy apply.
- Opted-in Pools with `networkPolicy` are accepted when the request names the Pool; `extensions.poolRef: "*"` (auto-assign) with `networkPolicy` returns `400` in v1. `"*"` without `networkPolicy` is supported: the controller mints the claim binding if the selected Pool is opted in. `credentialProxy.enabled` with `poolRef` remains `400` in v1.
- Forward-mode and scan-detection egress configurations are out of scope for pooled claim mode (the Pool is validated to use the standard sidecar policy server).
- `restartPolicy: Never`, `recycleStrategy.type: Delete`, `shareProcessNamespace: false`, and `hostPID: false` are required for opted-in Pools; other configurations return a clear validation error.
- No Pool or BatchSandbox CRD schema changes; annotations are additive and ignored by older controllers (an older controller would not apply the claim, so the server/controller versions should be rolled out together for opted-in Pools). Claim state reuses the existing `Ready` condition with reasons `ClaimEgressPending` / `ClaimEgressFailed`; the server maps `Ready=False, reason=ClaimEgressFailed` to the caller-visible failure message instead of the generic `Operation failed`.

### Observability

- BatchSandbox events: `ClaimEgressApplied` (with pod names) and `ClaimEgressFailed` (with reason); claim progress is reflected on the existing `Ready` condition with reasons `ClaimEgressPending` and `ClaimEgressFailed` (no new condition type, so the shipped CRD enum is unchanged). Pool events warn when an opted-in Pool is misconfigured.
- Metrics: `opensandbox.controller.claim_egress_apply_duration_seconds{result}` and `opensandbox.controller.claim_egress_failures_total{reason}`.
- Sidecar logs: one structured line per claim attempt with `claim_id`, `policy_applied`, and outcome; tokens are never logged.
- Server logs: one line per opted-in Pool create with the claim annotation keys present (not token values).

### Implementation plan

1. **egress sidecar**: add `OPENSANDBOX_EGRESS_POOL_CLAIM`, claim state, `PUT /claim` handler under the policy mutex, token rotation, bootstrap-token rejection after claim, idempotent retry and conflict handling, policy readback, and tests.
2. **server**: accept opted-in `poolRef` + `networkPolicy`, validate Pool annotations/template constraints, mint per-claim tokens, write claim annotations, keep non-opted-in `400`, and update tests.
3. **kubernetes controller**: read bootstrap Secret via uncached reader, call `PUT /claim` on allocated Pods after `alloc-status` and before initial task dispatch/`Running`, persist retry budget annotations, reuse the `Ready` condition with claim-specific reasons, retry/fail/release handling, events/metrics, RBAC Role for the bootstrap Secret, and envtest coverage. Server maps the `Ready` claim-failure reason to the error message.
4. **specs/docs**: document the Pool opt-in annotations, bootstrap Secret/RBAC, claim ordering, constraints, and remove the `network-security.md` limitation note for opted-in Pools; no lifecycle OpenAPI shape change (the existing `networkPolicy` field is now accepted with `poolRef`).
5. **tests**: unit, envtest, and end-to-end acceptance tests as described below.

## Test Plan

- **Server unit tests**:
  - `poolRef` + `networkPolicy` is accepted for an opted-in Pool and still rejected for a non-opted-in Pool.
  - Create writes `opensandbox.io/egress-auth-token` (fresh random value per create), `opensandbox.io/claim-egress-policy` (canonical JSON, only when requested), and `opensandbox.io/claim-egress-id`.
  - Two creates get different tokens; the token differs from the bootstrap Secret value.
  - Opted-in Pool without `networkPolicy` still gets a per-claim token and no policy annotation.
  - Missing annotations, wrong recycle/restart settings, `shareProcessNamespace: true`, `hostPID: true`, workload containers with `CAP_NET_RAW`, missing sidecar claim mode env, or missing bootstrap Secret produce `400 INVALID_PARAMETER`.
  - `credentialProxy.enabled` with `poolRef` remains `400`.
  - `GET /sandboxes/{id}/networkpolicy` and `/credential-vault` proxies attach the per-claim token from the annotation.
- **Controller envtest**:
  - A pooled BatchSandbox with claim annotations calls `PUT /claim` on the allocated Pod before status becomes `Running`; the fake sidecar sees the bootstrap token (`OPENSANDBOX-EGRESS-AUTH`) and claim payload.
  - A delayed `/claim` (including across a controller restart) blocks initial task dispatch as well as the `Running` transition: no task is dispatched before confirmation, while deletion-time task cleanup still runs.
  - Sidecar failure (500/timeout) keeps the BatchSandbox Pending, retries with backoff, and after the retry budget releases the Pod and reports `ClaimEgressFailed`; the first-failure/attempt annotations make the budget survive a controller restart between exhaustion and release.
  - The failure path sets the existing `Ready` condition reason `ClaimEgressFailed`, and the server maps that reason to the caller-visible error message.
  - Controller restart mid-claim retries idempotently using the per-claim token and completes without reapplying.
  - `Delete` recycle produces a fresh Pod with bootstrap state; `Restart`/`Noop` opted-in Pools are rejected.
  - Auto-assigned `poolRef: "*"` without `networkPolicy`: when the controller selects an opted-in Pool that passes the R8 template constraints, it mints and patches the per-claim token/claim-id annotations before `/claim`; a misconfigured opted-in Pool fails the claim with an event and releases the Pod; a non-opted-in Pool creates no claim binding.
  - Retry after a pre-commit failure and retry after a committed claim both succeed using the bootstrap credential for `/claim`; protected calls with the bootstrap credential still return `401`.
  - RBAC test asserts the controller Role has only `get` on the named bootstrap Secret.
- **Sidecar unit tests**:
  - Pre-claim `/policy` requires the bootstrap token; `/healthz` is open.
  - `PUT /claim` with bootstrap token applies the policy, rotates the token, and returns 200; bootstrap token is rejected on protected APIs afterward; per-claim token is accepted.
  - Idempotent retry with same `claimId` and token (or bootstrap token after a lost reply) returns 200; different `claimId` returns `409`; invalid policy returns `400`; bad credentials return `401`.
  - Claim policy replaces template policy (template allow rules do not remain); omitted policy keeps the template policy.
  - Concurrent policy writes during claim are serialized; vault is empty after claim.
- **End-to-end acceptance (from #3230)**:
  - Create an opted-in Pool with a sidecar and two test receivers. Claim a Pod for sandbox A with a policy allowing only receiver A; after A is Running, claim another Pod (or the recycled same Pod) for sandbox B with a policy allowing only receiver B. From B, a request to receiver A must not arrive and a request to receiver B must succeed; A's traffic reaches only A. Verify the per-claim token differs and the server proxy uses it.
  - Verify release-to-claim handoff: delete A, wait for Pod replacement/recycle, claim B, and confirm none of A's policy or token remains.
- **Regression**: existing Pool allocation, recycle, release, and template egress tests pass; server `tests/k8s`; `kubernetes` `make test` (envtest); `components/egress` `go test -race ./...` for changed packages.

## Drawbacks

- v1 only supports `Delete` recycling and `restartPolicy: Never`, so Pools that rely on `Restart` or `Noop` cannot opt in yet.
- The controller needs read access to the bootstrap Secret and a network path to Pod IPs on port 18080, which adds RBAC and network-policy setup for operators.
- The claim hop is plain HTTP on the Pod network in v1; deployments that do not trust Pod-to-Pod traffic need a network policy or a future TLS option.
- Claim application adds latency to pooled sandbox creation (one HTTP round trip per allocated Pod) and a new failure mode if the sidecar is slow.
- Claim policy and token are stored as BatchSandbox annotations; very large policies are bounded by annotation size and existing rule limits.

## Alternatives

- **Add Pool/BatchSandbox CRD fields and a new controller phase**: cleaner schema, but requires CRD regeneration, Helm/CRD rollout, and deeper controller changes. Annotations plus the existing allocation flow keep the change additive and can be promoted to fields later.
- **Server pushes the policy after the sandbox is Running**: simple, but the caller can observe and use the sandbox before the policy is applied, and a failed apply leaves a Running sandbox with the wrong policy. Controller gating before `Running` gives the required ordering.
- **Inject a per-claim token Secret or env into the pre-created Pod**: pre-created Pods cannot receive new env vars, and mounting a per-claim Secret requires mutating the Pod spec or restarting it, which defeats the warm pool.
- **Per-claim sidecar container**: would require creating a new container per claim in an existing Pod, which Kubernetes does not allow without Pod recreation.
- **Share the template token across claims and only apply policy per claim**: policy would be isolated, but any sandbox that can reach the sidecar API could mutate another claim's policy or vault. A per-claim token is needed for control-plane isolation.
- **Reset endpoint instead of Delete recycling**: supports `Restart`/`Noop`, but needs additional reset state and ordering; deferred to a follow-up.

## Infrastructure Needed

- An opted-in Pool namespace needs the bootstrap Secret and a namespaced Role/RoleBinding allowing the controller to `get` that Secret (documented in the Helm chart and deployment guide).
- The Pool template sidecar image must include the `/claim` endpoint; the controller and server must be upgraded together before opting a Pool in.
- No new external service, CRD, or storage dependency.

## Upgrade & Migration Strategy

- Deploy the updated egress sidecar image (with `/claim`), controller, and server. Existing Pools and template-mode sandboxes keep working unchanged.
- Opt a Pool in by adding the two annotations, setting `OPENSANDBOX_EGRESS_POOL_CLAIM=true`, sourcing `OPENSANDBOX_EGRESS_TOKEN` from the bootstrap Secret, and setting `recycleStrategy.type: Delete`, `restartPolicy: Never`, `shareProcessNamespace: false`, `hostPID: false`, and no `CAP_NET_RAW` on workload containers. Create the bootstrap Secret and controller Role/RoleBinding.
- **Drained cutover for existing Pools.** Because the allocator does not check template revision and Pool reconciliation schedules before updating the template, pre-existing Pods may predate the claim-capable sidecar. Drain or delete the old pre-warmed Pods (or opt in only new Pools) before sending claimed traffic to the Pool; rotating the bootstrap Secret also requires refreshing the Pool's Pods, since the Secret value is not part of the template hash.
- Existing non-opted-in Pools keep rejecting `networkPolicy` with `poolRef`; no migration is required until a Pool opts in.
- Rolling back the server/controller while a Pool remains opted in leaves claim annotations ignored by the older controller, so the sidecar would keep the template policy/token; remove the opt-in annotations or roll back the Pool template before downgrading.
- No CRD schema change and no persisted data migration.
