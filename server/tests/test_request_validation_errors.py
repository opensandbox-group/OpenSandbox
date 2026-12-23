# Copyright 2025 The OpenSandbox Authors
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

"""Request validation failures use the spec's 400 ErrorResponse on every route."""

from unittest.mock import patch

import pytest
from fastapi import FastAPI, Header
from fastapi.exceptions import RequestValidationError
from fastapi.testclient import TestClient

from opensandbox_server.main import app, request_validation_exception_handler

INVALID_PARAMETER = "SANDBOX::INVALID_PARAMETER"


def _create_body(**overrides) -> dict:
    return {
        "image": {"uri": "python:3.11"},
        "timeout": 3600,
        "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        "entrypoint": ["python"],
        **overrides,
    }


def _assert_invalid_parameter(response, message: str) -> None:
    assert response.status_code == 400
    assert response.headers["content-type"] == "application/json"
    assert response.json() == {"code": INVALID_PARAMETER, "message": message}


@pytest.mark.parametrize(
    "kwargs",
    [{}, {"json": {}}, {"json": {"optimize": None}}, {"json": {"optimize": False}}],
    ids=["no-body", "empty-object", "null-optimize", "false-optimize"],
)
def test_pause_uses_standard_behavior_without_optimize_true(client, auth_headers, kwargs):
    with patch("opensandbox_server.api.lifecycle.sandbox_service.pause_sandbox") as pause:
        response = client.post("/v1/sandboxes/sbx-001/pause", headers=auth_headers, **kwargs)

    assert response.status_code == 202
    pause.assert_called_once_with("sbx-001")


@pytest.mark.parametrize(
    "body",
    [
        '{"optimize":1}',
        '{"optimize":0}',
        '{"optimize":"true"}',
        '{"optimize":"false"}',
        '{"optimize":[]}',
        '{"optimize":',
    ],
)
def test_pause_rejects_invalid_optimize(client, auth_headers, body):
    with patch("opensandbox_server.api.lifecycle.sandbox_service.pause_sandbox") as pause:
        response = client.post(
            "/v1/sandboxes/sbx-001/pause",
            content=body,
            headers={**auth_headers, "Content-Type": "application/json"},
        )

    assert response.status_code == 400
    assert response.json()["code"] == INVALID_PARAMETER
    pause.assert_not_called()


@pytest.mark.parametrize(
    "kwargs",
    [{}, {"json": {}}, {"json": {"timeout": None}}],
    ids=["no-body", "empty-object", "null-timeout"],
)
def test_resume_uses_existing_behavior_without_explicit_timeout(client, auth_headers, kwargs):
    with patch("opensandbox_server.api.lifecycle.sandbox_service.resume_sandbox") as resume:
        response = client.post("/v1/sandboxes/sbx-001/resume", headers=auth_headers, **kwargs)

    assert response.status_code == 202
    resume.assert_called_once_with("sbx-001")


@pytest.mark.parametrize(
    ("body", "error_code"),
    [
        ('{"timeout":3600}', "SANDBOX::API_NOT_SUPPORTED"),
        ('{"timeout":0}', INVALID_PARAMETER),
        ('{"timeout":-5}', INVALID_PARAMETER),
        ('{"timeout":1.5}', INVALID_PARAMETER),
        ('{"timeout":"3600"}', INVALID_PARAMETER),
        ('{"timeout":true}', INVALID_PARAMETER),
        ('{"timeout":9223372036854775808}', INVALID_PARAMETER),
        ('{"timeout":', INVALID_PARAMETER),
    ],
)
def test_resume_rejects_unsupported_or_invalid_timeout(client, auth_headers, body, error_code):
    with patch("opensandbox_server.api.lifecycle.sandbox_service.resume_sandbox") as resume:
        response = client.post(
            "/v1/sandboxes/sbx-001/resume",
            content=body,
            headers={**auth_headers, "Content-Type": "application/json"},
        )

    assert response.status_code == 400
    assert response.json()["code"] == error_code
    resume.assert_not_called()


@pytest.mark.parametrize(
    ("method", "path", "kwargs", "message_prefix"),
    [
        (
            "post",
            "/v1/sandboxes",
            {"json": _create_body(timeout=10)},
            "body.timeout: Input should be greater than or equal to 60",
        ),
        (
            "post",
            "/v1/sandboxes",
            {"json": _create_body(image=None)},
            "body: Value error, Exactly one of image or snapshotId must be provided.",
        ),
        (
            "post",
            "/v1/sandboxes",
            {"json": _create_body(volumes=[{"name": "data", "mountPath": "/data", "pvc": {"claimName": 1}}])},
            "body.volumes[0].pvc.claimName: Input should be a valid string",
        ),
        (
            "post",
            "/v1/sandboxes",
            {"content": b"{not json", "headers": {"Content-Type": "application/json"}},
            "body: JSON decode error",
        ),
        (
            "post",
            "/v1/sandboxes",
            {"content": b"", "headers": {"Content-Type": "application/json"}},
            "body: Field required",
        ),
        (
            "post",
            "/v1/sandboxes",
            {"json": ["not", "an", "object"]},
            "body: Input should be a valid dictionary or object to extract fields from",
        ),
        (
            "get",
            "/v1/sandboxes",
            {"params": {"pageSize": 0}},
            "query.pageSize: Input should be greater than or equal to 1",
        ),
        (
            "get",
            "/sandboxes/sbx-001/endpoints/not-a-port",
            {},
            "path.port: Input should be a valid integer, unable to parse string as an integer",
        ),
        (
            "post",
            "/v1/sandboxes/sbx-001/renew-expiration",
            {"json": {"expiresAt": "not-a-date"}},
            "body.expiresAt: Input should be a valid datetime or date",
        ),
        (
            "post",
            "/v1/sandboxes/sbx-001/snapshots",
            {"json": {"nmae": "checkpoint"}},
            "body.nmae: Extra inputs are not permitted",
        ),
        (
            "get",
            "/v1/sandboxes/sbx-001/diagnostics/logs",
            {},
            "query.scope: Field required",
        ),
        (
            "post",
            "/v1/metrics/events",
            {"json": {"eventType": "sandbox.create"}},
            "body.createDurationMs: Field required",
        ),
        (
            "patch",
            "/v1/sandboxes/sbx-001/networkpolicy",
            {"json": [{"action": "deny", "target": "example.com", "extra": 1}]},
            "body[0].extra: Extra inputs are not permitted",
        ),
        (
            "get",
            "/v1/sandboxes/sbx-001/proxy/not-a-port/path",
            {},
            "path.port: Input should be a valid integer, unable to parse string as an integer",
        ),
    ],
)
def test_validation_errors_use_error_response(
    client: TestClient,
    auth_headers: dict,
    method: str,
    path: str,
    kwargs: dict,
    message_prefix: str,
) -> None:
    kwargs = {**kwargs, "headers": {**auth_headers, **kwargs.get("headers", {})}}

    response = client.request(method.upper(), path, **kwargs)

    assert response.status_code == 400
    assert response.headers["content-type"] == "application/json"
    body = response.json()
    assert set(body) == {"code", "message"}
    assert body["code"] == INVALID_PARAMETER
    # Prefix match: the wording after the location comes from pydantic.
    assert body["message"].startswith(message_prefix)


def test_multiple_validation_errors_are_joined_in_order(
    client: TestClient,
    auth_headers: dict,
) -> None:
    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json=_create_body(timeout=10, env={"A": 1}, entrypoint="python"),
    )

    _assert_invalid_parameter(
        response,
        "body.timeout: Input should be greater than or equal to 60; "
        "body.env.A: Input should be a valid string; "
        "body.entrypoint: Input should be a valid list",
    )


def test_validation_error_keeps_request_id_header(
    client: TestClient,
    auth_headers: dict,
) -> None:
    response = client.post(
        "/v1/sandboxes",
        headers={**auth_headers, "X-Request-ID": "req-validation-1"},
        json=_create_body(timeout=10),
    )

    assert response.status_code == 400
    assert response.headers["X-Request-ID"] == "req-validation-1"


@pytest.mark.parametrize(
    ("path", "body"),
    [
        (
            "/v1/sandboxes",
            _create_body(image={"uri": "registry.example.com/app", "auth": {"username": "u", "password": {"v": "sekrit"}}}),
        ),
        (
            # A model-level error: pydantic's ``input`` here is the whole body.
            "/v1/sandboxes",
            _create_body(image=None, env={"TOKEN": "sekrit"}),
        ),
        (
            "/v1/sandboxes/sbx-001/credential-vault",
            {"bindings": [], "credentials": [{"name": "c", "source": {"type": "inline", "value": ["sekrit"]}}]},
        ),
    ],
)
def test_validation_errors_do_not_echo_submitted_values(
    client: TestClient,
    auth_headers: dict,
    path: str,
    body: dict,
) -> None:
    response = client.post(path, headers=auth_headers, json=body)

    assert response.status_code == 400
    assert response.json()["code"] == INVALID_PARAMETER
    assert "sekrit" not in response.text


def test_header_validation_errors_use_error_response() -> None:
    # No production route has a constrained header, so pin the handler on one.
    header_app = FastAPI()
    header_app.exception_handler(RequestValidationError)(request_validation_exception_handler)

    @header_app.get("/items")
    def read_items(x_page: int = Header(ge=1)) -> dict:
        return {}

    response = TestClient(header_app).get("/items", headers={"X-Page": "0"})

    _assert_invalid_parameter(response, "header.x-page: Input should be greater than or equal to 1")


def test_openapi_documents_validation_errors_as_400() -> None:
    app.openapi_schema = None
    schema = app.openapi()
    error_response = {"application/json": {"schema": {"$ref": "#/components/schemas/ErrorResponse"}}}

    for path, path_item in schema["paths"].items():
        for method, operation in path_item.items():
            responses = operation["responses"]
            label = f"{method.upper()} {path}"
            assert "422" not in responses, label
            if (operation.get("parameters") or "requestBody" in operation) and "default" not in responses:
                assert "400" in responses, label
            if "400" in responses:
                assert responses["400"].get("content") == error_response, label
    networkpolicy_400 = schema["paths"]["/v1/sandboxes/{sandbox_id}/networkpolicy"]["patch"]["responses"]["400"]
    assert networkpolicy_400 == {"description": "The request was invalid or malformed", "content": error_response}
    # Routes that declare their own 400 keep its description and gain the schema.
    logs_400 = schema["paths"]["/v1/sandboxes/{sandbox_id}/diagnostics/logs"]["get"]["responses"]["400"]
    assert logs_400 == {
        "description": "Invalid request parameters or unsupported diagnostics scope",
        "content": error_response,
    }
    metrics_400 = schema["paths"]["/v1/metrics/events"]["post"]["responses"]["400"]
    assert metrics_400["content"] == error_response
    assert "HTTPValidationError" not in schema["components"]["schemas"]
    assert "ValidationError" not in schema["components"]["schemas"]
