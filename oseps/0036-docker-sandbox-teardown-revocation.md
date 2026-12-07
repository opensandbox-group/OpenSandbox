---
title: Docker Sandbox Teardown Revocation
authors:
  - "@Hazenix"
creation-date: 2026-12-02
last-updated: 2026-12-02
status: draft
---

# OSEP-0036: Docker Sandbox Teardown Revocation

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
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

Docker sandbox deletion and TTL expiration fence sidecar mutations, revoke the Credential Vault, and deny egress before stopping the workload. This narrows the period in which a terminating workload can use a credential or an existing connection. The public sandbox DELETE response remains 204.

## Motivation

Issue [#2866](https://github.com/opensandbox-group/OpenSandbox/issues/2866) records that Docker currently kills and removes the workload before stopping its sidecar. The Vault and egress policy remain active until sidecar cleanup. The issue's client workaround uses `PUT /networkpolicy?dropEstablished=true`, but `PUT` is handled as `POST /policy` and the sidecar intentionally ignores `dropEstablished` on that path.

### Goals

- Fence new Credential Vault and policy writes before revocation, including writes sent directly to the sidecar.
- Revoke the Vault and install a default deny policy before workload termination in both explicit DELETE and TTL expiration.
- Request established-flow drops where supported, and report incomplete teardown steps without withholding workload cleanup.
- Keep the public DELETE status and body backward compatible.

### Non-Goals

- Guarantee cancellation of requests already past credential injection.
- Change Kubernetes or Fast Sandbox deletion semantics.
- Add a public teardown API or a new server configuration flag.

## Requirements

- Only the lifecycle server may start the one-way teardown latch. The ordinary egress token is insufficient.
- Once latched, sidecar Vault and policy mutations return 409; reads remain available until sidecar removal.
- Missing sidecars, older sidecar images, paused or unreachable sidecars, and unsupported flow drops must not prevent workload termination.
- Logs and responses expose step outcomes, never credentials or teardown tokens.

## Proposal

For a Docker sandbox created with an egress sidecar, the server generates a separate random teardown token and records it with the sidecar management port in server-owned Docker labels. The sidecar receives the token through its environment. The server calls an authenticated sidecar `POST /teardown` before it kills the workload. Under the sidecar's policy/Vault mutation lock, the handler sets a permanent latch, deletes the Vault, reads back that it is absent, removes operator allow overlays, applies default deny with established-flow teardown when supported, and checks both the published policy and the kernel's base-chain default/drop and empty destination allow sets. The server records any unconfirmed step and proceeds with the existing workload, sidecar, volume, and metadata cleanup.

The same pre-stop call runs in explicit DELETE and TTL expiration. A sandbox without an egress sidecar skips it. The sidecar returns `vaultRevoked`, `policyDenied`, `dropEstablished`, and, when available, `droppedEstablished`, and logs a structured `egress.teardown` event with those outcomes. These are internal step outcomes; the public DELETE remains 204.

A policy-apply failure returns HTTP 500 with the same step-outcome JSON. The lifecycle server logs those booleans before continuing cleanup, including when Vault revocation succeeded but deny could not be confirmed.

### Notes/Constraints/Caveats

The `dropEstablished` count is best effort. The nft readback checks the live base-chain default and four destination allow sets; it is not a full packet-path audit of infrastructure exemptions. In-flight requests that already passed the credential proxy may finish. DNS-only mode can deny new traffic but cannot remove established nft state. In the experimental revision runtime, teardown first stops the credential-injecting child and prevents restart before revoking the Vault and applying deny. Forward mode has no local policy endpoint.

Issue #2866's author also requested a post-delete survivor check for netns, nft state, Vault, and DNS leases. The current pre-stop readbacks and Docker cleanup do not prove that host-level resources are absent after container removal. That check needs a namespace ownership and host-permission model; **maintainer confirmation is required before merging** on whether it belongs in this PR. Until then, HTTP 204 is not evidence of a cross-host survivor audit.

### Risks and Mitigations

- A caller with the public egress token could otherwise latch teardown permanently. A distinct random token, never returned by endpoint lookup, authorizes the internal operation.
- A concurrent write could re-open access between revoke and deny. The latch is set while holding the same sidecar mutex used by ordinary writes; both server-routed and direct writes receive 409 afterward.
- A sidecar call can fail or time out. The server logs the failure and continues Docker cleanup, preserving existing DELETE behavior and narrowing the residual window as far as available components allow.

## Design Details

The sidecar management route accepts only POST with `OPENSANDBOX-EGRESS-TEARDOWN-AUTH`. The management token is distinct from `OPENSANDBOX-EGRESS-AUTH`. Docker creation stores the token and mapped management port as internal labels on the workload container. The server uses that port directly and bypasses environment HTTP proxies, so teardown does not depend on the workload's execd proxy or expose the private token to a proxy. The sidecar state is process-local and one-way; sidecar removal ends its lifetime.

Policy writes and Vault writes check the latch under the existing policy mutex. Vault writes also check it before readiness validation so a latched sandbox consistently answers 409. The experimental revision mutation owner checks it under the same mutex before preparing a new revision. The sidecar snapshots the old effective policy before clearing `allow.always` and DNS infrastructure exceptions, so established-flow teardown includes those former grants; periodic always-rule reloads cannot re-enable access after the latch.

## Test Plan

- Verify Vault revocation precedes policy apply and that late Vault/policy writes return 409.
- Verify the private token is required and the public egress token cannot call teardown.
- Verify deny-only behavior when `dropEstablished` is unsupported.
- Verify that the experimental revision child stops before the Vault is revoked and cannot restart.
- Verify the kernel deny readback rejects a permissive base chain or a nonempty destination allow set, and run the real sidecar image teardown regression in CI.
- Hold one credentialed request at a real upstream origin behind a release signal until teardown responds, then record admitted/completed counts in the CI evidence artifact; this one-request sample describes the residual, not a universal bound.
- Verify Docker DELETE and TTL both invoke teardown before workload kill and sidecar removal, and that a failed sidecar call does not stop cleanup.
- Run focused Go and Python tests, linters, and the relevant repository suites.

## Drawbacks

The pre-stop HTTP call can add up to 35 seconds to deletion when the sidecar does not respond. This covers the existing 30-second nft apply budget but cannot bound a wait for another in-progress sidecar mutation. Docker labels on existing sandboxes lack the new management token and port, so their deletion retains the prior best-effort sequence until they are recreated.

## Alternatives

A server-only lock cannot fence direct sidecar writes. Reusing the public egress token would let API clients irreversibly latch teardown. Extending public `PUT /policy` with `dropEstablished` still leaves the Vault/policy race and changes general policy mutation semantics.

## Infrastructure Needed

No new external service or dependency.

## Upgrade & Migration Strategy

Deploy a sidecar image containing the management route before creating sandboxes with the updated server. Existing sandboxes lack the private token and port label; their deletion logs an unavailable pre-stop teardown and proceeds normally. Operators that require the new ordering should recreate those sandboxes after both images are updated. Rollback restores the prior deletion order without changing the public API or persisted Vault format.
