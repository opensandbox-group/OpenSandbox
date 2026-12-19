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

"""Server-side lifecycle operation metrics for mutating sandbox routes."""

from __future__ import annotations

import logging
import re
from collections.abc import Awaitable, Callable
from time import perf_counter
from typing import Any, TypeVar

from fastapi import Request, Response
from fastapi.exceptions import RequestValidationError
from fastapi.routing import APIRoute
from starlette.exceptions import HTTPException as StarletteHTTPException

from opensandbox_server.integrations.otel import record_sandbox_operation
from opensandbox_server.services.constants import SandboxErrorCodes

logger = logging.getLogger(__name__)

LIFECYCLE_OPERATIONS = frozenset(
    {
        "create",
        "update_metadata",
        "delete",
        "pause",
        "resume",
        "renew",
        "create_snapshot",
        "delete_snapshot",
    }
)
_LIFECYCLE_OPERATION_ATTR = "__opensandbox_lifecycle_operation__"
_ERROR_CODE_PATTERN = re.compile(r"^[A-Z][A-Z0-9_]*(?:::[A-Z][A-Z0-9_]*)+$")

F = TypeVar("F", bound=Callable[..., Any])


def lifecycle_operation(operation: str) -> Callable[[F], F]:
    """Mark a route handler as a mutating lifecycle operation."""
    if operation not in LIFECYCLE_OPERATIONS:
        raise ValueError(f"Unsupported lifecycle operation: {operation}")

    def decorator(func: F) -> F:
        setattr(func, _LIFECYCLE_OPERATION_ATTR, operation)
        return func

    return decorator


def _error_code_from_exception(exc: BaseException) -> str:
    if isinstance(exc, RequestValidationError):
        return SandboxErrorCodes.INVALID_PARAMETER
    if isinstance(exc, StarletteHTTPException):
        detail = exc.detail
        if isinstance(detail, dict):
            code = detail.get("code")
            if isinstance(code, str):
                return code if _ERROR_CODE_PATTERN.fullmatch(code) else "OTHER"
        return f"HTTP_{exc.status_code}"
    return SandboxErrorCodes.UNKNOWN_ERROR


class LifecycleMetricsRoute(APIRoute):
    """Record duration and outcome for marked lifecycle route handlers."""

    def get_route_handler(self) -> Callable[[Request], Awaitable[Response]]:
        original_route_handler = super().get_route_handler()
        operation = getattr(self.endpoint, _LIFECYCLE_OPERATION_ATTR, None)
        if not isinstance(operation, str):
            return original_route_handler

        async def route_handler(request: Request) -> Response:
            started_at = perf_counter()
            outcome = "success"
            error_code: str | None = None
            try:
                response = await original_route_handler(request)
                status_code = getattr(response, "status_code", None)
                if isinstance(status_code, int) and not 200 <= status_code < 300:
                    outcome = "error"
                    error_code = f"HTTP_{status_code}"
                return response
            except Exception as exc:
                outcome = "error"
                error_code = _error_code_from_exception(exc)
                raise
            finally:
                try:
                    record_sandbox_operation(
                        duration_ms=(perf_counter() - started_at) * 1000.0,
                        operation=operation,
                        outcome=outcome,
                        error_code=error_code,
                    )
                except Exception:
                    logger.exception("Failed to record sandbox lifecycle operation metric")

        return route_handler
