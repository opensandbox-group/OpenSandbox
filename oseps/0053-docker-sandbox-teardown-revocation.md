---
title: Docker Sandbox Teardown Revocation
authors:
  - "@noxlys"
creation-date: 2026-12-21
last-updated: 2026-12-21
status: draft
---

# OSEP-0053: Docker Sandbox Teardown Revocation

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
  - [Teardown sequence](#teardown-sequence)
  - [Sidecar teardown endpoint and latch](#sidecar-teardown-endpoint-and-latch)
  - [Readback and step outcomes](#readback-and-step-outcomes)
  - [Structured events and metrics](#structured-events-and-metrics)
  - [Explicit DELETE, TTL expiration, and no-sidecar sandboxes](#explicit-delete-ttl-expiration-and-no-sidecar-sandboxes)
  - [Concurrency and lifecycle lock](#concurrency-and-lifecycle-lock)
  - [Enforcement modes and experimental revision runtime](#enforcement-modes-and-experimental-revision-runtime)
  - [Implementation plan](#implementation-plan)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

For Docker sandboxes with an egress sidecar, revoke the Credential Vault, deny egress, and fence later sidecar mutations **before** stopping the workload container during both explicit `DELETE /sandboxes/{id}` and TTL expiration. The public DELETE response remains `204`; the lifecycle server performs a single authenticated pre-stop call to the sidecar, records structured step outcomes, and continues normal cleanup even when a step cannot be confirmed.

## Motivation

In the Docker runtime, `DELETE /sandboxes/{id}` currently kills and removes the workload container first and stops the egress sidecar last (`server/opensandbox_server/services/docker/docker_service.py` `_delete_sandbox_locked`, then `_cleanup_deleted_sandbox_resources` → `_cleanup_egress_sidecar`, which may wait up to 9 seconds for the sidecar to stop). TTL expiration takes a separate path (`_expire_sandbox_locked`) with the same ordering. Until the sidecar stops, the Credential Vault and the allow rules remain live and nothing revokes them explicitly.

A workload that ignores `SIGTERM`, or a child process left behind in the shared network namespace, can keep using an injected credential during that window. Issue [#2866](https://github.com/opensandbox-group/OpenSandbox/issues/2866) documents the event order and a client-side workaround:

1. `DELETE /credential-vault` (204; the next guest request gets 401).
2. `PUT /networkpolicy?dropEstablished=true` with deny-all.
3. `DELETE /sandboxes/{id}` (204).

That workaround is not equivalent for every caller. The sidecar's `PUT /policy` path is handled as a reset and ignores `dropEstablished` (only `PATCH` and `DELETE` honor it), a sandbox created without `networkPolicy` has no sidecar so step 2 fails, and clients can race the teardown with a late `PUT /networkpolicy` or vault write. Moving the sequence into the server gives every caller the same behavior, including TTL expiration.

### Goals

- Revoke the Credential Vault and install a default-deny egress policy before the workload container is stopped, on both explicit DELETE and TTL expiration.
- Fence concurrent sidecar policy and vault writes once teardown begins so a late write cannot re-open access between revoke and deny.
- Read back each step's effect (vault empty, deny policy published, kernel rules installed, established flows dropped when requested) instead of treating an accepted request as success.
- Report partial or unconfirmed teardown as structured events and metrics while still completing container, sidecar, volume, and metadata cleanup.
- Keep the public `DELETE /sandboxes/{id}` status and body backward compatible and make the no-sidecar case a no-op.
- Keep credentials and internal teardown credentials out of logs and public responses.

### Non-Goals

- Guarantee cancellation of requests already past credential injection or already streaming an upstream response. Revocation is forward-only.
- Change Kubernetes or Fast Sandbox deletion semantics in this proposal.
- Add a public teardown API, a new lifecycle endpoint, or a new user-visible DELETE response field.
- Reconcile vault lifetime across pause and resume ([#1366](https://github.com/opensandbox-group/OpenSandbox/issues/1366)); that transition model can build on this mechanism later.
- A cross-host post-delete survivor audit. The proposal defines best-effort step readbacks and a structured teardown record; a host-level sweep for leaked netns, nft rules, or DNS leases can be added separately.

## Requirements

| ID | Requirement |
|---|---|
| R1 | Before stopping the workload container in Docker DELETE and TTL expiration, the server asks the sandbox's egress sidecar to tear down when the sandbox has one. |
| R2 | The sidecar teardown operation sets a permanent one-way latch under its existing policy/vault mutation lock, so subsequent policy or vault writes return `409 Conflict` while reads remain available. |
| R3 | Under the same latch, the sidecar revokes the Credential Vault and applies a default-deny policy with established-flow teardown when the enforcement mode supports it. In DNS-only mode deny-all covers DNS/proxy decisions only; it does not install packet-level filtering. |
| R4 | The sidecar reads back each step and returns explicit step outcomes: vault state, policy mode/deny confirmation, active enforcement mode, whether packet-level deny was confirmed, whether `dropEstablished` was requested, and the dropped-flow count when available. |
| R5 | A failed, timed-out, or unsupported teardown step is recorded and does not block container kill/removal, sidecar removal, volume cleanup, or metadata cleanup. |
| R6 | Sandboxes without an egress sidecar skip the pre-stop step without error. Sandboxes created by an older server/sidecar combination fall back to the existing cleanup order. |
| R7 | Only the lifecycle server can trigger teardown; the ordinary public egress token is not sufficient to latch a sandbox. The teardown credential is never exposed through endpoint lookup or logs. |
| R8 | The server emits a structured teardown event and metrics for confirmed and degraded outcomes, without logging credentials or request payloads. |
| R9 | The public DELETE response remains `204 No Content`; TTL expiration continues to return no response to a caller. |
| R10 | Existing lifecycle locking, idempotent delete/404 cleanup, and concurrent operation behavior are preserved. |

## Proposal

Add an internal sidecar teardown operation and call it from the Docker lifecycle server before stopping the workload:

```text
DELETE /sandboxes/{id}   or   TTL expiration
        │
        ▼
  server acquires sandbox lifecycle lock
        │
        ├─ sandbox has egress sidecar?
        │        ├─ no  ──────────────────────────────┐
        │        └─ yes: POST sidecar /teardown        │
        │              (latch → revoke vault →         │
        │               readback → deny-all +           │
        │               dropEstablished → readback)     │
        │              record step outcomes              │
        ▼                                               ▼
  kill + remove workload container → stop/remove sidecar → volumes/metadata
```

The server creates a per-sandbox random teardown token when it starts the sidecar and stores it with the sidecar's management address in server-owned Docker labels on the workload container (the same place the egress auth token is recorded today). The sidecar receives the token through an environment variable. The teardown call goes directly to the sidecar management address, bypassing environment HTTP proxies, with a bounded timeout.

The sidecar's teardown handler holds the policy/vault mutation lock, sets the latch, deletes the vault, reads back that it is empty, applies a default-deny policy (with `dropEstablished` when supported), reads back the published policy and kernel state, and returns the step outcomes as JSON. After the latch, ordinary `PUT`/`PATCH`/`DELETE /policy` and `/credential-vault` writes return `409`, and a late write cannot re-open access before the sidecar is removed.

The server records the outcomes as one structured event and metrics, then proceeds with the existing container and sidecar cleanup. If the sidecar is missing, unreachable, older, or reports a degraded step, cleanup still completes and the teardown record says which step was not confirmed.

### Notes/Constraints/Caveats

- **Forward-only revocation.** Requests that already passed credential injection or already started an upstream response may complete. The teardown guarantees that after the vault step no new request can obtain an injected credential, and after the policy step no new flow is admitted by the enforced policy: with nft enforcement that means new connections are dropped; in DNS-only mode it means new DNS/proxy decisions are denied, while direct-IP or DoH flows can still pass until the sidecar stops.
- **No-sidecar sandboxes.** A Docker sandbox created without `networkPolicy` has no egress sidecar and no vault or egress policy to revoke. The pre-stop step is skipped.
- **`dropEstablished` is best effort.** It requires the `dns+nft` enforcement path and is not supported by the experimental revision runtime or the chained-upstream-proxy MITM combination. When unsupported, teardown still applies deny-all and reports `dropEstablished=false`; established TCP flows may finish until the sidecar stops.
- **Forward mode.** Forward-mode sidecars serve traffic through a different process topology and do not expose the same local policy endpoint; the server treats them as best effort and records an unavailable pre-stop step.
- **Latch lifetime.** The latch is process-local and one-way. Removing the sidecar ends its lifetime; a recreated sidecar starts unlatched. A sandbox that is paused and resumed before deletion keeps the same sidecar process unless it is recreated.
- **Teardown is an internal step, not a new public contract.** The existing DELETE response stays `204`; clients that need stronger confirmation can continue to use their own polling or the workaround sequence.
- **DNS-only mode.** Without nftables there is no packet-level filtering: deny-all stops new proxy/DNS decisions, but new direct-IP or DoH flows and existing kernel state are not blocked by the policy step (see [OSEP-0001](0001-fqdn-based-egress-control.md)). The teardown response reports `enforcementMode: "dns-only"` and `packetDenyConfirmed: false` so the outcome does not claim packet-level deny; the sidecar stop remains the final cutoff.

### Risks and Mitigations

- **A public caller could latch teardown early.** A distinct random teardown token, stored only in server-owned labels and the sidecar environment and never returned by endpoint lookup, authorizes the operation. The ordinary `OPENSANDBOX_EGRESS_TOKEN` is not accepted for teardown.
- **A concurrent write re-opens access between revoke and deny.** The latch is set under the same sidecar mutex that serializes ordinary writes, so server-routed and direct sidecar writes both observe the latch and return `409`.
- **The sidecar is slow or unreachable.** The server uses a bounded timeout (default 5 seconds, configurable) and proceeds with cleanup on timeout or error, preserving existing DELETE behavior. The degraded outcome is recorded.
- **Silent partial success.** Each step is read back, and the structured event/metric distinguishes vault-revoked-only, policy-denied, and fully confirmed teardown, so operators can alert on partial teardown instead of relying on log lines from a component that is about to disappear.
- **Label compatibility.** Existing sandboxes lack the teardown token and management address. They fall back to the legacy cleanup order and record `unavailable` for the pre-stop step.
- **Secret exposure.** The teardown token is never logged or returned to API callers. The event records booleans, counts, and error codes only.

## Design Details

### Teardown sequence

The Docker runtime adds a pre-stop helper used by both `_delete_sandbox_locked` and `_expire_sandbox_locked` while the sandbox lifecycle lock is held:

1. Read the sandbox container labels for the egress sidecar presence, teardown token, and management address.
2. If there is no sidecar, return `skipped` immediately.
3. If there is a sidecar but no teardown metadata (for example, the sandbox was created before this feature), record `unavailable` and continue.
4. Send `POST /teardown` to the sidecar management address with the teardown credential and a bounded timeout.
5. Parse the JSON step outcomes. On HTTP 200 with all steps confirmed, record `confirmed`. On HTTP 200 with partial steps, HTTP 500, timeout, or transport error, record `degraded` with the failed step(s) and error code.
6. Proceed with the existing kill/remove workload container and `_cleanup_deleted_sandbox_resources` path.

The helper never raises to the delete/expire path; every failure is converted into a teardown outcome so cleanup cannot be blocked by the sidecar. The sidecar call bypasses environment HTTP proxies (using a dedicated HTTP client with `trust_env=False` / proxy disabled) and does not follow redirects.

### Sidecar teardown endpoint and latch

The egress sidecar adds an internal management route on its HTTP policy server:

```text
POST /teardown
Header: OPENSANDBOX-EGRESS-TEARDOWN-AUTH: <per-sandbox teardown token>
```

- The token is provisioned through a new environment variable (for example `OPENSANDBOX_EGRESS_TEARDOWN_TOKEN`) that the server sets when it starts the sidecar. The existing `OPENSANDBOX_EGRESS_TOKEN` continues to authorize the public policy and vault API.
- Only `POST` is accepted. Missing or wrong teardown token returns `401`; the public egress token is rejected unless it happens to equal the teardown token (the server generates them independently).
- The handler acquires the same policy/vault mutation lock used by `/policy` and `/credential-vault` writes, sets `teardownLatched = true`, and keeps the latch set for the lifetime of the process. A second `POST /teardown` is idempotent and returns the current step outcomes.
- While latched, policy writes (`POST`/`PUT`/`PATCH`/`DELETE /policy`), vault writes (`POST`/`PATCH`/`DELETE /credential-vault`), and revision mutation preparation return `409 Conflict` with a stable error code. Read endpoints (`GET /policy`, `GET /credential-vault`, `/healthz`) remain available.
- The handler deletes the Credential Vault, reads back that it is empty, clears operator `allow.always` overlays and DNS infrastructure exceptions as part of applying deny-all, applies `policy.DefaultDenyPolicy()` with `dropEstablished=true` when supported, and verifies the published policy and kernel base-chain deny state.
- The handler stops or fences the credential-injecting MITM child before revoking the vault when the experimental revision runtime is active, and prevents it from restarting.
- Periodic `allow.always` reloads and other background updaters check the latch under the same lock so they cannot re-enable access after teardown begins.

Response body:

```json
{
  "status": "confirmed",
  "enforcementMode": "dns+nft",
  "vaultRevoked": true,
  "vaultEmpty": true,
  "policyDenied": true,
  "packetDenyConfirmed": true,
  "dropEstablishedRequested": true,
  "dropEstablished": true,
  "droppedEstablished": 3,
  "steps": [
    { "step": "latch", "ok": true },
    { "step": "vault_revoke", "ok": true },
    { "step": "vault_readback", "ok": true },
    { "step": "policy_deny", "ok": true },
    { "step": "policy_readback", "ok": true }
  ],
  "degradedReason": ""
}
```

`status` is `confirmed` when every step required by the active enforcement mode is ok, `degraded` when deny-all was applied but a required readback or policy step was not confirmed, and `unavailable` when the sidecar has no teardown support. `packetDenyConfirmed` is `true` only when nftables readback confirms the default-deny chain and empty destination allow sets; in DNS-only mode it is `false` and `enforcementMode` is `"dns-only"`, so a confirmed DNS-mode teardown does not claim packet-level deny. If policy application fails after the vault was revoked, the handler returns HTTP 500 with the same JSON body and `vaultRevoked=true`, `policyDenied=false` so the server can record the partial outcome.

### Readback and step outcomes

The sidecar confirms each step before reporting it:

- **Vault revocation:** after `DELETE /credential-vault` (or the internal revoke call), read the sanitized vault state and confirm zero credentials and zero bindings; the next credentialed request must be unauthenticated.
- **Policy deny:** read back the effective policy and confirm `defaultAction == "deny"` with no allow rules that admit traffic; when nft enforcement is active, read back the nftables base chain default and confirm destination allow sets are empty and set `packetDenyConfirmed=true`. In DNS-only mode, confirm the policy state only and set `packetDenyConfirmed=false`.
- **Established-flow drop:** report whether `dropEstablished` was requested and supported and the dropped-flow count returned by the policy commit. A count of zero is valid (no established flows); an unsupported mode is reported separately, not as a failure of deny-all.

The readback runs inside the sidecar, which owns the policy, nftables, and vault state. The server records the returned booleans and counts; it does not inspect kernel state itself.

### Structured events and metrics

The lifecycle server emits one structured log event and one metric increment per teardown attempt:

- Event `sandbox.teardown`: `sandbox_id`, `trigger` (`delete` or `expire`), `status` (`confirmed`, `degraded`, `skipped`, `unavailable`), `enforcement_mode`, `vault_revoked`, `policy_denied`, `packet_deny_confirmed`, `drop_established`, `dropped_established`, `degraded_reason`, and duration.
- Metric `opensandbox.sandbox.teardown.total{trigger,status}` and, when a step is not confirmed, `opensandbox.sandbox.teardown.degraded_steps{step}`. Existing server logging conventions and OTel metric setup apply.

No credentials, tokens, or request payloads appear in the event or metric labels. The event is emitted before the sidecar is removed so it is not lost with the sidecar's own logs.

### Explicit DELETE, TTL expiration, and no-sidecar sandboxes

Both entry points call the same helper before stopping the workload:

- `_delete_sandbox_locked`: run teardown, then `container.kill()`, `container.remove(force=True)`, then `_cleanup_deleted_sandbox_resources` (which stops/removes the sidecar and cleans volumes/metadata).
- `_expire_sandbox_locked`: run teardown before `container.kill()` / `container.remove(force=True)` and reuse the same cleanup path. If the container is already gone (404 race), skip the pre-stop call and continue the existing 404 cleanup.

A sandbox without an egress sidecar skips teardown (`status=skipped`), so callers no longer have to special-case a 502 from a missing sidecar. A sidecar that is already stopped or unreachable produces `status=degraded` and cleanup continues.

### Concurrency and lifecycle lock

The existing `_sandbox_lifecycle_lock(sandbox_id)` serializes delete, pause, resume, and other lifecycle operations in one server process. The pre-stop teardown runs inside that lock, so a concurrent server-side policy update cannot interleave after the teardown call starts. Direct sidecar writes are fenced by the sidecar latch. Concurrent DELETE calls keep their current idempotent/404 behavior; the second call observes the first call's cleanup or the missing container.

A server crash between the sidecar teardown and container removal leaves the sidecar latched but still running until the next cleanup; retrying DELETE finds the latched sidecar (idempotent `/teardown`) and finishes cleanup. A crash before the sidecar call leaves the existing behavior unchanged.

### Enforcement modes and experimental revision runtime

- **Default `dns+nft` mode:** full support, including `dropEstablished` and kernel readback.
- **DNS-only or non-nft enforcement:** deny-all is applied through the available enforcement layer and `policyDenied` confirms the policy state, but there is no packet-level filtering (`packetDenyConfirmed=false`, `enforcementMode="dns-only"`): new direct-IP/DoH flows are not blocked by the policy step, and established-flow teardown is reported unsupported. The sidecar stop is the final cutoff.
- **Experimental revision runtime (`OPENSANDBOX_EGRESS_EXPERIMENTAL_REVISION_RUNTIME=true`):** teardown first stops the revision/MITM child and blocks restart, then revokes the vault and applies deny-all. `dropEstablished` remains unsupported and is reported as such.
- **Forward mode and scan-detection topologies:** the server records `unavailable` when no local teardown endpoint is exposed and falls back to the existing cleanup order.
- **Chained upstream proxy with transparent MITM:** `dropEstablished` is unsupported; deny-all still applies.

### Implementation plan

1. **egress sidecar**: add teardown token config, latch state under the policy mutex, `POST /teardown` handler, vault/policy readback, revision-child fence, structured response, and tests.
2. **server Docker runtime**: generate and persist the teardown token and management address when starting the sidecar; add the pre-stop helper, call it from `_delete_sandbox_locked` and `_expire_sandbox_locked`, add structured event/metric, and tests.
3. **specs/docs**: document the internal sidecar management endpoint and the Docker teardown order in the egress and credential-vault guides where behavior is user-visible; keep public lifecycle OpenAPI unchanged.
4. **tests**: unit, integration, and real sidecar image tests as described below.

## Test Plan

- **Server unit tests** (fake Docker client and fake sidecar HTTP server):
  - DELETE calls teardown before `container.kill()` and `container.remove(force=True)`; event order is asserted.
  - TTL expiration calls the same teardown before kill/remove.
  - No-sidecar sandbox skips teardown; old sandbox without teardown labels records `unavailable` and still deletes.
  - Sidecar timeout, HTTP 500, malformed JSON, and partial outcome all record the expected status and do not block container or volume cleanup.
  - Teardown call bypasses `HTTP_PROXY`/`HTTPS_PROXY` and does not follow redirects.
  - The teardown token is not logged and not returned in any API response.
- **Sidecar unit tests**:
  - Missing/wrong teardown token returns `401`; the public egress token is rejected for teardown.
  - Teardown sets the latch under the mutex; subsequent policy and vault writes return `409`; reads still succeed.
  - Second `POST /teardown` is idempotent and reports the same outcomes.
  - Vault revoke is read back empty; deny-all policy and nft readback confirm with `packetDenyConfirmed=true`; DNS-only mode reports `policyDenied=true`, `packetDenyConfirmed=false`, `enforcementMode="dns-only"`; `dropEstablished` unsupported mode reports `dropEstablished=false` with `policyDenied=true`.
  - Revision runtime stops the child before vault revocation and cannot restart it.
  - Background always-rule reload cannot re-enable allow rules after the latch.
- **Integration and image tests**:
  - Real sidecar image test holds one credentialed request at a test origin until a release signal, triggers teardown, and records whether the request completed after the vault revoke; the sample documents the residual in-flight window.
  - Docker runtime test (unit-level with fake Docker or real Docker where available) creates a sandbox with a sidecar and verifies DELETE and TTL expiration both emit `confirmed` and remove the container, sidecar, and volume.
- **Regression**: existing Docker delete/expire, pause/resume, and egress sidecar test suites pass; `go test -race` for changed egress packages; server ruff/pytest for changed modules.

## Drawbacks

- The pre-stop sidecar call adds latency to DELETE and TTL expiration when the sidecar is slow or unresponsive. A bounded timeout (default 5 seconds) caps the added delay, but a healthy sidecar with a large policy apply can still take noticeable time.
- Teardown is best effort for established flows, in-flight requests, and modes without `dropEstablished`; the guarantee is "no new credential use after the vault step" rather than "no bytes after step N".
- Existing sandboxes created before the feature lack the teardown token and address and keep the old ordering until recreated.
- The sidecar gains another internal credential and a management endpoint that must be kept out of the public egress API surface.
- The full cross-host survivor audit requested in #2866 is not included; operators still need to inspect host-level leftovers if they suspect a leak.

## Alternatives

- **Client-side workaround sequence** (the current #2866 workaround): every client must know the order, `PUT /networkpolicy` does not drop established flows, and no-sidecar sandboxes require special handling. Keeping it as a fallback does not give consistent server-side behavior.
- **Server calls existing `DELETE /credential-vault` then `PATCH /policy` with deny-all**: two calls leave a race between revoke and deny unless fenced, and direct sidecar writes can still interleave. It also exposes teardown authorization to the public egress token. A single latched `/teardown` call is atomic with respect to sidecar mutations.
- **Server-side mutex only**: cannot fence writes sent directly to the sidecar (for example through the endpoint returned on port 18080). The latch must live in the sidecar.
- **Reuse the public `OPENSANDBOX_EGRESS_TOKEN` for teardown**: a caller that knows the public token could irreversibly latch teardown before deletion. A separate random token scopes the authority to the lifecycle server.
- **Add a public teardown/wait API**: would expand the lifecycle OpenAPI and SDK surface for an internal cleanup guarantee. The public DELETE response can stay unchanged.
- **Rely on sidecar stop to revoke credentials**: that is the current behavior and leaves the sidecar running for up to 9 seconds after the workload is killed.

## Infrastructure Needed

No new service or external dependency. The sidecar image and server image must be updated together for new sandboxes; existing sandboxes fall back as described.

## Upgrade & Migration Strategy

- Deploy the updated egress sidecar image before or with the updated server image. New sandboxes receive the teardown token and management address; their DELETE and TTL expiration use pre-stop teardown.
- Existing sandboxes lack the teardown metadata and keep the legacy cleanup order (`status=unavailable`). Recreate them to opt into the new ordering.
- The public lifecycle API, SDKs, and persisted vault format are unchanged. Rollback restores the previous cleanup order without data migration.
- If the sidecar image is older and ignores the teardown token, the server records `degraded`/`unavailable` and cleanup still completes.
