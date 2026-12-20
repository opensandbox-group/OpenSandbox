---
title: Per-sandbox Pod annotations for BatchSandbox
authors:
  - "@teavamc"
creation-date: 2026-12-18
last-updated: 2026-12-20
status: draft
---

# OSEP-0049: Per-sandbox Pod annotations for BatchSandbox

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

Let callers set approved Pod annotations when they create an image-based, non-pooled BatchSandbox. The server checks each key and value against an operator policy for the authenticated tenant and copies the approved map into the Pod template with the original spelling.

## Motivation

In [#3921](https://github.com/opensandbox-group/OpenSandbox/issues/3921), a network plugin reads a specific Pod annotation to select the source network address translation (SNAT) configuration. A Pod can start successfully and still have no outbound connectivity if the annotation is missing. Tenants need different values, so one static template cannot express the request.

Today the [create request model](../server/opensandbox_server/api/schema.py) silently drops an unknown `podAnnotations` field. The [extension mapping](../server/opensandbox_server/extensions/codec.py) introduced in [#772](https://github.com/opensandbox-group/OpenSandbox/pull/772) turns `opensandbox.extensions.required-key` into `opensandbox.io/extensions.required-key`. A plugin looking for `your.company.com/required-key` cannot use that key.

### Goals

- Preserve the exact annotation key and string value on the Pod at creation.
- Let operators restrict which network selections each tenant can request.
- Keep existing templates, extensions and requests without custom annotations working unchanged.

### Non-Goals

- Editing running Pods, changing pool allocation, or selecting a network for a pre-created Pod.
- Adding a general Pod patch API, modifying the CRD or configuring the cluster network plugin.
- Supporting snapshot restores, other workload providers or additional runtimes in the first release.

## Requirements

The server must authorize the entire map before creating PVCs, Secrets or a BatchSandbox. It must reject a request that it cannot honor. Callers must be able to omit the field on every runtime. The default policy denies all custom annotations.

## Proposal

Add an optional `podAnnotations` string-to-string map to `CreateSandboxRequest` in the [lifecycle API](../specs/sandbox-lifecycle.yml). For example, a caller in tenant `alpha` submits this request to `POST /sandboxes`.

```json
{
  "image": { "uri": "ubuntu:24.04" },
  "timeout": 600,
  "resourceLimits": { "cpu": "1", "memory": "2Gi" },
  "entrypoint": ["tail", "-f", "/dev/null"],
  "podAnnotations": { "your.company.com/required-key": "per-sandbox-value" }
}
```

With operator approval for this key and value, the relevant part of the BatchSandbox becomes

```yaml
spec:
  template:
    metadata:
      annotations:
        your.company.com/required-key: per-sandbox-value
```

The [controller](../kubernetes/internal/controller/batchsandbox_controller.go) builds the Pod with [GetPodFromTemplate](../kubernetes/internal/utils/pod.go), which copies template annotations. Keep the caller's map out of the top-level BatchSandbox annotations, labels and response extensions. This proposal adds no response field.

### Notes/Constraints/Caveats

Omitting the field or sending `{}` preserves existing behavior. A non-empty map requires an image-based Kubernetes BatchSandbox. Reject both an explicit `extensions.poolRef` (including automatic selection) and a pool specified by the operator template. The controller applies shard patches after copying the template, so initially reject templates with non-empty `spec.shardPatches` when the caller supplies annotations.

The guarantee covers what OpenSandbox submits to Kubernetes. Cluster admission may still change or reject a Pod. The server cannot infer network reachability from a successful create response.

### Risks and Mitigations

Each rule is a cluster-level trust decision. The kubelet, admission webhooks and controllers can act on annotations, including keys under third-party domains. Before granting a rule, identify which components read the key and what each permitted value does. Do not grant control over security profiles, sidecar injection, scheduling or eviction unless you intend to delegate that specific capability to the tenant. Reserving Kubernetes domains alone cannot enforce this boundary.

A network annotation can select a resource owned by another tenant. Require exact key and value matches scoped to the authenticated tenant. Callers can combine entries from multiple rules, so review their combined effects and use admission policy for constraints that depend on other fields.

Annotations are visible to readers of the Pod and BatchSandbox template. Do not put secrets in them. Omit values from validation errors and diagnostic logs.

## Design Details

### Operator policy

Use a list of rules in server configuration. Each rule names one qualified key and the values an operator permits. The following TOML illustrates the proposed configuration for a multi-tenant server.

```toml
[[kubernetes.pod_annotation_rules]]
tenant = "alpha"
key = "your.company.com/required-key"
values = ["per-sandbox-value", "second-approved-value"]

[[kubernetes.pod_annotation_rules]]
tenant = "beta"
key = "your.company.com/required-key"
values = ["beta-only"]
```

Each server replica loads and validates the rules once at startup. Changes require a restart. An absent or empty list disables the feature. Reject duplicate rules for the same scope and key, empty value lists and wildcard selectors at startup.

In multi-tenant mode require a tenant on every rule and resolve it from the authenticated request context. Reject requests without a resolved tenant. Never use a tenant name supplied in sandbox metadata. Single-tenant deployments omit the tenant selector.

Require a DNS-qualified Kubernetes annotation key. Reserve `opensandbox.io`, `kubernetes.io`, `k8s.io` and their subdomains even if listed by mistake. Validate configured keys at startup and compare incoming keys and values exactly, without normalization or prefix matching.

### Request handling

1. Return HTTP 400 and `SANDBOX::INVALID_PARAMETER` for malformed maps, syntactically invalid keys, non-string values or unsupported create modes. Check both pool sources and shard patches during [BatchSandbox preflight](../server/opensandbox_server/services/k8s/batchsandbox_provider.py).
2. Return HTTP 403 for a non-empty map if the required tenant context is missing, a key uses a reserved domain or any entry lacks a matching rule. Reject the entire map. Extend the existing `POST /sandboxes` 403 response with `SANDBOX::POD_ANNOTATIONS_FORBIDDEN` so clients can distinguish a policy denial from `KUBERNETES::QUOTA_EXCEEDED`. Return the same message for all denials, identifying only `podAnnotations` without revealing tenants, rules or values.
3. Keep the approved map separate from the shared [workload annotations](../server/opensandbox_server/services/k8s/kubernetes_service.py). Return HTTP 400 for collisions with template or generated keys, even for identical values. Before writing resources, sum the UTF-8 byte lengths of every key and value in the final Pod template's `metadata.annotations`, including template, generated and caller entries. Return HTTP 400 for totals above 256 KiB (262,144 bytes). Exclude JSON punctuation and escaping from the count.
4. Build a fresh annotation map for `spec.template.metadata.annotations`. Preserve the existing template and generated entries. Never mutate the shared map or cached template. Continue using the existing extension codec for extension keys.

### SDKs

Expose the optional map on image-based create calls in Python (sync and async), JavaScript, Kotlin/Java, Go and C#. Use each language's naming conventions and serialize the field as `podAnnotations`. Regenerate derived clients from the lifecycle spec. Preserve existing overloads and omit an unset map. Keep `metadata` and `extensions` independent. Document the minimum server version on release.

## Test Plan

- Reproduce the request above on the previous server and verify that the key disappears. With the feature enabled, capture the BatchSandbox create body and assert the exact key and value appear only in the Pod template. Repeat with and without an operator template.
- Send two successive requests with distinct allowed values and an unannotated third request. Check that the first two maps remain independent and the third inherits no caller annotations. Check that the legacy extension mapping and existing template keys survive.
- Check HTTP 400 for malformed keys and non-string values. Check the same HTTP 403 code and message for missing rules, missing tenant context in multi-tenant mode, reserved domains, cross-tenant values and a mixed allowed and denied map. Verify that a rule change takes effect only after restart.
- Reject collisions. Accept a merged map at 262,144 bytes and reject one extra byte in a key or value. Include multibyte values and existing template and generated annotations. Assert that every rejection leaves PVCs, Secrets and workloads untouched.
- Test both pool sources, shard patches, snapshot restore, Docker, Fast Sandbox and Agent Sandbox. Verify the normal path with an omitted or empty map on each runtime.
- Capture SDK requests for omitted and populated maps. Verify exact key spelling and string values on the wire.
- On Kind, inspect the resulting Pod and its owning BatchSandbox. Separately, ask the reporter to verify the intended outbound route in an environment with the relevant SNAT plugin.

## Drawbacks

Operators must maintain rule values as their networking configuration changes. A finite list cannot express dynamically generated values. The first version also excludes templates with unrelated shard patches.

## Alternatives

A fixed Pod template works when every sandbox shares the same settings. An operator-managed tenant default would work if the value never varies within a tenant. Confirm with the reporter whether a tenant can select multiple values before committing to a per-request field.

The existing extension channel renames keys. A new escape convention inside that channel would still need the same authorization rules and would make the accepted input harder to discover. A general Pod patch API would give callers control over unrelated workload settings.

## Infrastructure Needed

Use existing server configuration, lifecycle client generation and Kubernetes test infrastructure. A cluster with the reporter's networking plugin is needed only for the connectivity check.

## Upgrade & Migration Strategy

Configure rules and restart all server replicas on the new version before enabling callers. Older servers can accept the request and silently discard the field. Verify the resulting Pod annotation on a test sandbox, then enable the SDK option. When revoking a rule, replicas still running the old configuration can accept new requests until they restart. Existing workloads retain their annotations. Disable callers before rolling back the server.
