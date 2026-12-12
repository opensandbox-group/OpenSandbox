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

"""Conformance tests for documented API compatibility promises.

Pins behavioral and contract-parity claims in
``docs/api/implementation-compatibility.md`` against the live FastAPI server
and published OpenAPI specs (``specs/sandbox-lifecycle.yml`` and
``specs/diagnostic-api.yml``):

- Published spec version, ``/v1`` routes, 2xx statuses, request/response
  component ``$ref`` bindings, and schema property sets match ``/openapi.json``
  without leaking FastAPI's ``422`` validation schema.
- Documented unsupported-feature failures keep their status codes and flat
  ``ErrorResponse`` (``{"code", "message"}``) shape, and missing/invalid auth
  fails with ``401`` before unsupported-feature checks.
- Unsupported template ``resourceLimits`` keys (including sandbox-only disk
  aliases) and invalid sandbox ``resourceLimits`` values fail explicitly with
  HTTP ``400`` and actionable errors instead of fabricated success.
"""

from __future__ import annotations

import re
from pathlib import Path
from typing import Any, cast

import pytest
import yaml
from fastapi.testclient import TestClient

from opensandbox_server.api import lifecycle, templates as templates_api
from opensandbox_server.config import (
    AppConfig,
    KubernetesRuntimeConfig,
    RuntimeConfig,
    ServerConfig,
)
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.repositories.templates.sqlite import SQLiteFastSandboxTemplateRepository
from opensandbox_server.services.constants import SandboxErrorCodes
from opensandbox_server.services.snapshot_runtime import (
    NoopSnapshotRuntime,
    SnapshotRuntimeUnsupportedError,
)
from opensandbox_server.services.snapshot_service import (
    PersistedSnapshotService,
    SnapshotErrorCodes,
)
from opensandbox_server.services.templates.template_service import FastSandboxTemplateService

_HTTP_METHODS = frozenset({"get", "post", "put", "patch", "delete"})
_SPECS_DIR = Path(__file__).resolve().parents[2] / "specs"


def _load_spec(filename: str) -> dict[str, Any]:
    return yaml.safe_load((_SPECS_DIR / filename).read_text())


def _live_openapi(client: TestClient) -> dict[str, Any]:
    response = client.get("/openapi.json")
    assert response.status_code == 200
    return response.json()


def _normalize_path(path: str) -> str:
    return re.sub(r"\{[^}]+\}", "{}", path)


def _extract_schema_refs(node: Any) -> set[str]:
    refs: set[str] = set()
    if not isinstance(node, dict):
        return refs
    ref = node.get("$ref")
    if isinstance(ref, str) and ref.startswith("#/components/schemas/"):
        refs.add(ref.split("/")[-1])
    for combiner in ("anyOf", "oneOf", "allOf"):
        for item in node.get(combiner, []):
            refs |= _extract_schema_refs(item)
    items = node.get("items")
    if isinstance(items, dict):
        refs |= _extract_schema_refs(items)
    return refs


def _resolve_spec_properties(
    spec_schemas: dict[str, Any],
    schema_name: str,
) -> dict[str, Any]:
    definition = spec_schemas.get(schema_name, {})
    properties = dict(definition.get("properties", {}))
    for entry in definition.get("allOf", []):
        if "$ref" in entry:
            ref_name = entry["$ref"].split("/")[-1]
            properties.update(_resolve_spec_properties(spec_schemas, ref_name))
        else:
            properties.update(entry.get("properties", {}))
    return properties


def _assert_error_response(
    response,
    expected_status: int,
    *,
    expected_code: str | None = None,
) -> dict[str, str]:
    assert response.status_code == expected_status, response.text
    assert response.headers["content-type"].startswith("application/json")
    body = response.json()
    assert isinstance(body, dict)
    assert set(body) == {"code", "message"}
    assert isinstance(body["code"], str) and body["code"]
    assert isinstance(body["message"], str) and body["message"]
    if expected_code is not None:
        assert body["code"] == expected_code
    return body


def _docker_config() -> AppConfig:
    return AppConfig(
        server=ServerConfig(host="127.0.0.1", port=8080, api_key="test-api-key-12345"),
        runtime=RuntimeConfig(type="docker", execd_image="opensandbox/execd:latest"),
    )


def _k8s_config() -> AppConfig:
    return AppConfig(
        server=ServerConfig(host="127.0.0.1", port=8080, api_key="test-api-key-12345"),
        runtime=RuntimeConfig(
            type="kubernetes",
            execd_image="opensandbox/execd:latest",
            execd_run_as_init=False,
        ),
        kubernetes=KubernetesRuntimeConfig(
            namespace="default",
            template_s3_publish_secret="sandbox-oss-credentials",
        ),
    )


class _UnsupportedPreflightSnapshotRuntime(NoopSnapshotRuntime):
    def supports_create_snapshot(self) -> bool:
        return True

    def preflight_create_snapshot(
        self,
        sandbox_id: str,
        *,
        namespace: str | None = None,
        mode: str | None = None,
    ) -> None:
        raise SnapshotRuntimeUnsupportedError(
            "Snapshots are not supported for gVisor RuntimeClasses."
        )


# ---------------------------------------------------------------------------
# Contracts and OpenAPI parity (docs/api/implementation-compatibility.md)
# ---------------------------------------------------------------------------


@pytest.mark.parametrize("spec_file", ["sandbox-lifecycle.yml", "diagnostic-api.yml"])
def test_live_openapi_version_matches_published_specs(
    client: TestClient,
    spec_file: str,
) -> None:
    spec = _load_spec(spec_file)
    live = _live_openapi(client)
    assert live["info"]["version"] == spec["info"]["version"]


@pytest.mark.parametrize("spec_file", ["sandbox-lifecycle.yml", "diagnostic-api.yml"])
def test_all_published_spec_operations_are_served_under_v1(
    client: TestClient,
    spec_file: str,
) -> None:
    spec = _load_spec(spec_file)
    live = _live_openapi(client)
    live_schemas = set(live["components"]["schemas"])

    live_ops: dict[tuple[str, str], dict[str, Any]] = {}
    for path, path_item in live["paths"].items():
        for method, operation in path_item.items():
            if method.lower() in _HTTP_METHODS:
                live_ops[(method.lower(), _normalize_path(path))] = operation

    missing_ops: list[str] = []
    contract_mismatches: list[str] = []

    for spec_path, methods in spec["paths"].items():
        v1_key_path = _normalize_path("/v1" + spec_path)
        for method, spec_op in methods.items():
            if method.lower() not in _HTTP_METHODS:
                continue
            live_op = live_ops.get((method.lower(), v1_key_path))
            op_label = f"{method.upper()} /v1{spec_path}"
            if live_op is None:
                missing_ops.append(op_label)
                continue

            # Request body schema ref parity when materialized in live OpenAPI.
            spec_rb_schema = (
                spec_op.get("requestBody", {})
                .get("content", {})
                .get("application/json", {})
                .get("schema", {})
            )
            spec_rb_refs = _extract_schema_refs(spec_rb_schema) & live_schemas
            if spec_rb_refs:
                live_rb_schema = (
                    live_op.get("requestBody", {})
                    .get("content", {})
                    .get("application/json", {})
                    .get("schema", {})
                )
                live_rb_refs = _extract_schema_refs(live_rb_schema)
                if spec_rb_refs != live_rb_refs:
                    contract_mismatches.append(
                        f"{op_label} requestBody refs: spec={sorted(spec_rb_refs)} "
                        f"live={sorted(live_rb_refs)}"
                    )

            # 2xx response status codes and schema ref parity.
            live_responses = live_op.get("responses", {})
            for status_code, spec_resp in spec_op.get("responses", {}).items():
                code_str = str(status_code)
                if not code_str.startswith("2"):
                    continue
                if code_str not in live_responses:
                    contract_mismatches.append(f"{op_label} missing 2xx status {code_str}")
                    continue
                spec_resp_schema = (
                    spec_resp.get("content", {})
                    .get("application/json", {})
                    .get("schema", {})
                )
                spec_resp_refs = _extract_schema_refs(spec_resp_schema) & live_schemas
                if spec_resp_refs:
                    live_resp_schema = (
                        live_responses[code_str]
                        .get("content", {})
                        .get("application/json", {})
                        .get("schema", {})
                    )
                    live_resp_refs = _extract_schema_refs(live_resp_schema)
                    if spec_resp_refs != live_resp_refs:
                        contract_mismatches.append(
                            f"{op_label} {code_str} response refs: spec={sorted(spec_resp_refs)} "
                            f"live={sorted(live_resp_refs)}"
                        )

    assert not missing_ops, f"Published {spec_file} routes missing from live /v1: {missing_ops}"
    assert not contract_mismatches, f"Spec vs live /openapi.json drift: {contract_mismatches}"


def test_live_openapi_never_exposes_fastapi_422_validation_errors(
    client: TestClient,
) -> None:
    live = _live_openapi(client)
    leaking_ops = [
        f"{method.upper()} {path}"
        for path, path_item in live["paths"].items()
        for method, operation in path_item.items()
        if method.lower() in _HTTP_METHODS and "422" in operation.get("responses", {})
    ]
    assert not leaking_ops, f"Operations still expose FastAPI 422 responses: {leaking_ops}"

    live_schemas = live["components"]["schemas"]
    assert "HTTPValidationError" not in live_schemas
    assert "ValidationError" not in live_schemas


def test_live_schemas_match_published_spec_properties_and_component_refs(
    client: TestClient,
) -> None:
    """Guard against silent field or shared-component $ref drift (#2716 class)."""
    spec = _load_spec("sandbox-lifecycle.yml")
    spec_schemas = spec["components"]["schemas"]
    live_schemas = _live_openapi(client)["components"]["schemas"]

    matched_names = sorted(set(spec_schemas) & set(live_schemas))
    assert matched_names, "expected overlapping schemas between spec and live /openapi.json"

    property_diffs: list[str] = []
    ref_diffs: list[str] = []
    checked_refs = 0

    for schema_name in matched_names:
        spec_props = _resolve_spec_properties(spec_schemas, schema_name)
        live_props = live_schemas[schema_name].get("properties", {})

        if set(spec_props) != set(live_props):
            property_diffs.append(
                f"{schema_name}: only_in_spec={sorted(set(spec_props) - set(live_props))} "
                f"only_in_live={sorted(set(live_props) - set(spec_props))}"
            )
            continue

        for prop_name, spec_prop in sorted(spec_props.items()):
            spec_refs = _extract_schema_refs(spec_prop) & set(live_schemas)
            if not spec_refs:
                continue
            checked_refs += 1
            live_refs = _extract_schema_refs(live_props[prop_name])
            if spec_refs != live_refs:
                ref_diffs.append(
                    f"{schema_name}.{prop_name}: spec={sorted(spec_refs)} live={sorted(live_refs)}"
                )

    assert checked_refs >= 40, f"expected broad shared-component coverage, checked only {checked_refs}"
    assert not property_diffs, f"Schema property drift vs sandbox-lifecycle.yml: {property_diffs}"
    assert not ref_diffs, f"Schema component $ref drift vs sandbox-lifecycle.yml: {ref_diffs}"


def test_error_response_schema_matches_published_spec(client: TestClient) -> None:
    spec_error = _load_spec("sandbox-lifecycle.yml")["components"]["schemas"]["ErrorResponse"]
    live_error = _live_openapi(client)["components"]["schemas"]["ErrorResponse"]

    assert set(spec_error["properties"]) == {"code", "message"}
    assert set(live_error["properties"]) == {"code", "message"}
    assert set(spec_error["required"]) == {"code", "message"}
    assert set(live_error["required"]) == {"code", "message"}


# ---------------------------------------------------------------------------
# Backend-dependent unsupported-feature failure shapes & auth precedence
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("method", "path", "kwargs"),
    [
        (
            "post",
            "/v1/templates",
            {"json": {"image": "alpine:3.19", "publish": "oci://registry.example.com/tpl:latest"}},
        ),
        ("get", "/v1/templates", {}),
        ("get", "/v1/templates/tpl-001", {}),
        ("delete", "/v1/templates/tpl-001", {}),
    ],
)
def test_docker_template_routes_return_501_error_response(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
    method: str,
    path: str,
    kwargs: dict[str, Any],
) -> None:
    monkeypatch.setattr(templates_api, "_service", None)
    monkeypatch.setattr(templates_api, "get_config", _docker_config)

    response = client.request(method.upper(), path, headers=auth_headers, **kwargs)
    body = _assert_error_response(
        response,
        501,
        expected_code=SandboxErrorCodes.FSB_UNSUPPORTED,
    )
    assert "kubernetes" in body["message"].lower()


@pytest.mark.parametrize(
    ("method", "path", "kwargs"),
    [
        (
            "post",
            "/v1/templates",
            {"json": {"image": "alpine:3.19", "publish": "oci://registry.example.com/tpl:latest"}},
        ),
        ("get", "/v1/templates", {}),
        ("get", "/v1/templates/tpl-001", {}),
        ("delete", "/v1/templates/tpl-001", {}),
        ("post", "/v1/sandboxes/sbx-001/snapshots", {"json": {}}),
    ],
)
def test_unsupported_routes_distinguish_missing_auth_from_unsupported_feature(
    client: TestClient,
    monkeypatch,
    method: str,
    path: str,
    kwargs: dict[str, Any],
) -> None:
    """Missing or wrong credentials must yield 401, not 501/409."""
    monkeypatch.setattr(templates_api, "_service", None)
    monkeypatch.setattr(templates_api, "get_config", _docker_config)

    missing_auth = client.request(method.upper(), path, **kwargs)
    _assert_error_response(missing_auth, 401)

    wrong_auth = client.request(
        method.upper(),
        path,
        headers={"OPEN-SANDBOX-API-KEY": "wrong-key"},
        **kwargs,
    )
    _assert_error_response(wrong_auth, 401)


def test_snapshot_unsupported_runtime_preflight_returns_409_error_response(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
    tmp_path: Path,
) -> None:
    class _StubSandboxService:
        @staticmethod
        def get_sandbox(sandbox_id: str) -> dict[str, Any]:
            return {"id": sandbox_id, "status": {"state": "Running"}}

    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    service = PersistedSnapshotService(
        repo,
        _StubSandboxService(),
        snapshot_runtime=_UnsupportedPreflightSnapshotRuntime(),
    )
    monkeypatch.setattr(lifecycle, "snapshot_service", service)

    response = client.post(
        "/v1/sandboxes/sbx-gvisor/snapshots",
        headers=auth_headers,
        json={"name": "checkpoint"},
    )
    body = _assert_error_response(
        response,
        409,
        expected_code=SnapshotErrorCodes.UNSUPPORTED_RUNTIME,
    )
    assert "gvisor" in body["message"].lower()

    listing = client.get("/v1/snapshots", headers=auth_headers)
    assert listing.status_code == 200
    assert listing.json()["items"] == []


def test_snapshot_unsupported_create_returns_501_error_response(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
    tmp_path: Path,
) -> None:
    class _StubSandboxService:
        @staticmethod
        def get_sandbox(sandbox_id: str) -> dict[str, Any]:
            return {"id": sandbox_id, "status": {"state": "Running"}}

    service = PersistedSnapshotService(
        SQLiteSnapshotRepository(tmp_path / "snapshots.db"),
        _StubSandboxService(),
        snapshot_runtime=NoopSnapshotRuntime(),
    )
    monkeypatch.setattr(lifecycle, "snapshot_service", service)

    response = client.post("/v1/sandboxes/sbx-001/snapshots", headers=auth_headers)
    _assert_error_response(response, 501, expected_code="SNAPSHOT::NOT_IMPLEMENTED")


# ---------------------------------------------------------------------------
# Explicit failure, not fabricated success
# ---------------------------------------------------------------------------


@pytest.mark.parametrize("bad_key", ["storage", "ephemeral-storage", "gpu"])
def test_template_create_rejects_sandbox_aliases_and_unknown_resource_limits(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
    tmp_path: Path,
    bad_key: str,
) -> None:
    service = FastSandboxTemplateService(
        _k8s_config(),
        repository=cast(Any, SQLiteFastSandboxTemplateRepository(tmp_path / "templates.db")),
    )
    monkeypatch.setattr(templates_api, "_service", service)

    response = client.post(
        "/v1/templates",
        headers=auth_headers,
        json={
            "image": "alpine:3.19",
            "publish": "oci://registry.example.com/tpl:latest",
            "resourceLimits": {bad_key: "2Gi"},
        },
    )
    body = _assert_error_response(
        response,
        400,
        expected_code=SandboxErrorCodes.INVALID_PARAMETER,
    )
    assert bad_key in body["message"]
    assert "cpu, memory, disk" in body["message"]


def test_template_create_rejects_unknown_top_level_fields_as_400_error_response(
    client: TestClient,
    auth_headers: dict,
) -> None:
    response = client.post(
        "/v1/templates",
        headers=auth_headers,
        json={
            "image": "alpine:3.19",
            "publish": "oci://registry.example.com/tpl:latest",
            "unexpectedField": "value",
        },
    )
    body = _assert_error_response(
        response,
        400,
        expected_code=SandboxErrorCodes.INVALID_PARAMETER,
    )
    assert "unexpectedField" in body["message"]


@pytest.mark.parametrize(
    ("limit_key", "bad_value"),
    [
        ("cpu", "0"),
        ("memory", "not-a-size"),
        ("gpu", "0"),
        ("disk", "-1Gi"),
        ("storage", "0"),
        ("ephemeral-storage", "invalid"),
    ],
)
def test_sandbox_create_rejects_invalid_resource_limit_values_explicitly(
    client: TestClient,
    auth_headers: dict,
    limit_key: str,
    bad_value: str,
) -> None:
    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json={
            "image": {"uri": "python:3.11"},
            "timeout": 3600,
            "entrypoint": ["python", "-c", "print('ok')"],
            "resourceLimits": {limit_key: bad_value},
        },
    )
    body = _assert_error_response(
        response,
        400,
        expected_code=SandboxErrorCodes.INVALID_PARAMETER,
    )
    assert "resourceLimits" in body["message"]


# ---------------------------------------------------------------------------
# Standardized error shape across protected routes and HTTP framework errors
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("method", "path"),
    [
        ("get", "/v1/sandboxes"),
        ("get", "/v1/snapshots"),
        ("get", "/v1/templates"),
        ("get", "/v1/sandboxes/sbx-001/diagnostics/context"),
        ("get", "/v1/sandboxes/sbx-001/networkpolicy"),
        ("get", "/v1/sandboxes/sbx-001/credential-vault"),
    ],
)
def test_protected_contract_routes_reject_unauthenticated_requests_with_error_response(
    client: TestClient,
    method: str,
    path: str,
) -> None:
    response = client.request(method.upper(), path)
    _assert_error_response(response, 401)


def test_unknown_route_and_method_not_allowed_use_error_response(
    client: TestClient,
    auth_headers: dict,
) -> None:
    not_found = client.get("/v1/nonexistent-contract-route", headers=auth_headers)
    _assert_error_response(not_found, 404)

    method_not_allowed = client.delete("/v1/sandboxes", headers=auth_headers)
    _assert_error_response(method_not_allowed, 405)
