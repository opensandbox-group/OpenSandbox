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

from __future__ import annotations

import ipaddress
import socket
from urllib.parse import urlparse

_BLOCKED_HOSTNAMES = frozenset(
    {
        "localhost",
        "metadata.google.internal",
        "metadata.google",
        "100.100.100.200",
    },
)

_CGNAT_NETWORK = ipaddress.ip_network("100.64.0.0/10")


def _ip_always_forbidden(addr: ipaddress._BaseAddress) -> bool:
    if addr in _CGNAT_NETWORK:
        return True
    return bool(
        addr.is_loopback
        or addr.is_link_local
        or addr.is_unspecified
        or addr.is_multicast
        or addr.is_reserved,
    )


def _kubernetes_internal_hostname(host: str) -> bool:
    """Service DNS names commonly used for in-cluster Prometheus."""
    lowered = host.lower().rstrip(".")
    if lowered in _BLOCKED_HOSTNAMES:
        return False
    if "." not in lowered:
        return False
    return (
        lowered.endswith(".svc.cluster.local")
        or lowered.endswith(".cluster.local")
        or lowered.endswith(".svc")
    )


def _private_resolution_allowed(host: str, *, allow_internal: bool) -> bool:
    if allow_internal:
        return True
    return _kubernetes_internal_hostname(host)


def validate_http_https_base_url(raw: str, *, field_name: str = "URL") -> str:
    """Normalize an http(s) service base URL (Grafana, etc.)."""
    url = raw.strip().rstrip("/")
    if not url:
        raise ValueError(f"{field_name} must be non-empty when set")
    parsed = urlparse(url)
    if parsed.scheme not in ("http", "https"):
        raise ValueError(f"{field_name} must use http or https")
    if parsed.username or parsed.password:
        raise ValueError(f"{field_name} must not embed credentials")
    if not parsed.hostname:
        raise ValueError(f"{field_name} must include a hostname")
    return url


def validate_prometheus_base_url(raw: str, *, allow_internal: bool = True) -> str:
    """Return normalized base URL or raise ValueError.

    Console BFF usually runs in-cluster; ``allow_internal=True`` (default) permits
    RFC1918 targets. Loopback, link-local, and cloud metadata hostnames stay blocked.
    Set ``BFF_PROMETHEUS_ALLOW_INTERNAL=false`` when the BFF must not call private IPs.
    """
    url = raw.strip().rstrip("/")
    if not url:
        raise ValueError("prometheusUrl must be non-empty when set")
    parsed = urlparse(url)
    if parsed.scheme not in ("http", "https"):
        raise ValueError("prometheusUrl must use http or https")
    if parsed.username or parsed.password:
        raise ValueError("prometheusUrl must not embed credentials")
    host = parsed.hostname
    if not host:
        raise ValueError("prometheusUrl must include a hostname")
    lowered = host.lower()
    if lowered in _BLOCKED_HOSTNAMES:
        raise ValueError("prometheusUrl hostname is not allowed")

    try:
        literal = ipaddress.ip_address(host)
    except ValueError:
        literal = None
    if literal is not None:
        if _ip_always_forbidden(literal):
            raise ValueError("prometheusUrl must not target loopback or link-local addresses")
        if literal.is_private and not allow_internal:
            raise ValueError(
                "prometheusUrl must not target private addresses (set BFF_PROMETHEUS_ALLOW_INTERNAL=true for in-cluster Prometheus)",
            )
        return url

    if "." not in lowered and not _kubernetes_internal_hostname(host):
        raise ValueError("prometheusUrl must use a fully qualified hostname")

    port = parsed.port or (443 if parsed.scheme == "https" else 80)
    try:
        infos = socket.getaddrinfo(host, port, type=socket.SOCK_STREAM)
    except socket.gaierror as exc:
        raise ValueError(f"prometheusUrl hostname could not be resolved: {host}") from exc

    for info in infos:
        sockaddr = info[4]
        if not sockaddr:
            continue
        resolved = ipaddress.ip_address(sockaddr[0])
        if _ip_always_forbidden(resolved):
            raise ValueError("prometheusUrl must not resolve to loopback or link-local addresses")
        if resolved.is_private and not _private_resolution_allowed(host, allow_internal=allow_internal):
            raise ValueError(
                "prometheusUrl must not resolve to private addresses (use a cluster DNS name or enable BFF_PROMETHEUS_ALLOW_INTERNAL)",
            )

    return url
