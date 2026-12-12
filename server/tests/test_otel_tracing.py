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
from opentelemetry import propagate
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
from opentelemetry.trace import SpanKind, StatusCode

import opensandbox_server.integrations.otel.metrics as otel_metrics
import opensandbox_server.integrations.otel.tracing as otel_tracing
import opensandbox_server.middleware.http_tracing as http_tracing
from opensandbox_server.api.schema import Sandbox, SandboxStatus
from opensandbox_server.config import OtelConfig
from opensandbox_server.integrations.idle_pause.executor import FastPathPauseExecutor, PauseOutcome
from opensandbox_server.integrations.idle_pause.inventory import SandboxCandidate
from opensandbox_server.integrations.renew_intent.controller import AccessRenewController
from opensandbox_server.middleware.http_tracing import HttpTracingMiddleware
from opensandbox_server.middleware.request_id import RequestIdMiddleware
from opensandbox_server.services.fast_sandbox.fastpath_client import FastPathClient, FastPathNotFound
from opensandbox_server.services.fast_sandbox.generated import fastpath_pb2 as pb2
from opensandbox_server.services.fast_sandbox.generated import fastpath_pb2_grpc as pb2_grpc

_CALLER_TRACE_ID = "4bf92f3577b34da6a3ce929d0e0e4736"
_CALLER_PARENT_ID = "00f067aa0ba902b7"


def _expected_tp(span) -> str:
    ctx = span.context
    return f"00-{format(ctx.trace_id, '032x')}-{format(ctx.span_id, '016x')}-{ctx.trace_flags:02x}"


@pytest.fixture
def span_exporter(monkeypatch: pytest.MonkeyPatch):
    exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(exporter))
    monkeypatch.setattr(otel_tracing, "_tracer_provider", provider)
    monkeypatch.setattr(otel_tracing, "_tracer", provider.get_tracer("opensandbox.server"))
    try:
        yield exporter
    finally:
        provider.shutdown()


class _FakeFastPath(pb2_grpc.FastPathServiceServicer):
    def __init__(self) -> None:
        self.metadata: list[dict[str, str]] = []
        self.fail_get = False

    def _rec(self, ctx: grpc.ServicerContext) -> None:
        self.metadata.append({k.lower(): v for k, v in ctx.invocation_metadata()})

    def CreateSandbox(self, req, ctx):
        self._rec(ctx)
        return pb2.CreateSandboxResponse(
            sandbox=pb2.SandboxInfo(identity=pb2.SandboxIdentity(uid="u1", name=req.request_id, namespace=req.namespace)),
            generation=1,
        )

    def GetSandbox(self, req, ctx):
        self._rec(ctx)
        if self.fail_get:
            ctx.abort(grpc.StatusCode.NOT_FOUND, "missing")
        nn = req.sandbox.namespaced_name
        return pb2.GetSandboxResponse(
            sandbox=pb2.SandboxInfo(identity=pb2.SandboxIdentity(uid="u1", name=nn.name, namespace=nn.namespace)),
            generation=1,
        )

    def PauseSandbox(self, req, ctx):
        self._rec(ctx)
        nn = req.sandbox.namespaced_name
        return pb2.PauseSandboxResponse(
            sandbox=pb2.SandboxInfo(identity=pb2.SandboxIdentity(uid="u1", name=nn.name, namespace=nn.namespace)),
            generation=2,
        )

    def InvokeHandlerAction(self, req, ctx):
        self._rec(ctx)
        return pb2.InvokeHandlerActionResponse(result=pb2.HandlerActionResult(status=200, body=b"{}"))


@pytest.fixture
def fastpath():
    svc = _FakeFastPath()
    srv = grpc.server(futures.ThreadPoolExecutor(max_workers=2))
    pb2_grpc.add_FastPathServiceServicer_to_server(svc, srv)
    port = srv.add_insecure_port("127.0.0.1:0")
    srv.start()
    client = FastPathClient(endpoint=f"127.0.0.1:{port}")
    try:
        yield client, svc
    finally:
        client.close()
        srv.stop(0)


def test_setup_otel_master_switch_and_shared_endpoint(monkeypatch: pytest.MonkeyPatch) -> None:
    for var in ("OTEL_SDK_DISABLED", "OTEL_TRACES_EXPORTER", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"):
        monkeypatch.delenv(var, raising=False)

    # Master switch [otel].enabled=false keeps tracing off and leaves global propagator untouched.
    sentinel_propagator = MagicMock()
    prev_propagator = propagate.get_global_textmap()
    propagate.set_global_textmap(sentinel_propagator)
    try:
        monkeypatch.setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://env:4318/v1/traces")
        otel_tracing.setup_otel_tracing(OtelConfig(enabled=False, endpoint="http://collector:4318"))
        assert not otel_tracing.is_tracing_enabled()
        assert propagate.get_global_textmap() is sentinel_propagator
    finally:
        propagate.set_global_textmap(prev_propagator)

    # Standard OTEL disable switches suppress traces even when [otel].enabled=true.
    monkeypatch.delenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", raising=False)
    for k, v in (("OTEL_SDK_DISABLED", "true"), ("OTEL_TRACES_EXPORTER", "none")):
        monkeypatch.setenv(k, v)
        otel_tracing.setup_otel_tracing(OtelConfig(enabled=True, endpoint="http://collector:4318"))
        assert not otel_tracing.is_tracing_enabled()
        monkeypatch.delenv(k, raising=False)

    # One shared [otel].endpoint feeds both /v1/metrics and /v1/traces (base or /v1/metrics URL).
    for shared in ("http://collector:4318", "http://collector:4318/v1/metrics"):
        cfg = OtelConfig(enabled=True, endpoint=shared)
        with (
            patch("opentelemetry.exporter.otlp.proto.http.metric_exporter.OTLPMetricExporter", return_value=MagicMock()) as m_exp,
            patch("opentelemetry.exporter.otlp.proto.http.trace_exporter.OTLPSpanExporter", return_value=MagicMock()) as t_exp,
        ):
            otel_metrics.setup_otel_metrics(cfg)
            otel_tracing.setup_otel_tracing(cfg)
            try:
                assert otel_tracing.is_tracing_enabled()
                m_exp.assert_called_once_with(endpoint="http://collector:4318/v1/metrics")
                t_exp.assert_called_once_with(endpoint="http://collector:4318/v1/traces")
            finally:
                otel_tracing.shutdown_otel_tracing()
                otel_metrics.shutdown_otel_metrics()

    # Traces-specific env var and OTEL_SERVICE_NAME take precedence when [otel].enabled=true.
    monkeypatch.setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://env-traces:4318/v1/traces")
    monkeypatch.setenv("OTEL_SERVICE_NAME", "custom-svc")
    with patch("opentelemetry.exporter.otlp.proto.http.trace_exporter.OTLPSpanExporter", return_value=MagicMock()) as t_exp:
        otel_tracing.setup_otel_tracing(OtelConfig(enabled=True, endpoint="http://collector:4318"))
        try:
            t_exp.assert_called_once_with()
            assert otel_tracing._tracer_provider is not None
            assert otel_tracing._tracer_provider.resource.attributes["service.name"] == "custom-svc"
        finally:
            otel_tracing.shutdown_otel_tracing()


def test_http_to_fastpath_sync_and_async_propagation(span_exporter: InMemorySpanExporter, fastpath) -> None:
    fp_client, svc = fastpath
    app = FastAPI()

    @app.get("/health")
    def health():
        return {"status": "ok"}

    @app.post("/v1/sandboxes/{sandbox_id}/policy")
    def sync_relay(sandbox_id: str):
        fp_client.invoke_handler_action("ns-1", sandbox_id, expected_uid="u1", handler="egress", method="PUT", path="/policy/u1", payload=b"{}")
        return {"ok": True}

    @app.post("/v1/sandboxes")
    async def async_create():
        try:
            await fp_client.create_sandbox_async(pb2.CreateSandboxRequest(request_id="sbx-2", namespace="ns-2"))
        finally:
            await fp_client.aclose()
        return {"id": "sbx-2"}

    app.add_middleware(HttpTracingMiddleware)
    app.add_middleware(RequestIdMiddleware)
    http = TestClient(app)

    # /health is skipped; unsampled (-00) records nothing yet forwards traceparent.
    assert http.get("/health").status_code == 200
    assert http.post("/v1/sandboxes/sbx-1/policy", headers={"traceparent": f"00-{_CALLER_TRACE_ID}-{_CALLER_PARENT_ID}-00"}).status_code == 200
    assert span_exporter.get_finished_spans() == ()
    assert svc.metadata[-1]["traceparent"].startswith(f"00-{_CALLER_TRACE_ID}-") and svc.metadata[-1]["traceparent"].endswith("-00")

    # Sampled inbound traceparent: inherited across HTTP -> sync FastPath, request_id decoupled.
    resp = http.post(
        "/v1/sandboxes/sbx-1/policy",
        headers={"traceparent": f"00-{_CALLER_TRACE_ID}-{_CALLER_PARENT_ID}-01", "tracestate": "v=1", "X-Request-ID": "req-1"},
    )
    assert resp.status_code == 200 and resp.headers["X-Request-ID"] == "req-1"
    spans = span_exporter.get_finished_spans()
    srv_span = next(s for s in spans if s.kind == SpanKind.SERVER)
    cli_span = next(s for s in spans if s.kind == SpanKind.CLIENT)
    assert format(srv_span.context.trace_id, "032x") == _CALLER_TRACE_ID
    assert srv_span.attributes["opensandbox.request_id"] == "req-1"
    assert cli_span.parent is not None and cli_span.parent.span_id == srv_span.context.span_id
    assert cli_span.attributes["rpc.grpc.status_code"] == 0
    assert cli_span.attributes["fast_sandbox.action_handler"] == "egress"
    assert svc.metadata[-1]["traceparent"] == _expected_tp(cli_span) and svc.metadata[-1]["tracestate"] == "v=1"

    # No inbound traceparent: root trace generated and propagated over grpc.aio.
    span_exporter.clear()
    resp = http.post("/v1/sandboxes")
    assert resp.status_code == 200
    spans = span_exporter.get_finished_spans()
    srv_span = next(s for s in spans if s.kind == SpanKind.SERVER)
    cli_span = next(s for s in spans if s.kind == SpanKind.CLIENT)
    assert srv_span.parent is None and cli_span.context.trace_id == srv_span.context.trace_id
    assert resp.headers["X-Request-ID"] != format(srv_span.context.trace_id, "032x")
    assert svc.metadata[-1]["traceparent"] == _expected_tp(cli_span)


def test_disabled_tracing_passes_through_traceparent(monkeypatch: pytest.MonkeyPatch, fastpath) -> None:
    monkeypatch.setattr(otel_tracing, "_tracer_provider", None)
    monkeypatch.setattr(otel_tracing, "_tracer", None)
    fp_client, svc = fastpath
    app = FastAPI()

    @app.get("/v1/sandboxes/{sandbox_id}")
    def get_sbx(sandbox_id: str):
        fp_client.get_sandbox("ns-1", sandbox_id)
        return {"id": sandbox_id}

    app.add_middleware(HttpTracingMiddleware)
    tp = f"00-{_CALLER_TRACE_ID}-{_CALLER_PARENT_ID}-01"
    assert TestClient(app).get("/v1/sandboxes/sbx-1", headers={"traceparent": tp, "tracestate": "k=v"}).status_code == 200
    assert svc.metadata[-1]["traceparent"] == tp and svc.metadata[-1]["tracestate"] == "k=v"


@pytest.mark.asyncio
async def test_fastpath_grpc_errors_set_error_status(span_exporter: InMemorySpanExporter, fastpath) -> None:
    fp_client, svc = fastpath
    svc.fail_get = True
    try:
        with pytest.raises(FastPathNotFound):
            fp_client.get_sandbox("ns-1", "missing")
        with pytest.raises(FastPathNotFound):
            await fp_client.get_sandbox_async("ns-1", "missing")
    finally:
        await fp_client.aclose()

    spans = span_exporter.get_finished_spans()
    assert len(spans) == 2
    assert all(s.status.status_code == StatusCode.ERROR and s.attributes["rpc.grpc.status_code"] == grpc.StatusCode.NOT_FOUND.value[0] for s in spans)


def test_background_tasks_start_root_spans_and_propagate_to_fastpath(span_exporter: InMemorySpanExporter, fastpath) -> None:
    fp_client, svc = fastpath

    # idle_pause
    cand = SandboxCandidate("sbx-1", "ns-1", "u1", 4, "Running", datetime.now(timezone.utc) + timedelta(minutes=5), None)
    assert FastPathPauseExecutor(fp_client).pause(cand) == PauseOutcome.ACCEPTED
    spans = span_exporter.get_finished_spans()
    root = next(s for s in spans if s.name == "idle_pause.pause")
    rpc = next(s for s in spans if s.kind == SpanKind.CLIENT)
    assert root.parent is None and rpc.context.trace_id == root.context.trace_id
    assert svc.metadata[-1]["traceparent"] == _expected_tp(rpc)

    # renew_intent
    span_exporter.clear()
    sbx_svc = MagicMock()
    sbx_svc.get_sandbox.return_value = Sandbox(
        id="sbx-1", status=SandboxStatus(state="Running"),
        expiresAt=datetime.now(timezone.utc) + timedelta(minutes=5), createdAt=datetime.now(timezone.utc),
    )

    def renew(sid, request, *, extend_only):
        assert extend_only
        fp_client.get_sandbox("ns-1", sid)
        return request

    sbx_svc.renew_expiration.side_effect = renew
    ext_svc = MagicMock()
    ext_svc.get_access_renew_extend_seconds.return_value = 600
    assert AccessRenewController(sbx_svc, ext_svc)._try_renew_sync("sbx-1", source="redis_queue", namespace="ns-1") is True
    spans = span_exporter.get_finished_spans()
    root = next(s for s in spans if s.name == "renew_intent.renew")
    rpc = next(s for s in spans if s.kind == SpanKind.CLIENT)
    assert root.parent is None and rpc.context.trace_id == root.context.trace_id
    assert svc.metadata[-1]["traceparent"] == _expected_tp(rpc)


@pytest.mark.asyncio
async def test_authenticated_fastpath_channel_preserves_traceparent_and_authorization(
    span_exporter: InMemorySpanExporter, fastpath_tls
) -> None:
    ca, key = fastpath_tls
    svc = _FakeFastPath()
    srv = grpc.server(futures.ThreadPoolExecutor(max_workers=2))
    pb2_grpc.add_FastPathServiceServicer_to_server(svc, srv)
    port = srv.add_secure_port("127.0.0.1:0", grpc.ssl_server_credentials([(key.read_bytes(), ca.read_bytes())]))
    srv.start()

    token_source = MagicMock()
    token_source.token.return_value = "test-jwt-token"
    client = FastPathClient(
        endpoint=f"127.0.0.1:{port}",
        auth_enabled=True,
        token_source=token_source,
        tls_ca_file=str(ca),
        tls_server_name="localhost",
    )
    try:
        with otel_tracing.get_tracer().start_as_current_span("parent"):
            client.get_sandbox("ns-1", "sbx-sync")
            await client.get_sandbox_async("ns-1", "sbx-async")
    finally:
        await client.aclose()
        client.close()
        srv.stop(0)

    client_spans = [s for s in span_exporter.get_finished_spans() if s.kind == SpanKind.CLIENT]
    assert len(client_spans) == 2 and len(svc.metadata) == 2
    for sp, md in zip(client_spans, svc.metadata):
        assert md["authorization"] == "Bearer test-jwt-token"
        assert md["traceparent"] == _expected_tp(sp)
        assert sp.attributes["rpc.grpc.status_code"] == 0


def test_polling_routes_conditional_sampling(
    monkeypatch: pytest.MonkeyPatch, span_exporter: InMemorySpanExporter, fastpath
) -> None:
    fp_client, svc = fastpath
    app = FastAPI()

    @app.get("/version")
    def version():
        return {"version": "1.0"}

    @app.get("/v1/sandboxes/{sandbox_id}")
    def poll_sandbox(sandbox_id: str):
        fp_client.get_sandbox("ns-1", sandbox_id)
        return {"id": sandbox_id}

    @app.get("/v1/snapshots/{snapshot_id}")
    def poll_snapshot(snapshot_id: str):
        if snapshot_id == "missing":
            from fastapi import HTTPException
            raise HTTPException(status_code=404, detail="not found")
        fp_client.get_sandbox("ns-1", snapshot_id)
        return {"id": snapshot_id}

    app.add_middleware(HttpTracingMiddleware)
    app.add_middleware(RequestIdMiddleware)
    http = TestClient(app)

    # /version and fast 200 polls without sampled traceparent emit 0 spans (and send -00 downstream).
    assert http.get("/version").status_code == 200
    assert http.get("/v1/sandboxes/sbx-1").status_code == 200
    assert http.get("/v1/snapshots/snap-1").status_code == 200
    assert span_exporter.get_finished_spans() == ()
    assert svc.metadata[-1]["traceparent"].endswith("-00")

    # Non-2xx poll emits a conditional SERVER span.
    assert http.get("/v1/snapshots/missing").status_code == 404
    spans = span_exporter.get_finished_spans()
    assert len(spans) == 1
    assert spans[0].name == "GET /v1/snapshots/{snapshot_id}"
    assert spans[0].attributes["opensandbox.polling_sampled_reason"] == "non_2xx"

    # Slow poll (>= threshold) emits a conditional SERVER span.
    span_exporter.clear()
    monkeypatch.setattr(http_tracing, "_POLLING_SLOW_THRESHOLD_NS", 0)
    assert http.get("/v1/sandboxes/sbx-slow").status_code == 200
    spans = span_exporter.get_finished_spans()
    assert len(spans) == 1
    assert spans[0].attributes["opensandbox.polling_sampled_reason"] == "slow"

    # Explicit unsampled (-00) traceparent preserves caller trace_id and tracestate verbatim.
    span_exporter.clear()
    unsampled_tp = f"00-{_CALLER_TRACE_ID}-{_CALLER_PARENT_ID}-00"
    assert http.get(
        "/v1/sandboxes/sbx-unsampled",
        headers={"traceparent": unsampled_tp, "tracestate": "vendor=keep"},
    ).status_code == 200
    assert span_exporter.get_finished_spans() == ()
    assert svc.metadata[-1]["traceparent"].startswith(f"00-{_CALLER_TRACE_ID}-")
    assert svc.metadata[-1]["traceparent"].endswith("-00")
    assert svc.metadata[-1]["tracestate"] == "vendor=keep"

    # Explicit sampled traceparent always traces full SERVER + downstream FastPath CLIENT chain.
    span_exporter.clear()
    tp = f"00-{_CALLER_TRACE_ID}-{_CALLER_PARENT_ID}-01"
    assert http.get("/v1/sandboxes/sbx-traced", headers={"traceparent": tp}).status_code == 200
    spans = span_exporter.get_finished_spans()
    assert len(spans) == 2
    assert {s.kind for s in spans} == {SpanKind.SERVER, SpanKind.CLIENT}
    assert all(format(s.context.trace_id, "032x") == _CALLER_TRACE_ID for s in spans)
