# Copyright 2025 Alibaba Group Holding Ltd.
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

This module implements API Key authentication as specified in the OpenAPI spec.
API keys are configured via config.toml and validated against the OPEN-SANDBOX-API-KEY header.

Implemented as a pure ASGI middleware (not BaseHTTPMiddleware) to avoid the
per-request stream/task_group/coroutine overhead that BaseHTTPMiddleware
imposes under high concurrency.
"""

import json
import re
from typing import Optional

from opensandbox_server.config import AppConfig, get_config
from starlette.types import ASGIApp, Receive, Scope, Send

SANDBOX_API_KEY_HEADER = "OPEN-SANDBOX-API-KEY"

# Lowercase bytes for ASGI header comparison.
_API_KEY_HEADER_LB = SANDBOX_API_KEY_HEADER.lower().encode()


class AuthMiddleware:
    """
    Pure ASGI middleware for API Key authentication.

    Validates the OPEN-SANDBOX-API-KEY header for all requests except health check.
    Returns 401 Unauthorized if authentication fails.
    """

    # Paths that don't require authentication
    EXEMPT_PATHS = ["/health", "/docs", "/redoc", "/openapi.json"]

    # Strict pattern for proxy-to-sandbox: /sandboxes/{id}/proxy/{port}/... with numeric port only.
    # Matches the actual route in proxy.py; rejects path traversal (..) and malformed port.
    _PROXY_PATH_RE = re.compile(r"^(/v1)?/sandboxes/[^/]+/proxy/\d+(/|$)")

    @staticmethod
    def _is_proxy_path(path: str) -> bool:
        """True only for the exact proxy-route shape; rejects path traversal (..)."""
        if ".." in path:
            return False
        return bool(AuthMiddleware._PROXY_PATH_RE.match(path))

    def __init__(self, app: ASGIApp, config: Optional[AppConfig] = None) -> None:
        """
        Initialize authentication middleware.

        Args:
            app: ASGI application instance
            config: Optional application configuration (for dependency injection)
        """
        self.app = app
        self.config = config or get_config()
        # Read the API key directly from config; suitable for dev/test usage
        self.valid_api_keys = self._load_api_keys()

    def _load_api_keys(self) -> set:
        """
        Load valid API keys from configuration.

        Returns:
            set: Set of valid API keys
        """
        # Supports a single API key from config; extend later for secret managers
        api_key = self.config.server.api_key
        # Treat empty string as no key configured
        if api_key and api_key.strip():
            return {api_key}
        return set()

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] != "http":
            await self.app(scope, receive, send)
            return

        path = scope["path"]

        # Skip authentication for exempt paths
        if any(path.startswith(exempt) for exempt in self.EXEMPT_PATHS):
            await self.app(scope, receive, send)
            return

        # Skip authentication only for the exact proxy-to-sandbox route shape
        # (no path traversal, no loose substring match)
        if self._is_proxy_path(path):
            await self.app(scope, receive, send)
            return

        # If no API keys are configured, skip authentication
        if not self.valid_api_keys:
            await self.app(scope, receive, send)
            return

        # Extract API key from header
        api_key = _get_header(scope, _API_KEY_HEADER_LB)

        # Validate API key
        if not api_key:
            await _send_json_response(
                send,
                status_code=401,
                body={
                    "code": "MISSING_API_KEY",
                    "message": "Authentication credentials are missing. "
                    f"Provide API key via {SANDBOX_API_KEY_HEADER} header.",
                },
            )
            return

        # Enforce strict comparison whenever API keys are configured
        if api_key not in self.valid_api_keys:
            await _send_json_response(
                send,
                status_code=401,
                body={
                    "code": "INVALID_API_KEY",
                    "message": "Authentication credentials are invalid. "
                    "Check your API key and try again.",
                },
            )
            return

        # Authentication successful, proceed to next middleware/handler
        await self.app(scope, receive, send)


def _get_header(scope: Scope, name_lower_bytes: bytes) -> str | None:
    """Read a header from the ASGI scope by its lowercase bytes name."""
    for key, value in scope.get("headers", []):
        if key == name_lower_bytes:
            return value.decode()
    return None


async def _send_json_response(send: Send, status_code: int, body: dict) -> None:
    """Send a JSON response directly via the ASGI send callable."""
    payload = json.dumps(body).encode()
    await send(
        {
            "type": "http.response.start",
            "status": status_code,
            "headers": [
                (b"content-type", b"application/json"),
                (b"content-length", str(len(payload)).encode()),
            ],
        }
    )
    await send(
        {
            "type": "http.response.body",
            "body": payload,
        }
    )
