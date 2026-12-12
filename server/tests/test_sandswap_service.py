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

"""Lifecycle behavior of the sandswap runtime against a fake gateway."""

import base64
import json
import re
import threading
from datetime import datetime, timedelta, timezone

import httpx
import pytest
from fastapi import HTTPException

from opensandbox_server.api.schema import (
    CreateSandboxRequest,
    ListSandboxesRequest,
    RenewSandboxExpirationRequest,
)
from opensandbox_server.config import (
    AppConfig,
    ExecdConfig,
    RuntimeConfig,
    SandswapRuntimeConfig,
    ServerConfig,
)
from opensandbox_server.services.constants import SandboxErrorCodes
from opensandbox_server.services.execd_auth import ExecdTokenManager
from opensandbox_server.services.sandswap.client import SandswapGatewayClient
from opensandbox_server.services.sandswap.mapping import sandbox_id_from_sandfs_id
from opensandbox_server.services.sandswap.records import SandswapRecordStore
from opensandbox_server.services.sandswap.service import SandswapService
from opensandbox_server.services.snapshot_runtime import NoopSnapshotRuntime
from opensandbox_server.services.snapshot_runtime_factory import create_snapshot_runtime
from opensandbox_server.services.factory import create_sandbox_service

GATEWAY = "http://sandswap.local:3100"


class FakeGateway:
    """In-memory stand-in for the Sandswap human API."""

    def __init__(self) -> None:
        self.sandfs: dict[str, dict] = {}
        self.requests: list[tuple[str, str]] = []
        self.deleted = threading.Event()
        self.next_status = 200
        self.next_error: tuple[int, dict] | None = None
        self.counter = 0

    def transport(self) -> httpx.MockTransport:
        def handler(request: httpx.Request) -> httpx.Response:
            self.requests.append((request.method, request.url.path))
            if self.next_error is not None:
                status, payload = self.next_error
                self.next_error = None
                return httpx.Response(status, json=payload)
            path = request.url.path
            if path == "/ready":
                return httpx.Response(200, json={"status": "ready"})
            if path == "/human/sandfs" and request.method == "POST":
                self.counter += 1
                sandfs_id = f"sandfs-{self.counter:08x}"
                body = json.loads(request.content)
                self.sandfs[sandfs_id] = {
                    "sandfs_id": sandfs_id,
                    "agent_id": body["agent_id"],
                    "template": body["template"],
                    "mode": body["mode"],
                    "min_vcpus": body.get("vcpus", 0),
                    "min_memory_mb": body.get("memory_mb", 0),
                    "status": "",
                    "created_at": datetime.now(timezone.utc).isoformat(),
                }
                return httpx.Response(201, json=self.sandfs[sandfs_id])
            if path == "/human/sandfs" and request.method == "GET":
                items = list(self.sandfs.values())
                return httpx.Response(200, json={"items": items, "truncated": False})
            match = re.fullmatch(r"/human/sandfs/(sandfs-[0-9a-f]+)", path)
            if match is None:
                return httpx.Response(404, json={"error": "not found"})
            record = self.sandfs.get(match.group(1))
            if record is None:
                return httpx.Response(404, json={"error": "sandfs not found"})
            if request.method == "DELETE":
                del self.sandfs[match.group(1)]
                self.deleted.set()
                return httpx.Response(204)
            return httpx.Response(200, json=record)

        return httpx.MockTransport(handler)


def _request(**overrides) -> CreateSandboxRequest:
    body = {
        "image": {"uri": "python:3.12"},
        "entrypoint": ["sleep", "infinity"],
        "resourceLimits": {"cpu": "1", "memory": "512Mi"},
        "timeout": 600,
        "env": {"DEBUG": "1"},
        "metadata": {"team": "ml"},
    }
    body.update(overrides)
    for key in [key for key, value in body.items() if value is None]:
        del body[key]
    return CreateSandboxRequest.model_validate(body)


def _service(tmp_path, gateway: FakeGateway, **config_overrides) -> SandswapService:
    sandswap_config = SandswapRuntimeConfig(
        gateway_url=GATEWAY,
        adapter_endpoint="adapter.example:8080",
        agent_id="agent-1",
        template_map={"python:3.12": "python-312:v1"},
        **config_overrides,
    )
    config = AppConfig(
        server=ServerConfig(),
        runtime=RuntimeConfig(type="sandswap"),
        sandswap=sandswap_config,
    )
    client = SandswapGatewayClient(GATEWAY, transport=gateway.transport())
    return SandswapService(
        config, client=client, record_store=SandswapRecordStore(root=tmp_path / "records"), token_manager=None
    )


def _detail(exc: HTTPException) -> dict:
    assert isinstance(exc.detail, dict)
    return exc.detail


@pytest.mark.asyncio
async def test_create_maps_request_to_sandfs(tmp_path) -> None:
    gateway = FakeGateway()
    service = _service(tmp_path, gateway)

    response = await service.create_sandbox(_request())

    assert response.status.state == "Running"
    assert response.id.startswith("ssw-sandfs-")
    assert response.expires_at is not None
    assert response.entrypoint == ["sleep", "infinity"]
    assert response.metadata == {"team": "ml"}
    remote = gateway.sandfs[response.id.removeprefix("ssw-")]
    assert remote["agent_id"] == "agent-1"
    assert remote["template"] == "python-312:v1"
    assert remote["mode"] == "overlay"
    assert remote["min_vcpus"] == 1
    assert remote["min_memory_mb"] == 512
    service.close()


@pytest.mark.asyncio
async def test_create_without_timeout_has_no_expiry(tmp_path) -> None:
    gateway = FakeGateway()
    service = _service(tmp_path, gateway)
    response = await service.create_sandbox(_request(timeout=None))
    assert response.expires_at is None
    assert service.get_sandbox(response.id).expires_at is None
    service.close()


@pytest.mark.parametrize(
    "overrides,field",
    [
        ({"volumes": [{"name": "data", "pvc": {"claimName": "data-pvc"}, "mountPath": "/data"}]}, "volumes"),
        ({"networkPolicy": {"defaultAction": "allow"}}, "networkPolicy"),
        ({"entrypoint": ["python", "-c", "print(1)"]}, "entrypoint"),
        ({"image": {"uri": "unknown:latest"}}, "image"),
        ({"resourceLimits": {"cpu": "1", "gpu": "1"}}, "resourceLimits"),
        ({"extensions": {"poolRef": "default"}}, "extensions"),
    ],
)
@pytest.mark.asyncio
async def test_create_rejects_unsupported_fields(tmp_path, overrides, field) -> None:
    gateway = FakeGateway()
    service = _service(tmp_path, gateway)
    with pytest.raises(HTTPException) as excinfo:
        await service.create_sandbox(_request(**overrides))
    assert excinfo.value.status_code == 400
    detail = _detail(excinfo.value)
    assert detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
    assert detail["message"].startswith(f"{field} is not supported on sandswap")
    assert gateway.sandfs == {}
    service.close()


@pytest.mark.asyncio
async def test_create_surfaces_template_not_found(tmp_path) -> None:
    gateway = FakeGateway()
    gateway.next_error = (422, {"error": "template unknown", "error_code": "TEMPLATE_NOT_FOUND"})
    service = _service(tmp_path, gateway)
    with pytest.raises(HTTPException) as excinfo:
        await service.create_sandbox(_request())
    assert excinfo.value.status_code == 400
    assert _detail(excinfo.value)["code"] == SandboxErrorCodes.SANDSWAP_TEMPLATE_NOT_FOUND
    service.close()


@pytest.mark.asyncio
async def test_create_surfaces_unavailable_storage_plane(tmp_path) -> None:
    gateway = FakeGateway()
    gateway.next_error = (503, {"error": "no provision instance connected"})
    service = _service(tmp_path, gateway)
    with pytest.raises(HTTPException) as excinfo:
        await service.create_sandbox(_request())
    assert excinfo.value.status_code == 503
    assert _detail(excinfo.value)["code"] == SandboxErrorCodes.SANDSWAP_API_UNAVAILABLE
    service.close()


def test_get_lists_and_deletes(tmp_path) -> None:
    gateway = FakeGateway()
    service = _service(tmp_path, gateway)
    created = [service._create_sandbox_sync(_request(metadata={"team": team})) for team in ("ml", "ops")]
    ids = {item.id for item in created}

    # A SandFS the agent owns but OpenSandbox did not create is not listed.
    foreign = "sandfs-ffffffff"
    gateway.sandfs[foreign] = {"sandfs_id": foreign, "status": "", "created_at": None}
    listed = service.list_sandboxes(ListSandboxesRequest.model_validate({}))
    assert {item.id for item in listed.items} == ids
    filtered = service.list_sandboxes(
        ListSandboxesRequest.model_validate({"filter": {"metadata": {"team": "ops"}}})
    )
    assert [item.id for item in filtered.items] == [created[1].id]
    assert filtered.items[0].image is not None and filtered.items[0].image.uri == "python:3.12"

    sandbox = service.get_sandbox(created[0].id)
    assert sandbox.status.state == "Running"
    assert sandbox.metadata == {"team": "ml"}

    service.delete_sandbox(created[0].id)
    assert ("DELETE", f"/human/sandfs/{created[0].id.removeprefix('ssw-')}") in gateway.requests
    assert created[0].id not in {item.id for item in service.list_sandboxes(ListSandboxesRequest.model_validate({})).items}
    with pytest.raises(HTTPException) as excinfo:
        service.delete_sandbox(created[0].id)
    assert excinfo.value.status_code == 404
    service.close()


def test_get_prunes_records_deleted_outside_opensandbox(tmp_path) -> None:
    gateway = FakeGateway()
    service = _service(tmp_path, gateway)
    created = service._create_sandbox_sync(_request())
    del gateway.sandfs[created.id.removeprefix("ssw-")]
    with pytest.raises(HTTPException) as excinfo:
        service.get_sandbox(created.id)
    assert excinfo.value.status_code == 404
    assert service._records.get(created.id) is None
    service.close()


def test_status_mapping(tmp_path) -> None:
    gateway = FakeGateway()
    service = _service(tmp_path, gateway)
    created = service._create_sandbox_sync(_request())
    sandfs_id = created.id.removeprefix("ssw-")

    gateway.sandfs[sandfs_id]["status"] = "deleting"
    assert service.get_sandbox(created.id).status.state == "Stopping"

    gateway.sandfs[sandfs_id]["status"] = "detached"
    sandbox = service.get_sandbox(created.id)
    assert sandbox.status.state == "Running"
    assert sandbox.status.reason == "TEMPLATE_DETACHED"
    service.close()


def test_pause_and_resume_are_explicitly_unsupported(tmp_path) -> None:
    gateway = FakeGateway()
    service = _service(tmp_path, gateway)
    created = service._create_sandbox_sync(_request())
    for call in (service.pause_sandbox, service.resume_sandbox):
        with pytest.raises(HTTPException) as excinfo:
            call(created.id)
        assert excinfo.value.status_code == 400
        assert _detail(excinfo.value)["code"] == SandboxErrorCodes.PAUSE_RESUME_NOT_SUPPORTED
    assert not [r for r in gateway.requests if "template" in r[1]]
    with pytest.raises(HTTPException) as excinfo:
        service.pause_sandbox("ssw-sandfs-deadbeef")
    assert excinfo.value.status_code == 404
    service.close()


def test_renew_and_patch_metadata(tmp_path) -> None:
    gateway = FakeGateway()
    service = _service(tmp_path, gateway)
    created = service._create_sandbox_sync(_request())
    new_expiry = datetime.now(timezone.utc) + timedelta(hours=2)

    renewed = service.renew_expiration(
        created.id, RenewSandboxExpirationRequest.model_validate({"expiresAt": new_expiry.isoformat()})
    )
    assert renewed.expires_at == new_expiry
    assert service.get_sandbox(created.id).expires_at == new_expiry

    patched = service.patch_sandbox_metadata(created.id, {"team": None, "owner": "alice"})
    assert patched.metadata == {"owner": "alice"}
    with pytest.raises(HTTPException) as excinfo:
        service.patch_sandbox_metadata(created.id, {"opensandbox.io/x": "y"})
    assert excinfo.value.status_code == 400
    service.close()


def test_endpoints(tmp_path) -> None:
    gateway = FakeGateway()
    service = _service(tmp_path, gateway)
    created = service._create_sandbox_sync(_request())

    execd = service.get_endpoint(created.id, 44772)
    assert execd.endpoint == f"adapter.example:8080/sandboxes/{created.id}"
    assert execd.headers is None
    policy = service.get_endpoint(created.id, 18080)
    assert policy.endpoint == execd.endpoint

    with pytest.raises(HTTPException) as excinfo:
        service.get_endpoint(created.id, 8080)
    assert excinfo.value.status_code == 400
    assert _detail(excinfo.value)["code"] == SandboxErrorCodes.SANDSWAP_UNSUPPORTED
    with pytest.raises(HTTPException) as excinfo:
        service.get_endpoint(created.id, 44772, expires=123)
    assert excinfo.value.status_code == 400
    with pytest.raises(HTTPException) as excinfo:
        service.get_endpoint("not-a-sandswap-id", 44772)
    assert excinfo.value.status_code == 400
    with pytest.raises(HTTPException) as excinfo:
        service.get_endpoint("ssw-sandfs-deadbeef", 44772)
    assert excinfo.value.status_code == 404
    service.close()


def test_execd_endpoint_carries_derived_token(tmp_path) -> None:
    gateway = FakeGateway()
    key_file = tmp_path / "keys.json"
    key_file.write_text(
        json.dumps({"active": "k1", "keys": {"k1": base64.b64encode(b"k" * 32).decode()}})
    )
    service = _service(tmp_path, gateway)
    token_service = SandswapService(
        service._app_config.model_copy(update={"execd": ExecdConfig(auth_signing_key_file=str(key_file))}),
        client=service._client,
        record_store=service._records,
    )
    created = service._create_sandbox_sync(_request())

    endpoint = token_service.get_endpoint(created.id, 44772)
    assert endpoint.headers is not None
    token = endpoint.headers["X-EXECD-ACCESS-TOKEN"]
    # The adapter re-derives the same token from the key ring and sandbox id.
    manager = ExecdTokenManager(ExecdConfig(auth_signing_key_file=str(key_file)))
    assert token == manager.resolve_raw_token(manager.mint_env_value(nonce=created.id))
    service.close()


def test_expiry_timer_deletes_sandfs_and_restore_rearms(tmp_path) -> None:
    gateway = FakeGateway()
    service = _service(tmp_path, gateway)
    # A record left expired by a previous server process (timer fires at once).
    service._records.put(
        {
            "sandbox_id": "ssw-sandfs-00000001",
            "sandfs_id": "sandfs-00000001",
            "agent_id": "agent-1",
            "template": "python-312:v1",
            "mode": "overlay",
            "image": "python:3.12",
            "env": {},
            "metadata": {},
            "extensions": None,
            "entrypoint": ["sleep", "infinity"],
            "created_at": datetime.now(timezone.utc).isoformat(),
            "expires_at": (datetime.now(timezone.utc) - timedelta(seconds=1)).isoformat(),
        }
    )
    gateway.sandfs["sandfs-00000001"] = {"sandfs_id": "sandfs-00000001", "status": ""}

    restarted = SandswapService(
        service._app_config, client=service._client, record_store=service._records, token_manager=None
    )
    assert gateway.deleted.wait(timeout=5)
    assert restarted._records.get("ssw-sandfs-00000001") is None
    assert "sandfs-00000001" not in gateway.sandfs
    restarted.close()
    service.close()


def test_list_is_unavailable_when_gateway_is_down(tmp_path) -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("down", request=request)

    config = AppConfig(
        server=ServerConfig(),
        runtime=RuntimeConfig(type="sandswap"),
        sandswap=SandswapRuntimeConfig(gateway_url=GATEWAY, agent_id="agent-1"),
    )
    service = SandswapService(
        config,
        client=SandswapGatewayClient(GATEWAY, transport=httpx.MockTransport(handler)),
        record_store=SandswapRecordStore(root=tmp_path / "records"),
        token_manager=None,
    )
    service._records.put(
        {
            "sandbox_id": "ssw-sandfs-00000001",
            "sandfs_id": "sandfs-00000001",
            "created_at": datetime.now(timezone.utc).isoformat(),
            "expires_at": None,
        }
    )
    with pytest.raises(HTTPException) as excinfo:
        service.list_sandboxes(ListSandboxesRequest.model_validate({}))
    assert excinfo.value.status_code == 503
    with pytest.raises(HTTPException) as excinfo:
        service.get_sandbox(sandbox_id_from_sandfs_id("sandfs-00000001"))
    assert excinfo.value.status_code == 503
    service.close()


def test_factory_selects_sandswap_service(tmp_path, monkeypatch) -> None:
    from opensandbox_server.services.sandswap import records

    monkeypatch.setattr(records, "DEFAULT_STORE_DIR", tmp_path / "records")
    config = AppConfig(
        server=ServerConfig(),
        runtime=RuntimeConfig(type="sandswap"),
        sandswap=SandswapRuntimeConfig(gateway_url=GATEWAY, agent_id="agent-1"),
    )
    service = create_sandbox_service("sandswap", config)
    try:
        assert isinstance(service, SandswapService)
    finally:
        service.close()
    assert isinstance(create_snapshot_runtime(config), NoopSnapshotRuntime)
