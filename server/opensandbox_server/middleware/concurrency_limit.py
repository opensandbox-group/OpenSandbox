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

"""Pure ASGI middleware enforcing in-flight HTTP concurrency limits.

Enforcing ``server.limit_concurrency`` at the ASGI layer rather than in uvicorn
lets kubelet liveness/readiness probes (``/health``) and ``/version`` bypass
backpressure, ensures rejected 503 responses are observed by HTTP metrics and
return the standard JSON error schema, and counts only active in-flight HTTP
requests instead of idle keep-alive sockets.
"""

from __future__ import annotations

import logging
from typing import Optional

from fastapi.responses import JSONResponse
from starlette.types import ASGIApp, Receive, Scope, Send

logger = logging.getLogger(__name__)

EXEMPT_PATHS: frozenset[str] = frozenset({"/health", "/version"})
CONCURRENCY_LIMIT_ERROR_CODE = "SERVER::CONCURRENCY_LIMIT_EXCEEDED"
CONCURRENCY_LIMIT_ERROR_MESSAGE = "Server concurrency limit exceeded; retry later."
CONCURRENCY_LIMIT_RETRY_AFTER_SECONDS = 1


class ConcurrencyLimitMiddleware:
    """Cap concurrent in-flight HTTP requests while exempting probe endpoints."""

    def __init__(
        self,
        app: ASGIApp,
        limit: Optional[int] = None,
        exempt_paths: frozenset[str] = EXEMPT_PATHS,
    ) -> None:
        self.app = app
        self.limit = limit
        self.exempt_paths = exempt_paths
        self._in_flight = 0

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if (
            self.limit is None
            or scope["type"] != "http"
            or scope.get("path") in self.exempt_paths
        ):
            await self.app(scope, receive, send)
            return

        # Single-threaded event loop: check and increment have no intervening
        # await, so admission stays atomic without an extra lock/semaphore.
        if self._in_flight >= self.limit:
            logger.warning(
                "Exceeded HTTP concurrency limit (%d in-flight); rejecting %s %s with 503",
                self.limit,
                scope.get("method", "UNKNOWN"),
                scope.get("path", ""),
            )
            response = JSONResponse(
                status_code=503,
                headers={"Retry-After": str(CONCURRENCY_LIMIT_RETRY_AFTER_SECONDS)},
                content={
                    "code": CONCURRENCY_LIMIT_ERROR_CODE,
                    "message": CONCURRENCY_LIMIT_ERROR_MESSAGE,
                },
            )
            await response(scope, receive, send)
            return

        self._in_flight += 1
        try:
            await self.app(scope, receive, send)
        finally:
            self._in_flight -= 1
