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

"""
Request ID middleware and logging context for OpenSandbox Lifecycle API.

Reads X-Request-ID from incoming requests (or generates one), stores it in
contextvars so that all logs emitted during that request can be correlated
by request_id. Response includes X-Request-ID for client-side tracing.

Implemented as a pure ASGI middleware (not BaseHTTPMiddleware) to avoid the
per-request stream/task_group/coroutine overhead that BaseHTTPMiddleware
imposes under high concurrency.
"""

import logging
import re
import uuid
from contextvars import ContextVar
from typing import Awaitable, Callable

from starlette.types import ASGIApp, Message, Receive, Scope, Send

# Context variable holding the current request ID for this async context.
# Used by RequestIdFilter to attach request_id to log records.
request_id_ctx: ContextVar[str | None] = ContextVar("request_id", default=None)

X_REQUEST_ID_HEADER = "X-Request-ID"
_MAX_REQUEST_ID_LENGTH = 128
# Printable ASCII without control chars, whitespace/newlines, or log-framing brackets.
_SAFE_REQUEST_ID_RE = re.compile(r"^[A-Za-z0-9._:/@+-]{1,128}$")


def sanitize_request_id(raw: str | None) -> str:
    """Return stripped request ID if safe for logs/headers, else generate a fresh UUID hex."""
    if raw is not None:
        candidate = raw.strip()
        if 0 < len(candidate) <= _MAX_REQUEST_ID_LENGTH and _SAFE_REQUEST_ID_RE.fullmatch(candidate):
            return candidate
    return uuid.uuid4().hex


def get_request_id() -> str | None:
    """Return the current request ID in this async context, or None."""
    return request_id_ctx.get()


class RequestIdMiddleware:
    """
    Pure ASGI middleware that sets request ID from X-Request-ID header or generates one.

    The ID is stored in a context variable so that any code (including service
    layer) running in the same request context can correlate logs via
    RequestIdFilter without passing request_id explicitly.
    """

    def __init__(self, app: ASGIApp) -> None:
        self.app = app

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] != "http":
            await self.app(scope, receive, send)
            return

        # Extract or generate request ID from request headers.
        raw = _get_header(scope, X_REQUEST_ID_HEADER)
        request_id = (raw and raw.strip()) or uuid.uuid4().hex
        token = request_id_ctx.set(request_id)

        async def send_with_request_id(message: Message) -> None:
            if message["type"] == "http.response.start":
                headers = message.get("headers", [])
                # Avoid duplicate X-Request-ID if downstream already set one.
                has_rid = any(
                    k.lower() == X_REQUEST_ID_HEADER.lower().encode()
                    for k, _ in headers
                )
                if not has_rid:
                    headers = list(headers)
                    headers.append(
                        (X_REQUEST_ID_HEADER.lower().encode(), request_id.encode())
                    )
                    message["headers"] = headers
            await send(message)

        try:
            await self.app(scope, receive, send_with_request_id)
        finally:
            request_id_ctx.reset(token)


def _get_header(scope: Scope, name: str) -> str | None:
    """Read a header from the ASGI scope (case-insensitive)."""
    target = name.lower().encode()
    for key, value in scope.get("headers", []):
        if key == target:
            return value.decode()
    return None


class RequestIdFilter(logging.Filter):
    """
    Inject the current request_id from context into each log record.

    Attach this filter to handlers whose formatter uses %(request_id)s.
    When no request context (e.g. startup or health check), request_id is "-".
    """

    def filter(self, record: logging.LogRecord) -> bool:
        rid = get_request_id()
        setattr(record, "request_id", rid if rid else "-")
        return True
