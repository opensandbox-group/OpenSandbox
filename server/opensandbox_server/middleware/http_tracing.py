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

"""ASGI middleware for W3C Trace Context propagation and HTTP Server spans."""

from __future__ import annotations

import logging
from typing import Any

from opentelemetry import context as otel_context
from opentelemetry.trace import SpanKind, Status, StatusCode
from starlette.types import ASGIApp, Message, Receive, Scope, Send

from opensandbox_server.integrations.otel.tracing import (
    extract_http_context,
    get_tracer,
    is_tracing_enabled,
)
from opensandbox_server.middleware.http_metrics import _matched_route_path
from opensandbox_server.middleware.request_id import get_request_id

logger = logging.getLogger(__name__)

_SKIP_PATHS = frozenset({"/health"})


class HttpTracingMiddleware:
    """Extract W3C traceparent/tracestate and record low-cardinality HTTP SERVER spans.

    When trace export is disabled, incoming W3C Trace Context is still attached to
    the active OpenTelemetry context so downstream FastPath gRPC calls transparently
    propagate the caller's traceparent/tracestate.
    """

    def __init__(self, app: ASGIApp) -> None:
        self.app = app

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] != "http" or scope.get("path") in _SKIP_PATHS:
            await self.app(scope, receive, send)
            return

        parent_ctx = extract_http_context(scope.get("headers", ()))

        if not is_tracing_enabled():
            token = otel_context.attach(parent_ctx)
            try:
                await self.app(scope, receive, send)
            finally:
                otel_context.detach(token)
            return

        method = str(scope.get("method") or "UNKNOWN").upper()
        attrs: dict[str, Any] = {
            "http.request.method": method,
        }
        request_id = get_request_id()
        if request_id:
            attrs["opensandbox.request_id"] = request_id

        status_code = 500

        async def send_wrapper(message: Message) -> None:
            nonlocal status_code
            if message["type"] == "http.response.start":
                status_code = int(message["status"])
            await send(message)

        with get_tracer().start_as_current_span(
            method,
            context=parent_ctx,
            kind=SpanKind.SERVER,
            attributes=attrs,
        ) as span:
            try:
                await self.app(scope, receive, send_wrapper)
            except Exception as exc:
                status_code = 500
                span.record_exception(exc)
                span.set_status(Status(StatusCode.ERROR, str(exc)))
                raise
            finally:
                try:
                    route = _matched_route_path(scope)
                    if route and route != "unknown":
                        span.update_name(f"{method} {route}")
                        span.set_attribute("http.route", route)
                    span.set_attribute("http.response.status_code", status_code)

                    path_params = scope.get("path_params")
                    if isinstance(path_params, dict):
                        sandbox_id = path_params.get("sandbox_id")
                        if sandbox_id:
                            span.set_attribute("opensandbox.sandbox_id", str(sandbox_id))
                        snapshot_id = path_params.get("snapshot_id")
                        if snapshot_id:
                            span.set_attribute("opensandbox.snapshot_id", str(snapshot_id))

                    if status_code >= 500:
                        span.set_status(Status(StatusCode.ERROR))
                except Exception:  # pragma: no cover - defensive; never fail request
                    logger.exception("Failed to finalize HTTP tracing span")
