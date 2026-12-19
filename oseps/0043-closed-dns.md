---
title: Optional Closed DNS Mode for Egress Policies
authors:
  - "@Hazenix"
creation-date: 2026-12-02
last-updated: 2026-12-18
status: draft
---

# OSEP-0043: Optional Closed DNS Mode for Egress Policies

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

Add an opt-in `networkPolicy.dnsMode: closed` for default-deny sandboxes using the sidecar `dns+nft` enforcement mode and transparent MITM. The DNS proxy answers allowed wildcard A/AAAA questions locally with synthetic addresses, so a guest can no longer transmit arbitrary labels upstream by making DNS queries alone. A connection to a synthetic address is routed only after the transparent proxy checks the real hostname against the same effective policy and resolves it through the configured upstream resolver. The default `forward` mode keeps its current behavior.

This proposal addresses [#2867](https://github.com/opensandbox-group/OpenSandbox/issues/2867). It is split from the implementation in [#3264](https://github.com/opensandbox-group/OpenSandbox/pull/3264) so the guarantee and supported scope can be reviewed before implementation.

## Motivation

Today, `dns+nft` denies a forbidden name locally, but forwards an allowed name exactly as the guest wrote it. With an allow rule such as `*.example.com`, a guest can place arbitrary data in the leftmost labels and send DNS questions to the zone's authoritative servers even when no application connection succeeds. Issue #2867 includes a packet capture of this behavior, including A, AAAA, and TXT queries.

The existing FQDN policy in [OSEP-0001](0001-fqdn-based-egress-control.md) was designed for destination control; it does not distinguish an exact allowed name from the free-form labels admitted by a wildcard. An optional mode makes the narrower DNS guarantee available without changing existing policies.

### Goals

1. Stop guest-originated DNS questions for wildcard-only matches from reaching an upstream resolver.
2. Preserve exact-name allows and the existing first-match effective policy, including operator overlays and deny precedence.
3. Keep synthetic-address connections useful for HTTP and HTTPS while checking the hostname before sidecar resolution and dialing.
4. Fail closed when the hostname, policy, resolver, address grant, or transparent proxy cannot be trusted.
5. Preserve IPv4/IPv6 connection availability when one resolved address is unreachable.
6. Leave existing `forward` policies and SDK clients compatible.

### Non-Goals

- Blocking DNS-over-HTTPS or other data sent through a destination already allowed by policy. The guarantee is **no upstream leak through guest DNS queries handled by the DNS proxy**; an allowed application connection can still disclose its hostname during policy-checked resolution.
- Enforcing closed DNS in Fast Sandbox, pool allocations, `dns`-only mode, or without transparent MITM in the first phase.
- Providing a general-purpose DNS firewall or interpreting arbitrary DNS record types.
- Protecting against a guest that obtains the sidecar's management credential or can rewrite the sidecar's policy. The management API and token are part of the trusted local plane.

## Requirements

| ID | Requirement |
|---|---|
| R1 | `dnsMode` is optional. Omitted or `forward` keeps current behavior; unknown values are rejected. `closed` requires `defaultAction: deny`, sidecar `dns+nft`, and transparent MITM, and rejects `OPENSANDBOX_EGRESS_NAMESERVER_EXEMPT`. Unsupported creates and policy replacements are rejected before they become active. |
| R2 | DNS and synthetic-connection admission use the same effective first-match domain decision, including operator denies. An exact allow remains exact; `*.example.com` does not allow `example.com`. |
| R3 | In `closed`, an allowed wildcard-only A or AAAA question receives a short-lived local synthetic answer and causes no upstream exchange. Denied names remain local. Other question types/classes and multi-question messages are refused. |
| R4 | An exact allowed A/AAAA name may be forwarded, but the proxy builds a fresh canonical single-question upstream message. Guest-supplied additional records, EDNS options, or extra questions never cross that boundary. When the guest query sets the EDNS DNSSEC OK (DO) bit, the fresh OPT record preserves DO while dropping guest-supplied options, so a validating guest still receives RRSIG records. Synthetic wildcard answers are unsigned and documented as such. |
| R5 | A synthetic HTTP request is admitted by a valid Host or HTTP/2 authority; a synthetic TLS connection requires valid SNI. HTTPS Host/authority must match the admitted SNI. Missing, conflicting, or denied identity fails closed. Wire-level Host and SNI are preserved. |
| R6 | The transparent proxy asks a private sidecar resolver to recheck the hostname before upstream lookup or dial. The resolver uses the configured upstream DNS path, rechecks policy after resolution, and installs candidate addresses in nft before probing or returning one. Failure never falls back to an unverified direct dial. |
| R7 | For a direct upstream dial, the private resolver considers both A and AAAA candidates. It checks TCP reachability at the requested destination port within one bounded request budget, reserves time for later candidates, and selects a reachable address; if none can be confirmed it fails closed. A chained CONNECT gateway retains hostname resolution at the gateway. |
| R8 | A change or removal of the policy preserves `dnsMode` where appropriate and cannot leave a stale synthetic path with broader admission than the active effective policy. The transparent proxy checks the active mode before treating a reserved marker address as synthetic, so a real destination at that address remains usable in `forward`. |
| R9 | The private resolver is available only on a mitmproxy-owned Unix socket, not on the guest-reachable management listener. The sidecar's authenticated management plane and secret token remain outside guest control. |
| R10 | DNS and connection telemetry uses bounded-cardinality reason codes and does not log guest-controlled names as metric labels or reveal secrets. |

## Proposal

```text
guest DNS question
  -> effective name policy
  -> exact allow: sanitized A/AAAA upstream query
  -> wildcard-only allow: local synthetic A/AAAA answer
  -> deny or unsupported query: local denial

guest connection to synthetic address
  -> transparent proxy validates Host or SNI
  -> private resolver repeats the same effective name-policy check
  -> configured upstream DNS resolves A and AAAA
  -> nft grant and bounded destination-port reachability check
  -> proxy dials the selected real address with original Host/SNI
```

The synthetic address is a routing marker, never a real destination. It is not returned by the private resolver. Every new HTTP request on a keepalive client connection is checked again, and its checked address determines the upstream connection selected by mitmproxy. A TLS connection keeps its admitted SNI as the authority for requests on that connection.

### Notes/Constraints/Caveats

- The guarantee covers DNS questions intercepted by the sidecar's port-53 redirect. A guest-controlled `/etc/resolv.conf` does not bypass that redirect. `OPENSANDBOX_EGRESS_NAMESERVER_EXEMPT` would exempt destinations for every process in the shared network namespace, including the guest, so closed mode rejects that configuration. An allowed application channel, including DoH to an allowed host, remains outside this guarantee.
- In a shared network namespace, the guest can reach some local sidecar surfaces. The guarantee assumes that policy-changing endpoints remain authenticated and their token is not exposed to the guest.
- Sidecar DNS resolution after a synthetic connection is intentional and happens only after the name-policy check. A DNS question alone cannot trigger that lookup for a wildcard-only name.
- Synthetic wildcard A/AAAA answers are unsigned (no RRSIG). A DNSSEC-validating guest that sets DO receives the synthetic answer as an unsigned local response and may reject it if it requires signed answers; exact-name queries preserve DO upstream so DNSSEC validation continues to work there.
- `closed` is opt-in. Operators should keep wildcard rules narrow, especially for multi-tenant domains.

### Risks and Mitigations

- **Extra connections and latency:** reachability checks open and close TCP connections to candidate addresses. They use the requested port and a shared deadline; the first confirmed candidate wins. This costs at least one additional TCP handshake and may be visible to the destination. The resolver does not send application data during a probe.
- **Broader temporary IP grants:** candidates must be granted before the sidecar can probe them through nft. Grants retain the normal bounded DNS lease and remain tied to the checked domain; no candidate is returned to the guest. Tests cover policy revocation and grant failure.
- **Address rotation:** a candidate can fail between probe and the actual dial. This is an ordinary network race; the connection fails closed. Reachability checks do not claim to validate TLS or application health.
- **Hostname confusion:** mixed Host/authority/SNI, direct synthetic-IP requests without a valid name, and reuse of a connected upstream for a different checked address are rejected or routed to a new upstream connection.

## Design Details

`NetworkPolicy` gains the optional enum `dnsMode: forward | closed`, exposed by lifecycle and egress OpenAPI schemas and SDKs. The server checks the configured enforcement mode before creating a sandbox. The egress sidecar repeats that validation at startup and on policy replacement, including rejection of destination-exempt DNS, so a server-side validation gap cannot silently enable a partial mode.

The DNS proxy classifies each canonical hostname using the compiled effective policy. Its wildcard result is meaningful only for the first matching allow rule; a preceding exact or wildcard deny wins. For a wildcard-only allow, it returns reserved synthetic IPv4 and IPv6 addresses with a short TTL and never forwards the guest packet. For an exact allow or a required infrastructure exception, it constructs a new A/AAAA query containing only the approved name and question type, plus a fresh OPT record that preserves the guest's DO bit while dropping guest-supplied EDNS options and additional records. The original question may be copied back into the reply for client compatibility.

The private `/dns/_resolve` request carries a canonical hostname and destination TCP port. The sidecar checks the active mode and returns a `forward` marker without rewriting the connection when the mode is not `closed`; this preserves real destinations at the reserved marker addresses. In `closed`, it rejects malformed input and unsupported ports, checks the active effective policy, resolves both families through configured upstreams, then checks the policy again. For direct dialing it installs candidate leases through the existing nft policy path, attempts bounded TCP connections to the requested port, and returns one confirmed address. The mitmproxy addon uses that address as its transport target while preserving the HTTP Host or TLS SNI. If an upstream CONNECT gateway is configured, the gateway owns destination resolution, so the private resolver returns the checked hostname instead of probing direct addresses.

The private socket is separate from the guest-facing management API and bounded by socket-directory permissions. No public API exposes candidate IPs. Policy updates invalidate learned leases through existing nft reconciliation.

## Test Plan

- Go policy tests: exact/wildcard/deny precedence, operator overlay parity, mode validation (including destination-exempt DNS rejection), and update preservation.
- Go DNS tests: no upstream wildcard exchange, refused TXT/multi-question/class variants, sanitized exact forwarding with EDNS DO preserved and guest options stripped, unsigned synthetic A/AAAA answers, and unchanged `forward` behavior.
- Go private resolver tests: policy denial before/after DNS resolution, nft failure, A unreachable with AAAA reachable, candidate timeout, invalid port, and gateway-owned resolution.
- Addon tests: forward-mode reserved-address preservation and Host/SNI mismatch denial. Real mitmdump tests: synthetic HTTP and TLS routing, keepalive requests to two hosts on one client connection, and no unverified direct fallback.
- Linux `dns+nft` integration: packet capture confirms no guest DNS wildcard question leaves the sidecar; direct-IP and denied-name paths remain blocked. CI runs on Linux because nft is unavailable on macOS.
- Server and SDK tests: schema validation, unsupported-runtime errors, and `dnsMode` round trips across the supported SDKs.

## Drawbacks

Transparent MITM is required, and DNS-only clients cannot obtain a real address for wildcard-only names. Destination-port probes add a connection and can increase latency on unreachable addresses. The private resolver and SDK surface add maintenance cost across languages.

## Alternatives

- **Keep forwarding wildcard DNS:** preserves compatibility but leaves the channel in #2867 open.
- **Reject wildcard rules entirely:** closes the channel but breaks legitimate CDN and service-discovery use cases.
- **Return real addresses directly in DNS:** leaks guest-chosen wildcard names upstream before an application connection and does not meet the goal.
- **Have mitmproxy resolve the hostname a second time:** can loop through the intercepted DNS proxy and may produce addresses outside the installed nft grant.
- **Use only the first A/AAAA result:** avoids extra handshakes but loses availability when that address is unreachable and another family works.

## Infrastructure Needed

No new service or dependency. The design uses the existing sidecar DNS proxy, nft dynamic allow sets, transparent mitmproxy, and private Unix socket.

## Upgrade & Migration Strategy

Existing policies remain in `forward` mode and keep their wire behavior. Operators opt in by setting `dnsMode: closed` with a default-deny policy on a supported sidecar runtime. Unsupported combinations return a clear validation error. Removing `dnsMode` restores forwarding behavior; rolling back the feature requires removing `closed` from policies before deploying a version that does not recognize the enum.
