# Copyright 2025 The OpenSandbox Authors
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

"""
Authentication middleware for OpenSandbox Lifecycle API.

Supports two modes:
- Single-tenant: validates against server.api_key (legacy)
- Multi-tenant: delegates to a TenantProvider for key→tenant resolution
"""

import asyncio
import hashlib
import hmac
import logging
import posixpath
import re
from typing import Callable, Optional

from fastapi import Request, Response, status
from fastapi.responses import JSONResponse
from starlette.middleware.base import BaseHTTPMiddleware

from opensandbox_server.config import AppConfig, get_config
from opensandbox_server.services.egress_signing import is_valid_kid
from opensandbox_server.tenants.configmap_provider import ConfigMapTenantProvider
from opensandbox_server.tenants.context import set_admin_context, set_current_tenant
from opensandbox_server.tenants.file_provider import FileTenantProvider
from opensandbox_server.tenants.http_provider import HTTPTenantProvider
from opensandbox_server.tenants.provider import TenantProvider, TenantProviderUnavailable

logger = logging.getLogger(__name__)

SANDBOX_API_KEY_HEADER = "OPEN-SANDBOX-API-KEY"
ADMIN_READ_ONLY_ERROR_CODE = "ADMIN_READ_ONLY"
ADMIN_READ_ONLY_METHODS = frozenset({"GET", "HEAD", "OPTIONS"})


class AuthMiddleware(BaseHTTPMiddleware):
    """
    Middleware for API Key authentication.

    Validates the OPEN-SANDBOX-API-KEY header for all requests except health check.
    Returns 401 Unauthorized if authentication fails.
    """

    EXEMPT_PATHS = frozenset(
        {"/health", "/version", "/docs", "/docs/oauth2-redirect", "/redoc", "/openapi.json"}
    )

    # Strict pattern for proxy-to-sandbox: /sandboxes/{id}/proxy/{port}/... with numeric port only.
    # Matches the actual route in proxy.py; rejects path traversal (..) and malformed port.
    _PROXY_PATH_RE = re.compile(r"^(/v1)?/sandboxes/[^/]+/proxy/\d+(/|$)")

    # Broad deny pattern for admin keys: FastAPI's `port: int` accepts spellings like `+8080`,
    # so admin denial blocks the entire proxy subtree regardless of port spelling.
    _ADMIN_PROXY_PATH_RE = re.compile(r"^(?:/v1)?/sandboxes/[^/]+/proxy(?:/|$)")

    # Endpoint resolution mints signed gateway routes and returns data-plane access tokens
    # (execd/egress/secure-access), so read-only admin keys must not access it.
    _ENDPOINT_PATH_RE = re.compile(r"^(?:/v1)?/sandboxes/[^/]+/endpoints(?:/|$)")

    # Strict pattern for public JWKS: GET (/v1)?/credential-vault/jwks/<valid-kid>.
    # Blocks "..", encoded slashes, extra segments, and non-GET methods.
    _JWKS_PATH_RE = re.compile(r"^(?:/v1)?/credential-vault/jwks/([^/]+)$")

    @staticmethod
    def _is_proxy_path(path: str) -> bool:
        """True only for the exact proxy-route shape; rejects path traversal (..)."""
        if ".." in path:
            return False
        return bool(AuthMiddleware._PROXY_PATH_RE.match(path))

    @staticmethod
    def _is_admin_denied_data_plane_path(path: str) -> tuple[bool, str]:
        """Return (denied, reason) for routes that grant data-plane access or credentials.

        Normalizes path segments (including POSIX leading double-slash) so traversal
        or duplicate slashes cannot bypass denial, and denies the entire proxy and
        endpoint subtrees regardless of port spelling (e.g. ``+8080``).
        """
        normalized = re.sub(r"/+", "/", posixpath.normpath(path)) if path else ""
        if (
            AuthMiddleware._ADMIN_PROXY_PATH_RE.match(path)
            or AuthMiddleware._ADMIN_PROXY_PATH_RE.match(normalized)
        ):
            return True, "proxy"
        if AuthMiddleware._ENDPOINT_PATH_RE.match(path) or AuthMiddleware._ENDPOINT_PATH_RE.match(normalized):
            return True, "endpoint"
        return False, ""

    @staticmethod
    def _route_relative_path(request: Request) -> str:
        """Return the router-relative ASGI path with any mounted root_path prefix stripped."""
        path = str(request.scope.get("path") or "")
        root_path = str(request.scope.get("root_path") or "").rstrip("/")
        if not root_path or not path.startswith(root_path):
            return path
        if path == root_path:
            return ""
        if path[len(root_path)] == "/":
            return path[len(root_path) :]
        return path

    @staticmethod
    def _is_admin_denied_data_plane_request(request: Request) -> tuple[bool, str]:
        """Check both the router-relative path (respecting ASGI root_path) and full URL path."""
        candidates = (
            AuthMiddleware._route_relative_path(request),
            str(request.scope.get("path") or ""),
            request.url.path,
        )
        for candidate in candidates:
            if not candidate:
                continue
            denied, kind = AuthMiddleware._is_admin_denied_data_plane_path(candidate)
            if denied:
                return True, kind
        return False, ""

    @staticmethod
    def _is_jwks_request(request: Request) -> bool:
        """True only for GET (/v1)?/credential-vault/jwks/<valid-kid> with no traversal or encoded slashes."""
        if request.method != "GET":
            return False
        raw_path = request.scope.get("raw_path")
        if isinstance(raw_path, (bytes, bytearray)):
            raw_text = raw_path.decode("latin-1")
            if ".." in raw_text or "%2f" in raw_text.lower() or "%5c" in raw_text.lower() or "%2e" in raw_text.lower():
                return False
        path = request.url.path
        if ".." in path:
            return False
        match = AuthMiddleware._JWKS_PATH_RE.fullmatch(path)
        if match is None:
            return False
        return is_valid_kid(match.group(1))

    def __init__(self, app, config: Optional[AppConfig] = None, tenant_provider: Optional[TenantProvider] = None):
        super().__init__(app)
        self.config = config or get_config()
        self.tenant_provider = tenant_provider
        self.valid_api_keys = self._load_api_keys()
        self.admin_api_keys = self._load_admin_api_keys()
        self._admin_api_key_bytes = tuple(key.encode("utf-8") for key in self.admin_api_keys)

    def _load_api_keys(self) -> set:
        api_key = self.config.server.api_key
        if api_key and api_key.strip():
            return {api_key}
        return set()

    def _load_admin_api_keys(self) -> tuple[str, ...]:
        tenants_cfg = self.config.tenants
        if tenants_cfg is None or not tenants_cfg.admin_api_keys:
            return ()
        return tuple(key for key in tenants_cfg.admin_api_keys if key and key.strip())

    def _is_admin_api_key(self, api_key: str) -> bool:
        if not self._admin_api_key_bytes:
            return False
        # Compare UTF-8 bytes so non-ASCII keys/headers never raise TypeError in compare_digest.
        api_key_bytes = api_key.encode("utf-8")
        matched = False
        for candidate in self._admin_api_key_bytes:
            if hmac.compare_digest(api_key_bytes, candidate):
                matched = True
        return matched

    @staticmethod
    def _admin_key_fingerprint(api_key: str) -> str:
        """Return a short non-reversible identifier for audit logs (never log raw keys)."""
        return f"sha256:{hashlib.sha256(api_key.encode('utf-8')).hexdigest()[:8]}"

    @property
    def _is_multi_tenant(self) -> bool:
        return self.tenant_provider is not None

    async def dispatch(self, request: Request, call_next: Callable) -> Response:
        set_admin_context(False)

        if request.url.path in self.EXEMPT_PATHS:
            return await call_next(request)

        if self._is_jwks_request(request):
            return await call_next(request)

        if self._is_proxy_path(request.url.path) and not self._is_multi_tenant:
            return await call_next(request)

        # If no API keys configured AND no tenant provider → skip auth
        if not self._is_multi_tenant and not self.valid_api_keys:
            return await call_next(request)

        api_key = request.headers.get(SANDBOX_API_KEY_HEADER)

        if not api_key:
            return JSONResponse(
                status_code=status.HTTP_401_UNAUTHORIZED,
                content={
                    "code": "MISSING_API_KEY",
                    "message": "Authentication credentials are missing. "
                              f"Provide API key via {SANDBOX_API_KEY_HEADER} header.",
                },
            )

        if self._is_multi_tenant:
            return await self._authenticate_multi_tenant(api_key, request, call_next)
        else:
            return await self._authenticate_single_tenant(api_key, request, call_next)

    async def _authenticate_multi_tenant(
        self, api_key: str, request: Request, call_next: Callable
    ) -> Response:
        assert self.tenant_provider is not None
        provider_unavailable: Optional[TenantProviderUnavailable] = None
        tenant = None
        try:
            if isinstance(self.tenant_provider, (FileTenantProvider, ConfigMapTenantProvider)):
                tenant = self.tenant_provider.lookup(api_key)
            elif isinstance(self.tenant_provider, HTTPTenantProvider):
                hit, cached_tenant = self.tenant_provider.lookup_cached(api_key)
                tenant = (
                    cached_tenant
                    if hit
                    else await asyncio.to_thread(self.tenant_provider.lookup, api_key)
                )
            else:
                tenant = await asyncio.to_thread(self.tenant_provider.lookup, api_key)
        except TenantProviderUnavailable as e:
            provider_unavailable = e

        if tenant is not None:
            set_current_tenant(tenant)
            set_admin_context(False)
            request.state.tenant = tenant
            request.state.is_admin = False
            return await call_next(request)

        if self._is_admin_api_key(api_key):
            fingerprint = self._admin_key_fingerprint(api_key)
            if provider_unavailable is not None:
                logger.warning(
                    "Tenant provider unavailable (%s); authenticated read-only admin key "
                    "(key=%s method=%s path=%s)",
                    provider_unavailable,
                    fingerprint,
                    request.method,
                    request.url.path,
                )

            denied_data_plane, denied_kind = self._is_admin_denied_data_plane_request(request)
            if denied_data_plane:
                logger.warning(
                    "Admin API key denied on %s route (key=%s method=%s path=%s)",
                    denied_kind,
                    fingerprint,
                    request.method,
                    request.url.path,
                )
                reason_msg = (
                    "Admin API keys are read-only and cannot access sandbox proxy routes. "
                    "Use a tenant API key instead."
                    if denied_kind == "proxy"
                    else "Admin API keys are read-only and cannot resolve sandbox endpoints or data-plane credentials. "
                    "Use a tenant API key instead."
                )
                return JSONResponse(
                    status_code=status.HTTP_403_FORBIDDEN,
                    content={
                        "code": ADMIN_READ_ONLY_ERROR_CODE,
                        "message": reason_msg,
                    },
                )

            if request.method.upper() not in ADMIN_READ_ONLY_METHODS:
                logger.warning(
                    "Admin API key denied on write operation (key=%s method=%s path=%s)",
                    fingerprint,
                    request.method,
                    request.url.path,
                )
                return JSONResponse(
                    status_code=status.HTTP_403_FORBIDDEN,
                    content={
                        "code": ADMIN_READ_ONLY_ERROR_CODE,
                        "message": "Admin API keys are read-only and cannot perform write operations. "
                                   "Use a tenant API key instead.",
                    },
                )

            logger.info(
                "Admin API key authenticated (key=%s method=%s path=%s)",
                fingerprint,
                request.method,
                request.url.path,
            )
            set_current_tenant(None)
            set_admin_context(True)
            request.state.tenant = None
            request.state.is_admin = True
            return await call_next(request)

        if provider_unavailable is not None:
            logger.error(f"Tenant provider unavailable: {provider_unavailable}")
            return JSONResponse(
                status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                content={
                    "code": "TENANT_PROVIDER_UNAVAILABLE",
                    "message": "Tenant authentication service is temporarily unavailable.",
                },
            )

        return JSONResponse(
            status_code=status.HTTP_401_UNAUTHORIZED,
            content={
                "code": "INVALID_API_KEY",
                "message": "Authentication credentials are invalid. "
                          "Check your API key and try again.",
            },
        )

    async def _authenticate_single_tenant(
        self, api_key: str, request: Request, call_next: Callable
    ) -> Response:
        if self.valid_api_keys and not any(
            hmac.compare_digest(api_key.encode("utf-8"), valid.encode("utf-8"))
            for valid in self.valid_api_keys
        ):
            return JSONResponse(
                status_code=status.HTTP_401_UNAUTHORIZED,
                content={
                    "code": "INVALID_API_KEY",
                    "message": "Authentication credentials are invalid. "
                              "Check your API key and try again.",
                },
            )

        set_current_tenant(None)
        set_admin_context(False)
        response = await call_next(request)
        return response
