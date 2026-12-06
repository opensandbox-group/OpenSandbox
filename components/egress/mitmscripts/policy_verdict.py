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
# background poller refreshes it from GET /policy on the local policy API
# (header OPENSANDBOX-EGRESS-AUTH: $OPENSANDBOX_EGRESS_TOKEN) about every 30s
# so runtime POST/PATCH updates apply to MITM legs too. Fetch or parse
# failures keep the last-known policy (fail closed to last-known).
#
# Verdict semantics mirror pkg/policy: the original destination is matched by
# IP literal (EvaluateIP plus the nft port-scoped precedence: any matching
# deny — port-scoped or plain — wins over any allow) and by SNI / HTTP Host
# name (Evaluate: first matching domain rule wins). Any deny verdict refuses
# the dial; with no match at all the policy's defaultAction decides
# (deny → refuse, allow → pass).

from __future__ import annotations

import ipaddress
import json
import os
import threading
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

POLL_INTERVAL_SECONDS = 30.0
FETCH_TIMEOUT_SECONDS = 5.0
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
    __slots__ = ("default_action", "ip_rules", "domain_rules")

    def __init__(
        self,
        default_action: str,
        ip_rules: list[_Rule],
        domain_rules: list[_DomainRule],
    ) -> None:
        self.default_action = default_action
        self.ip_rules = ip_rules
        self.domain_rules = domain_rules

    def rule_count(self) -> int:
        return len(self.ip_rules) + len(self.domain_rules)


def _default_deny_policy() -> _Policy:
    return _Policy(ACTION_DENY, [], [])


_enabled = False
_policy: _Policy = _default_deny_policy()
_client_hosts: dict[str, str] = {}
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

    egress = obj.get("egress")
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
    return _Policy(default_action, ip_rules, domain_rules)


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


def _verdict(policy: _Policy, addr, names: list[str], port: int) -> tuple[str, str]:
    """Combined verdict for one upstream dial: a deny on any identity refuses
    (fail closed, like the nft chain where deny sets precede allow sets), an
    allow on any identity passes, no match falls to defaultAction."""
    verdicts: list[tuple[str, str]] = []
    ip_verdict = _evaluate_ip(policy, addr, port)
    if ip_verdict is not None:
        verdicts.append((ip_verdict, f"ip rule for {addr}" if addr is not None else "port rule"))
    for name in names:
        domain_verdict = _evaluate_domain(policy, name)
        if domain_verdict is not None:
            verdicts.append((domain_verdict, f"domain rule for {name}"))
    for action, reason in verdicts:
        if action == ACTION_DENY:
            return ACTION_DENY, reason
    for action, reason in verdicts:
        if action == ACTION_ALLOW:
            return ACTION_ALLOW, reason
    return policy.default_action, "defaultAction (no matching rule)"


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
    return f"http://127.0.0.1:{_policy_port()}/policy"


def _log_info(message: str) -> None:
    try:
        ctx.log.info(message)
    except Exception:
        pass


def _log_warn(message: str) -> None:
    try:
        ctx.log.warn(message)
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
        refreshed = _parse_policy(payload.get("policy"))
    except Exception as exc:  # fail closed to the last-known policy
        if _last_refresh_ok:
            _log_warn(
                f"mesh-compat policy verdict: refresh from {_policy_url()} failed; "
                f"keeping last-known policy (defaultAction={_policy.default_action}, "
                f"{_policy.rule_count()} rules): {exc}"
            )
        _last_refresh_ok = False
        return False
    _policy = refreshed
    if not _last_refresh_ok:
        _log_info(
            f"mesh-compat policy verdict: refresh recovered "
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
        _log_warn(f"mesh-compat policy verdict: invalid {RULES_ENV}; enforcing default deny: {exc}")
    _enabled = True
    _log_info(
        f"mesh-compat egress policy verdicts enabled at the mitm upstream dial "
        f"(defaultAction={_policy.default_action}, {_policy.rule_count()} rules; "
        f"refreshing from GET /policy every {POLL_INTERVAL_SECONDS:.0f}s)"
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

    action, reason = _verdict(_policy, addr, names, port)
    if action == ACTION_ALLOW:
        return
    server.error = f"egress policy: upstream dial to {host}:{port} denied ({reason})"
    _log_warn(f"mesh-compat policy verdict: refused upstream dial to {host}:{port} ({reason})")
