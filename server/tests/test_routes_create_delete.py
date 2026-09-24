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

import json
import re
from datetime import datetime, timedelta, timezone
from unittest.mock import AsyncMock, MagicMock

import pytest
from docker.errors import NotFound as DockerNotFound
from fastapi.testclient import TestClient

from opensandbox_server.api import lifecycle
from opensandbox_server.services.async_adapter import AsyncSandboxServiceAdapter
from opensandbox_server.api.schema import CreateSandboxResponse, SandboxStatus


def test_create_sandbox_openapi_describes_synchronous_provisioning(
    client: TestClient,
) -> None:
    response = client.get("/openapi.json")

    assert response.status_code == 200
    create_response = response.json()["paths"]["/v1/sandboxes"]["post"]["responses"]["202"]
    assert create_response["description"] == "Sandbox created and provisioned successfully"


def test_create_sandbox_openapi_declares_quota_rejection_403(
    client: TestClient,
) -> None:
    response = client.get("/openapi.json")

    assert response.status_code == 200
    responses = response.json()["paths"]["/v1/sandboxes"]["post"]["responses"]
    quota_response = responses["403"]
    assert quota_response["description"].startswith("Namespace ResourceQuota exhausted")
    assert quota_response["content"]["application/json"]["schema"]["$ref"].endswith("ErrorResponse")


@pytest.mark.parametrize(
    "network_policy",
    [
        None,
        {},
        {"egress": [{"action": "allow", "target": "example.com"}]},
        {"defaultAction": "allow", "egress": [{"action": "deny", "ports": [25]}]},
        {
            "defaultAction": "deny",
            "egress": [
                {"action": "allow", "target": "*.example.com"},
                {"action": "deny", "target": "10.0.0.0/8", "ports": [22, 443]},
            ],
        },
    ],
)
def test_create_sandbox_returns_202_and_service_payload(
    client: TestClient,
    auth_headers: dict,
    sample_sandbox_request: dict,
    monkeypatch,
    network_policy,
) -> None:
    now = datetime.now(timezone.utc)
    calls: list[CreateSandboxRequest] = []

    class StubService:
        @staticmethod
        async def create_sandbox(request) -> CreateSandboxResponse:
            calls.append(request)
            return CreateSandboxResponse(
                id="sbx-001",
                status=SandboxStatus(state="Pending"),
                metadata={"project": "test-project"},
                expiresAt=now + timedelta(hours=1),
                createdAt=now,
                entrypoint=["python", "-c", "print('Hello from sandbox')"],
            )

    monkeypatch.setattr(lifecycle, "sandbox_service", AsyncSandboxServiceAdapter(StubService()))

    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json={**sample_sandbox_request, "networkPolicy": network_policy},
    )

    assert response.status_code == 202
    payload = response.json()
    assert payload["id"] == "sbx-001"
    assert payload["status"]["state"] == "Pending"
    assert payload["metadata"]["project"] == "test-project"
    assert payload["entrypoint"] == ["python", "-c", "print('Hello from sandbox')"]
    assert len(calls) == 1
    assert calls[0].image is not None
    assert calls[0].image.uri == "python:3.11"
    if network_policy is None:
        assert calls[0].network_policy is None
    else:
        assert calls[0].network_policy is not None
        assert calls[0].network_policy.model_dump(by_alias=True, exclude_none=True) == {
            "egress": [],
            **network_policy,
        }


def test_create_sandbox_manual_cleanup_omits_none_fields(
    client: TestClient,
    auth_headers: dict,
    sample_sandbox_request: dict,
    monkeypatch,
) -> None:
    now = datetime.now(timezone.utc)

    class StubService:
        @staticmethod
        async def create_sandbox(request) -> CreateSandboxResponse:
            return CreateSandboxResponse(
                id="sbx-manual",
                status=SandboxStatus(state="Pending"),
                metadata=None,
                expiresAt=None,
                createdAt=now,
                entrypoint=["python", "-c", "print('Hello from sandbox')"],
            )

    monkeypatch.setattr(lifecycle, "sandbox_service", AsyncSandboxServiceAdapter(StubService()))
    sample_sandbox_request.pop("timeout", None)

    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json=sample_sandbox_request,
    )

    assert response.status_code == 202
    payload = response.json()
    assert "expiresAt" not in payload
    assert "metadata" not in payload
    assert "reason" not in payload["status"]
    assert "message" not in payload["status"]
    assert "lastTransitionAt" not in payload["status"]


def test_create_sandbox_rejects_invalid_request(
    client: TestClient,
    auth_headers: dict,
) -> None:
    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json={"timeout": 10},
    )

    assert response.status_code == 400
    assert response.json() == {
        "code": "SANDBOX::INVALID_PARAMETER",
        "message": "body.timeout: Input should be greater than or equal to 60",
    }


@pytest.mark.parametrize("value", ["enable", "true", "false", ""])
def test_create_sandbox_rejects_runtime_init_extension_on_image_request(
    client: TestClient,
    auth_headers: dict,
    sample_sandbox_request: dict,
    value: str,
) -> None:
    payload = {
        **sample_sandbox_request,
        "extensions": {"bootstrap.execd.runtime-init": value},
    }
    response = client.post("/v1/sandboxes", headers=auth_headers, json=payload)

    assert response.status_code == 400
    assert response.json()["code"] == "SANDBOX::INVALID_PARAMETER"
    assert "bootstrap.execd.runtime-init" in response.json()["message"]


@pytest.mark.parametrize(
    ("network_policy", "location", "error_type"),
    [
        ({"egress": [{"action": "allow", "target": "10.0.0.0/8", "port": [443]}]}, ".egress[0].port", "extra_forbidden"),
        ({"egres": []}, ".egres", "extra_forbidden"),
        ({"egress": [{"action": "allow", "target": "example.com", "ports": [443]}]}, ".egress[0]", "value_error"),
    ],
)
def test_create_sandbox_rejects_invalid_network_policy(
    client: TestClient,
    auth_headers: dict,
    sample_sandbox_request: dict,
    monkeypatch,
    network_policy,
    location,
    error_type,
) -> None:
    create = AsyncMock(return_value=pending_sandbox())
    monkeypatch.setattr(lifecycle.sandbox_service, "create_sandbox", create)

    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json={**sample_sandbox_request, "networkPolicy": network_policy},
    )

    assert response.status_code == 400
    messages = {
        "extra_forbidden": "Extra inputs are not permitted",
        "value_error": "Value error, NetworkRule ports are not supported for domain targets yet.",
    }
    assert response.json() == {
        "code": "SANDBOX::INVALID_PARAMETER",
        "message": f"body.networkPolicy{location}: {messages[error_type]}",
    }
    create.assert_not_called()


PVC_VOLUME = {"name": "data", "pvc": {"claimName": "data-vol"}, "mountPath": "/data"}
OSSFS_BACKEND = {
    "bucket": "my-bucket",
    "endpoint": "oss-cn-hangzhou.aliyuncs.com",
    "accessKeyId": "ak",
    "accessKeySecret": "sk",
}


def pending_sandbox() -> CreateSandboxResponse:
    return CreateSandboxResponse.model_validate({
        "id": "sbx-001",
        "status": {"state": "Pending"},
        "createdAt": datetime.now(timezone.utc),
        "entrypoint": [],
    })


@pytest.mark.parametrize(
    ("patch", "location"),
    [
        ({"image": {"uri": "python:3.11", "auht": {"username": "u", "password": "p"}}}, "image.auht"),
        (
            {"image": {"uri": "python:3.11", "auth": {"username": "u", "password": "p", "token": "t"}}},
            "image.auth.token",
        ),
        ({"platform": {"os": "linux", "arch": "arm64", "variant": "v8"}}, "platform.variant"),
        ({"credentialProxy": {"enable": True}}, "credentialProxy.enable"),
        ({"volumes": [{**PVC_VOLUME, "readonly": True}]}, "volumes[0].readonly"),
        (
            {"volumes": [{**PVC_VOLUME, "pvc": {"claimName": "data-vol", "createIfNotExist": False}}]},
            "volumes[0].pvc.createIfNotExist",
        ),
        (
            {"volumes": [{"name": "data", "host": {"path": "/srv/data", "readonly": True}, "mountPath": "/data"}]},
            "volumes[0].host.readonly",
        ),
        (
            {"volumes": [{"name": "data", "ossfs": {**OSSFS_BACKEND, "versoin": "1.0"}, "mountPath": "/data"}]},
            "volumes[0].ossfs.versoin",
        ),
    ],
)
def test_create_sandbox_rejects_unknown_fields_in_closed_request_objects(
    client: TestClient,
    auth_headers: dict,
    sample_sandbox_request: dict,
    monkeypatch,
    patch,
    location,
) -> None:
    create = AsyncMock(return_value=pending_sandbox())
    monkeypatch.setattr(lifecycle.sandbox_service, "create_sandbox", create)

    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json={**sample_sandbox_request, **patch},
    )

    assert response.status_code == 400
    assert response.json() == {
        "code": "SANDBOX::INVALID_PARAMETER",
        "message": f"body.{location}: Extra inputs are not permitted",
    }
    create.assert_not_called()


def snake_case_keys(value: dict) -> dict:
    """The same object with snake_case field names, which the models accept next to the camelCase aliases."""
    return {
        re.sub(r"(?<=[a-z])(?=[A-Z])", "_", key).lower(): snake_case_keys(item) if isinstance(item, dict) else item
        for key, item in value.items()
    }


def test_create_sandbox_accepts_declared_fields_aliases_and_open_maps(
    client: TestClient,
    auth_headers: dict,
    sample_sandbox_request: dict,
    monkeypatch,
) -> None:
    calls: list[CreateSandboxRequest] = []

    async def create_sandbox(request: CreateSandboxRequest) -> CreateSandboxResponse:
        calls.append(request)
        return pending_sandbox()

    monkeypatch.setattr(lifecycle.sandbox_service, "create_sandbox", create_sandbox)
    pvc = {
        "claimName": "data-vol",
        "createIfNotExists": False,
        "deleteOnSandboxTermination": True,
        "storageClass": "fast",
        "storage": "1Gi",
        "accessModes": ["ReadWriteOnce"],
    }
    volumes = [
        {"name": "pvc", "pvc": pvc, "mountPath": "/pvc", "readOnly": True, "subPath": "sub"},
        {"name": "host", "host": {"path": "/srv/data"}, "mountPath": "/host", "readOnly": False},
        {
            "name": "oss",
            "ossfs": {**OSSFS_BACKEND, "version": "1.0", "options": ["allow_other"]},
            "mountPath": "/oss",
            "readOnly": False,
        },
    ]
    snake_volumes = [
        {**volume, "name": f"{volume['name']}-snake", "mountPath": f"{volume['mountPath']}-snake"}
        for volume in volumes
    ]

    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json={
            **sample_sandbox_request,
            "image": {"uri": "python:3.11", "auth": {"username": "u", "password": "p"}},
            "platform": {"os": "linux", "arch": "arm64"},
            "credentialProxy": {"enabled": True},
            "networkPolicy": {"defaultAction": "deny"},
            "metadata": {"any-key": "v", "example.com/owner": "a"},
            "env": {"ANY_VAR": "1", "UNSET_VAR": None},
            "extensions": {"vendor.example.com/flag": "on"},
            "resourceLimits": {"cpu": "500m", "memory": "512Mi", "vendor.example.com/gpu": "1"},
            "volumes": [*volumes, *(snake_case_keys(volume) for volume in snake_volumes)],
        },
    )

    assert response.status_code == 202
    parsed = calls[0]
    dumped = parsed.model_dump(by_alias=True, exclude_none=True)
    assert dumped["image"] == {"uri": "python:3.11", "auth": {"username": "u", "password": "p"}}
    assert dumped["platform"] == {"os": "linux", "arch": "arm64"}
    assert dumped["credentialProxy"] == {"enabled": True}
    assert dumped["resourceLimits"] == {"cpu": "500m", "memory": "512Mi", "vendor.example.com/gpu": "1"}
    assert dumped["volumes"] == [*volumes, *snake_volumes]
    assert parsed.metadata == {"any-key": "v", "example.com/owner": "a"}
    assert parsed.env == {"ANY_VAR": "1", "UNSET_VAR": None}
    assert parsed.extensions == {"vendor.example.com/flag": "on"}


@pytest.fixture
def docker_policy_runtime(monkeypatch):
    docker_client = MagicMock()
    docker_client.containers.list.return_value = []
    docker_client.api.create_container.side_effect = [
        {"Id": "sidecar-id"}, {"Id": "main-id"},
    ]
    docker_client.containers.get.side_effect = [
        MagicMock(id="sidecar-id"), MagicMock(id="main-id"),
    ]
    monkeypatch.setattr(
        "opensandbox_server.services.docker.docker_service.docker.from_env",
        lambda: docker_client,
    )
    service = DockerSandboxService(config=AppConfig(
        runtime=RuntimeConfig(type="docker", execd_image="execd:latest"),
        docker=DockerConfig(network_mode="bridge"),
        egress=EgressConfig(image="egress:latest"),
    ))
    monkeypatch.setattr(lifecycle, "sandbox_service", service)
    for name in (
        "_ensure_image_available",
        "_prepare_sandbox_runtime",
        "_wait_for_egress_sidecar_ready",
        "_schedule_expiration",
    ):
        monkeypatch.setattr(service, name, MagicMock())
    monkeypatch.setattr(
        "opensandbox_server.services.docker.docker_service.allocate_port_bindings",
        lambda *args, **kwargs: {
            "44772": ("0.0.0.0", 44772),
            "8080": ("0.0.0.0", 8080),
            "18080": ("0.0.0.0", 18080),
        },
    )
    return docker_client


@pytest.mark.parametrize(
    ("configured_path", "request_path", "expected_path"),
    [
        ("/etc/opensandbox/operator.toml", "/etc/opensandbox/creator.toml", "/etc/opensandbox/operator.toml"),
        ("/etc/opensandbox/operator.toml", "", "/etc/opensandbox/operator.toml"),
        ("/etc/opensandbox/operator.toml", None, "/etc/opensandbox/operator.toml"),
        (None, "/etc/opensandbox/creator.toml", "/etc/opensandbox/creator.toml"),
        (None, None, None),
    ],
    ids=["operator", "operator-with-empty-request", "operator-without-request", "creator", "image-default"],
)
def test_create_docker_applies_execd_isolation_config(
    client, auth_headers, sample_sandbox_request, docker_policy_runtime, monkeypatch,
    configured_path, request_path, expected_path,
) -> None:
    service = lifecycle.sandbox_service
    assert isinstance(service, DockerSandboxService)
    config = service.app_config
    runtime_values = {**config.runtime.model_dump(), "execd_isolation_config": configured_path}
    monkeypatch.setattr(config, "runtime", RuntimeConfig.model_validate(runtime_values))
    monkeypatch.setitem(config.docker.sandbox_env, "LOG_LEVEL", "warn")
    env = {"LOG_LEVEL": "info"}
    if request_path is not None:
        env["EXECD_ISOLATION_CONFIG"] = request_path
        if configured_path is not None:
            monkeypatch.setitem(config.docker.sandbox_env, "EXECD_ISOLATION_CONFIG", configured_path)

    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json={**sample_sandbox_request, "metadata": {}, "env": env},
    )

    assert response.status_code == 202
    environment = docker_policy_runtime.api.create_container.call_args.kwargs["environment"]
    assert [item for item in environment if item.startswith("EXECD_ISOLATION_CONFIG=")] == (
        [f"EXECD_ISOLATION_CONFIG={expected_path}"] if expected_path else []
    )
    assert "LOG_LEVEL=info" in environment


def test_create_docker_strips_alternate_execd_isolation_env_keys(
    client, auth_headers, sample_sandbox_request, docker_policy_runtime, monkeypatch,
) -> None:
    service = lifecycle.sandbox_service
    assert isinstance(service, DockerSandboxService)
    config = service.app_config
    operator_path = "/etc/opensandbox/operator.toml"
    runtime_values = {**config.runtime.model_dump(), "execd_isolation_config": operator_path}
    monkeypatch.setattr(config, "runtime", RuntimeConfig.model_validate(runtime_values))
    monkeypatch.setitem(config.docker.sandbox_env, "EXECD_ISOLATION_CONFIG=default", "x")

    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json={
            **sample_sandbox_request,
            "metadata": {},
            "env": {
                "EXECD_ISOLATION_CONFIG": "/etc/opensandbox/creator.toml",
                "EXECD_ISOLATION_CONFIG=evil": "x",
            },
        },
    )

    assert response.status_code == 202
    environment = docker_policy_runtime.api.create_container.call_args.kwargs["environment"]
    assert [item for item in environment if item.split("=", 1)[0] == "EXECD_ISOLATION_CONFIG"] == [
        f"EXECD_ISOLATION_CONFIG={operator_path}"
    ]


@pytest.mark.parametrize(
    ("network_policy", "message"),
    [
        ({"egress": [{"action": "permit", "target": "example.com"}]}, "networkPolicy rule action must be allow or deny."),
        ({"defaultAction": "permit"}, "networkPolicy.defaultAction must be allow or deny."),
        ({"egress": [{"action": " DROP ", "target": "example.com"}]}, "networkPolicy rule action must be allow or deny."),
        ({"defaultAction": " BLOCK "}, "networkPolicy.defaultAction must be allow or deny."),
    ],
)
def test_create_docker_rejects_invalid_network_policy_actions(
    client, auth_headers, sample_sandbox_request, docker_policy_runtime, network_policy, message,
):
    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json={**sample_sandbox_request, "metadata": {}, "networkPolicy": network_policy},
    )

    assert response.status_code == 400
    assert response.json() == {"code": "SANDBOX::INVALID_PARAMETER", "message": message}
    docker_policy_runtime.api.create_container.assert_not_called()


@pytest.mark.parametrize(
    ("network_policy", "expected"),
    [
        (
            {"defaultAction": "DENY", "egress": [{"action": " Allow ", "target": "example.com"}]},
            {"defaultAction": "deny", "egress": [{"action": "allow", "target": "example.com"}]},
        ),
        (
            {"defaultAction": " Allow ", "egress": [{"action": "DENY", "ports": [25]}]},
            {"defaultAction": "allow", "egress": [{"action": "deny", "ports": [25]}]},
        ),
        (
            {"defaultAction": "deny", "egress": [{"action": "allow", "target": "10.0.0.0/8", "ports": [443]}]},
            {"defaultAction": "deny", "egress": [{"action": "allow", "target": "10.0.0.0/8", "ports": [443]}]},
        ),
        ({"egress": [{"action": "allow", "target": "example.com"}]}, {"egress": [{"action": "allow", "target": "example.com"}]}),
        ({}, {"egress": []}),
    ],
)
def test_create_docker_sends_normalized_network_policy_to_sidecar(
    client, auth_headers, sample_sandbox_request, docker_policy_runtime, network_policy, expected,
):
    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json={**sample_sandbox_request, "metadata": {}, "networkPolicy": network_policy},
    )

    assert response.status_code == 202
    sidecar_call = docker_policy_runtime.api.create_container.call_args_list[0]
    assert sidecar_call.kwargs["name"].startswith("sandbox-egress-")
    environment = dict(item.split("=", 1) for item in sidecar_call.kwargs["environment"])
    assert json.loads(environment[EGRESS_RULES_ENV]) == expected


@pytest.mark.parametrize(
    ("read_only", "status_code", "binds"),
    [
        ({"readOnly": True}, 202, ["data-vol:/data:ro"]),
        ({"read_only": True}, 202, ["data-vol:/data:ro"]),
        ({"readonly": True}, 400, None),
    ],
)
def test_create_docker_does_not_mount_a_misspelled_read_only_volume_read_write(
    client, auth_headers, sample_sandbox_request, docker_policy_runtime, read_only, status_code, binds,
):
    response = client.post(        "/v1/sandboxes",
        headers=auth_headers,
        json={**sample_sandbox_request, "metadata": {}, "volumes": [{**PVC_VOLUME, **read_only}]},
    )

    assert response.status_code == status_code
    if binds is None:
        assert response.json()["code"] == "SANDBOX::INVALID_PARAMETER"
        docker_policy_runtime.api.create_container.assert_not_called()
    else:
        assert docker_policy_runtime.api.create_host_config.call_args.kwargs["binds"] == binds


@pytest.mark.parametrize(
    ("pvc", "error_code"),
    [
        ({"claimName": "data-vol", "createIfNotExists": False}, "VOLUME::PVC_NOT_FOUND"),
        ({"claimName": "data-vol", "createIfNotExist": False}, "SANDBOX::INVALID_PARAMETER"),
    ],
)
def test_create_docker_does_not_create_a_volume_when_the_create_flag_is_misspelled(
    client, auth_headers, sample_sandbox_request, docker_policy_runtime, pvc, error_code,
):
    docker_policy_runtime.api.inspect_volume.side_effect = [
        DockerNotFound("no such volume"),
        {"Name": "data-vol", "Driver": "local"},
    ]

    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json={**sample_sandbox_request, "metadata": {}, "volumes": [{**PVC_VOLUME, "pvc": pvc}]},
    )

    assert response.status_code == 400
    assert response.json()["code"] == error_code
    docker_policy_runtime.api.create_volume.assert_not_called()


def test_create_sandbox_accepts_snapshot_id_without_entrypoint(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    now = datetime.now(timezone.utc)
    calls: list[object] = []

    async def passthrough_resolve(request):
        return request

    monkeypatch.setattr(lifecycle, "resolve_sandbox_image_from_request", passthrough_resolve)

    class StubService:
        @staticmethod
        async def create_sandbox(request) -> CreateSandboxResponse:
            calls.append(request)
            return CreateSandboxResponse(
                id="sbx-from-snapshot",
                status=SandboxStatus(state="Pending"),
                metadata=None,
                expiresAt=now + timedelta(hours=1),
                createdAt=now,
                entrypoint=[],
            )

    monkeypatch.setattr(lifecycle, "sandbox_service", AsyncSandboxServiceAdapter(StubService()))

    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json={
            "snapshotId": "snap-001",
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    )

    assert response.status_code == 202
    assert calls[0].snapshot_id == "snap-001"
    assert calls[0].entrypoint is None


def test_create_sandbox_accepts_snapshot_id_with_entrypoint(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    now = datetime.now(timezone.utc)
    calls: list[object] = []

    async def passthrough_resolve(request):
        return request

    monkeypatch.setattr(lifecycle, "resolve_sandbox_image_from_request", passthrough_resolve)

    class StubService:
        @staticmethod
        async def create_sandbox(request) -> CreateSandboxResponse:
            calls.append(request)
            return CreateSandboxResponse(
                id="sbx-from-snapshot",
                status=SandboxStatus(state="Pending"),
                metadata=None,
                expiresAt=now + timedelta(hours=1),
                createdAt=now,
                entrypoint=["python", "app.py"],
            )

    monkeypatch.setattr(lifecycle, "sandbox_service", AsyncSandboxServiceAdapter(StubService()))

    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json={
            "snapshotId": "snap-001",
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "entrypoint": ["python", "app.py"],
        },
    )

    assert response.status_code == 202
    assert calls[0].snapshot_id == "snap-001"
    assert calls[0].entrypoint == ["python", "app.py"]


def test_create_sandbox_provider_runtime_error_returns_structured_500(
    client: TestClient,
    auth_headers: dict,
    sample_sandbox_request: dict,
    monkeypatch,
) -> None:
    class StubService:
        @staticmethod
        async def create_sandbox(request) -> CreateSandboxResponse:
            raise RuntimeError(
                "template resource drift: template ram-mb 2048 (huge-pages=true) "
                "does not match SubSandboxGroup hugepages total"
            )

    monkeypatch.setattr(lifecycle, "sandbox_service", AsyncSandboxServiceAdapter(StubService()))

    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json=sample_sandbox_request,
    )

    assert response.status_code == 500
    assert response.headers["content-type"].startswith("application/json")
    payload = response.json()
    assert payload["code"] == "GENERAL::UNKNOWN_ERROR"
    assert "template resource drift" in payload["message"]
    assert "ram-mb 2048" in payload["message"]


def test_delete_sandbox_returns_204_and_calls_service(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    calls: list[str] = []

    class StubService:
        @staticmethod
        def delete_sandbox(sandbox_id: str) -> None:
            calls.append(sandbox_id)

    monkeypatch.setattr(lifecycle, "sandbox_service", AsyncSandboxServiceAdapter(StubService()))

    response = client.delete("/v1/sandboxes/sbx-001", headers=auth_headers)

    assert response.status_code == 204
    assert response.text == ""
    assert calls == ["sbx-001"]


def test_create_sandbox_pool_only_passes_resolution_untouched(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    now = datetime.now(timezone.utc)
    calls: list[CreateSandboxRequest] = []
    resolve_calls: list[CreateSandboxRequest] = []

    async def spy_resolve(request: CreateSandboxRequest):
        resolve_calls.append(request)
        return request

    monkeypatch.setattr(lifecycle, "resolve_sandbox_image_from_request", spy_resolve)

    class StubService:
        @staticmethod
        async def create_sandbox(request) -> CreateSandboxResponse:
            calls.append(request)
            return CreateSandboxResponse(
                id="sbx-pool",
                status=SandboxStatus(state="Pending"),
                metadata=None,
                expiresAt=now + timedelta(hours=1),
                createdAt=now,
                entrypoint=[],
            )

    monkeypatch.setattr(lifecycle, "sandbox_service", StubService())

    response = client.post(
        "/v1/sandboxes",
        headers=auth_headers,
        json={
            "extensions": {"poolRef": "pool-a"},
            "timeout": 3600,
        },
    )

    # Pool-only creates carry no snapshot; resolution must pass them
    # through to the backend untouched (no 400/404 from the snapshot repo).
    assert response.status_code == 202, response.text
    assert len(resolve_calls) == 1
    assert calls[0].extensions == {"poolRef": "pool-a"}


@pytest.mark.parametrize("mode", ["mid_flight", "late_race"])
def test_create_sandbox_client_disconnect_rolls_back_and_skips_history(
    mode: str,
    auth_headers: dict,
    sample_sandbox_request: dict,
    monkeypatch,
) -> None:
    import asyncio

    from opensandbox_server.main import app

    now = datetime.now(timezone.utc)
    rollbacks: list[str] = []
    history_scheduled: list[str] = []

    async def run() -> list[tuple[str, int | None]]:
        entered = asyncio.Event()
        finish = asyncio.Event()
        disconnect = asyncio.Event()

        class StubService:
            @staticmethod
            async def create_sandbox(request) -> CreateSandboxResponse:
                entered.set()
                try:
                    await finish.wait()
                except asyncio.CancelledError:
                    rollbacks.append("cancelled:fsb-orphan")
                    raise
                return CreateSandboxResponse(
                    id="fsb-late-race",
                    status=SandboxStatus(state="Pending"),
                    metadata=None,
                    expiresAt=now + timedelta(hours=1),
                    createdAt=now,
                    entrypoint=["sleep", "60"],
                )

            @staticmethod
            def delete_sandbox(sandbox_id: str) -> None:
                rollbacks.append(f"deleted:{sandbox_id}")

        monkeypatch.setattr(lifecycle, "sandbox_service", StubService())
        monkeypatch.setattr(
            lifecycle,
            "schedule_lifecycle_history_create",
            lambda bg, req, resp: history_scheduled.append(resp.id),
        )

        msgs = [{"type": "http.request", "body": json.dumps(sample_sandbox_request).encode(), "more_body": False}]

        async def receive():
            if msgs:
                return msgs.pop(0)
            await disconnect.wait()
            return {"type": "http.disconnect"}

        sent: list[tuple[str, int | None]] = []

        async def send(message):
            sent.append((message["type"], message.get("status")))

        scope = {
            "type": "http",
            "asgi": {"version": "3.0"},
            "http_version": "1.1",
            "method": "POST",
            "scheme": "http",
            "path": "/v1/sandboxes",
            "raw_path": b"/v1/sandboxes",
            "query_string": b"",
            "headers": [
                (b"content-type", b"application/json"),
                *[(k.lower().encode("latin-1"), v.encode("latin-1")) for k, v in auth_headers.items()],
            ],
        }
        req_task = asyncio.create_task(app(scope, receive, send))
        await asyncio.wait_for(entered.wait(), timeout=5)
        if mode == "late_race":
            finish.set()
        disconnect.set()
        await asyncio.wait_for(req_task, timeout=5)
        return sent

    sent_events = asyncio.run(run())
    expected = ["cancelled:fsb-orphan"] if mode == "mid_flight" else ["deleted:fsb-late-race"]
    assert rollbacks == expected
    assert history_scheduled == []
    assert sent_events[0] == ("http.response.start", 408)


def test_create_sandbox_preserves_lifecycle_history_shape_across_disconnect_guard(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    from opensandbox_server.api.schema import ResourceLimits
    from opensandbox_server.services import lifecycle_history as history_module

    now = datetime.now(timezone.utc)
    recorded: dict = {}

    class _Repo:
        def upsert_created(self, **kwargs: object) -> None:
            recorded.update(kwargs)

    class _StubService:
        @staticmethod
        async def create_sandbox(request) -> CreateSandboxResponse:
            history_module.publish_lifecycle_history_shape(
                image_uri="registry.example.com/template-src:1.0",
                resource_limits=ResourceLimits(root={"cpu": "2", "memory": "4Gi"}),
                artifact_refs={"template_id": "tpl-123", "resolved_image": "registry.example.com/baked:sha"},
            )
            return CreateSandboxResponse(
                id="fsb-audit-1",
                status=SandboxStatus(state="Running"),
                metadata=None,
                expiresAt=now + timedelta(hours=1),
                createdAt=now,
                entrypoint=["sleep", "60"],
            )

    monkeypatch.setattr(lifecycle, "sandbox_service", _StubService())
    monkeypatch.setattr(history_module, "lifecycle_history_enabled", lambda: True)
    monkeypatch.setattr(history_module, "get_lifecycle_history_repository", lambda: _Repo())
    monkeypatch.setattr(history_module, "_tenant_context", lambda: ("acme", "ns-acme"))

    response = client.post("/v1/sandboxes", headers=auth_headers, json={"templateId": "tpl-123", "timeout": 60})
    assert response.status_code == 202
    assert recorded["image_uri"] == "registry.example.com/template-src:1.0"
    assert recorded["cpu_limit"] == "2"
    assert recorded["memory_gi"] == 4.0
    assert recorded["create_request"]["artifact_refs"]["template_id"] == "tpl-123"


def test_docker_create_sandbox_mid_flight_disconnect_rolls_back_without_loop_error() -> None:
    import asyncio
    import threading

    from opensandbox_server.api.schema import ImageSpec, ResourceLimits

    now = datetime.now(timezone.utc)
    service = DockerSandboxService(config=AppConfig(runtime=RuntimeConfig(type="docker", execd_image="execd:test")))
    service._validate_network_exists = lambda: None  # type: ignore[method-assign]
    service._validate_volumes = lambda req, sid: []  # type: ignore[method-assign]
    release = threading.Event()
    deleted: list[str] = []
    entered_holder: list[tuple[asyncio.AbstractEventLoop, asyncio.Event]] = []

    def slow_provision(sandbox_id, *args, **kwargs):
        ev_loop, ev = entered_holder[0]
        ev_loop.call_soon_threadsafe(ev.set)
        assert release.wait(timeout=5)
        return CreateSandboxResponse(
            id=sandbox_id,
            status=SandboxStatus(state="Running"),
            createdAt=now,
            entrypoint=["sleep", "60"],
        )

    service._provision_sandbox = slow_provision  # type: ignore[method-assign]
    service.delete_sandbox = deleted.append  # type: ignore[method-assign]
    req = CreateSandboxRequest(
        image=ImageSpec(uri="python:3.11"),
        entrypoint=["sleep", "60"],
        timeout=60,
        resourceLimits=ResourceLimits(root={"cpu": "500m", "memory": "512Mi"}),
    )

    async def run() -> list[dict]:
        loop = asyncio.get_running_loop()
        entered = asyncio.Event()
        entered_holder.append((loop, entered))
        loop_errors: list[dict] = []
        loop.set_exception_handler(lambda _loop, ctx: loop_errors.append(ctx))
        task = asyncio.create_task(service.create_sandbox(req))
        wait_entered = asyncio.create_task(entered.wait())
        try:
            done, _ = await asyncio.wait({task, wait_entered}, timeout=5, return_when=asyncio.FIRST_COMPLETED)
            if task in done:
                task.result()
            assert wait_entered in done
            task.cancel()
            release.set()
            with pytest.raises(asyncio.CancelledError):
                await asyncio.wait_for(task, timeout=5)
            await asyncio.sleep(0.02)
            return loop_errors
        finally:
            release.set()
            wait_entered.cancel()
            await asyncio.gather(wait_entered, return_exceptions=True)

    errors = asyncio.run(run())
    assert len(deleted) == 1
    assert errors == []
