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
# Single source of truth: this addon keeps NO policy copy. Every upstream dial
# asks the Go policy engine for a verdict via the authenticated loopback
# endpoint GET /policy/verdict?ip=<dst>&port=<p>&host=<name> (header
# OPENSANDBOX-EGRESS-AUTH: $OPENSANDBOX_EGRESS_TOKEN). The engine evaluates
# its own current state — operator overlays (deny.always / allow.always / the
# reachable-ports floor) merged ahead of the user policy, domain allows bound
# to the egress DNS proxy's actual lease state (never a fresh lookup this
# addon could be fed a spoofed answer for), and defaultAction — so runtime
# POST/PATCH updates and overlay reloads apply to MITM legs the moment the
# engine commits them.
#
# Identical dial tuples are memoized for at most CACHE_TTL_SECONDS (<= 5s) to
# keep per-connection overhead low; verdicts can therefore lag a policy change
# by that much and no more. A verdict that cannot be obtained — the endpoint
# unreachable (including before its first success), a non-200, or an
# unparseable response — refuses the dial (fail closed).

from __future__ import annotations

import ipaddress
import json
import os
import time
import urllib.parse
import urllib.request

from mitmproxy import ctx

MESH_COMPAT_ENV = "OPENSANDBOX_EGRESS_MESH_COMPAT"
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

ACTION_ALLOW = "allow"
ACTION_DENY = "deny"

# Per-dial verdict request budget. The dial blocks on it; the policy API is a
# loopback peer, so anything slower is itself a failure (and fails closed).
VERDICT_TIMEOUT_SECONDS = 3.0
# A verdict response is a tiny JSON object; anything bigger is not ours.
MAX_RESPONSE_BYTES = 64 * 1024

# Short memoization of identical dial tuples: bounds the window a verdict may
# lag an engine-side policy change. Only successful verdicts are cached;
# failures retry on the next dial.
CACHE_TTL_SECONDS = 5.0
_MAX_CACHE = 1024

# Parity with the Go-side constants.IsTruthy.
_TRUTHY = {"1", "true", "yes", "y", "on"}

# Host names recorded from HTTP request headers, keyed by client connection
# id, so the server_connect verdict for plain-HTTP flows (no SNI) can still
# carry the destination name the DNS/domain rules know.
_MAX_TRACKED_CLIENTS = 4096

_enabled = False
_client_hosts: dict[str, str] = {}
# (ip, port, names) -> (monotonic expiry, action, reason).
_verdict_cache: dict[tuple, tuple[float, str, str]] = {}
_endpoint_ok = True  # suppress repeated endpoint-failure log lines


def _is_truthy(name: str) -> bool:
    return os.environ.get(name, "").strip().lower() in _TRUTHY


def _normalize_name(raw: object) -> str:
    return str(raw or "").strip().lower().rstrip(".")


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


def _verdict_url(ip: str, names: tuple[str, ...], port: int) -> str:
    params: list[tuple[str, str]] = [("port", str(port))]
    if ip:
        params.append(("ip", ip))
    for name in names:
        params.append(("host", name))
    return (
        f"http://127.0.0.1:{_policy_port()}/policy/verdict?"
        + urllib.parse.urlencode(params)
    )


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


def _fetch_verdict(ip: str, names: tuple[str, ...], port: int) -> tuple[str, str] | None:
    """One GET /policy/verdict round trip. Returns (action, reason), or None
    when no usable verdict was obtained (the caller fails closed)."""
    global _endpoint_ok
    url = _verdict_url(ip, names, port)
    try:
        request = urllib.request.Request(url)
        token = os.environ.get(TOKEN_ENV, "").strip()
        if token:
            request.add_header(AUTH_HEADER, token)
        with urllib.request.urlopen(request, timeout=VERDICT_TIMEOUT_SECONDS) as response:
            status = getattr(response, "status", 200)
            if status != 200:
                raise ValueError(f"unexpected status {status}")
            body = response.read(MAX_RESPONSE_BYTES + 1)
        if len(body) > MAX_RESPONSE_BYTES:
            raise ValueError("verdict response too large")
        payload = json.loads(body)
        if not isinstance(payload, dict):
            raise ValueError("verdict response must be a JSON object")
        action = str(payload.get("action") or "").strip().lower()
        if action not in (ACTION_ALLOW, ACTION_DENY):
            raise ValueError(f"unsupported verdict action {action!r}")
        reason = str(payload.get("reason") or "").strip() or "no reason given"
    except Exception as exc:
        if _endpoint_ok:
            _log_warn(f"verdict request to the policy API failed; refusing dials (fail closed): {exc}")
        _endpoint_ok = False
        return None
    if not _endpoint_ok:
        _log_info("policy verdict endpoint recovered")
    _endpoint_ok = True
    return action, reason


def _verdict(ip: str, names: tuple[str, ...], port: int) -> tuple[str, str]:
    """Memoized engine verdict for one dial tuple. Fails closed to deny when
    the endpoint yields no verdict (never cached: the next dial retries)."""
    key = (ip, port, names)
    now = time.monotonic()
    cached = _verdict_cache.get(key)
    if cached is not None and cached[0] > now:
        return cached[1], cached[2]
    fetched = _fetch_verdict(ip, names, port)
    if fetched is None:
        return ACTION_DENY, "policy verdict unavailable (fail closed)"
    action, reason = fetched
    if len(_verdict_cache) >= _MAX_CACHE and key not in _verdict_cache:
        _verdict_cache.pop(next(iter(_verdict_cache)), None)
    _verdict_cache[key] = (now + CACHE_TTL_SECONDS, action, reason)
    return action, reason


def load(_loader) -> None:
    global _enabled
    if not _is_truthy(MESH_COMPAT_ENV):
        # The launcher only loads this addon under mesh compat; stay inert when
        # loaded manually without it (the nft chain covers the non-mesh case).
        return
    _enabled = True
    _log_info(
        "enabled at the mitm upstream dial "
        f"(per-dial GET /policy/verdict on 127.0.0.1:{_policy_port()}, "
        f"memoized <= {CACHE_TTL_SECONDS:.0f}s, fail closed when unavailable)"
    )


def requestheaders(flow) -> None:
    """Record the HTTP Host per client connection so the server_connect
    verdict for plain-HTTP flows (no SNI) can carry the destination name;
    under lazy connection strategy the request is read before the upstream
    dial."""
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
    tuple to 127.0.0.1:<mesh outbound port>. The verdict itself is computed by
    the Go policy engine (GET /policy/verdict); this hook only gathers the
    dial identities and refuses the dial on deny.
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

    action, reason = _verdict(str(addr) if addr is not None else "", tuple(names), port)
    if action == ACTION_ALLOW:
        return
    server.error = f"egress policy: upstream dial to {host}:{port} denied ({reason})"
    _log_warn(f"refused upstream dial to {host}:{port} ({reason})")
