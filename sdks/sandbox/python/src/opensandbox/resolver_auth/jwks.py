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

"""RFC 7517 JWKS fetching with bounded caching (OSEP-0025).

Fetches ``{jwks_base}/jwks/{kid}`` over verified HTTPS (optional CA pinning;
TLS verification can never be disabled), parses ``{"keys": [<EC P-521 JWK>]}``,
refreshes positive-cached keys at least every 15 minutes, honors ``404``
immediately to revoke retired keys, and negative-caches unknown grammar-valid
kids without caching transient 5xx/network errors as absence.
"""

from __future__ import annotations

import json
import os
import ssl
import threading
import time
from collections.abc import Callable, Mapping
from typing import Any, Protocol

import httpx

try:
    import jwt
except ImportError as exc:  # pragma: no cover
    raise ImportError(
        "Install opensandbox[resolver-auth] to use opensandbox.resolver_auth"
    ) from exc

from .verifier import (
    VerifierConfig,
    VerifyError,
    is_valid_kid,
    precheck_credential_header,
    verify_credential,
)

#: Positive-cached keys refresh at least every 15 minutes (aligned with JWT TTL).
DEFAULT_MAX_CACHE_AGE_SECONDS = 900.0

#: Negative cache TTL for authoritative 404 misses.
DEFAULT_NEGATIVE_TTL_SECONDS = 300.0

#: Hard cap on cached kids per map to bound memory under sandbox churn.
DEFAULT_CACHE_CAP = 4096

#: Global cap on concurrent outbound JWKS fetches across distinct kids.
DEFAULT_MAX_CONCURRENT_FETCHES = 16


class Transport(Protocol):
    """Fetches a URL; returns ``(status_code, body_bytes)``. Test seam."""

    def __call__(self, url: str, *, timeout: float) -> tuple[int, bytes]: ...


class _HTTPXTransport:
    def __init__(
        self,
        *,
        ca_cert: str | os.PathLike[str] | ssl.SSLContext | None = None,
    ) -> None:
        if isinstance(ca_cert, bool):
            raise ValueError("TLS verification cannot be disabled; pass a CA path/SSLContext or None")
        verify: bool | ssl.SSLContext = True
        if ca_cert is not None:
            if isinstance(ca_cert, ssl.SSLContext):
                if ca_cert.verify_mode != ssl.CERT_REQUIRED or not ca_cert.check_hostname:
                    raise ValueError(
                        "TLS verification cannot be disabled; supplied SSLContext must set "
                        "verify_mode=CERT_REQUIRED and check_hostname=True"
                    )
                verify = ca_cert
            else:
                ca_path = os.fspath(ca_cert)
                if os.path.isdir(ca_path):
                    verify = ssl.create_default_context(capath=ca_path)
                else:
                    verify = ssl.create_default_context(cafile=ca_path)
        self._client = httpx.Client(follow_redirects=False, verify=verify)

    def __call__(self, url: str, *, timeout: float) -> tuple[int, bytes]:
        response = self._client.get(url, timeout=timeout)
        return response.status_code, response.content

    def close(self) -> None:
        self._client.close()


class JWKSFetchError(Exception):
    """Transient JWKS fetch failure (5xx, network, malformed body); never negative-cached."""


class JWKSClient:
    """Bounded-caching RFC 7517 JWKS client with one-call credential verification."""

    def __init__(
        self,
        config: VerifierConfig,
        *,
        transport: Transport | None = None,
        ca_cert: str | os.PathLike[str] | ssl.SSLContext | None = None,
        now: Callable[[], float] | None = None,
        max_cache_age: float = DEFAULT_MAX_CACHE_AGE_SECONDS,
        negative_ttl: float = DEFAULT_NEGATIVE_TTL_SECONDS,
        fetch_timeout: float = 5.0,
        cache_cap: int = DEFAULT_CACHE_CAP,
        max_concurrent_fetches: int = DEFAULT_MAX_CONCURRENT_FETCHES,
    ) -> None:
        if not config.jwks_base.startswith("https://"):
            raise ValueError(
                "jwks_base must be an https:// URL; TLS verification is never disabled"
            )
        if max_concurrent_fetches < 1:
            raise ValueError("max_concurrent_fetches must be >= 1")
        if cache_cap < 1:
            raise ValueError("cache_cap must be >= 1")
        self._config = config
        self._owned_transport: _HTTPXTransport | None = (
            _HTTPXTransport(ca_cert=ca_cert) if transport is None else None
        )
        self._transport: Transport = (
            transport if transport is not None else self._owned_transport  # type: ignore[assignment]
        )
        self._now = now or time.time
        self._max_cache_age = max_cache_age
        self._negative_ttl = negative_ttl
        self._fetch_timeout = fetch_timeout
        self._cache_cap = cache_cap

        self._lock = threading.Lock()
        self._keys: dict[str, tuple[Mapping[str, Any], float]] = {}
        self._misses: dict[str, float] = {}
        self._inflight: dict[str, threading.Lock] = {}
        self._fetch_semaphore = threading.BoundedSemaphore(max_concurrent_fetches)
        self._total_fetches = 0

    def close(self) -> None:
        """Close the underlying HTTP transport if owned by this client."""
        if self._owned_transport is not None:
            self._owned_transport.close()

    def __enter__(self) -> JWKSClient:
        return self

    def __exit__(self, *_exc: object) -> None:
        self.close()

    def verify(
        self,
        credential: str,
        *,
        document_subject: str,
        now: int | None = None,
    ) -> str:
        """Verify one ES512 credential, fetching its JWK from JWKS when needed."""
        _, parsed_kid = precheck_credential_header(
            credential,
            document_subject=document_subject,
            config=self._config,
        )
        try:
            jwk = self._key_for_kid(parsed_kid.raw)
        except JWKSFetchError as exc:
            raise VerifyError("unknown_kid", str(exc)) from exc
        if now is None:
            now = int(self._now())
        return verify_credential(
            credential,
            jwk=jwk,
            document_subject=document_subject,
            config=self._config,
            now=now,
        )

    @property
    def fetch_count(self) -> int:
        """Total JWKS fetch attempts (test/observability seam)."""
        with self._lock:
            return self._total_fetches

    def _key_for_kid(self, kid: str) -> Mapping[str, Any] | None:
        if not is_valid_kid(kid):
            raise VerifyError(
                "kid_grammar", "kid does not match the platform identifier grammar"
            )

        with self._lock:
            cached = self._keys.get(kid)
            if cached is not None and self._now() - cached[1] <= self._max_cache_age:
                return cached[0]
            missed_at = self._misses.get(kid)
            if missed_at is not None and self._now() - missed_at <= self._negative_ttl:
                return None
            flight = self._inflight.setdefault(kid, threading.Lock())
        with flight:
            now = self._now()
            try:
                with self._lock:
                    cached = self._keys.get(kid)
                    if cached is not None and now - cached[1] <= self._max_cache_age:
                        return cached[0]
                    missed_at = self._misses.get(kid)
                    if missed_at is not None and now - missed_at <= self._negative_ttl:
                        return None
                if not self._fetch_semaphore.acquire(timeout=self._fetch_timeout):
                    raise JWKSFetchError("JWKS fetch concurrency budget exhausted")
                try:
                    status, body = self._transport(
                        f"{self._config.jwks_base.rstrip('/')}/jwks/{kid}",
                        timeout=self._fetch_timeout,
                    )
                except Exception as exc:
                    with self._lock:
                        self._total_fetches += 1
                    raise JWKSFetchError(f"JWKS fetch failed: {exc}") from exc
                finally:
                    self._fetch_semaphore.release()
                with self._lock:
                    self._total_fetches += 1
                if status == 200:
                    jwk = self._parse_jwks(body, kid)
                    with self._lock:
                        self._record(self._keys, kid, (jwk, now))
                        self._misses.pop(kid, None)
                        self._sweep_locked(now)
                    return jwk
                if status == 404:
                    with self._lock:
                        self._record(self._misses, kid, now)
                        self._keys.pop(kid, None)
                        self._sweep_locked(now)
                    return None
                raise JWKSFetchError(f"JWKS fetch returned HTTP {status}")
            finally:
                with self._lock:
                    if self._inflight.get(kid) is flight:
                        del self._inflight[kid]

    def _sweep_locked(self, now: float) -> None:
        for stale_kid, missed_at in list(self._misses.items()):
            if now - missed_at > self._negative_ttl:
                del self._misses[stale_kid]
        for stale_kid, (_jwk, fetched_at) in list(self._keys.items()):
            if now - fetched_at > self._max_cache_age:
                del self._keys[stale_kid]

    def _parse_jwks(self, body: bytes, kid: str) -> Mapping[str, Any]:
        """Parse RFC 7517 ``{"keys": [<JWK>]}`` via PyJWKSet and select matching EC P-521 key."""
        try:
            payload = json.loads(body)
        except Exception as exc:
            raise JWKSFetchError("JWKS response is not JSON") from exc
        if not isinstance(payload, dict) or not isinstance(payload.get("keys"), list):
            raise JWKSFetchError(
                "JWKS response must be an RFC 7517 object with a 'keys' list"
            )
        raw_matches = [
            entry
            for entry in payload["keys"]
            if isinstance(entry, dict) and entry.get("kid") == kid
        ]
        if len(raw_matches) != 1:
            raise JWKSFetchError(
                f"JWKS response must contain exactly one key matching kid {kid!r}"
            )
        if "d" in raw_matches[0]:
            raise JWKSFetchError("JWKS entry must not carry private coordinate d")
        try:
            jwk_set = jwt.PyJWKSet.from_dict({"keys": raw_matches})
            pyjwk = jwk_set[kid]
        except Exception as exc:
            raise JWKSFetchError("JWKS entry is not a valid EC P-521 JWK") from exc
        if pyjwk.key_type != "EC" or raw_matches[0].get("crv") != "P-521":
            raise JWKSFetchError("JWKS entry is not a public EC P-521 JWK")
        return raw_matches[0]

    def _record(self, store: dict, kid: str, value: Any) -> None:
        store.pop(kid, None)
        store[kid] = value
        if len(store) > self._cache_cap:
            evict_count = max(1, len(store) // 2)
            for stale in list(store)[:evict_count]:
                del store[stale]
