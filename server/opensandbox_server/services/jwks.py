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

"""JWKS publication for ES512 egress caller-authentication keys (OSEP-0025).

Serves RFC 7517 ``{"keys": [<EC P-521 JWK>]}`` at ``GET /credential-vault/jwks/{kid}``.
Pool kids (``pool.<pool>.v<N>``) resolve O(1) from the configured signing Secret
index; sidecar kids (``sbx.<scope>.<sandboxId>.<incarnation>``) route O(1) via
``<scope>`` (namespace or ``docker``) — never via cluster-wide listing.
"""

from __future__ import annotations

import base64
from dataclasses import dataclass
import logging
import threading
import time
from typing import Callable, Mapping, Optional, Protocol

from opensandbox_server.services.egress_signing import (
    ParsedPoolKid,
    ParsedSidecarKid,
    parse_kid,
    parse_public_key_bytes_to_jwk,
)

logger = logging.getLogger(__name__)

SIGNING_PUBLIC_KEY_ENTRY = "signing.pub"
KID_ENTRY = "kid"

DEFAULT_CACHE_TTL_SECONDS = 45.0


class SecretReader(Protocol):
    """Returns one Secret's decoded data mapping, or None if absent."""

    def __call__(self, name: str, /) -> Optional[Mapping[str, bytes]]: ...


class SidecarKeyReader(Protocol):
    """O(1) scoped sidecar JWK lookup by (scope, sandbox_id, kid).

    None means authoritative absence; transient backend failures should raise
    so the route answers 503 instead of caching a false 404.
    """

    def __call__(self, scope: str, sandbox_id: str, kid: str, /) -> Optional[dict]: ...


class JWKSBackendError(Exception):
    """Transient backend failure surfaced as HTTP 503 (never cached as 404)."""


@dataclass
class _SidecarFlight:
    """Refcounted per-kid singleflight state and invalidation generation."""

    lock: threading.Lock
    sandbox_id: str
    waiters: int = 0
    generation: int = 0


class JWKSService:
    """Serves RFC 7517 per-kid JWKS objects for pool and sidecar callers."""

    def __init__(
        self,
        *,
        secret_names: list[str],
        reader: SecretReader,
        cache_ttl: float = DEFAULT_CACHE_TTL_SECONDS,
        clock: Callable[[], float] = time.monotonic,
        sidecar_reader: Optional[SidecarKeyReader] = None,
    ) -> None:
        self._secret_names = list(secret_names)
        self._reader = reader
        self._cache_ttl = cache_ttl
        self._clock = clock
        self._sidecar_reader = sidecar_reader

        self._lock = threading.Lock()
        self._pool_keys: dict[str, dict] = {}
        self._refreshed_at: float = float("-inf")
        self._sidecar_cache: dict[str, tuple[Optional[dict], float]] = {}
        self._sidecar_cache_cap = 4096
        self._refresh_flight = threading.Lock()
        self._sidecar_flights: dict[str, _SidecarFlight] = {}

    def set_sidecar_reader(self, reader: SidecarKeyReader) -> None:
        with self._lock:
            self._sidecar_reader = reader
            self._sidecar_cache.clear()
            for flight in self._sidecar_flights.values():
                flight.generation += 1

    def invalidate_kid(self, kid: str) -> None:
        """Immediately evict a rotated or retired sidecar kid from cache."""
        with self._lock:
            self._sidecar_cache.pop(kid, None)
            flight = self._sidecar_flights.get(kid)
            if flight is not None:
                flight.generation += 1

    def invalidate_sandbox(self, sandbox_id: str) -> None:
        """Evict all cached sidecar kids belonging to sandbox_id (e.g. on K8s resume)."""
        with self._lock:
            to_drop = [
                k for k in self._sidecar_cache
                if isinstance((parsed := parse_kid(k)), ParsedSidecarKid)
                and parsed.sandbox_id == sandbox_id
            ]
            for k in to_drop:
                del self._sidecar_cache[k]
            for flight in self._sidecar_flights.values():
                if flight.sandbox_id == sandbox_id:
                    flight.generation += 1

    @property
    def configured_secret_count(self) -> int:
        return len(self._secret_names)

    def get_jwks(self, kid: str) -> Optional[dict]:
        """Return RFC 7517 ``{"keys": [<JWK>]}`` for kid, or None if unknown."""
        jwk = self.get(kid)
        if jwk is None:
            return None
        return {"keys": [jwk]}

    def get(self, kid: str) -> Optional[dict]:
        """Return the public EC P-521 JWK for kid, or None when authoritatively unknown."""
        parsed = parse_kid(kid)
        if parsed is None:
            return None
        now = self._clock()
        if isinstance(parsed, ParsedPoolKid):
            if not self._secret_names:
                return None
            refresh_err: Optional[JWKSBackendError] = None
            with self._lock:
                needs_refresh = now - self._refreshed_at > self._cache_ttl
            if needs_refresh:
                refresh_err = self._refresh_pool_keys(now)
            with self._lock:
                jwk = self._pool_keys.get(kid)
                if jwk is not None:
                    return jwk
                if refresh_err is not None or now - self._refreshed_at > self._cache_ttl:
                    raise refresh_err or JWKSBackendError(
                        "jwks: pool signing Secret index is stale after refresh failure"
                    )
                return None
        assert isinstance(parsed, ParsedSidecarKid)
        with self._lock:
            cached = self._sidecar_cache.get(kid)
            if cached is not None and now - cached[1] <= self._cache_ttl:
                return cached[0]
        return self._sidecar_lookup(parsed)

    def _refresh_pool_keys(self, now: float) -> Optional[JWKSBackendError]:
        with self._refresh_flight:
            with self._lock:
                if now - self._refreshed_at <= self._cache_ttl:
                    return None
            try:
                keys = self._read_pool_secrets()
            except JWKSBackendError as exc:
                logger.warning(
                    "jwks: signing Secret refresh failed; preserving last successful refresh timestamp",
                    exc_info=True,
                )
                # Keep _refreshed_at at the last successful refresh so misses
                # return 503 (never a cached 404) while cached keys stay usable.
                return exc
            with self._lock:
                self._pool_keys = keys
                self._refreshed_at = now
            return None

    def _sidecar_lookup(self, parsed: ParsedSidecarKid) -> Optional[dict]:
        kid = parsed.raw
        with self._lock:
            flight = self._sidecar_flights.get(kid)
            if flight is None:
                flight = _SidecarFlight(lock=threading.Lock(), sandbox_id=parsed.sandbox_id)
                self._sidecar_flights[kid] = flight
            flight.waiters += 1
        try:
            with flight.lock:
                with self._lock:
                    check_now = self._clock()
                    cached = self._sidecar_cache.get(kid)
                    if cached is not None and check_now - cached[1] <= self._cache_ttl:
                        return cached[0]
                    reader = self._sidecar_reader
                    start_gen = flight.generation
                if reader is None:
                    with self._lock:
                        if flight.generation == start_gen:
                            self._record_sidecar(kid, None, self._clock())
                    return None
                try:
                    jwk = reader(parsed.scope, parsed.sandbox_id, kid)
                except JWKSBackendError:
                    raise
                except Exception as exc:
                    raise JWKSBackendError(
                        f"sidecar key read for {kid} failed: {exc}"
                    ) from exc
                if jwk is not None and jwk.get("kid") != kid:
                    jwk = None
                with self._lock:
                    if flight.generation == start_gen:
                        self._record_sidecar(kid, jwk, self._clock())
                return jwk
        finally:
            with self._lock:
                flight.waiters -= 1
                if flight.waiters == 0 and self._sidecar_flights.get(kid) is flight:
                    del self._sidecar_flights[kid]

    def _record_sidecar(self, kid: str, jwk: Optional[dict], now: float) -> None:
        if len(self._sidecar_cache) >= self._sidecar_cache_cap:
            for stale in list(self._sidecar_cache)[: len(self._sidecar_cache) // 2]:
                del self._sidecar_cache[stale]
        self._sidecar_cache[kid] = (jwk, now)

    def _read_pool_secrets(self) -> dict[str, dict]:
        keys: dict[str, dict] = {}
        for name in self._secret_names:
            try:
                data = self._reader(name)
            except Exception as exc:
                raise JWKSBackendError(
                    f"egress signing Secret {name} read failed: {exc}"
                ) from exc
            if not data:
                logger.warning(f"jwks: egress signing Secret {name} not found")
                continue
            jwk = _secret_to_jwk(name, data)
            if jwk is None:
                continue
            kid = jwk["kid"]
            if kid in keys:
                logger.error(
                    f"jwks: duplicate kid {kid} from Secrets — keeping earlier (current-version-first) entry"
                )
                continue
            keys[kid] = jwk
        return keys


def _secret_to_jwk(secret_name: str, data: Mapping[str, bytes]) -> Optional[dict]:
    def entry(key: str) -> Optional[bytes]:
        val = data.get(key)
        if val is None:
            return None
        return val if isinstance(val, bytes) else str(val).encode("utf-8")

    kid_raw = entry(KID_ENTRY)
    pub_raw = entry(SIGNING_PUBLIC_KEY_ENTRY)
    if kid_raw is None or pub_raw is None:
        logger.error(
            f"jwks: egress signing Secret {secret_name} must carry {SIGNING_PUBLIC_KEY_ENTRY} and {KID_ENTRY}"
        )
        return None
    kid = kid_raw.decode("utf-8", errors="replace").strip()
    parsed_kid = parse_kid(kid)
    if not isinstance(parsed_kid, ParsedPoolKid):
        logger.error(
            f"jwks: egress signing Secret {secret_name} carries invalid pool kid {kid!r}"
        )
        return None
    jwk = parse_public_key_bytes_to_jwk(pub_raw, kid)
    if jwk is None:
        logger.error(
            f"jwks: egress signing Secret {secret_name} signing.pub is not a valid EC P-521 public key"
        )
        return None
    return jwk


def build_k8s_secret_reader(
    core_v1_api: object, namespace: str
) -> Callable[[str], Optional[Mapping[str, bytes]]]:
    """Adapt the CoreV1 API into a SecretReader for the platform namespace."""

    def reader(name: str) -> Optional[Mapping[str, bytes]]:
        from kubernetes.client import ApiException

        try:
            secret = core_v1_api.read_namespaced_secret(name, namespace)  # type: ignore[attr-defined]
        except ApiException as exc:
            if exc.status == 404:
                return None
            raise
        decoded: dict[str, bytes] = {}
        allowed_keys = (SIGNING_PUBLIC_KEY_ENTRY, KID_ENTRY)
        for key in allowed_keys:
            value = (secret.data or {}).get(key)
            if isinstance(value, str):
                try:
                    decoded[key] = base64.b64decode(value)
                except Exception:
                    logger.warning(
                        f"jwks: egress signing Secret {name} entry {key} is not valid base64"
                    )
                    return {}
        return decoded

    return reader


def build_sidecar_only_jwks_service(
    sidecar_reader: SidecarKeyReader,
) -> JWKSService:
    return JWKSService(
        secret_names=[],
        reader=lambda _name: None,
        sidecar_reader=sidecar_reader,
    )
