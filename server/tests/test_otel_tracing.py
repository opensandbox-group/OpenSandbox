# pyright: reportAttributeAccessIssue=false
# protobuf-generated modules expose dynamic attributes.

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

from __future__ import annotations

from concurrent import futures
from datetime import datetime, timedelta, timezone
from unittest.mock import MagicMock, patch

import grpc
import pytest
from fastapi import FastAPI
from fastapi.testclient import TestClient
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
from opentelemetry.trace import SpanKind, StatusCode

import opensandbox_server.integrations.otel.metrics as otel_metrics
import opensandbox_server.integrations.otel.tracing as otel_tracing
from opensandbox_server.api.schema import Sandbox, SandboxStatus
from opensandbox_server.config import OtelConfig
from opensandbox_server.integrations.idle_pause.executor import FastPathPauseExecutor, PauseOutcome
from opensandbox_server.integrations.idle_pause.inventory import SandboxCandidate
from opensandbox_server.integrations.renew_intent.controller import AccessRenewController
from opensandbox_server.middleware.http_tracing import HttpTracingMiddleware
from opensandbox_server.middleware.request_id import RequestIdMiddleware
from opensandbox_server.services.fast_sandbox.fastpath_client import (
    FastPathClient,
    FastPathNotFound,
    namespaced_reference,
)
from opensandbox_server.services.fast_sandbox.generated import fastpath_pb2 as pb2
from opensandbox_server.services.fast_sandbox.generated import fastpath_pb2_grpc as pb2_grpc


@pytest.fixture
def in_memory_tracing(monkeypatch: pytest.MonkeyPatch):
    exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(exporter))
    monkeypatch.setattr(otel_tracing, "_tracer_provider", provider)
    monkeypatch.setattr(otel_tracing, "_tracer", provider.get_tracer("opensandbox.server"))
    try:
        yield exporter
    finally:
        provider.shutdown()


@pytest.fixture
def disabled_tracing(monkeypatch: pytest.MonkeyPatch):
    monkeypatch.setattr(otel_tracing, "_tracer_provider", None)
    monkeypatch.setattr(otel_tracing, "_tracer", None)


class _RecordingFastPathServicer(pb2_grpc.FastPathServiceServicer):
    def __init__(self) -> None:
        self.received_metadata: list[dict[str, str]] = []
        self.fail_get_not_found = False

    def _capture(self, context: grpc.ServicerContext) -> None:
        self.received_metadata.append({k.lower(): v for k, v in context.invocation_metadata()})

    def CreateSandbox(self, request, context):
        self._capture(context)
        return pb2.CreateSandboxResponse(
            sandbox=pb2.SandboxInfo(
                identity=pb2.SandboxIdentity(
                    uid="uid-sbx-1", name=request.request_id, namespace=request.namespace
                ),
                ready=True,
            ),
            generation=1,
        )

    def GetSandbox(self, request, context):
        self._capture(context)
        if self.fail_get_not_found:
            context.abort(grpc.StatusCode.NOT_FOUND, "missing sandbox")
        return pb2.GetSandboxResponse(
            sandbox=pb2.SandboxInfo(
                identity=pb2.SandboxIdentity(
                    uid="uid-sbx-1",
                    name=request.sandbox.namespaced_name.name,
                    namespace=request.sandbox.namespaced_name.namespace,
                ),
                ready=True,
            ),
            generation=1,
        )

    def PauseSandbox(self, request, context):
        self._capture(context)
        return pb2.PauseSandboxResponse(
            sandbox=pb2.SandboxInfo(
                identity=pb2.SandboxIdentity(
                    uid=request.sandbox.expected_uid or "uid-sbx-1",
                    name=request.sandbox.namespaced_name.name,
                    namespace=request.sandbox.namespaced_name.namespace,
                )
            ),
            generation=2,
        )

    def CreateSandboxSnapshot(self, request, context):
        self._capture(context)
        return pb2.CreateSandboxSnapshotResponse(
            snapshot=pb2.SandboxSnapshotInfo(
                identity=pb2.SandboxIdentity(
                    uid="uid-snap-1",
                    name=request.request_id,
                    namespace=request.sandbox.namespaced_name.namespace,
                ),
                sandbox_name=request.sandbox.namespaced_name.name,
                template_name=request.template_name,
                phase=pb2.SNAPSHOT_PHASE_CREATING,
            )
        )

    def InvokeHandlerAction(self, request, context):
        self._capture(context)
        return pb2.InvokeHandlerActionResponse(
            result=pb2.HandlerActionResult(status=200, body=b'{"ok":true}')
        )


@pytest.fixture
def fastpath_grpc_server():
    servicer = _RecordingFastPathServicer()
    server = grpc.server(futures.ThreadPoolExecutor(max_workers=4))
    pb2_grpc.add_FastPathServiceServicer_to_server(servicer, server)
    port = server.add_insecure_port("127.0.0.1:0")
    server.start()
    try:
        yield f"127.0.0.1:{port}", servicer
    finally:
        server.stop(0)


# -- setup_otel_tracing configuration resolution ---------------------------


def test_setup_otel_tracing_gated_by_master_otel_enabled(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.delenv("OTEL_SDK_DISABLED", raising=False)
    monkeypatch.delenv("OTEL_TRACES_EXPORTER", raising=False)
    monkeypatch.setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://collector:4318/v1/traces")

    # Master switch [otel].enabled=false keeps tracing disabled even if env/endpoint is set.
    otel_tracing.setup_otel_tracing(
        OtelConfig(enabled=False, endpoint="http://collector:4318")
    )
    assert not otel_tracing.is_tracing_enabled()
    otel_tracing.shutdown_otel_tracing()


def test_setup_otel_tracing_enabled_with_master_switch_and_env_endpoint(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.delenv("OTEL_SDK_DISABLED", raising=False)
    monkeypatch.delenv("OTEL_TRACES_EXPORTER", raising=False)
    monkeypatch.setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://collector:4318/v1/traces")
    monkeypatch.setenv("OTEL_SERVICE_NAME", "custom-server-svc")

    fake_exporter = MagicMock()
    with patch(
        "opentelemetry.exporter.otlp.proto.http.trace_exporter.OTLPSpanExporter",
        return_value=fake_exporter,
    ) as exporter_cls:
        otel_tracing.setup_otel_tracing(
            OtelConfig(enabled=True, endpoint="http://shared-collector:4318")
        )
        try:
            assert otel_tracing.is_tracing_enabled()
            # OTEL_EXPORTER_OTLP_TRACES_ENDPOINT takes precedence over shared [otel].endpoint.
            exporter_cls.assert_called_once_with()
            assert otel_tracing._tracer_provider is not None
            assert (
                otel_tracing._tracer_provider.resource.attributes["service.name"]
                == "custom-server-svc"
            )
        finally:
            otel_tracing.shutdown_otel_tracing()

    assert not otel_tracing.is_tracing_enabled()


def test_setup_otel_shares_single_endpoint_for_metrics_and_traces(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.delenv("OTEL_SDK_DISABLED", raising=False)
    monkeypatch.delenv("OTEL_TRACES_EXPORTER", raising=False)
    monkeypatch.delenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", raising=False)
    monkeypatch.delenv("OTEL_EXPORTER_OTLP_ENDPOINT", raising=False)

    # OTEL_SDK_DISABLED=true / OTEL_TRACES_EXPORTER=none disable traces under [otel].enabled=true.
    for env_k, env_v in (("OTEL_SDK_DISABLED", "true"), ("OTEL_TRACES_EXPORTER", "none")):
        monkeypatch.setenv(env_k, env_v)
        otel_tracing.setup_otel_tracing(
            OtelConfig(enabled=True, endpoint="http://collector:4318")
        )
        assert not otel_tracing.is_tracing_enabled()
        monkeypatch.delenv(env_k, raising=False)

    # One shared [otel].endpoint serves both /v1/metrics and /v1/traces.
    for shared, expected_metrics, expected_traces in (
        (
            "http://collector:4318",
            "http://collector:4318/v1/metrics",
            "http://collector:4318/v1/traces",
        ),
        (
            "http://collector:4318/v1/metrics",
            "http://collector:4318/v1/metrics",
            "http://collector:4318/v1/traces",
        ),
    ):
        cfg = OtelConfig(enabled=True, endpoint=shared)
        with (
            patch(
                "opentelemetry.exporter.otlp.proto.http.metric_exporter.OTLPMetricExporter",
                return_value=MagicMock(),
            ) as metric_exporter_cls,
            patch(
                "opentelemetry.exporter.otlp.proto.http.trace_exporter.OTLPSpanExporter",
                return_value=MagicMock(),
            ) as trace_exporter_cls,
        ):
            otel_metrics.setup_otel_metrics(cfg)
            otel_tracing.setup_otel_tracing(cfg)
            try:
                assert otel_tracing.is_tracing_enabled()
                metric_exporter_cls.assert_called_once_with(endpoint=expected_metrics)
                trace_exporter_cls.assert_called_once_with(endpoint=expected_traces)
            finally:
                otel_tracing.shutdown_otel_tracing()
                otel_metrics.shutdown_otel_metrics()


# -- HTTP middleware -> FastPath gRPC end-to-end propagation ---------------


def test_http_to_sync_fastpath_inherits_caller_traceparent_and_decouples_request_id(
    in_memory_tracing: InMemorySpanExporter,
    fastpath_grpc_server: tuple[str, _RecordingFastPathServicer],
) -> None:
    endpoint, servicer = fastpath_grpc_server
    fp_client = FastPathClient(endpoint=endpoint)

    app = FastAPI()

    @app.post("/v1/sandboxes/{sandbox_id}/policy")
    def update_policy(sandbox_id: str) -> dict[str, str]:
        fp_client.invoke_handler_action(
            "ns-1",
            sandbox_id,
            expected_uid="uid-sbx-1",
            handler="egress",
            method="PUT",
            path="/policy/uid-sbx-1",
            payload=b"{}",
        )
        return {"status": "ok"}

    @app.get("/health")
    def health() -> dict[str, str]:
        return {"status": "healthy"}

    app.add_middleware(HttpTracingMiddleware)
    app.add_middleware(RequestIdMiddleware)

    caller_trace_id = "4bf92f3577b34da6a3ce929d0e0e4736"
    caller_parent_id = "00f067aa0ba902b7"
    caller_traceparent = f"00-{caller_trace_id}-{caller_parent_id}-01"

    try:
        http_client = TestClient(app)
        assert http_client.get("/health").status_code == 200
        assert in_memory_tracing.get_finished_spans() == ()

        resp = http_client.post(
            "/v1/sandboxes/sbx-1/policy",
            headers={
                "traceparent": caller_traceparent,
                "tracestate": "vendor=abc",
                "X-Request-ID": "req-custom-1",
            },
        )
        assert resp.status_code == 200
        assert resp.headers["X-Request-ID"] == "req-custom-1"
    finally:
        fp_client.close()

    spans = in_memory_tracing.get_finished_spans()
    assert len(spans) == 2

    client_span = next(s for s in spans if s.kind == SpanKind.CLIENT)
    server_span = next(s for s in spans if s.kind == SpanKind.SERVER)

    # Both spans inherit the caller's W3C trace_id; request_id stays decoupled as an attribute.
    assert format(server_span.context.trace_id, "032x") == caller_trace_id
    assert server_span.parent is not None
    assert format(server_span.parent.span_id, "016x") == caller_parent_id
    assert server_span.name == "POST /v1/sandboxes/{sandbox_id}/policy"
    assert server_span.attributes["http.request.method"] == "POST"
    assert server_span.attributes["http.route"] == "/v1/sandboxes/{sandbox_id}/policy"
    assert server_span.attributes["http.response.status_code"] == 200
    assert server_span.attributes["opensandbox.request_id"] == "req-custom-1"
    assert server_span.attributes["opensandbox.sandbox_id"] == "sbx-1"

    assert format(client_span.context.trace_id, "032x") == caller_trace_id
    assert client_span.parent is not None
    assert client_span.parent.span_id == server_span.context.span_id
    assert client_span.name == "fastpath.v2.FastPathService/InvokeHandlerAction"
    assert client_span.attributes["rpc.system"] == "grpc"
    assert client_span.attributes["rpc.service"] == "fastpath.v2.FastPathService"
    assert client_span.attributes["rpc.method"] == "InvokeHandlerAction"
    assert client_span.attributes["rpc.grpc.status_code"] == 0
    assert client_span.attributes["fast_sandbox.namespace"] == "ns-1"
    assert client_span.attributes["fast_sandbox.sandbox_name"] == "sbx-1"
    assert client_span.attributes["fast_sandbox.sandbox_uid"] == "uid-sbx-1"
    assert client_span.attributes["fast_sandbox.action_handler"] == "egress"

    # FastPath gRPC server received lowercase W3C metadata pointing to the CLIENT span.
    assert len(servicer.received_metadata) == 1
    md = servicer.received_metadata[0]
    expected_client_span_id = format(client_span.context.span_id, "016x")
    assert md["traceparent"] == f"00-{caller_trace_id}-{expected_client_span_id}-01"
    assert md["tracestate"] == "vendor=abc"


def test_http_to_async_fastpath_generates_root_trace_and_propagates_over_grpc_aio(
    in_memory_tracing: InMemorySpanExporter,
    fastpath_grpc_server: tuple[str, _RecordingFastPathServicer],
) -> None:
    endpoint, servicer = fastpath_grpc_server
    fp_client = FastPathClient(endpoint=endpoint)

    app = FastAPI()

    @app.post("/v1/sandboxes")
    async def create_sandbox() -> dict[str, str]:
        req = pb2.CreateSandboxRequest(request_id="sbx-async-1", namespace="ns-async")
        try:
            await fp_client.create_sandbox_async(req)
        finally:
            await fp_client.aclose()
        return {"id": "sbx-async-1"}

    app.add_middleware(HttpTracingMiddleware)
    app.add_middleware(RequestIdMiddleware)

    http_client = TestClient(app)
    resp = http_client.post("/v1/sandboxes")
    assert resp.status_code == 200

    spans = in_memory_tracing.get_finished_spans()
    assert len(spans) == 2
    client_span = next(s for s in spans if s.kind == SpanKind.CLIENT)
    server_span = next(s for s in spans if s.kind == SpanKind.SERVER)

    trace_id_hex = format(server_span.context.trace_id, "032x")
    assert server_span.parent is None
    assert client_span.context.trace_id == server_span.context.trace_id
    assert client_span.parent is not None
    assert client_span.parent.span_id == server_span.context.span_id
    assert client_span.name == "fastpath.v2.FastPathService/CreateSandbox"
    assert client_span.attributes["fast_sandbox.request_id"] == "sbx-async-1"
    assert client_span.attributes["fast_sandbox.namespace"] == "ns-async"
    assert client_span.attributes["rpc.grpc.status_code"] == 0

    # Generated X-Request-ID remains independent from trace_id.
    assert resp.headers["X-Request-ID"] == server_span.attributes["opensandbox.request_id"]
    assert resp.headers["X-Request-ID"] != trace_id_hex

    assert len(servicer.received_metadata) == 1
    expected_client_span_id = format(client_span.context.span_id, "016x")
    expected_flags = f"{client_span.context.trace_flags:02x}"
    assert client_span.context.trace_flags.sampled
    assert (
        servicer.received_metadata[0]["traceparent"]
        == f"00-{trace_id_hex}-{expected_client_span_id}-{expected_flags}"
    )


def test_disabled_tracing_still_passes_through_incoming_traceparent_to_fastpath(
    disabled_tracing: None,
    fastpath_grpc_server: tuple[str, _RecordingFastPathServicer],
) -> None:
    endpoint, servicer = fastpath_grpc_server
    fp_client = FastPathClient(endpoint=endpoint)

    app = FastAPI()

    @app.post("/v1/sandboxes/{sandbox_id}/snapshots")
    def create_snapshot(sandbox_id: str) -> dict[str, str]:
        req = pb2.CreateSandboxSnapshotRequest(
            request_id="snap-1",
            sandbox=namespaced_reference("ns-1", sandbox_id, expected_uid="uid-sbx-1"),
            template_name="tpl-1",
        )
        fp_client.create_sandbox_snapshot(req)
        return {"status": "ok"}

    app.add_middleware(HttpTracingMiddleware)
    app.add_middleware(RequestIdMiddleware)

    caller_traceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
    try:
        resp = TestClient(app).post(
            "/v1/sandboxes/sbx-1/snapshots",
            headers={"traceparent": caller_traceparent, "tracestate": "k=v"},
        )
        assert resp.status_code == 200
    finally:
        fp_client.close()

    assert len(servicer.received_metadata) == 1
    assert servicer.received_metadata[0]["traceparent"] == caller_traceparent
    assert servicer.received_metadata[0]["tracestate"] == "k=v"


@pytest.mark.asyncio
async def test_fastpath_grpc_errors_record_error_status_on_sync_and_async_spans(
    in_memory_tracing: InMemorySpanExporter,
    fastpath_grpc_server: tuple[str, _RecordingFastPathServicer],
) -> None:
    endpoint, servicer = fastpath_grpc_server
    servicer.fail_get_not_found = True
    fp_client = FastPathClient(endpoint=endpoint)

    try:
        with pytest.raises(FastPathNotFound):
            fp_client.get_sandbox("ns-1", "missing-sync")

        with pytest.raises(FastPathNotFound):
            await fp_client.get_sandbox_async("ns-1", "missing-async")
    finally:
        await fp_client.aclose()
        fp_client.close()

    spans = in_memory_tracing.get_finished_spans()
    assert len(spans) == 2
    for span in spans:
        assert span.kind == SpanKind.CLIENT
        assert span.name == "fastpath.v2.FastPathService/GetSandbox"
        assert span.attributes["rpc.grpc.status_code"] == grpc.StatusCode.NOT_FOUND.value[0]
        assert span.status.status_code == StatusCode.ERROR


# -- Background task root spans --------------------------------------------


def test_idle_pause_executor_starts_root_span_and_propagates_to_fastpath(
    in_memory_tracing: InMemorySpanExporter,
    fastpath_grpc_server: tuple[str, _RecordingFastPathServicer],
) -> None:
    endpoint, servicer = fastpath_grpc_server
    fp_client = FastPathClient(endpoint=endpoint)
    executor = FastPathPauseExecutor(fp_client)
    candidate = SandboxCandidate(
        sandbox_id="sbx-idle-1",
        namespace="ns-idle",
        uid="uid-idle-1",
        generation=4,
        state="Running",
        expires_at=datetime.now(timezone.utc) + timedelta(minutes=10),
        policy=None,
    )

    try:
        outcome = executor.pause(candidate)
    finally:
        fp_client.close()

    assert outcome == PauseOutcome.ACCEPTED
    spans = in_memory_tracing.get_finished_spans()
    assert len(spans) == 2
    root_span = next(s for s in spans if s.name == "idle_pause.pause")
    rpc_span = next(s for s in spans if s.kind == SpanKind.CLIENT)

    assert root_span.parent is None
    assert root_span.attributes["opensandbox.sandbox_id"] == "sbx-idle-1"
    assert root_span.attributes["idle_pause.outcome"] == "accepted"
    assert rpc_span.context.trace_id == root_span.context.trace_id
    assert rpc_span.parent is not None
    assert rpc_span.parent.span_id == root_span.context.span_id

    trace_id_hex = format(root_span.context.trace_id, "032x")
    rpc_span_id_hex = format(rpc_span.context.span_id, "016x")
    expected_flags = f"{rpc_span.context.trace_flags:02x}"
    assert rpc_span.context.trace_flags.sampled
    assert (
        servicer.received_metadata[0]["traceparent"]
        == f"00-{trace_id_hex}-{rpc_span_id_hex}-{expected_flags}"
    )


def test_renew_intent_controller_starts_root_span_and_propagates_to_fastpath(
    in_memory_tracing: InMemorySpanExporter,
    fastpath_grpc_server: tuple[str, _RecordingFastPathServicer],
) -> None:
    endpoint, servicer = fastpath_grpc_server
    fp_client = FastPathClient(endpoint=endpoint)

    sandbox = Sandbox(
        id="sbx-renew-1",
        status=SandboxStatus(state="Running"),
        expiresAt=datetime.now(timezone.utc) + timedelta(minutes=5),
        createdAt=datetime.now(timezone.utc),
    )
    sandbox_service = MagicMock()
    sandbox_service.get_sandbox.return_value = sandbox
    sandbox_service.renew_expiration.side_effect = lambda sandbox_id, req: fp_client.get_sandbox(
        "ns-renew", sandbox_id
    )
    extension_service = MagicMock()
    extension_service.get_access_renew_extend_seconds.return_value = 600

    controller = AccessRenewController(sandbox_service, extension_service)
    try:
        ok = controller._try_renew_sync(
            "sbx-renew-1", source="redis_queue", namespace="ns-renew"
        )
    finally:
        fp_client.close()

    assert ok is True
    spans = in_memory_tracing.get_finished_spans()
    assert len(spans) == 2
    root_span = next(s for s in spans if s.name == "renew_intent.renew")
    rpc_span = next(s for s in spans if s.kind == SpanKind.CLIENT)

    assert root_span.parent is None
    assert root_span.attributes["opensandbox.sandbox_id"] == "sbx-renew-1"
    assert root_span.attributes["renew_intent.source"] == "redis_queue"
    assert root_span.attributes["renew_intent.outcome"] == "succeeded"
    assert rpc_span.context.trace_id == root_span.context.trace_id
    assert rpc_span.parent is not None
    assert rpc_span.parent.span_id == root_span.context.span_id

    trace_id_hex = format(root_span.context.trace_id, "032x")
    rpc_span_id_hex = format(rpc_span.context.span_id, "016x")
    expected_flags = f"{rpc_span.context.trace_flags:02x}"
    assert rpc_span.context.trace_flags.sampled
    assert (
        servicer.received_metadata[0]["traceparent"]
        == f"00-{trace_id_hex}-{rpc_span_id_hex}-{expected_flags}"
    )


def test_unsampled_parent_records_no_spans_but_forwards_unsampled_traceparent(
    in_memory_tracing: InMemorySpanExporter,
    fastpath_grpc_server: tuple[str, _RecordingFastPathServicer],
) -> None:
    endpoint, servicer = fastpath_grpc_server
    fp_client = FastPathClient(endpoint=endpoint)

    app = FastAPI()

    @app.get("/v1/sandboxes/{sandbox_id}")
    def get_sbx(sandbox_id: str) -> dict[str, str]:
        fp_client.get_sandbox("ns-1", sandbox_id)
        return {"id": sandbox_id}

    app.add_middleware(HttpTracingMiddleware)
    app.add_middleware(RequestIdMiddleware)

    unsampled_tp = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00"
    try:
        resp = TestClient(app).get("/v1/sandboxes/sbx-1", headers={"traceparent": unsampled_tp})
        assert resp.status_code == 200
    finally:
        fp_client.close()

    assert in_memory_tracing.get_finished_spans() == ()
    assert len(servicer.received_metadata) == 1
    assert servicer.received_metadata[0]["traceparent"].startswith(
        "00-4bf92f3577b34da6a3ce929d0e0e4736-"
    )
    assert servicer.received_metadata[0]["traceparent"].endswith("-00")
