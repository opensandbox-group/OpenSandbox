# Copyright 2026 The OpenSandbox Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# OpenSandbox egress mesh-compat policy verdict addon.
#
# Loaded by the egress mitmproxy launcher (after system.py, like doh_block.py)
# whenever OPENSANDBOX_EGRESS_MESH_COMPAT is enabled.
#
# Why in-process: under mesh compat the mesh's outbound REDIRECT rewrites
# mitmproxy's upstream dials to 127.0.0.1:<mesh outbound port> before the
# egress nft filter chain runs, and the filter's unconditional mesh accept
# passes that rewritten tuple ahead of the policy deny / default-deny rules —
# so a workload dial to a policy-denied IP on an intercepted port (80/443)
# would complete through the MITM leg without ever meeting a deny verdict.
# The mitm upstream dial is the one point that still knows the ORIGINAL
# destination, so the sandbox egress policy verdict is enforced here for every
# intercepted flow. Non-intercepted TCP deliberately stays with the mesh's
# destination authority (REGISTRY_ONLY/ServiceEntries) — see
# docs/architecture/network/egress.md, Service Mesh Compatibility.
#
# Policy source parity with the Go side: the initial policy comes from
# OPENSANDBOX_EGRESS_RULES (the same env the egress loads at startup), and a
# background poller refreshes the authenticated effective-policy view from
# GET /policy?effective=1 on the local policy API (header
# OPENSANDBOX-EGRESS-AUTH: $OPENSANDBOX_EGRESS_TOKEN) about every 30s so
# runtime POST/PATCH updates AND the operator overlay (deny.always /
# allow.always / the reachable.ports.cap port floor, response field
# "overlays") apply to MITM legs too. Fetch or parse failures keep the
# last-known policy (fail closed to last-known). The env seed carries no
# overlay; the first refresh (issued as soon as the proxy is running)
# converges it with the server's effective view.
#
# Verdict semantics mirror pkg/policy: the original destination is matched by
# IP literal (EvaluateIP plus the nft port-scoped precedence: any matching
# deny — port-scoped or plain — wins over any allow) and by SNI / HTTP Host
# name (Evaluate: first matching domain rule wins; overlay rules are merged
# ahead of user rules exactly like MergeAlwaysOverlay, so deny.always wins
# over any allow). The reachable-ports floor denies first, unconditionally.
# Any deny verdict refuses the dial; with no match at all the policy's
# defaultAction decides (deny → refuse, allow → pass).
#
# Domain-allow binding parity with the DNS-learned nft leases: a verdict that
# is only allowed by a domain rule must prove the ORIGINAL destination IP is
# one the egress DNS proxy (127.0.0.1:15353) currently resolves that domain
# to — otherwise a dial to an arbitrary IP with a spoofed SNI/Host would be
# admitted. Resolution failure fails closed (deny). IP-literal and port
# rules, and defaultAction allows, are unaffected.

from __future__ import annotations

import ipaddress
import json
import os
import socket
import struct
import threading
import time
import urllib.request

from mitmproxy import ctx

MESH_COMPAT_ENV = "OPENSANDBOX_EGRESS_MESH_COMPAT"
RULES_ENV = "OPENSANDBOX_EGRESS_RULES"
TOKEN_ENV = "OPENSANDBOX_EGRESS_TOKEN"
HTTP_ADDR_ENV = "OPENSANDBOX_EGRESS_HTTP_ADDR"

# Parity with the Go-side constants.EgressAuthTokenHeader.
AUTH_HEADER = "OPENSANDBOX-EGRESS-AUTH"

# Parity with the Go-side constants (DefaultEgressServerAddr ":18080").
DEFAULT_POLICY_PORT = 18080

# Every addon log line starts with this prefix; the Go-side mitmdump output
# relay (pkg/mitmproxy forwardMitmdumpOutput) recognizes it and forwards the
# line to the egress logger at warn level instead of discarding it.
LOG_PREFIX = "mesh-compat policy verdict: "

POLL_INTERVAL_SECONDS = 30.0
FETCH_TIMEOUT_SECONDS = 5.0

# The egress DNS proxy (pkg/dnsproxy, default listen 127.0.0.1:15353) is the
# source of truth for domain→IP bindings: it is what feeds the DNS-learned
# nft leases outside mesh compat. Module-level so tests can point it at a
# stub server.
_DNS_PROXY_HOST = "127.0.0.1"
_DNS_PROXY_PORT = 15353
_DNS_TIMEOUT_SECONDS = 3.0
_DNS_TYPE_A = 1
_DNS_TYPE_AAAA = 28
# Short TTL-respecting cache bounds for domain-allow bindings.
_DNS_TTL_MIN_SECONDS = 1.0
_DNS_TTL_MAX_SECONDS = 30.0
_MAX_DNS_CACHE = 1024
# Hard bound on the GET /policy response we are willing to parse; a policy of
# DefaultMaxEgressRules IP rules serializes far below this.
MAX_RESPONSE_BYTES = 16 * 1024 * 1024

ACTION_ALLOW = "allow"
ACTION_DENY = "deny"

# Parity with the Go-side policy.maxPortsPerRule.
_MAX_PORTS_PER_RULE = 256

# Parity with the Go-side constants.IsTruthy.
_TRUTHY = {"1", "true", "yes", "y", "on"}

# Host names recorded from HTTP request headers, keyed by client connection
# id, so the server_connect verdict for plain-HTTP flows (no SNI) can still
# match domain rules the way the DNS-learned nft leases would have.
_MAX_TRACKED_CLIENTS = 4096


class _Rule:
    """One normalized egress rule. network is None for port-only rules
    (empty target: the rule scopes by port across all destinations)."""

    __slots__ = ("action", "network", "ports")

    def __init__(self, action: str, network, ports: frozenset[int] | None) -> None:
        self.action = action
        self.network = network
        self.ports = ports


class _DomainRule:
    __slots__ = ("action", "pattern")

    def __init__(self, action: str, pattern: str) -> None:
        self.action = action
        self.pattern = pattern


class _Policy:
    """The effective policy enforced at the dial: overlay rules merged ahead
    of user rules (MergeAlwaysOverlay parity) plus the reachable-ports floor
    as unconditional deny port intervals."""

    __slots__ = ("default_action", "ip_rules", "domain_rules", "port_floor")

    def __init__(
        self,
        default_action: str,
        ip_rules: list[_Rule],
        domain_rules: list[_DomainRule],
        port_floor: tuple[tuple[int, int], ...] = (),
    ) -> None:
        self.default_action = default_action
        self.ip_rules = ip_rules
        self.domain_rules = domain_rules
        self.port_floor = port_floor

    def rule_count(self) -> int:
        return len(self.ip_rules) + len(self.domain_rules) + len(self.port_floor)


class _Overlays:
    """The operator overlay sets from GET /policy?effective=1: deny.always,
    allow.always, and reachable.ports.cap's complement as deny intervals."""

    __slots__ = ("deny_ip", "deny_domain", "allow_ip", "allow_domain", "port_floor")

    def __init__(
        self,
        deny_ip: list[_Rule] | None = None,
        deny_domain: list[_DomainRule] | None = None,
        allow_ip: list[_Rule] | None = None,
        allow_domain: list[_DomainRule] | None = None,
        port_floor: tuple[tuple[int, int], ...] = (),
    ) -> None:
        self.deny_ip = deny_ip or []
        self.deny_domain = deny_domain or []
        self.allow_ip = allow_ip or []
        self.allow_domain = allow_domain or []
        self.port_floor = port_floor


def _default_deny_policy() -> _Policy:
    return _Policy(ACTION_DENY, [], [])


_enabled = False
_policy: _Policy = _default_deny_policy()
_client_hosts: dict[str, str] = {}
# Domain-allow binding cache: (name, ip family) -> (monotonic expiry, ips).
_dns_cache: dict[tuple[str, int], tuple[float, frozenset]] = {}
_poll_thread: threading.Thread | None = None
_poll_stop = threading.Event()
_last_refresh_ok = True  # suppress repeated refresh-failure log lines


def _is_truthy(name: str) -> bool:
    return os.environ.get(name, "").strip().lower() in _TRUTHY


def _normalize_action(raw: object) -> str:
    """Parity with normalizePolicy: empty action defaults to deny, anything
    other than allow/deny rejects the whole policy."""
    action = str(raw or "").strip().lower()
    if action == "":
        return ACTION_DENY
    if action not in (ACTION_ALLOW, ACTION_DENY):
        raise ValueError(f"unsupported action {action!r}")
    return action


def _normalize_ports(raw: object) -> frozenset[int] | None:
    """Parity with normalizePorts: 1-65535, no duplicates, bounded size."""
    if raw is None:
        return None
    if not isinstance(raw, list):
        raise ValueError("ports must be a list")
    if not raw:
        return None
    if len(raw) > _MAX_PORTS_PER_RULE:
        raise ValueError(f"too many ports ({len(raw)}), max {_MAX_PORTS_PER_RULE} per rule")
    ports: set[int] = set()
    for value in raw:
        if isinstance(value, bool) or not isinstance(value, int):
            raise ValueError(f"invalid port {value!r}")
        if value < 1 or value > 65535:
            raise ValueError(f"port {value} out of range 1-65535")
        if value in ports:
            raise ValueError(f"duplicate port {value}")
        ports.add(value)
    return frozenset(ports)


def _normalize_name(raw: object) -> str:
    return str(raw or "").strip().lower().rstrip(".")


def _parse_rules(
    egress: object, expected_action: str | None = None
) -> tuple[list[_Rule], list[_DomainRule]]:
    """Parity with normalizePolicy over an already-decoded egress rule list.
    expected_action (overlay sets) rejects any rule whose action disagrees
    with the set it rides in (the caller then fails closed)."""
    if egress is None:
        egress = []
    if not isinstance(egress, list):
        raise ValueError("egress must be a list")

    ip_rules: list[_Rule] = []
    domain_rules: list[_DomainRule] = []
    for entry in egress:
        if not isinstance(entry, dict):
            raise ValueError("egress rule must be a JSON object")
        action = _normalize_action(entry.get("action"))
        if expected_action is not None and action != expected_action:
            raise ValueError(f"overlay rule action {action!r} does not match its {expected_action} set")
        ports = _normalize_ports(entry.get("ports"))
        target = str(entry.get("target") or "").strip()
        if target == "":
            if ports is None:
                raise ValueError("egress target cannot be empty")
            # No target: this rule scopes by port alone, across all destinations.
            ip_rules.append(_Rule(action, None, ports))
            continue
        try:
            addr = ipaddress.ip_address(target)
        except ValueError:
            addr = None
        if addr is not None:
            mapped = getattr(addr, "ipv4_mapped", None)
            if mapped is not None:
                addr = mapped  # parity with the Go side's Unmap
            ip_rules.append(_Rule(action, ipaddress.ip_network(addr), ports))
            continue
        try:
            network = ipaddress.ip_network(target, strict=False)
        except ValueError:
            network = None
        if network is not None:
            ip_rules.append(_Rule(action, network, ports))
            continue
        if ports is not None:
            raise ValueError(f"egress target {target!r}: ports are not supported for domain targets yet")
        domain_rules.append(_DomainRule(action, _normalize_name(target)))
    return ip_rules, domain_rules


def _parse_policy(obj: object) -> _Policy:
    """Parity with ParsePolicy/normalizePolicy over the already-decoded JSON
    object: None/{} is default deny; invalid entries reject the whole policy
    (the caller then fails closed)."""
    if obj is None:
        return _default_deny_policy()
    if not isinstance(obj, dict):
        raise ValueError("policy must be a JSON object")

    default_action = str(obj.get("defaultAction") or "").strip().lower()
    if default_action == "":
        default_action = ACTION_DENY
    if default_action not in (ACTION_ALLOW, ACTION_DENY):
        raise ValueError(f"unsupported defaultAction {default_action!r}")

    ip_rules, domain_rules = _parse_rules(obj.get("egress"))
    return _Policy(default_action, ip_rules, domain_rules)


def _parse_port_floor(raw: object) -> tuple[tuple[int, int], ...]:
    """Parses the overlays.portFloorDeny intervals (reachable.ports.cap's
    complement, lo/hi inclusive)."""
    if raw is None:
        return ()
    if not isinstance(raw, list):
        raise ValueError("portFloorDeny must be a list")
    out: list[tuple[int, int]] = []
    for entry in raw:
        if not isinstance(entry, dict):
            raise ValueError("portFloorDeny entry must be a JSON object")
        lo, hi = entry.get("lo"), entry.get("hi")
        for value in (lo, hi):
            if isinstance(value, bool) or not isinstance(value, int):
                raise ValueError(f"invalid portFloorDeny bound {value!r}")
        if not 1 <= lo <= hi <= 65535:
            raise ValueError(f"portFloorDeny range {lo}-{hi} out of 1-65535 or inverted")
        out.append((lo, hi))
    return tuple(out)


def _parse_overlays(obj: object) -> _Overlays:
    """Parses the GET /policy?effective=1 "overlays" field. Absent overlays
    (older policy API) mean an empty overlay; anything malformed rejects the
    whole refresh (the caller then fails closed to the last-known policy)."""
    if obj is None:
        return _Overlays()
    if not isinstance(obj, dict):
        raise ValueError("overlays must be a JSON object")
    deny_ip, deny_domain = _parse_rules(obj.get("alwaysDeny"), ACTION_DENY)
    allow_ip, allow_domain = _parse_rules(obj.get("alwaysAllow"), ACTION_ALLOW)
    return _Overlays(deny_ip, deny_domain, allow_ip, allow_domain, _parse_port_floor(obj.get("portFloorDeny")))


def _merge_overlays(user: _Policy, overlays: _Overlays) -> _Policy:
    """Parity with MergeAlwaysOverlay: overlay deny rules, then overlay allow
    rules, then user rules. Domain evaluation is first-match so deny.always
    wins over allow.always and any user rule; IP evaluation is any-deny-wins,
    which subsumes the same precedence. The port floor is enforced ahead of
    every rule as an unconditional deny."""
    return _Policy(
        user.default_action,
        list(overlays.deny_ip) + list(overlays.allow_ip) + user.ip_rules,
        list(overlays.deny_domain) + list(overlays.allow_domain) + user.domain_rules,
        overlays.port_floor,
    )


def _parse_policy_text(raw: str) -> _Policy:
    trimmed = raw.strip()
    if trimmed in ("", "null", "{}"):
        return _default_deny_policy()
    return _parse_policy(json.loads(trimmed))


def _matches_domain(name: str, pattern: str) -> bool:
    """Parity with EgressRule.matchesDomain: exact match, or "*.example.com"
    matching subdomains but not the apex."""
    if not pattern:
        return False
    if pattern == name:
        return True
    if pattern.startswith("*."):
        suffix = pattern[1:]  # ".example.com"
        return name.endswith(suffix) and name != pattern[2:]
    return False


def _addr_candidates(addr) -> list:
    candidates = [addr]
    mapped = getattr(addr, "ipv4_mapped", None)
    if mapped is not None:
        candidates.append(mapped)
    return candidates


def _evaluate_ip(policy: _Policy, addr, port: int) -> str | None:
    """IP/CIDR/port-only verdict for the dial. Mirrors EvaluateIP plus the
    nft port-scoped precedence contract (PortScopedRules): any matching deny
    — port-scoped or plain — wins over any allow. None = no rule matched."""
    candidates = _addr_candidates(addr) if addr is not None else []
    allowed = False
    for rule in policy.ip_rules:
        if rule.ports is not None and port not in rule.ports:
            continue
        if rule.network is None:
            # Port-only rule: applies to all destinations on those ports.
            matched = True
        else:
            matched = any(c in rule.network for c in candidates)
        if not matched:
            continue
        if rule.action == ACTION_DENY:
            return ACTION_DENY
        allowed = True
    return ACTION_ALLOW if allowed else None


def _evaluate_domain(policy: _Policy, name: str) -> str | None:
    """Domain verdict for an SNI/Host name. Mirrors NetworkPolicy.Evaluate:
    first matching domain rule wins. None = no rule matched."""
    if not name:
        return None
    for rule in policy.domain_rules:
        if _matches_domain(name, rule.pattern):
            return rule.action
    return None


def _verdict(policy: _Policy, addr, names: list[str], port: int) -> tuple[str, str, list[str]]:
    """Combined verdict for one upstream dial: the reachable-ports floor
    denies first, then a deny on any identity refuses (fail closed, like the
    nft chain where deny sets precede allow sets), an allow on any identity
    passes, no match falls to defaultAction.

    The third element lists the allowed domain names when (and only when) the
    allow rests solely on domain rules: the caller must then bind the dial
    address to one of them via the egress DNS proxy. It is empty for IP/port
    rule allows and defaultAction allows."""
    for lo, hi in policy.port_floor:
        if lo <= port <= hi:
            return ACTION_DENY, f"reachable-ports cap denies port {port}", []
    verdicts: list[tuple[str, str, str | None]] = []
    ip_verdict = _evaluate_ip(policy, addr, port)
    if ip_verdict is not None:
        verdicts.append((ip_verdict, f"ip rule for {addr}" if addr is not None else "port rule", None))
    for name in names:
        domain_verdict = _evaluate_domain(policy, name)
        if domain_verdict is not None:
            verdicts.append((domain_verdict, f"domain rule for {name}", name))
    for action, reason, _ in verdicts:
        if action == ACTION_DENY:
            return ACTION_DENY, reason, []
    for action, reason, name in verdicts:
        if action == ACTION_ALLOW:
            if name is None:
                return ACTION_ALLOW, reason, []
            return ACTION_ALLOW, reason, [
                n for a, _, n in verdicts if a == ACTION_ALLOW and n is not None
            ]
    return policy.default_action, "defaultAction (no matching rule)", []


def _policy_port() -> int:
    addr = os.environ.get(HTTP_ADDR_ENV, "").strip()
    if addr:
        _, _, raw_port = addr.rpartition(":")
        try:
            port = int(raw_port)
            if 1 <= port <= 65535:
                return port
        except ValueError:
            pass
    return DEFAULT_POLICY_PORT


def _policy_url() -> str:
    # ?effective=1 asks the policy API for the operator overlay sets alongside
    # the user policy; an older API ignores the parameter (empty overlay).
    return f"http://127.0.0.1:{_policy_port()}/policy?effective=1"


def _log_info(message: str) -> None:
    try:
        ctx.log.info(LOG_PREFIX + message)
    except Exception:
        pass


def _log_warn(message: str) -> None:
    try:
        ctx.log.warn(LOG_PREFIX + message)
    except Exception:
        pass


def _refresh_once() -> bool:
    """One GET /policy refresh. Any fetch/parse failure keeps the last-known
    policy (fail closed): a dead or restarting policy API must never widen
    enforcement at the MITM leg."""
    global _policy, _last_refresh_ok
    try:
        request = urllib.request.Request(_policy_url())
        token = os.environ.get(TOKEN_ENV, "").strip()
        if token:
            request.add_header(AUTH_HEADER, token)
        with urllib.request.urlopen(request, timeout=FETCH_TIMEOUT_SECONDS) as response:
            status = getattr(response, "status", 200)
            if status != 200:
                raise ValueError(f"unexpected status {status}")
            body = response.read(MAX_RESPONSE_BYTES + 1)
        if len(body) > MAX_RESPONSE_BYTES:
            raise ValueError("policy response too large")
        payload = json.loads(body)
        if not isinstance(payload, dict):
            raise ValueError("policy response must be a JSON object")
        # GET /policy omits "policy" only for the default deny-all state.
        user = _parse_policy(payload.get("policy"))
        refreshed = _merge_overlays(user, _parse_overlays(payload.get("overlays")))
    except Exception as exc:  # fail closed to the last-known policy
        if _last_refresh_ok:
            _log_warn(
                f"refresh from {_policy_url()} failed; "
                f"keeping last-known policy (defaultAction={_policy.default_action}, "
                f"{_policy.rule_count()} rules): {exc}"
            )
        _last_refresh_ok = False
        return False
    _policy = refreshed
    if not _last_refresh_ok:
        _log_info(
            f"refresh recovered "
            f"(defaultAction={refreshed.default_action}, {refreshed.rule_count()} rules)"
        )
    _last_refresh_ok = True
    return True


def _poll_loop() -> None:
    # First refresh right away: it converges the env-seeded policy with the
    # policy API's current state (which also covers a file-loaded initial
    # policy) as soon as the API is up.
    while not _poll_stop.is_set():
        _refresh_once()
        _poll_stop.wait(POLL_INTERVAL_SECONDS)


def load(_loader) -> None:
    global _enabled, _policy
    if not _is_truthy(MESH_COMPAT_ENV):
        # The launcher only loads this addon under mesh compat; stay inert when
        # loaded manually without it (the nft chain covers the non-mesh case).
        return
    try:
        _policy = _parse_policy_text(os.environ.get(RULES_ENV, ""))
    except Exception as exc:
        # The Go side refuses to start on an invalid initial policy, so this
        # is unreachable in a launcher-started child; fail closed regardless.
        _policy = _default_deny_policy()
        _log_warn(f"invalid {RULES_ENV}; enforcing default deny: {exc}")
    _enabled = True
    _log_info(
        f"enabled at the mitm upstream dial "
        f"(defaultAction={_policy.default_action}, {_policy.rule_count()} rules; "
        f"refreshing from GET /policy?effective=1 every {POLL_INTERVAL_SECONDS:.0f}s)"
    )


def running() -> None:
    global _poll_thread
    if not _enabled or _poll_thread is not None:
        return
    _poll_thread = threading.Thread(
        target=_poll_loop, name="opensandbox-policy-verdict-poll", daemon=True
    )
    _poll_thread.start()


def done() -> None:
    _poll_stop.set()


def requestheaders(flow) -> None:
    """Record the HTTP Host per client connection so the server_connect
    verdict for plain-HTTP flows (no SNI) can match domain rules; under lazy
    connection strategy the request is read before the upstream dial."""
    if not _enabled:
        return
    try:
        client_id = str(flow.client_conn.id)
        name = _normalize_name(flow.request.pretty_host)
    except (AttributeError, TypeError, ValueError):
        return
    if not name:
        return
    if len(_client_hosts) >= _MAX_TRACKED_CLIENTS and client_id not in _client_hosts:
        _client_hosts.pop(next(iter(_client_hosts)), None)
    _client_hosts[client_id] = name


def client_disconnected(client) -> None:
    if not _enabled:
        return
    client_id = getattr(client, "id", None)
    if client_id is not None:
        _client_hosts.pop(str(client_id), None)


# ---------------------------------------------------------------------------
# Domain-allow binding: mirror of the DNS-learned nft lease semantics.
# ---------------------------------------------------------------------------

# Sentinel for a UDP datagram that is not our answer (wrong txid / a query):
# keep waiting for the real one instead of failing the lookup.
_DNS_UNRELATED = object()


def _encode_dns_name(name: str) -> bytes:
    out = bytearray()
    for label in name.split("."):
        raw = label.encode("ascii")
        if not raw or len(raw) > 63:
            raise ValueError(f"invalid DNS label in {name!r}")
        out.append(len(raw))
        out += raw
    out.append(0)
    if len(out) > 255:
        raise ValueError(f"DNS name too long: {name!r}")
    return bytes(out)


def _skip_dns_name(data: bytes, offset: int) -> int:
    """Returns the offset just past a (possibly compressed) DNS name."""
    while True:
        if offset >= len(data):
            raise ValueError("truncated DNS name")
        length = data[offset]
        if length == 0:
            return offset + 1
        if length & 0xC0 == 0xC0:
            if offset + 2 > len(data):
                raise ValueError("truncated DNS compression pointer")
            return offset + 2
        if length & 0xC0:
            raise ValueError("unsupported DNS label type")
        offset += 1 + length


def _parse_dns_response(data: bytes, txid: int, record_type: int):
    """Returns (frozenset of answered addresses, min address-record TTL),
    None for an unusable answer (fail closed: non-NOERROR — the DNS proxy
    answers REFUSED for denied domains — truncation, malformed), or
    _DNS_UNRELATED for a datagram that is not the awaited response."""
    try:
        rid, flags, qdcount, ancount, _, _ = struct.unpack_from("!HHHHHH", data, 0)
    except struct.error:
        return None
    if rid != txid or not flags & 0x8000:
        return _DNS_UNRELATED
    if flags & 0x0200:  # truncated; no TCP fallback here
        return None
    if flags & 0x000F:  # rcode != NOERROR
        return None
    try:
        offset = 12
        for _ in range(qdcount):
            offset = _skip_dns_name(data, offset) + 4
        ips: set = set()
        ttl_floor: int | None = None
        for _ in range(ancount):
            offset = _skip_dns_name(data, offset)
            rtype, _, ttl, rdlength = struct.unpack_from("!HHIH", data, offset)
            offset += 10
            rdata = data[offset : offset + rdlength]
            if len(rdata) != rdlength:
                raise ValueError("truncated answer record")
            offset += rdlength
            if rtype != record_type:
                continue  # e.g. CNAME links; their targets' A/AAAA also appear
            if rdlength != (4 if record_type == _DNS_TYPE_A else 16):
                raise ValueError(f"bad rdlength {rdlength} for record type {record_type}")
            ips.add(ipaddress.ip_address(rdata))
            ttl_floor = ttl if ttl_floor is None else min(ttl_floor, ttl)
        return frozenset(ips), float(ttl_floor or 0)
    except (ValueError, struct.error, IndexError):
        return None


def _dns_lookup(name: str, record_type: int):
    """One A/AAAA query against the egress DNS proxy. Returns (addresses,
    ttl seconds) or None on any failure (the caller fails closed)."""
    try:
        encoded = _encode_dns_name(name)
    except (ValueError, UnicodeError):
        return None
    txid = int.from_bytes(os.urandom(2), "big")
    message = struct.pack("!HHHHHH", txid, 0x0100, 1, 0, 0, 0) + encoded + struct.pack(
        "!HH", record_type, 1
    )
    try:
        sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    except OSError:
        return None
    try:
        sock.sendto(message, (_DNS_PROXY_HOST, _DNS_PROXY_PORT))
        deadline = time.monotonic() + _DNS_TIMEOUT_SECONDS
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return None
            sock.settimeout(remaining)
            data, _ = sock.recvfrom(4096)
            parsed = _parse_dns_response(data, txid, record_type)
            if parsed is not _DNS_UNRELATED:
                return parsed
    except OSError:
        return None
    finally:
        sock.close()


def _resolve_domain_ips(name: str, addr) -> frozenset | None:
    """Resolves name via the egress DNS proxy for the dial address's family,
    through a short TTL-respecting cache. None means resolution failure."""
    mapped = getattr(addr, "ipv4_mapped", None)
    family = 4 if addr.version == 4 or mapped is not None else 6
    key = (name, family)
    now = time.monotonic()
    cached = _dns_cache.get(key)
    if cached is not None and cached[0] > now:
        return cached[1]
    result = _dns_lookup(name, _DNS_TYPE_A if family == 4 else _DNS_TYPE_AAAA)
    if result is None:
        return None  # failures are never cached: retry on the next dial
    ips, ttl = result
    ttl = min(max(ttl, _DNS_TTL_MIN_SECONDS), _DNS_TTL_MAX_SECONDS)
    if len(_dns_cache) >= _MAX_DNS_CACHE and key not in _dns_cache:
        _dns_cache.pop(next(iter(_dns_cache)), None)
    _dns_cache[key] = (now + ttl, ips)
    return ips


def _domain_binding(names: list[str], addr) -> tuple[bool, str]:
    """Requires the ORIGINAL destination address to be among the egress DNS
    proxy's current answers for at least one of the allowed domain names —
    the mesh-compat stand-in for only admitting DNS-learned nft leases. A
    dial to an arbitrary IP with a spoofed SNI/Host therefore stays denied,
    and resolution failure fails closed."""
    failures: list[str] = []
    for name in names:
        ips = _resolve_domain_ips(name, addr)
        if ips is None:
            failures.append(f"{name}: resolution via the egress DNS proxy failed")
            continue
        if any(candidate in ips for candidate in _addr_candidates(addr)):
            return True, ""
        failures.append(f"{name}: {addr} not among its resolved addresses")
    return False, "domain allow not bound to the dial address (" + "; ".join(failures) + ")"


def server_connect(data) -> None:
    """Enforce the sandbox egress policy on every upstream dial (fail closed).

    This is the mesh-compat stand-in for the nft egress chain's policy deny /
    default-deny rules: the pre-dial address here is the original destination,
    which the nft chain can no longer see once the mesh has rewritten the
    tuple to 127.0.0.1:<mesh outbound port>.
    """
    if not _enabled:
        return
    server = data.server
    address = getattr(server, "address", None)
    # A hook exception is logged by mitmproxy but does not stop the dial, so
    # the evaluation below is total; only unreadable dial metadata returns
    # early (the mesh and nft layers still apply to such a dial).
    try:
        if (
            getattr(server, "transport_protocol", "tcp") != "tcp"
            or address is None
            or len(address) < 2
        ):
            return
        host = str(address[0])
        port = int(address[1])
    except (TypeError, ValueError):
        return

    try:
        addr = ipaddress.ip_address(host)
    except ValueError:
        addr = None

    names: list[str] = []
    if addr is None:
        name = _normalize_name(host)
        if name:
            names.append(name)
    client = getattr(data, "client", None)
    sni = _normalize_name(getattr(client, "sni", None)) if client is not None else ""
    if sni:
        try:
            # Defensive: an IP-literal SNI participates as an address, not a name.
            sni_addr = ipaddress.ip_address(sni)
        except ValueError:
            if sni not in names:
                names.append(sni)
        else:
            if addr is None:
                addr = sni_addr
    client_id = getattr(client, "id", None) if client is not None else None
    if client_id is not None:
        recorded = _client_hosts.get(str(client_id), "")
        if recorded and recorded not in names:
            try:
                ipaddress.ip_address(recorded)
            except ValueError:
                names.append(recorded)

    action, reason, binding_names = _verdict(_policy, addr, names, port)
    if action == ACTION_ALLOW:
        if not binding_names or addr is None:
            # IP/port-rule or defaultAction allow; or a hostname dial, whose
            # own resolution already goes through the egress DNS proxy.
            return
        bound, binding_reason = _domain_binding(binding_names, addr)
        if bound:
            return
        action, reason = ACTION_DENY, binding_reason
    server.error = f"egress policy: upstream dial to {host}:{port} denied ({reason})"
    _log_warn(f"refused upstream dial to {host}:{port} ({reason})")
