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

"""Sync and grpc.aio client interceptors for FastPath W3C trace propagation."""

from __future__ import annotations

from collections import namedtuple
import inspect
from typing import Any

import grpc
import grpc.aio
from opentelemetry.trace import Span, SpanKind, Status, StatusCode

from opensandbox_server.integrations.otel.tracing import (
    get_tracer,
    inject_grpc_metadata,
    is_tracing_enabled,
)

_CallDetails = namedtuple(
    "_CallDetails", "method timeout metadata credentials wait_for_ready compression"
)


class _ClientCallDetails(_CallDetails, grpc.ClientCallDetails):
    pass


def _parse_rpc_method(raw_method: str | bytes) -> tuple[str, str, str]:
    """Split '/pkg.Service/Method' into ('pkg.Service/Method', 'pkg.Service', 'Method')."""
    method_str = (
        raw_method.decode("utf-8", errors="replace")
        if isinstance(raw_method, bytes)
        else str(raw_method)
    )
    trimmed = method_str.lstrip("/")
    if "/" in trimmed:
        service, method = trimmed.split("/", 1)
        return trimmed, service, method
    return trimmed or "grpc", "", trimmed or "grpc"


def _non_empty_str(value: Any) -> str:
    return value if isinstance(value, str) and value else ""


def _request_trace_attributes(request: Any) -> dict[str, str]:
    """Extract low-overhead fast-sandbox lifecycle identity attributes from a gRPC request."""
    attrs: dict[str, str] = {}
    if request is None:
        return attrs

    # CreateRootfsSandboxRequest wraps CreateSandboxRequest in `create`.
    create_req = getattr(request, "create", None)
    request_id = _non_empty_str(getattr(request, "request_id", None)) or _non_empty_str(
        getattr(create_req, "request_id", None)
    )
    if request_id:
        attrs["fast_sandbox.request_id"] = request_id

    namespace = _non_empty_str(getattr(request, "namespace", None)) or _non_empty_str(
        getattr(create_req, "namespace", None)
    )
    sandbox_name = _non_empty_str(getattr(request, "sandbox_name", None))
    sandbox_uid = ""

    sandbox_ref = getattr(request, "sandbox", None)
    if sandbox_ref is not None:
        sandbox_uid = _non_empty_str(getattr(sandbox_ref, "expected_uid", None))
        nn = getattr(sandbox_ref, "namespaced_name", None)
        if nn is not None:
            namespace = namespace or _non_empty_str(getattr(nn, "namespace", None))
            sandbox_name = sandbox_name or _non_empty_str(getattr(nn, "name", None))

    snapshot_ref = getattr(request, "snapshot", None)
    if snapshot_ref is not None:
        namespace = namespace or _non_empty_str(getattr(snapshot_ref, "namespace", None))
        snap_nn = getattr(snapshot_ref, "namespaced_name", None)
        if snap_nn is not None:
            namespace = namespace or _non_empty_str(getattr(snap_nn, "namespace", None))
            snapshot_name = _non_empty_str(getattr(snap_nn, "name", None))
        else:
            snapshot_name = _non_empty_str(getattr(snapshot_ref, "name", None))
        if snapshot_name:
            attrs["fast_sandbox.snapshot_name"] = snapshot_name

    if namespace:
        attrs["fast_sandbox.namespace"] = namespace
    if sandbox_name:
        attrs["fast_sandbox.sandbox_name"] = sandbox_name
    if sandbox_uid:
        attrs["fast_sandbox.sandbox_uid"] = sandbox_uid

    handler = _non_empty_str(getattr(request, "handler", None))
    if handler:
        attrs["fast_sandbox.action_handler"] = handler

    return attrs


def _record_grpc_status(span: Span, code: Any, exc: BaseException | None = None) -> None:
    if isinstance(code, grpc.StatusCode):
        span.set_attribute("rpc.grpc.status_code", code.value[0])
        if code != grpc.StatusCode.OK:
            if exc is not None:
                span.record_exception(exc)
            message = exc.details() if isinstance(exc, grpc.RpcError) and exc.details() else code.name
            span.set_status(Status(StatusCode.ERROR, message))
    elif exc is not None:
        span.record_exception(exc)
        span.set_status(Status(StatusCode.ERROR, str(exc)))


class TracingInterceptor(grpc.UnaryUnaryClientInterceptor):
    """Sync gRPC client interceptor: CLIENT span + W3C traceparent/tracestate injection."""

    def intercept_unary_unary(self, continuation, client_call_details, request):
        if not is_tracing_enabled():
            metadata = inject_grpc_metadata(client_call_details.metadata)
            details = _ClientCallDetails(
                client_call_details.method,
                client_call_details.timeout,
                metadata,
                client_call_details.credentials,
                client_call_details.wait_for_ready,
                client_call_details.compression,
            )
            return continuation(details, request)

        span_name, service, method = _parse_rpc_method(client_call_details.method)
        attrs: dict[str, Any] = {
            "rpc.system": "grpc",
            "rpc.service": service,
            "rpc.method": method,
        }
        attrs.update(_request_trace_attributes(request))

        with get_tracer().start_as_current_span(
            span_name,
            kind=SpanKind.CLIENT,
            attributes=attrs,
        ) as span:
            metadata = inject_grpc_metadata(client_call_details.metadata)
            details = _ClientCallDetails(
                client_call_details.method,
                client_call_details.timeout,
                metadata,
                client_call_details.credentials,
                client_call_details.wait_for_ready,
                client_call_details.compression,
            )
            try:
                outcome = continuation(details, request)
            except Exception as exc:
                code = exc.code() if isinstance(exc, grpc.RpcError) else None
                _record_grpc_status(span, code, exc)
                raise

            code_fn = getattr(outcome, "code", None)
            exc_fn = getattr(outcome, "exception", None)
            code = code_fn() if callable(code_fn) else None
            exc = exc_fn() if callable(exc_fn) else None
            if code is None and exc is None:
                code = grpc.StatusCode.OK
            _record_grpc_status(span, code, exc if isinstance(exc, BaseException) else None)
            return outcome


def _aio_metadata_items(raw_metadata: Any) -> list[tuple[str, str | bytes]]:
    if not raw_metadata:
        return []
    return [(k, v) for k, v in raw_metadata]


class AsyncTracingInterceptor(grpc.aio.UnaryUnaryClientInterceptor):
    """Async grpc.aio client interceptor: CLIENT span + W3C traceparent/tracestate injection."""

    async def intercept_unary_unary(self, continuation, client_call_details, request):
        if not is_tracing_enabled():
            injected = inject_grpc_metadata(_aio_metadata_items(client_call_details.metadata))
            new_details = grpc.aio.ClientCallDetails(
                method=client_call_details.method,
                timeout=client_call_details.timeout,
                metadata=grpc.aio.Metadata(*injected),
                credentials=client_call_details.credentials,
                wait_for_ready=client_call_details.wait_for_ready,
            )
            return await continuation(new_details, request)

        span_name, service, method = _parse_rpc_method(client_call_details.method)
        attrs: dict[str, Any] = {
            "rpc.system": "grpc",
            "rpc.service": service,
            "rpc.method": method,
        }
        attrs.update(_request_trace_attributes(request))

        with get_tracer().start_as_current_span(
            span_name,
            kind=SpanKind.CLIENT,
            attributes=attrs,
        ) as span:
            injected = inject_grpc_metadata(_aio_metadata_items(client_call_details.metadata))
            new_details = grpc.aio.ClientCallDetails(
                method=client_call_details.method,
                timeout=client_call_details.timeout,
                metadata=grpc.aio.Metadata(*injected),
                credentials=client_call_details.credentials,
                wait_for_ready=client_call_details.wait_for_ready,
            )
            try:
                call = await continuation(new_details, request)
                if inspect.isawaitable(call):
                    result = await call
                    code_fn = getattr(call, "code", None)
                    code = await code_fn() if inspect.iscoroutinefunction(code_fn) else grpc.StatusCode.OK
                    _record_grpc_status(span, code)
                    return result
                _record_grpc_status(span, grpc.StatusCode.OK)
                return call
            except grpc.aio.AioRpcError as exc:
                _record_grpc_status(span, exc.code(), exc)
                raise
            except Exception as exc:
                _record_grpc_status(span, None, exc)
                raise
