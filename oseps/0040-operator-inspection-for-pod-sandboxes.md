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
- A request to a mandatory authority either completes the required inspection or is denied. Full-traffic inspection deployments can keep their current sidecar mode while evaluating the new mode.
- The first release covers managed HTTPS over TCP on port 443. Its release gate includes HTTP/1.1 and HTTP/2 for both credential-bound and inspection-only traffic. The operator must constrain HTTPS to the managed egress path and verify that unsupported routes, including QUIC on UDP port 443, are blocked for opted-in Pods.

## Configuration and admission

Use an operator-owned server deployment profile to select the mode and sidecar configuration for new Pod sandboxes. Inject the resulting configuration into the sidecar through protected workload settings. The current `all` behavior stays the default. A later server configuration schema can expose an operator opt-in after contract review. Sandbox request environment, extensions, Vault permissions and binding changes must have no authority over mandatory selection, the trust configuration or required addons.

Parse the forced-decrypt list once per sidecar process. Use OSEP-0023's canonical exact FQDN and leftmost wildcard grammar, bounded input and controlled Go-to-Python handoff. Both lists belong to one immutable configuration generation. Reject malformed selectors and reject a configuration that combines mandatory selectors with any static pass-through selector. A forced selector may overlap a credential binding. In a profile with an empty mandatory list, every binding/pass-through overlap still rejects the entire candidate Vault revision. Compare host languages, including IDNA normalization and wildcard membership, before installing a candidate.

Validate the effective mitmproxy configuration before publishing readiness. Reject native routing and bypass options (`allow_hosts`, `ignore_hosts`, and `tcp_hosts`), insecure upstream TLS, conflicting interception ports, and a chained proxy configuration without verified support for the transparent selection contract. Restrict option updates throughout the process generation. Treat a missing or stale configuration handoff, unavailable trust material, or a missing or failed required addon as startup failure. Treat egress profile mismatch as a provisioning failure. Deny traffic with a durable Pod network fence whenever enforcement or required-addon state becomes unknown. Establish that fence before the sandbox can send traffic and verify its survival across sidecar crashes and restarts before releasing the new mode.

## TLS and request decisions

Apply network policy and validate the fenced sandbox identity and original destination first. The original destination must establish port 443. Use normalized wire SNI to establish the TLS connection identity. When mandatory selectors are configured, terminate every eligible TLS connection on this managed path so HTTP authority can be verified before forwarding. [OSEP-0023 explains the limit of opaque TLS](0023-credential-bound-tls-interception.md#sni-ech-and-destination-identity). The admission decision must work even when several authorities are served by one origin or certificate.

| Condition | Action in the credential-bound Pod profile |
| --- | --- |
| Missing identity, unknown enforcement state or invalid destination identity | Deny |
| Mandatory selectors are configured and ECH hides the inner name, SNI is missing or invalid, or the connection cannot be terminated under a verified identity | Deny |
| Hidden or missing SNI with no mandatory selectors configured | Follow the existing OSEP-0023 behavior |
| The mandatory list is empty and the visible name matches a validated static pass-through selector | Pass through opaquely with network policy enforced |
| Snapshot is bootstrapping or unavailable | Deny other SNI-bearing traffic |
| Mandatory selectors are configured and the visible name is valid | Register for decryption under the acknowledged revision. Apply mandatory inspection to requests whose verified authority matches a forced selector |
| The mandatory list is empty and the visible name matches the active credential-binding union | Register for decryption under the acknowledged revision |
| The mandatory list is empty and the visible name falls outside the active credential-binding union | Pass through opaquely with network policy enforced |
| Required registration or upstream TLS validation fails | Deny without an opaque retry |

In the mandatory profile, every HTTP/1.1 request and HTTP/2 stream must present a canonical authority host equal to the connection's canonical SNI, with the effective port 443 and a matching verified upstream destination. Reject mismatches before opening an origin request, including when the upstream certificate covers both names. Forward only to the destination validated during admission. Deny unsupported application protocols and any tunnel or upgrade whose subsequent traffic cannot be checked against the same authority and inspection rules.

A force-selected connection stays decrypted across Vault mutations, including removal of the final binding. New requests use the current snapshot and credentials apply only after the scheme, authority, method and path checks. Force-selected traffic can be inspected with an authoritative empty Vault snapshot. Apply per-sandbox admission and connection budgets to all decrypted traffic. Reserve capacity or cap forced admissions independently if testing shows forced traffic can exhaust credential-bound admission capacity.

Required addons need a capability contract for each enabled protocol and content type. Installation, configuration acknowledgement and request disposition must be observable. Addons must receive the data required by their inspection policy before forwarding anything that policy could deny. Deny streamed or over-limit requests when the policy needs the full body. A required addon error, timeout or restart denies affected traffic. Apply existing redaction rules and emit bounded decision reasons without recording selectors, credentials or payloads.

When inspection is required, each admitted request or stream must receive a disposition from the required inspection chain for the same configuration generation before forwarding to the origin. An acknowledgement that the addon loaded is sufficient for startup validation only. Test an addon that remains loaded but stops reporting dispositions.

HTTP/1.1 must admit each request on keep-alive connections against the current generation. HTTP/2 must admit each stream independently, validate `:authority` against the TLS connection's identity and isolate failures and credential state across concurrent streams. After a revision cutover, admitted requests and streams may drain within the OSEP-0023 limit. Reject new admissions against retired epochs, send GOAWAY with the highest already admitted stream ID where required, and close overdue connections. An inspection-only connection remains subject to the forced list when its binding is removed. Changing the operator configuration requires a fenced restart that closes old connections before new traffic is admitted.

## Test plan and release prerequisites

| Level | Required evidence |
| --- | --- |
| Unit and configuration | Reject any combination of mandatory and static pass-through selectors. Cover exact/wildcard overlap for bindings, IDNA, invalid and oversized handoffs, empty versus missing configuration, all precedence rows, native option changes, server create or template override attempts, and mode/image mismatch |
| Linux sidecar image | Trusted TLS succeeds and the required addon sees forced-only and bound requests. Verify authority checks on unselected connections in the mandatory profile and opaque static or unbound traffic with an empty mandatory list. A controlled origin receives no denied requests. Cover missing SNI, ECH, unsupported tunnels, streaming, required addon faults, admission exhaustion and failed upstream TLS |
| Protocol lifecycle | Verify shared-origin isolation with distinct authorities and a shared certificate. An authority mismatch must reach neither the origin nor the credential resolver. Verify that a valid mandatory request reaches the origin only after the required addon disposition. Cover HTTP/1.1 reuse, concurrent HTTP/2 streams with empty Vault, add/revoke, GOAWAY, bounded drain and sidecar restart |
| Kubernetes | Verify the fence before initial readiness and after child or sidecar restart. Verify that the approved TCP path is enforced and that unsupported routes, including UDP port 443, are blocked. Check protected workload configuration, version skew, replacement and rollback using actual Pod sandboxes |

## Upgrade and migration

Pin compatible server, controller and egress image versions. Publish the additive operator mode after the configuration authority, network fence, addon contract and protocol gates pass. Keep existing workloads on their deployed mode. Gate readiness on enforcement of the managed egress path for the mandatory profile. Pilot newly provisioned Pod sandboxes in an isolated deployment and verify network policy and audit coverage before expanding.

Inventory static pass-through requirements before opting in. Use separate Pod profiles for workloads that require opaque pass-through and workloads that require mandatory inspection. Confirm that clients on the mandatory profile expose observable SNI, trust the operator CA, and support the managed HTTP protocols. Size the TLS handling budget for all permitted TCP/443 traffic in that profile. Recreate canary Pods with the prior profile for rollback and verify its policy, CA and addon behavior before restoring access. Keep the network fence closed wherever the rollback profile cannot provide the required inspection.

## Review decisions

Confirm the protected server and Kubernetes configuration surfaces, the network fence and restart behavior, the required-addon capability and fault contract, and the cost of terminating all managed TLS in the mandatory profile.
