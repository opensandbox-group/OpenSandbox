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

# Copyright 2026 Alibaba Group Holding Ltd.
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy at http://www.apache.org/licenses/LICENSE-2.0

"""Exercise the real HTTP client, generated decoder and public SDK facades."""

from __future__ import annotations

import json

import httpx
import pytest
from pydantic import ValidationError

from opensandbox.adapters.sandboxes_adapter import SandboxesAdapter
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import SandboxApiException
from opensandbox.manager import SandboxManager
from opensandbox.models.sandboxes import CreateSnapshotRequest, SnapshotFilter
from opensandbox.sandbox import Sandbox
from opensandbox.sync.adapters.sandboxes_adapter import SandboxesAdapterSync
from opensandbox.sync.manager import SandboxManagerSync
from opensandbox.sync.sandbox import SandboxSync


def vm_snapshot(state: str = "Ready") -> dict:
    payload = {
        "id": "snap-vm",
        "sandboxId": "source",
        "snapshotType": "VMSnapshot",
        "runtimeClassName": "kata-firecracker",
        "runtimeFingerprint": {
            "runtimeClassName": "kata-firecracker",
            "containerdVersion": "approved-containerd",
        },
        "status": {"state": state},
        "createdAt": "2026-11-16T12:00:00Z",
    }
    if state == "Ready":
        payload["artifact"] = {
            "uri": "s3://unit-snapshots/snap-vm/archive.tar",
            "digest": "sha256:" + "a" * 64,
            "sizeBytes": 5_000_000_000,
        }
    if state == "Failed":
        payload["status"]["errorCode"] = "FUTURE_RUNTIME_FAILURE"
        payload["status"]["message"] = "runtime failed"
    return payload


def assert_vm_ready(snapshot) -> None:
    assert snapshot.snapshot_type == "VMSnapshot"
    assert snapshot.image is None
    assert snapshot.artifact.uri == "s3://unit-snapshots/snap-vm/archive.tar"
    assert snapshot.artifact.digest == "sha256:" + "a" * 64
    assert snapshot.artifact.size_bytes == 5_000_000_000
    assert snapshot.runtime_class_name == "kata-firecracker"
    assert snapshot.runtime_fingerprint == {
        "runtimeClassName": "kata-firecracker",
        "containerdVersion": "approved-containerd",
    }


@pytest.mark.parametrize("facade", ["sandbox", "manager"])
@pytest.mark.parametrize("snapshot_type", [None, "Rootfs", "VMSnapshot"])
@pytest.mark.asyncio
async def test_async_facades_send_snapshot_type(facade, snapshot_type) -> None:
    requests = []

    def handler(request):
        requests.append(request)
        assert request.url.path == "/v1/sandboxes/source/snapshots"
        assert request.headers["OPEN-SANDBOX-API-KEY"] == "test-key"
        expected = {"name": "before-upgrade"}
        if snapshot_type is not None:
            expected["snapshotType"] = snapshot_type
        assert json.loads(request.content) == expected
        if snapshot_type == "VMSnapshot":
            return httpx.Response(202, json=vm_snapshot("Creating"))
        return httpx.Response(
            201,
            json={
                "id": "snap-rootfs",
                "sandboxId": "source",
                "image": "registry/rootfs:1",
                "status": {"state": "Ready"},
                "createdAt": "2026-11-16T12:00:00Z",
            },
        )

    config = ConnectionConfig(
        domain="unit.test", api_key="test-key", transport=httpx.MockTransport(handler)
    )
    adapter = SandboxesAdapter(config)
    if facade == "manager":
        client = SandboxManager(adapter, config)
        args = ("source", "before-upgrade")
    else:
        client = Sandbox("source", adapter, None, None, None, None, None, config)
        args = ("before-upgrade",)
    kwargs = {} if snapshot_type is None else {"snapshot_type": snapshot_type}
    try:
        snapshot = await client.create_snapshot(*args, **kwargs)
        assert snapshot.snapshot_type == (snapshot_type or "Rootfs")
        assert snapshot.status.state == (
            "Creating" if snapshot_type == "VMSnapshot" else "Ready"
        )
        assert len(requests) == 1
    finally:
        await adapter._httpx_client.aclose()


@pytest.mark.parametrize("facade", ["sandbox", "manager"])
@pytest.mark.parametrize("snapshot_type", [None, "Rootfs", "VMSnapshot"])
def test_sync_facades_send_snapshot_type(facade, snapshot_type) -> None:
    requests = []

    def handler(request):
        requests.append(request)
        assert request.url.path == "/v1/sandboxes/source/snapshots"
        assert request.headers["OPEN-SANDBOX-API-KEY"] == "test-key"
        expected = {"name": "before-upgrade"}
        if snapshot_type is not None:
            expected["snapshotType"] = snapshot_type
        assert json.loads(request.content) == expected
        if snapshot_type == "VMSnapshot":
            return httpx.Response(202, json=vm_snapshot("Creating"))
        return httpx.Response(
            201,
            json={
                "id": "snap-rootfs",
                "sandboxId": "source",
                "image": "registry/rootfs:1",
                "status": {"state": "Ready"},
                "createdAt": "2026-11-16T12:00:00Z",
            },
        )

    config = ConnectionConfigSync(
        domain="unit.test", api_key="test-key", transport=httpx.MockTransport(handler)
    )
    adapter = SandboxesAdapterSync(config)
    if facade == "manager":
        client = SandboxManagerSync(adapter, config)
        args = ("source", "before-upgrade")
    else:
        client = SandboxSync("source", adapter, None, None, None, None, None, config)
        args = ("before-upgrade",)
    kwargs = {} if snapshot_type is None else {"snapshot_type": snapshot_type}
    try:
        snapshot = client.create_snapshot(*args, **kwargs)
        assert snapshot.snapshot_type == (snapshot_type or "Rootfs")
        assert snapshot.status.state == (
            "Creating" if snapshot_type == "VMSnapshot" else "Ready"
        )
        assert len(requests) == 1
    finally:
        adapter._httpx_client.close()


@pytest.mark.parametrize("listing", [False, True])
@pytest.mark.asyncio
async def test_async_get_and_list_preserve_vm_metadata(listing) -> None:
    def handler(request):
        if listing:
            assert request.url.path == "/v1/snapshots"
            return httpx.Response(
                200,
                json={
                    "items": [vm_snapshot()],
                    "pagination": {
                        "page": 1,
                        "pageSize": 20,
                        "totalItems": 1,
                        "totalPages": 1,
                        "hasNextPage": False,
                    },
                },
            )
        assert request.url.path == "/v1/snapshots/snap-vm"
        return httpx.Response(200, json=vm_snapshot())

    adapter = SandboxesAdapter(
        ConnectionConfig(domain="unit.test", transport=httpx.MockTransport(handler))
    )
    try:
        if listing:
            snapshots = await adapter.list_snapshots(SnapshotFilter())
            assert_vm_ready(snapshots.snapshot_infos[0])
        else:
            assert_vm_ready(await adapter.get_snapshot("snap-vm"))
    finally:
        await adapter._httpx_client.aclose()


@pytest.mark.parametrize("state", ["Creating", "Ready", "Failed"])
def test_sync_snapshot_polling_preserves_vm_metadata_and_unknown_error(state) -> None:
    adapter = SandboxesAdapterSync(
        ConnectionConfigSync(
            domain="unit.test",
            transport=httpx.MockTransport(
                lambda _: httpx.Response(200, json=vm_snapshot(state))
            ),
        )
    )
    try:
        snapshot = adapter.get_snapshot("snap-vm")
        assert snapshot.snapshot_type == "VMSnapshot"
        assert snapshot.status.state == state
        if state == "Ready":
            assert_vm_ready(snapshot)
        else:
            assert snapshot.artifact is None
        assert snapshot.status.error_code == (
            "FUTURE_RUNTIME_FAILURE" if state == "Failed" else None
        )
    finally:
        adapter._httpx_client.close()


def test_snapshot_request_rejects_unknown_type() -> None:
    with pytest.raises(ValidationError):
        CreateSnapshotRequest(snapshot_type="unsupported")


@pytest.fixture(params=["html", "undocumented-json"])
def delete_error_response(request) -> httpx.Response:
    headers = {"X-Request-ID": "req-delete"}
    if request.param == "html":
        return httpx.Response(500, text="<html>upstream error</html>", headers=headers)
    return httpx.Response(
        429,
        json={"code": "RATE_LIMITED", "message": "slow down"},
        headers=headers,
    )


def assert_delete_api_error(exc: SandboxApiException, response: httpx.Response) -> None:
    assert exc.status_code == response.status_code
    assert exc.request_id == "req-delete"
    if response.status_code == 429:
        assert exc.error.code == "RATE_LIMITED"
        assert exc.error.message == "slow down"
    else:
        assert exc.error.code == "UNEXPECTED_RESPONSE"


def test_sync_delete_preserves_http_error_details(delete_error_response) -> None:
    adapter = SandboxesAdapterSync(
        ConnectionConfigSync(
            domain="unit.test",
            transport=httpx.MockTransport(lambda _: delete_error_response),
        )
    )
    try:
        with pytest.raises(SandboxApiException) as raised:
            adapter.delete_snapshot("snap-vm")
        assert_delete_api_error(raised.value, delete_error_response)
    finally:
        adapter._httpx_client.close()


@pytest.mark.asyncio
async def test_async_delete_preserves_http_error_details(delete_error_response) -> None:
    adapter = SandboxesAdapter(
        ConnectionConfig(
            domain="unit.test",
            transport=httpx.MockTransport(lambda _: delete_error_response),
        )
    )
    try:
        with pytest.raises(SandboxApiException) as raised:
            await adapter.delete_snapshot("snap-vm")
        assert_delete_api_error(raised.value, delete_error_response)
    finally:
        await adapter._httpx_client.aclose()
