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

# OpenSandbox egress mesh-compat DoH-443 blocking addon.
#
# Loaded by the egress mitmproxy launcher (after system.py, like
# upstream_proxy.py) only when OPENSANDBOX_EGRESS_MESH_COMPAT and
# OPENSANDBOX_EGRESS_BLOCK_DOH_443 are both enabled.
#
# Why in-process: under mesh compat the mesh's outbound REDIRECT rewrites
# mitmproxy's upstream dials to 127.0.0.1:<mesh outbound port> before the
# egress nft filter chain runs, and the filter accepts that rewritten tuple
# for every UID — so the nft DoH-443 drop rules, which match the ORIGINAL
# destination, can never see an intercepted flow's real target. The mitm
# upstream dial is the one point that still knows the original destination
# (recovered from connection state), so the same blocklist is enforced here.
# Non-intercepted 443 (transparent MITM off) deliberately stays with the
# mesh's destination authority (REGISTRY_ONLY/ServiceEntries) — see
# docs/architecture/network/egress.md, Service Mesh Compatibility.
#
# Blocklist semantics mirror the Go-side parseDoHBlocklist and nft rendering:
# OPENSANDBOX_EGRESS_DOH_BLOCKLIST is a comma-separated list of IPs or CIDRs,
# invalid entries are logged and skipped; the switch enabled WITHOUT a
# blocklist is strict and refuses every upstream TCP dial to port 443.

from __future__ import annotations

import ipaddress
import os

from mitmproxy import ctx

MESH_COMPAT_ENV = "OPENSANDBOX_EGRESS_MESH_COMPAT"
BLOCK_DOH_ENV = "OPENSANDBOX_EGRESS_BLOCK_DOH_443"
BLOCKLIST_ENV = "OPENSANDBOX_EGRESS_DOH_BLOCKLIST"

# Parity with the Go-side constants.IsTruthy.
_TRUTHY = {"1", "true", "yes", "y", "on"}

_enabled = False
_networks: list[ipaddress.IPv4Network | ipaddress.IPv6Network] = []


def _is_truthy(name: str) -> bool:
    return os.environ.get(name, "").strip().lower() in _TRUTHY


def _parse_blocklist(raw: str) -> list[ipaddress.IPv4Network | ipaddress.IPv6Network]:
    """Parity with the Go-side parseDoHBlocklist: IP or CIDR entries,
    invalid entries logged and skipped."""
    networks: list[ipaddress.IPv4Network | ipaddress.IPv6Network] = []
    for part in raw.split(","):
        target = part.strip()
        if not target:
            continue
        try:
            networks.append(ipaddress.ip_network(ipaddress.ip_address(target)))
            continue
        except ValueError:
            pass
        try:
            networks.append(ipaddress.ip_network(target, strict=False))
        except ValueError:
            ctx.log.warn(f"ignoring invalid DoH blocklist entry: {target}")
    return networks


def load(_loader) -> None:
    global _enabled, _networks
    if not (_is_truthy(MESH_COMPAT_ENV) and _is_truthy(BLOCK_DOH_ENV)):
        # The launcher only loads this addon when both switches are on; stay
        # inert when loaded manually without them (nft covers the non-mesh case).
        return
    _networks = _parse_blocklist(os.environ.get(BLOCKLIST_ENV, ""))
    _enabled = True
    if _networks:
        ctx.log.info(
            f"mesh-compat DoH-443 blocking enabled at the mitm upstream dial "
            f"({len(_networks)} blocklist entries)"
        )
    else:
        # strict: block all 443 when enabled but no blocklist provided,
        # exactly like the nft rendering.
        ctx.log.info(
            "mesh-compat DoH-443 strict blocking enabled: every mitm upstream "
            "dial to tcp/443 is refused (no blocklist provided)"
        )


def _blocked(host: object) -> bool:
    if not _networks:
        return True  # strict mode: every tcp/443 upstream dial is refused
    try:
        addr = ipaddress.ip_address(str(host))
    except ValueError:
        # Hostname dial: an IP-set blocklist has nothing to match, exactly like
        # the nft daddr sets; name resolution stays gated by the DNS layer.
        return False
    candidates = [addr]
    mapped = getattr(addr, "ipv4_mapped", None)
    if mapped is not None:
        candidates.append(mapped)
    return any(c in net for c in candidates for net in _networks)


def server_connect(data) -> None:
    """Refuse upstream dials matching the DoH-443 blocklist (fail closed).

    This is the mesh-compat stand-in for the nft `tcp dport 443` DoH drop
    rules: the pre-dial address here is the original destination, which the
    nft chain can no longer see once the mesh has rewritten the tuple.
    """
    if not _enabled:
        return
    server = data.server
    address = getattr(server, "address", None)
    # A hook exception is logged by mitmproxy but does not stop the dial, so
    # the match must be total: unreadable dial metadata is treated as a miss
    # only when the blocklist positively cannot match it.
    try:
        if (
            getattr(server, "transport_protocol", "tcp") != "tcp"
            or address is None
            or len(address) < 2
            or int(address[1]) != 443
            or not _blocked(address[0])
        ):
            return
    except (TypeError, ValueError):
        return
    server.error = "DoH blocked: upstream dial to tcp/443 refused (OPENSANDBOX_EGRESS_BLOCK_DOH_443)"
    ctx.log.warn(f"mesh-compat DoH-443 block: refused upstream dial to {address[0]}:443")
