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

from unittest.mock import MagicMock, patch

import pytest
from fastapi import APIRouter, FastAPI, HTTPException, Response
from fastapi.testclient import TestClient
from opentelemetry.sdk.metrics import MeterProvider
from opentelemetry.sdk.metrics.export import Histogram, InMemoryMetricReader
from pydantic import BaseModel

import opensandbox_server.api.lifecycle as lifecycle_api
import opensandbox_server.api.lifecycle_metrics as lifecycle_metrics
import opensandbox_server.integrations.otel.metrics as otel_metrics
from opensandbox_server.api.lifecycle_metrics import (
    LIFECYCLE_OPERATIONS,
    LifecycleMetricsRoute,
    lifecycle_operation,
)
from opensandbox_server.services.constants import SandboxErrorCodes


def _metric_app() -> FastAPI:
    app = FastAPI()
    router = APIRouter(route_class=LifecycleMetricsRoute)

    class Payload(BaseModel):
        count: int

    @router.post("/ok")
    @lifecycle_operation("create")
    def ok(payload: Payload) -> dict[str, int]:
        return {"count": payload.count}

    @router.post("/async-ok")
    @lifecycle_operation("resume")
    async def async_ok() -> dict[str, bool]:
        return {"ok": True}

    @router.post("/coded-error")
    @lifecycle_operation("pause")
    def coded_error() -> None:
        raise HTTPException(
            status_code=409,
            detail={"code": SandboxErrorCodes.INVALID_STATE, "message": "not paused"},
        )

    @router.post("/plain-error")
    @lifecycle_operation("delete")
    def plain_error() -> None:
        raise HTTPException(status_code=404, detail="sandbox not found")

    @router.post("/weird-code")
    @lifecycle_operation("renew")
    def weird_code() -> None:
        raise HTTPException(status_code=400, detail={"code": "not a bounded code"})

    @router.post("/explode")
    @lifecycle_operation("update_metadata")
    def explode() -> None:
        raise RuntimeError("boom")

    @router.post("/returned-error")
    @lifecycle_operation("renew")
    def returned_error() -> Response:
        return Response(status_code=408)

    @router.post("/returned-no-content")
    @lifecycle_operation("delete")
    def returned_no_content() -> Response:
        return Response(status_code=204)

    @router.get("/unmarked")
    def unmarked() -> dict[str, bool]:
        return {"ok": True}

    app.include_router(router)
    return app


def test_lifecycle_route_records_success_and_preserves_request_validation() -> None:
    client = TestClient(_metric_app())

    with patch.object(lifecycle_metrics, "record_sandbox_operation") as record:
        response = client.post("/ok", json={"count": 3})

    assert response.status_code == 200
    assert response.json() == {"count": 3}
    record.assert_called_once()
    kwargs = record.call_args.kwargs
    assert kwargs["operation"] == "create"
    assert kwargs["outcome"] == "success"
    assert kwargs["error_code"] is None
    assert kwargs["duration_ms"] >= 0


def test_lifecycle_route_records_async_success() -> None:
    client = TestClient(_metric_app())

    with patch.object(lifecycle_metrics, "record_sandbox_operation") as record:
        response = client.post("/async-ok")

    assert response.status_code == 200
    record.assert_called_once()
    assert record.call_args.kwargs["operation"] == "resume"
    assert record.call_args.kwargs["outcome"] == "success"


def test_lifecycle_route_records_request_validation_error_code() -> None:
    client = TestClient(_metric_app())

    with patch.object(lifecycle_metrics, "record_sandbox_operation") as record:
        response = client.post("/ok", json={"count": "not-an-int"})

    assert response.status_code == 422
    record.assert_called_once()
    assert record.call_args.kwargs["outcome"] == "error"
    assert record.call_args.kwargs["error_code"] == SandboxErrorCodes.INVALID_PARAMETER


@pytest.mark.parametrize(
    ("path", "expected_code", "expected_status"),
    [
        ("/coded-error", SandboxErrorCodes.INVALID_STATE, 409),
        ("/plain-error", "HTTP_404", 404),
        ("/weird-code", "OTHER", 400),
    ],
)
def test_lifecycle_route_records_http_error_codes(
    path: str,
    expected_code: str,
    expected_status: int,
) -> None:
    client = TestClient(_metric_app())

    with patch.object(lifecycle_metrics, "record_sandbox_operation") as record:
        response = client.post(path)

    assert response.status_code == expected_status
    record.assert_called_once()
    assert record.call_args.kwargs["outcome"] == "error"
    assert record.call_args.kwargs["error_code"] == expected_code


def test_lifecycle_route_records_returned_error_response() -> None:
    client = TestClient(_metric_app())

    with patch.object(lifecycle_metrics, "record_sandbox_operation") as record:
        response = client.post("/returned-error")

    assert response.status_code == 408
    record.assert_called_once()
    kwargs = record.call_args.kwargs
    assert kwargs["operation"] == "renew"
    assert kwargs["outcome"] == "error"
    assert kwargs["error_code"] == "HTTP_408"


def test_lifecycle_route_records_returned_2xx_response_as_success() -> None:
    client = TestClient(_metric_app())

    with patch.object(lifecycle_metrics, "record_sandbox_operation") as record:
        response = client.post("/returned-no-content")

    assert response.status_code == 204
    record.assert_called_once()
    kwargs = record.call_args.kwargs
    assert kwargs["operation"] == "delete"
    assert kwargs["outcome"] == "success"
    assert kwargs["error_code"] is None


def test_lifecycle_route_records_unexpected_exception() -> None:
    client = TestClient(_metric_app(), raise_server_exceptions=False)

    with patch.object(lifecycle_metrics, "record_sandbox_operation") as record:
        response = client.post("/explode")

    assert response.status_code == 500
    record.assert_called_once()
    assert record.call_args.kwargs["outcome"] == "error"
    assert record.call_args.kwargs["error_code"] == SandboxErrorCodes.UNKNOWN_ERROR


def test_lifecycle_route_ignores_unmarked_routes() -> None:
    client = TestClient(_metric_app())

    with patch.object(lifecycle_metrics, "record_sandbox_operation") as record:
        response = client.get("/unmarked")

    assert response.status_code == 200
    record.assert_not_called()


def test_lifecycle_route_recorder_failure_does_not_fail_or_mask_request() -> None:
    client = TestClient(_metric_app(), raise_server_exceptions=False)

    with patch.object(
        lifecycle_metrics,
        "record_sandbox_operation",
        side_effect=RuntimeError("recorder boom"),
    ):
        assert client.post("/ok", json={"count": 1}).status_code == 200
        assert client.post("/explode").status_code == 500


def test_lifecycle_router_marks_all_mutating_handlers() -> None:
    marked: dict[tuple[str, str], str] = {}
    for route in lifecycle_api.router.routes:
        operation = getattr(route.endpoint, "__opensandbox_lifecycle_operation__", None)
        if operation is None:
            continue
        for method in route.methods:
            marked[(route.path, method)] = operation

    assert marked == {
        ("/sandboxes", "POST"): "create",
        ("/sandboxes/{sandbox_id}/metadata", "PATCH"): "update_metadata",
        ("/sandboxes/{sandbox_id}", "DELETE"): "delete",
        ("/sandboxes/{sandbox_id}/pause", "POST"): "pause",
        ("/sandboxes/{sandbox_id}/resume", "POST"): "resume",
        ("/sandboxes/{sandbox_id}/renew-expiration", "POST"): "renew",
        ("/sandboxes/{sandbox_id}/snapshots", "POST"): "create_snapshot",
        ("/snapshots/{snapshot_id}", "DELETE"): "delete_snapshot",
    }
    assert {operation for _, operation in marked.items()} == LIFECYCLE_OPERATIONS


def test_lifecycle_operation_rejects_unknown_operation() -> None:
    with pytest.raises(ValueError):
        lifecycle_operation("not-an-operation")


def test_record_sandbox_operation_records_histogram_and_counter() -> None:
    histogram = MagicMock()
    counter = MagicMock()

    with (
        patch.object(otel_metrics, "_sandbox_operation_duration_histogram", histogram),
        patch.object(otel_metrics, "_sandbox_operation_total_counter", counter),
    ):
        otel_metrics.record_sandbox_operation(
            duration_ms=12.5,
            operation="create",
            outcome="success",
        )

    histogram.record.assert_called_once_with(
        12.5,
        attributes={"operation": "create", "outcome": "success"},
    )
    counter.add.assert_called_once_with(
        1,
        attributes={"operation": "create", "outcome": "success"},
    )


def test_record_sandbox_operation_adds_error_code_only_on_failure() -> None:
    histogram = MagicMock()
    counter = MagicMock()

    with (
        patch.object(otel_metrics, "_sandbox_operation_duration_histogram", histogram),
        patch.object(otel_metrics, "_sandbox_operation_total_counter", counter),
    ):
        otel_metrics.record_sandbox_operation(
            duration_ms=3.0,
            operation="pause",
            outcome="error",
            error_code=SandboxErrorCodes.INVALID_STATE,
        )

    histogram.record.assert_called_once_with(
        3.0,
        attributes={"operation": "pause", "outcome": "error"},
    )
    counter.add.assert_called_once_with(
        1,
        attributes={
            "operation": "pause",
            "outcome": "error",
            "error.code": SandboxErrorCodes.INVALID_STATE,
        },
    )


def test_record_sandbox_operation_defaults_missing_error_code() -> None:
    counter = MagicMock()

    with patch.object(otel_metrics, "_sandbox_operation_total_counter", counter):
        otel_metrics.record_sandbox_operation(
            duration_ms=3.0,
            operation="delete",
            outcome="error",
        )

    assert counter.add.call_args.kwargs["attributes"]["error.code"] == "OTHER"


def test_record_sandbox_operation_swallows_errors() -> None:
    histogram = MagicMock()
    histogram.record.side_effect = RuntimeError("boom")
    counter = MagicMock()

    with (
        patch.object(otel_metrics, "_sandbox_operation_duration_histogram", histogram),
        patch.object(otel_metrics, "_sandbox_operation_total_counter", counter),
    ):
        otel_metrics.record_sandbox_operation(
            duration_ms=1.0,
            operation="create",
            outcome="success",
        )

    histogram.record.assert_called_once()


def test_sandbox_operation_instruments_are_collectable() -> None:
    reader = InMemoryMetricReader()
    provider = MeterProvider(metric_readers=[reader])
    histogram = otel_metrics._sandbox_operation_duration_histogram_from_provider(provider)
    counter = otel_metrics._sandbox_operation_total_counter_from_provider(provider)

    with (
        patch.object(otel_metrics, "_sandbox_operation_duration_histogram", histogram),
        patch.object(otel_metrics, "_sandbox_operation_total_counter", counter),
    ):
        otel_metrics.record_sandbox_operation(
            duration_ms=12.5,
            operation="create",
            outcome="success",
        )
        otel_metrics.record_sandbox_operation(
            duration_ms=2.0,
            operation="create",
            outcome="error",
            error_code=SandboxErrorCodes.INVALID_PARAMETER,
        )

    metrics_data = reader.get_metrics_data()
    assert metrics_data is not None
    metrics = {
        metric.name: metric
        for scope_metrics in metrics_data.resource_metrics[0].scope_metrics
        for metric in scope_metrics.metrics
    }
    duration_metric = metrics["opensandbox.sandbox.operation.duration"]
    assert duration_metric.unit == "ms"
    assert isinstance(duration_metric.data, Histogram)
    duration_points = {
        (point.attributes["operation"], point.attributes["outcome"]): point
        for point in duration_metric.data.data_points
    }
    assert duration_points[("create", "success")].count == 1
    assert duration_points[("create", "error")].count == 1

    total_metric = metrics["opensandbox.sandbox.operation.total"]
    total_points = {
        tuple(sorted(point.attributes.items())): point.value
        for point in total_metric.data.data_points
    }
    assert total_points[(("operation", "create"), ("outcome", "success"))] == 1
    assert (
        total_points[
            (
                ("error.code", SandboxErrorCodes.INVALID_PARAMETER),
                ("operation", "create"),
                ("outcome", "error"),
            )
        ]
        == 1
    )
    provider.shutdown()
