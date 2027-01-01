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

"""HTTP-based TenantProvider with per-key in-memory TTL cache.

Endpoint contract:
    GET {endpoint}
    Header: OPEN-SANDBOX-API-KEY: <api_key>

    200 OK:
        {
            "namespace": "ns-a",
            "ttl": 60
        }
        - namespace: target K8s namespace for this key
        - ttl: suggested cache duration in seconds

    401 Unauthorized:
        {
            "code": "UNAUTHORIZED",
            "message": "..."
        }

Cache strategy:
    - Per-key cache entry with server-suggested TTL
    - lookup hit + within TTL → return cached
    - lookup hit + TTL expired → sync GET → refresh or serve stale within max_stale
    - lookup miss → sync GET → 200: cache + return; 401: return None
    - Network failure + beyond max_stale → raise TenantProviderUnavailable
"""

from __future__ import annotations

import logging
import math
import threading
import time
from collections import OrderedDict
from dataclasses import dataclass
from typing import Callable, Dict, List, Optional

import httpx

from opensandbox_server.tenants.models import TenantEntry
from opensandbox_server.tenants.provider import TenantProviderUnavailable

logger = logging.getLogger(__name__)


@dataclass
class HTTPTenantProviderConfig:
    endpoint: str
    max_stale_seconds: float = 300.0
    timeout_seconds: float = 5.0
    auth_header: Optional[str] = None
    auth_token: Optional[str] = None


_MAX_CACHED_KEYS = 10_000
_MAX_KNOWN_TENANTS = 10_000
_STALE_RETRY_COOLDOWN_SECONDS = 2.0


@dataclass
class _CacheEntry:
    tenant: TenantEntry
    fetched_at: float
    ttl: float
    retry_after: float = 0.0


class _FlightEvent(threading.Event):
    """Event with attached result/error for singleflight propagation."""

    def __init__(self) -> None:
        super().__init__()
        self.result: Optional[TenantEntry] = None
        self.error: Optional[Exception] = None


class HTTPTenantProvider:
    """TenantProvider backed by a remote HTTP endpoint with per-key TTL cache.

    Each lookup that misses or expires in cache triggers a sync GET to the
    remote endpoint. The server response includes a suggested TTL for caching.
    Concurrent lookups for the same key share one in-flight request.
    """

    def __init__(self, config: HTTPTenantProviderConfig) -> None:
        self._config = config
        self._lock = threading.Lock()
        self._cache: "OrderedDict[str, _CacheEntry]" = OrderedDict()
        # Separate key-free tenant registry so background sweepers (e.g.
        # IdlePauseSweeper) keep inventorying observed tenant namespaces after
        # per-key auth cache entries expire (TTL + max_stale_seconds).
        self._known_tenants: "OrderedDict[str, TenantEntry]" = OrderedDict()
        self._inflight: Dict[str, _FlightEvent] = {}
        self._ready = False
        self._callbacks: List[Callable[[List[TenantEntry]], None]] = []
        self._client: Optional[httpx.Client] = None

    def _record_known_tenant_locked(self, tenant: TenantEntry) -> None:
        sanitized = TenantEntry(name=tenant.name, namespace=tenant.namespace, api_keys=())
        self._known_tenants[sanitized.name] = sanitized
        self._known_tenants.move_to_end(sanitized.name)
        while len(self._known_tenants) > _MAX_KNOWN_TENANTS:
            self._known_tenants.popitem(last=False)

    @property
    def supports_enumeration(self) -> bool:
        """The HTTP provider only knows tenants seen in prior per-key lookups."""
        return False

    def lookup_cached(self, api_key: str) -> tuple[bool, Optional[TenantEntry]]:
        """Fast non-blocking cache check: returns (True, tenant) when fresh or in stale cooldown."""
        with self._lock:
            tenant = self._lookup_cached_locked(api_key)
            return tenant is not None, tenant

    def _lookup_cached_locked(self, api_key: str) -> Optional[TenantEntry]:
        cached = self._cache.get(api_key)
        if cached is not None:
            now = time.monotonic()
            age = now - cached.fetched_at
            if age <= cached.ttl or (
                now < cached.retry_after and age <= cached.ttl + self._config.max_stale_seconds
            ):
                self._cache.move_to_end(api_key)
                return cached.tenant
        return None

    def lookup(self, api_key: str) -> Optional[TenantEntry]:
        try:
            return self._fetch_and_cache(api_key)
        except _Unauthorized:
            return None
        except Exception as exc:
            return self._serve_stale_or_raise(api_key, exc)

    def _serve_stale_or_raise(self, api_key: str, cause: Exception) -> TenantEntry:
        # Both the cache and the stale deadline may have changed while waiting.
        with self._lock:
            cached = self._cache.get(api_key)
            if cached is None:
                if isinstance(cause, TenantProviderUnavailable):
                    raise cause
                raise TenantProviderUnavailable(
                    f"HTTP tenant endpoint unreachable: {cause}"
                ) from cause

            now = time.monotonic()
            age = now - cached.fetched_at
            if age <= cached.ttl:
                return cached.tenant
            if age > cached.ttl + self._config.max_stale_seconds:
                self._cache.pop(api_key)
                raise TenantProviderUnavailable(
                    f"HTTP tenant endpoint unreachable and cache stale "
                    f"beyond {self._config.max_stale_seconds}s"
                ) from cause
            cached.retry_after = now + min(
                _STALE_RETRY_COOLDOWN_SECONDS,
                max(0.0, self._config.max_stale_seconds),
            )

        logger.info("HTTP tenant fetch failed, serving stale entry (age=%.1fs)", age)
        return cached.tenant

    def list_tenants(self) -> List[TenantEntry]:
        now = time.monotonic()
        with self._lock:
            expired_keys: list[str] = []
            for key, entry in self._cache.items():
                self._record_known_tenant_locked(entry.tenant)
                if now - entry.fetched_at > entry.ttl + self._config.max_stale_seconds:
                    expired_keys.append(key)
            for key in expired_keys:
                self._cache.pop(key, None)
            return list(self._known_tenants.values())

    def ready(self) -> bool:
        return self._ready

    def start(self) -> None:
        if self._config.endpoint and not self._config.endpoint.startswith("https://"):
            logger.warning(
                f"HTTP tenant endpoint is not HTTPS ({self._config.endpoint}). "
                "API keys will be transmitted in cleartext."
            )
        client = httpx.Client(timeout=self._config.timeout_seconds)
        with self._lock:
            self._client = client
            self._ready = True
        logger.info(f"HTTP tenant provider started, endpoint={self._config.endpoint}")

    def close(self) -> None:
        with self._lock:
            self._cache.clear()
            self._known_tenants.clear()
            self._inflight.clear()
            self._ready = False
            client, self._client = self._client, None
        if client is not None:
            client.close()

    def on_reload(self, callback: Callable[[List[TenantEntry]], None]) -> None:
        self._callbacks.append(callback)

    def _fetch_and_cache(self, api_key: str) -> TenantEntry:
        """Singleflight GET: only one fetch per key at a time, others wait.

        Propagates leader result (entry or exception) to all waiters so
        provider outages / 5xx errors don't masquerade as invalid credentials.
        """
        with self._lock:
            cached = self._lookup_cached_locked(api_key)
            if cached is not None:
                return cached
            client = self._client
            if not self._ready or client is None:
                raise TenantProviderUnavailable("HTTP tenant provider is not ready")
            flight = self._inflight.get(api_key)
            is_leader = flight is None
            if flight is None:
                flight = _FlightEvent()
                self._inflight[api_key] = flight

        if not is_leader:
            flight.wait(timeout=self._config.timeout_seconds)
            with self._lock:
                error = flight.error
                result = flight.result
            if error is not None:
                raise error
            if result is not None:
                return result
            raise TenantProviderUnavailable("Timed out waiting for in-flight tenant lookup")

        result_entry: Optional[TenantEntry] = None
        result_ttl = 0.0
        fetch_error: Optional[Exception] = None
        try:
            result_entry, result_ttl = self._do_fetch(api_key, client)
            return result_entry
        except Exception as exc:
            fetch_error = exc
            raise
        finally:
            with self._lock:
                flight.result = result_entry
                flight.error = fetch_error
                if result_entry is None and fetch_error is None:
                    flight.error = TenantProviderUnavailable("In-flight tenant lookup aborted")
                # A close/restart can detach this flight and start another for the same key.
                if self._ready and self._inflight.get(api_key) is flight:
                    self._inflight.pop(api_key)
                    if flight.result is not None:
                        self._cache[api_key] = _CacheEntry(
                            tenant=flight.result,
                            fetched_at=time.monotonic(),
                            ttl=result_ttl,
                        )
                        self._cache.move_to_end(api_key)
                        while len(self._cache) > _MAX_CACHED_KEYS:
                            self._cache.popitem(last=False)
                        self._record_known_tenant_locked(flight.result)
                    elif isinstance(flight.error, _Unauthorized):
                        self._cache.pop(api_key, None)
            flight.set()

    def _do_fetch(self, api_key: str, client: httpx.Client) -> tuple[TenantEntry, float]:
        """GET the endpoint for a single api_key. Returns (TenantEntry, ttl) or raises."""
        headers: Dict[str, str] = {"OPEN-SANDBOX-API-KEY": api_key}
        if self._config.auth_header and self._config.auth_token:
            headers[self._config.auth_header] = self._config.auth_token

        resp = client.get(self._config.endpoint, headers=headers)

        if resp.status_code == 401:
            raise _Unauthorized()

        resp.raise_for_status()

        data = resp.json()
        namespace = (data.get("namespace") or "").strip()
        if not namespace:
            raise ValueError("HTTP tenant endpoint returned empty namespace for key")
        ttl = _parse_ttl(data.get("ttl"))

        entry = TenantEntry(
            name=namespace,
            namespace=namespace,
            api_keys=(api_key,),
        )
        return entry, ttl


_DEFAULT_TTL_SECONDS = 30.0


def _parse_ttl(value: object) -> float:
    """Suggested cache TTL; a missing or malformed value falls back to the default."""
    try:
        ttl = float(value)  # type: ignore[arg-type]
    except (TypeError, ValueError):
        return _DEFAULT_TTL_SECONDS
    if not math.isfinite(ttl) or ttl < 0:
        return _DEFAULT_TTL_SECONDS
    return ttl


class _Unauthorized(Exception):
    pass
