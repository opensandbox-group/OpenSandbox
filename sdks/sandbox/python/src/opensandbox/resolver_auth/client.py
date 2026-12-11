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

"""Resolver entry point for ES512 caller authentication (OSEP-0025)."""

from __future__ import annotations

import os
import ssl
from collections.abc import Callable, Iterable

from .jwks import (
    DEFAULT_MAX_CACHE_AGE_SECONDS,
    DEFAULT_MAX_CONCURRENT_FETCHES,
    DEFAULT_NEGATIVE_TTL_SECONDS,
    JWKSClient,
    Transport,
)
from .verifier import DEFAULT_ALLOWED_ALGS, DEFAULT_ISSUER, VerifierConfig

__all__ = ["CredentialVaultCallerAuth"]


class CredentialVaultCallerAuth:
    """Verifies ``OpenSandbox-Egress-Credential`` ES512 JWTs for a resolver."""

    def __init__(
        self,
        *,
        jwks_base: str,
        expected_aud: str | None = None,
        expected_audience: str | None = None,
        expected_issuer: str = DEFAULT_ISSUER,
        allowed_pools: Iterable[str] | None = None,
        allowed_algs: Iterable[str] = DEFAULT_ALLOWED_ALGS,
        ca_cert: str | os.PathLike[str] | ssl.SSLContext | None = None,
        transport: Transport | None = None,
        now: Callable[[], float] | None = None,
        max_cache_age: float = DEFAULT_MAX_CACHE_AGE_SECONDS,
        negative_ttl: float = DEFAULT_NEGATIVE_TTL_SECONDS,
        fetch_timeout: float = 5.0,
        max_concurrent_fetches: int = DEFAULT_MAX_CONCURRENT_FETCHES,
    ) -> None:
        if expected_aud is not None and expected_audience is not None and expected_aud != expected_audience:
            raise ValueError("Pass either expected_aud or expected_audience, not two different values")
        resolved_aud = expected_aud if expected_aud is not None else (expected_audience or "")
        if not resolved_aud:
            raise ValueError("expected_aud (or expected_audience) is required")
        self._config = VerifierConfig(
            jwks_base=jwks_base,
            expected_issuer=expected_issuer,
            expected_audience=resolved_aud,
            allowed_pools=frozenset(allowed_pools) if allowed_pools is not None else None,
            allowed_algs=frozenset(allowed_algs),
        )
        self._client = JWKSClient(
            self._config,
            transport=transport,
            ca_cert=ca_cert,
            now=now,
            max_cache_age=max_cache_age,
            negative_ttl=negative_ttl,
            fetch_timeout=fetch_timeout,
            max_concurrent_fetches=max_concurrent_fetches,
        )

    @property
    def config(self) -> VerifierConfig:
        return self._config

    @property
    def jwks_fetch_count(self) -> int:
        """Total JWKS fetches performed (observability/test seam)."""
        return self._client.fetch_count

    def close(self) -> None:
        """Close the underlying JWKS HTTP client."""
        self._client.close()

    def __enter__(self) -> CredentialVaultCallerAuth:
        return self

    def __exit__(self, *_exc: object) -> None:
        self.close()

    def verify_caller(
        self,
        credential: str,
        *,
        document_subject: str,
        now: int | None = None,
    ) -> str:
        """Verify one resolve request's ``OpenSandbox-Egress-Credential`` JWT.

        Returns the egress-attested subject (``JWT.sub``). Raises
        :class:`VerifyError` on any failure (map to HTTP 401).
        """
        return self._client.verify(
            credential, document_subject=document_subject, now=now
        )
