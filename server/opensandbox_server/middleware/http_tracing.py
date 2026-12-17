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
import re
import time
from typing import Any

from opentelemetry import context as otel_context
from opentelemetry import trace
from opentelemetry.sdk.trace.id_generator import RandomIdGenerator
from opentelemetry.trace import (
    NonRecordingSpan,
    Span,
    SpanContext,
    SpanKind,
    Status,
    StatusCode,
    TraceFlags,
)
from starlette.types import ASGIApp, Message, Receive, Scope, Send

from opensandbox_server.integrations.otel.tracing import (
    extract_http_context,
    get_tracer,
    is_tracing_enabled,
)
from opensandbox_server.middleware.http_metrics import _matched_route_path
from opensandbox_server.middleware.request_id import get_request_id

logger = logging.getLogger(__name__)

_SKIP_PATHS = frozenset({"/health", "/version"})
# High-frequency single-resource status polling endpoints (GET only). When
# called without an explicit sampled traceparent, fast 2xx polls drop tracing
# (and propagate an unsampled parent context so downstream FastPath/fast-sandbox
# spans are also dropped); slow, non-2xx, or failing polls still emit a span.
_POLLING_PATH_RE = re.compile(r"^(/v1)?/(sandboxes|snapshots)/[^/]+$")
_POLLING_SLOW_THRESHOLD_NS = 500_000_000  # 500ms
_ID_GENERATOR = RandomIdGenerator()


def _is_polling_request(method: str, path: str) -> bool:
    return method == "GET" and bool(_POLLING_PATH_RE.fullmatch(path))


def _has_sampled_parent(parent_ctx: otel_context.Context) -> bool:
    sc = trace.get_current_span(parent_ctx).get_span_context()
    return sc.is_valid and bool(sc.trace_flags.sampled)


def _unsampled_polling_context() -> otel_context.Context:
    sc = SpanContext(
        trace_id=_ID_GENERATOR.generate_trace_id(),
        span_id=_ID_GENERATOR.generate_span_id(),
        is_remote=False,
        trace_flags=TraceFlags(0x00),
    )
    return trace.set_span_in_context(NonRecordingSpan(sc), otel_context.Context())


def _finalize_http_span(span: Span, scope: Scope, method: str, status_code: int) -> None:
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
        path = str(scope.get("path") or "")
        if _is_polling_request(method, path) and not _has_sampled_parent(parent_ctx):
            await self._handle_untraced_polling(scope, receive, send, method, parent_ctx)
            return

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
                    _finalize_http_span(span, scope, method, status_code)
                except Exception:  # pragma: no cover - defensive; never fail request
                    logger.exception("Failed to finalize HTTP tracing span")

    async def _handle_untraced_polling(
        self,
        scope: Scope,
        receive: Receive,
        send: Send,
        method: str,
        parent_ctx: otel_context.Context,
    ) -> None:
        started_wall_ns = time.time_ns()
        started_mono_ns = time.perf_counter_ns()
        status_code = 500
        raised_exc: Exception | None = None

        async def send_wrapper(message: Message) -> None:
            nonlocal status_code
            if message["type"] == "http.response.start":
                status_code = int(message["status"])
            await send(message)

        # If the caller already supplied a valid unsampled (-00) W3C traceparent,
        # retain that context (and tracestate) verbatim and honor its unsampled
        # decision. Otherwise synthesize an unsampled SpanContext so downstream
        # ParentBased samplers also drop child spans for quiet polls.
        has_valid_parent = trace.get_current_span(parent_ctx).get_span_context().is_valid
        active_ctx = parent_ctx if has_valid_parent else _unsampled_polling_context()

        token = otel_context.attach(active_ctx)
        try:
            await self.app(scope, receive, send_wrapper)
        except Exception as exc:
            status_code = 500
            raised_exc = exc
            raise
        finally:
            otel_context.detach(token)
            if not has_valid_parent:
                elapsed_ns = max(0, time.perf_counter_ns() - started_mono_ns)
                ended_wall_ns = started_wall_ns + elapsed_ns
                reason = ""
                if raised_exc is not None:
                    reason = "error"
                elif status_code < 200 or status_code >= 300:
                    reason = "non_2xx"
                elif elapsed_ns >= _POLLING_SLOW_THRESHOLD_NS:
                    reason = "slow"

                if reason:
                    try:
                        attrs: dict[str, Any] = {
                            "http.request.method": method,
                            "opensandbox.polling_sampled_reason": reason,
                        }
                        request_id = get_request_id()
                        if request_id:
                            attrs["opensandbox.request_id"] = request_id
                        span = get_tracer().start_span(
                            method,
                            context=otel_context.Context(),
                            kind=SpanKind.SERVER,
                            attributes=attrs,
                            start_time=started_wall_ns,
                        )
                        if raised_exc is not None:
                            span.record_exception(raised_exc)
                            span.set_status(Status(StatusCode.ERROR, str(raised_exc)))
                        _finalize_http_span(span, scope, method, status_code)
                        span.end(end_time=ended_wall_ns)
                    except Exception:  # pragma: no cover - defensive; never fail request
                        logger.exception("Failed to emit conditional polling span")
