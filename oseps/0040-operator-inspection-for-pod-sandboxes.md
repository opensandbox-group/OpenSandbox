---
title: Operator-Owned TLS Inspection for Pod Sandboxes
authors:
  - "@yangjj-iso"
creation-date: 2026-12-01
last-updated: 2026-12-07
status: draft
---

# OSEP-0040: Operator-Owned TLS Inspection for Pod Sandboxes

## Summary

Give operators the option to enable credential-bound TLS interception for new Pod sandboxes and require inspection for a configured set of HTTPS destinations. This proposal extends [OSEP-0023](0023-credential-bound-tls-interception.md) Phase 4e and addresses [#3205](https://github.com/opensandbox-group/OpenSandbox/issues/3205). It requires review before changing the public Pod sandbox contract.

## Requirements

- The platform operator controls the mode, mandatory host selectors, static pass-through selectors and inspection addons. Kubernetes admission must protect the owning workloads, templates and configuration from sandbox callers.
- A mandatory connection either completes the required inspection or is denied. Full-traffic inspection deployments can keep their current sidecar mode while evaluating the new mode.
- The first release covers TCP HTTPS on port 443. Its release gate includes HTTP/1.1 and HTTP/2 for both credential-bound and inspection-only traffic.

## Configuration and admission

Use an operator-owned server deployment profile to select the mode and sidecar configuration for new Pod sandboxes. Inject the resulting configuration into the sidecar through protected workload settings. The current `all` behavior stays the default. A later server configuration schema can expose an operator opt-in after contract review. Sandbox request environment, extensions, Vault permissions and binding changes must have no authority over mandatory selection, the trust configuration or required addons.

Parse the forced-decrypt list once per sidecar process. Use OSEP-0023's canonical exact FQDN and leftmost wildcard grammar, existing selector intersection logic, bounded input and controlled Go-to-Python handoff. Both lists belong to one immutable configuration generation. Reject malformed selectors and every semantic intersection between forced-decrypt and static pass-through at startup. A forced selector may overlap a credential binding. Every binding/pass-through overlap still rejects the entire candidate Vault revision. Compare host languages, including IDNA normalization and wildcard membership, before installing a candidate.

Validate the effective mitmproxy configuration before publishing readiness. Reject native routing and bypass options (`allow_hosts`, `ignore_hosts`, and `tcp_hosts`), insecure upstream TLS, conflicting interception ports, and a chained proxy configuration without verified support for the transparent selection contract. Restrict option updates throughout the process generation. Treat a missing or stale configuration handoff, unavailable trust material, or a missing or failed required addon as startup failure. Treat egress profile mismatch as a provisioning failure. Deny traffic with a durable Pod network fence whenever enforcement or required-addon state becomes unknown. Establish that fence before the sandbox can send traffic and verify its survival across sidecar crashes and restarts before releasing the new mode.

## TLS and request decisions

Apply network policy and validate the fenced sandbox identity and original destination first. The original destination must establish port 443. Use normalized wire SNI for the remaining decision. Validate HTTP authority later during request admission.

| Condition | Action in the credential-bound Pod profile |
| --- | --- |
| Missing identity, unknown enforcement state or invalid destination identity | Deny |
| ECH hides the inner name, SNI is missing, or SNI is invalid, and mandatory selectors are configured | Deny unless a future trusted mechanism can prove the destination is outside the required selector set |
| Hidden or missing SNI with no mandatory selectors configured | Follow the existing OSEP-0023 behavior |
| Visible name matches a forced selector | Require a running inspection chain and a current decision snapshot. Register for decryption before opening the upstream path |
| Visible name matches a validated static pass-through selector | Pass through opaquely with network policy enforced |
| Snapshot is bootstrapping or unavailable | Deny other SNI-bearing traffic |
| Visible name matches the active credential-binding union | Register for decryption under the acknowledged revision |
| Visible name matches neither the forced list nor the active credential-binding union | Pass through opaquely |
| Required registration or upstream TLS validation fails | Deny without an opaque retry |

A force-selected connection stays decrypted across Vault mutations, including removal of the final binding. New requests use the current snapshot and credentials apply only after the scheme, authority, method and path checks. Force-selected traffic can be inspected with an authoritative empty Vault snapshot. Apply per-sandbox admission and connection budgets to all decrypted traffic. Reserve capacity or cap forced admissions independently if testing shows forced traffic can exhaust credential-bound admission capacity.

Required addons need a capability contract for each enabled protocol and content type. Installation, configuration acknowledgement and request disposition must be observable. Addons must receive the data required by their inspection policy before forwarding anything that policy could deny. Deny streamed or over-limit requests when the policy needs the full body. A required addon error, timeout or restart denies affected traffic. Apply existing redaction rules and emit bounded decision reasons without recording selectors, credentials or payloads.

For each admitted request or stream, require a disposition from the required inspection chain for the same configuration generation before forwarding the request to the origin. An acknowledgement that the addon loaded is sufficient for startup validation only. Test an addon that remains loaded but stops reporting dispositions.

HTTP/1.1 must admit each request on keep-alive connections against the current generation. HTTP/2 must admit each stream independently, validate `:authority` against the TLS connection's identity and isolate failures and credential state across concurrent streams. After a revision cutover, admitted requests and streams may drain within the OSEP-0023 limit. Reject new admissions against retired epochs, send GOAWAY with the highest already admitted stream ID where required, and close overdue connections. An inspection-only connection remains subject to the forced list when its binding is removed. Changing the operator configuration requires a fenced restart that closes old connections before new traffic is admitted.

## Test plan and release prerequisites

| Level | Required evidence |
| --- | --- |
| Unit and configuration | Exact/wildcard overlap, IDNA, invalid and oversized handoffs, empty versus missing configuration, all precedence rows, native option changes, server create or template override attempts, and mode/image mismatch |
| Linux sidecar image | Trusted TLS succeeds and the required addon sees forced-only and bound requests. Static and unbound traffic stays opaque. A controlled origin receives no denied requests. Cover missing SNI, ECH, streaming, required addon faults, admission exhaustion and failed upstream TLS |
| Protocol lifecycle | HTTP/1.1 reuse and concurrent HTTP/2 streams with empty Vault, add/revoke, GOAWAY, bounded drain, sidecar process loss, stale bootstrap and close/recreate. Verify cross-sandbox and cross-authority isolation |
| Kubernetes | Verify the fence before initial readiness and after child or sidecar restart. Check supported network plumbing, protected workload configuration, version skew, replacement and rollback using actual Pod sandboxes |

## Upgrade and migration

Pin compatible server, controller and egress image versions. Publish the additive operator mode after the configuration authority, network fence, addon contract and protocol gates pass. Keep existing workloads on their deployed mode. Pilot newly provisioned Pod sandboxes in an isolated deployment and verify network policy and audit coverage before expanding.

Inventory native pass-through options before opting in. Convert expressible hostname rules to typed selectors, resolve overlaps and confirm that mandatory-inspection clients expose observable SNI. Announce that general unbound HTTPS becomes opaque to HTTP addons. Workloads requiring broader visibility should stay on their current inspection profile. Recreate canary Pods with the prior profile for rollback and verify its policy, CA and addon behavior before restoring access. Keep the network fence closed wherever the rollback profile cannot provide the required inspection.

## Review decisions

Confirm the protected server and Kubernetes configuration surfaces, the network fence and restart behavior, the required-addon capability and fault contract, and capacity isolation between forced and credential-bound connections.
