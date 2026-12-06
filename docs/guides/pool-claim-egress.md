---
title: Pool claim egress binding
description: Experimental authenticated policy and token binding before pooled task start.
---

# Pool claim egress binding

This change addresses #3230 for DNS-mode pools. Set `OPENSANDBOX_EGRESS_POOL=true` on the egress sidecar, provide a nonempty random `OPENSANDBOX_EGRESS_TOKEN` bootstrap credential accessible only to the controller, and retain deny-all startup policy. Use `restartPolicy: Never` and pool `recycleStrategy.type: Delete`. Forward-mode pools and credential-proxy pools remain unsupported. Do not share the bootstrap credential with sandbox workloads.

Create with an explicit pool name in `extensions.poolRef` and `networkPolicy`. Automatic pool selection is not supported by this experimental binding. The server generates a claim token. A trusted gateway can instead supply `extensions.poolEgressToken`, a fresh 32-byte lowercase hex credential. Keep request bodies, workload annotations and endpoint headers private. Existing SDK extension maps can carry these values without generated client changes.

The server writes `sandbox.opensandbox.io/claim-network-policy` and the existing `opensandbox.io/egress-auth-token` annotation to the BatchSandbox. Before task scheduling, the controller sends the BatchSandbox UID, token and policy to `PUT /claim` on each allocated pod. The sidecar applies the policy before publishing the token under an exclusive API barrier. The bootstrap token cannot access policy or vault routes in pool mode. It is rejected by `/claim` after a successful bind. Identical retries use the new credential and do not reapply policy; other bindings conflict. Transport failure never authorizes task start. Pods are destroyed on release; this does not add a recycling protocol.

For a bootstrap `secretKeyRef`, grant the controller ServiceAccount a namespace Role containing only `get` on the named Secret using `resourceNames`. The controller reads it through the uncached API reader. No cluster-wide Secret permission is added. Missing permission or credentials blocks task start. Keep the controller-to-sidecar path private and restricted by NetworkPolicy, as for the task executor. The current internal HTTP transport does not provide TLS confidentiality.

## Pool-mode authentication

Pool mode requires a nonempty token and a bound claim for protected policy and credential-vault API access. Health probes remain unauthenticated.

The claim binding is process-local. A pool process restart returns to unclaimed, API-denied state, rather than making the old claim token valid. Deploy only with non-restarting, delete-on-release pods. Durable recycled-pod claims, live-cluster isolation and restart acceptance are not established by unit tests.
