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

from datetime import datetime, timezone
from unittest.mock import Mock

import pytest

import pytest
from fastapi import HTTPException
from fastapi.testclient import TestClient

from opensandbox_server.api import lifecycle
from opensandbox_server.api.schema import (
    ListSnapshotsResponse,
    PaginationInfo,
    Snapshot,
    SnapshotArtifact,
    SnapshotStatus,
)
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.async_adapter import AsyncSandboxServiceAdapter
from opensandbox_server.services.k8s.snapshot_runtime import KubernetesSnapshotRuntime
from opensandbox_server.services.snapshot_runtime import NoopSnapshotRuntime
from opensandbox_server.services.snapshot_service import PersistedSnapshotService
from opensandbox_server.services import snapshot_service as snapshot_service_module


def _sample_snapshot(now: datetime, snapshot_id: str = "snap-001") -> Snapshot:
    return Snapshot(
        id=snapshot_id,
        sandboxId="sbx-001",
        name="checkpoint-before-import",
        image="registry.example.com/snapshots/snap-001",
        status=SnapshotStatus(state="Ready"),
        createdAt=now,
    )


def test_create_snapshot_returns_201_and_location_header(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    now = datetime.now(timezone.utc)
    calls: list[object] = []

    class StubService:
        @staticmethod
        def create_snapshot(sandbox_id: str, request) -> Snapshot:
            calls.append((sandbox_id, request))
            return _sample_snapshot(now)

    monkeypatch.setattr(lifecycle, "snapshot_service", StubService())

    response = client.post(
        "/v1/sandboxes/sbx-001/snapshots",
        headers=auth_headers,
        json={"name": "checkpoint-before-import"},
    )

    assert response.status_code == 201
    assert response.headers["location"] == "/v1/snapshots/snap-001"
    assert response.json()["sandboxId"] == "sbx-001"
    assert response.json()["image"] == "registry.example.com/snapshots/snap-001"
    assert calls[0][0] == "sbx-001"
    assert calls[0][1].name == "checkpoint-before-import"


@pytest.mark.parametrize("request_kwargs", [{}, {"json": {}}], ids=["no-body", "empty-object"])
def test_create_snapshot_accepts_empty_body(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
    request_kwargs: dict,
) -> None:
    now = datetime.now(timezone.utc)

    class StubService:
        @staticmethod
        def create_snapshot(sandbox_id: str, request) -> Snapshot:
            assert sandbox_id == "sbx-001"
            assert request.name is None
            return _sample_snapshot(now)

    monkeypatch.setattr(lifecycle, "snapshot_service", StubService())

    response = client.post(
        "/v1/sandboxes/sbx-001/snapshots", headers=auth_headers, **request_kwargs,
    )

    assert response.status_code == 201


@pytest.mark.parametrize(
    ("body", "unknown_field"),
    [
        ({"nmae": "checkpoint-before-import"}, "nmae"),
        ({"name": "checkpoint-before-import", "extra": 1}, "extra"),
    ],
)
def test_create_snapshot_rejects_unknown_fields(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
    body: dict,
    unknown_field: str,
) -> None:
    create = MagicMock(return_value=_sample_snapshot(datetime.now(timezone.utc)))
    monkeypatch.setattr(lifecycle.snapshot_service, "create_snapshot", create)

    response = client.post("/v1/sandboxes/sbx-001/snapshots", headers=auth_headers, json=body)

    assert response.status_code == 400
    assert response.json() == {
        "code": "SANDBOX::INVALID_PARAMETER",
        "message": f"body.{unknown_field}: Extra inputs are not permitted",
    }
    create.assert_not_called()


def test_list_snapshots_parses_filters_and_pagination(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    now = datetime.now(timezone.utc)
    captured_requests: list[object] = []

    class StubService:
        @staticmethod
        def list_snapshots(request) -> ListSnapshotsResponse:
            captured_requests.append(request)
            return ListSnapshotsResponse(
                items=[_sample_snapshot(now)],
                pagination=PaginationInfo(
                    page=2,
                    pageSize=5,
                    totalItems=6,
                    totalPages=2,
                    hasNextPage=False,
                ),
            )

    monkeypatch.setattr(lifecycle, "snapshot_service", StubService())

    response = client.get(
        "/v1/snapshots",
        params={
            "sandboxId": "sbx-001",
            "name": "toolchain:python@rev-1",
            "state": ["Ready", "Failed"],
            "page": 2,
            "pageSize": 5,
        },
        headers=auth_headers,
    )

    assert response.status_code == 200
    payload = response.json()
    assert payload["items"][0]["id"] == "snap-001"
    assert captured_requests[0].filter.sandbox_id == "sbx-001"
    assert captured_requests[0].filter.name == "toolchain:python@rev-1"
    assert captured_requests[0].filter.state == ["Ready", "Failed"]
    assert captured_requests[0].pagination.page == 2
    assert captured_requests[0].pagination.page_size == 5


def test_get_snapshot_returns_service_payload(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    now = datetime.now(timezone.utc)

    class StubService:
        @staticmethod
        def get_snapshot(snapshot_id: str) -> Snapshot:
            assert snapshot_id == "snap-001"
            return _sample_snapshot(now, snapshot_id=snapshot_id)

    monkeypatch.setattr(lifecycle, "snapshot_service", StubService())

    response = client.get("/v1/snapshots/snap-001", headers=auth_headers)

    assert response.status_code == 200
    assert response.json()["id"] == "snap-001"


def test_delete_snapshot_returns_204_and_calls_service(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    calls: list[str] = []

    class StubService:
        @staticmethod
        def delete_snapshot(snapshot_id: str, image: str | None = None, team_id: str | None = None) -> None:
            calls.append(snapshot_id)

    monkeypatch.setattr(lifecycle, "snapshot_service", StubService())

    response = client.delete("/v1/snapshots/snap-001", headers=auth_headers)

    assert response.status_code == 204
    assert response.text == ""
    assert calls == ["snap-001"]


def test_delete_snapshot_returns_409_when_snapshot_delete_conflicts(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    class StubService:
        @staticmethod
        def delete_snapshot(snapshot_id: str, image: str | None = None, team_id: str | None = None) -> None:
            raise HTTPException(
                status_code=409,
                detail={
                    "code": "SNAPSHOT::DELETE_CONFLICT",
                    "message": "snapshot image cannot be deleted due to a conflict",
                },
            )

    monkeypatch.setattr(lifecycle, "snapshot_service", StubService())

    response = client.delete("/v1/snapshots/snap-001", headers=auth_headers)

    assert response.status_code == 409
    assert response.json() == {
        "code": "SNAPSHOT::DELETE_CONFLICT",
        "message": "snapshot image cannot be deleted due to a conflict",
    }


def test_delete_vm_returns_204_when_background_finishes_during_confirmation(
    client, auth_headers, monkeypatch, tmp_path,
) -> None:
    from opensandbox_server.services.snapshot_models import SnapshotRecord, SnapshotState, SnapshotStatusRecord, SnapshotType
    from tests.snapshot_fixtures import vm_restore_config, vm_snapshot_cr

    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = repo.create(SnapshotRecord(
        id="11111111-2222-4333-8444-555555555555",
        source_sandbox_id="source",
        snapshot_type=SnapshotType.VM_SNAPSHOT,
        status=SnapshotStatusRecord(state=SnapshotState.READY),
        restore_config=vm_restore_config(),
    ))
    snapshot = vm_snapshot_cr(record)
    k8s = Mock()
    k8s.get_custom_object.side_effect = lambda **kwargs: snapshot or None

    def request_delete(**kwargs):
        snapshot["metadata"]["deletionTimestamp"] = "2026-11-25T00:00:00Z"

    k8s.delete_custom_object.side_effect = request_delete
    runtime = KubernetesSnapshotRuntime(k8s, namespace="default")
    service = PersistedSnapshotService(repo, Mock(), runtime, recover_unfinished_snapshots=False)
    monkeypatch.setattr(lifecycle, "snapshot_service", service)
    sleeps = []

    def complete_finalizer(seconds):
        sleeps.append(seconds)
        assert repo.get(record.id).status.state is SnapshotState.DELETING
        snapshot.clear()
        service.reconcile_vm_snapshots_once()
        assert repo.get(record.id) is None

    monkeypatch.setattr("opensandbox_server.services.k8s.snapshot_runtime.time.sleep", complete_finalizer)
    path = f"/v1/snapshots/{record.id}"
    try:
        response = client.delete(path, headers=auth_headers)
        assert (response.status_code, response.content) == (204, b"")
        assert len(sleeps) == 1
        assert client.delete(path, headers=auth_headers).status_code == 404
    finally:
        service.close()


def test_snapshot_routes_can_use_persisted_service(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
    tmp_path,
) -> None:
    class StubSandboxService:
        @staticmethod
        def get_sandbox(sandbox_id: str):
            return {"id": sandbox_id, "status": {"state": "Running"}}

    class StubSnapshotRuntime:
        @staticmethod
        def supports_create_snapshot() -> bool:
            return True

        @staticmethod
        def supports_synchronous_create() -> bool:
            return False

        @staticmethod
        def create_snapshot_unsupported_message() -> str:
            return ""

        @staticmethod
        def preflight_create_snapshot(
            sandbox_id: str,
            *,
            namespace: str | None = None,
            mode: str | None = None,
        ) -> None:
            return None

        @staticmethod
        def create_snapshot(snapshot_id: str, sandbox_id: str, *, mode: str | None = None):
            return None

        @staticmethod
        def get_snapshot_status(snapshot_id: str):
            return None

        @staticmethod
        def delete_snapshot(snapshot_id: str, image: str | None = None, team_id: str | None = None) -> None:
            return None

    service = PersistedSnapshotService(
        SQLiteSnapshotRepository(tmp_path / "snapshots.db"),
        StubSandboxService(),
        snapshot_runtime=StubSnapshotRuntime(),
    )
    monkeypatch.setattr(lifecycle, "snapshot_service", service)

    created = client.post("/v1/sandboxes/sbx-001/snapshots", headers=auth_headers)
    assert created.status_code == 201

    listing = client.get("/v1/snapshots", headers=auth_headers)
    assert listing.status_code == 200
    assert listing.json()["pagination"]["totalItems"] == 1


@pytest.mark.parametrize("snapshot_type", [None, "Rootfs", "VMSnapshot"])
def test_snapshot_factory_accepts_async_lifecycle_service(
    client, auth_headers, monkeypatch, tmp_path, snapshot_type,
) -> None:
    class StubSandboxService:
        @staticmethod
        def get_sandbox(sandbox_id: str):
            return {"id": sandbox_id, "status": {"state": "Running"}}

    from tests.test_vm_snapshot_source import source_client

    source = source_client()
    source.source["metadata"]["name"] = "sbx-001"
    source.pods[0]["metadata"]["ownerReferences"][0]["name"] = "sbx-001"
    k8s_client = Mock()
    k8s_client.list_pods.return_value = source.pods
    ready_snapshot = {
        "status": {
            "phase": "Succeed",
            "containers": [{"containerName": "sandbox", "imageUri": "registry/sandbox:snap"}],
        },
    }
    def create_runtime_snapshot(**kwargs):
        from copy import deepcopy

        created = deepcopy(kwargs["body"])
        created["metadata"].update(uid="rootfs-runtime-uid", generation=1, resourceVersion="1")
        created["status"] = ready_snapshot["status"]
        ready_snapshot.update(created)
        return created

    k8s_client.create_custom_object.side_effect = create_runtime_snapshot
    k8s_client.get_custom_object.side_effect = lambda **kwargs: (
        source.source if kwargs["plural"] == "batchsandboxes" else ready_snapshot
    )
    runtime = KubernetesSnapshotRuntime(
        k8s_client, namespace="default", enable_vm_snapshot=False,
    )
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    monkeypatch.setattr(snapshot_service_module, "create_snapshot_repository", lambda: repo)
    monkeypatch.setattr(snapshot_service_module, "create_snapshot_runtime", lambda **kwargs: runtime)
    adapter = AsyncSandboxServiceAdapter(StubSandboxService())
    service = snapshot_service_module.create_snapshot_service(adapter)
    monkeypatch.setattr(lifecycle, "snapshot_service", service)
    try:
        response = client.post(
            "/v1/sandboxes/sbx-001/snapshots",
            headers=auth_headers,
            json={"snapshotType": snapshot_type} if snapshot_type else {},
        )

        assert response.status_code == 201
        payload = response.json()
        if snapshot_type == "VMSnapshot":
            assert payload["status"]["state"] == "Failed"
            assert payload["status"]["errorCode"] == "CAPABILITY_NOT_SUPPORTED"
            k8s_client.create_custom_object.assert_not_called()
        else:
            assert payload["status"]["state"] == "Ready"
            assert payload["image"] == "registry/sandbox:snap"
            k8s_client.create_custom_object.assert_called_once()
    finally:
        service.close()


def test_create_snapshot_returns_501_when_runtime_is_not_supported(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
    tmp_path,
) -> None:
    class StubSandboxService:
        @staticmethod
        def get_sandbox(sandbox_id: str):
            return {"id": sandbox_id, "status": {"state": "Running"}}

    service = PersistedSnapshotService(
        SQLiteSnapshotRepository(tmp_path / "snapshots.db"),
        StubSandboxService(),
        snapshot_runtime=NoopSnapshotRuntime(),
    )
    monkeypatch.setattr(lifecycle, "snapshot_service", service)

    response = client.post("/v1/sandboxes/sbx-001/snapshots", headers=auth_headers)

    assert response.status_code == 501
    assert response.json()["code"] == "SNAPSHOT::NOT_IMPLEMENTED"


def _sample_vm_snapshot(now: datetime, snapshot_id: str = "snap-vm-001") -> Snapshot:
    return Snapshot(
        id=snapshot_id,
        sandboxId="sbx-001",
        name="vm-checkpoint",
        snapshotType="VMSnapshot",
        artifact=SnapshotArtifact(
            uri="s3://bucket/vm-snapshots/osb-snap-x/archive.tar",
            digest="sha256:deadbeef",
            size_bytes=4096,
        ),
        runtimeFingerprint={"runtimeClassName": "kata-firecracker"},
        status=SnapshotStatus(state="Creating", reason="snapshot_accepted"),
        createdAt=now,
    )


def test_create_vm_snapshot_returns_202_and_location_header(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    now = datetime.now(timezone.utc)
    captured: list[object] = []

    class StubService:
        @staticmethod
        def create_snapshot(sandbox_id: str, request) -> Snapshot:
            captured.append((sandbox_id, request))
            return _sample_vm_snapshot(now)

    monkeypatch.setattr(lifecycle, "snapshot_service", StubService())

    response = client.post(
        "/v1/sandboxes/sbx-001/snapshots",
        headers=auth_headers,
        json={"name": "vm-checkpoint", "snapshotType": "VMSnapshot"},
    )

    assert response.status_code == 202
    assert response.headers["location"] == "/v1/snapshots/snap-vm-001"
    payload = response.json()
    assert payload["status"]["state"] == "Creating"
    assert payload["snapshotType"] == "VMSnapshot"
    assert captured[0][0] == "sbx-001"
    assert captured[0][1].snapshot_type == "VMSnapshot"


def test_create_rootfs_snapshot_still_returns_201_when_terminal(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    now = datetime.now(timezone.utc)

    class StubService:
        @staticmethod
        def create_snapshot(sandbox_id: str, request) -> Snapshot:
            return _sample_snapshot(now)

    monkeypatch.setattr(lifecycle, "snapshot_service", StubService())

    response = client.post(
        "/v1/sandboxes/sbx-001/snapshots",
        headers=auth_headers,
        json={"name": "checkpoint-before-import"},
    )

    assert response.status_code == 201
    assert response.json()["status"]["state"] == "Ready"


def test_create_vm_snapshot_accepts_omitted_body_defaulting_to_rootfs(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    now = datetime.now(timezone.utc)
    captured: list[object] = []

    class StubService:
        @staticmethod
        def create_snapshot(sandbox_id: str, request) -> Snapshot:
            captured.append(request)
            return _sample_snapshot(now)

    monkeypatch.setattr(lifecycle, "snapshot_service", StubService())

    response = client.post("/v1/sandboxes/sbx-001/snapshots", headers=auth_headers)

    assert response.status_code == 201
    assert captured[0].snapshot_type is None


def test_get_vm_snapshot_returns_artifact_metadata(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    now = datetime.now(timezone.utc)

    class StubService:
        @staticmethod
        def get_snapshot(snapshot_id: str) -> Snapshot:
            assert snapshot_id == "snap-vm-001"
            return _sample_vm_snapshot(now)

    monkeypatch.setattr(lifecycle, "snapshot_service", StubService())

    response = client.get("/v1/snapshots/snap-vm-001", headers=auth_headers)

    assert response.status_code == 200
    payload = response.json()
    assert payload["artifact"]["uri"] == "s3://bucket/vm-snapshots/osb-snap-x/archive.tar"
    assert payload["artifact"]["digest"] == "sha256:deadbeef"
    assert payload["artifact"]["sizeBytes"] == 4096
    assert payload["runtimeFingerprint"] == {"runtimeClassName": "kata-firecracker"}


def test_create_snapshot_rejects_unknown_snapshot_type(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    class StubService:
        @staticmethod
        def create_snapshot(sandbox_id: str, request) -> Snapshot:
            raise AssertionError("service must not be called for an invalid request")

    monkeypatch.setattr(lifecycle, "snapshot_service", StubService())

    response = client.post(
        "/v1/sandboxes/sbx-001/snapshots",
        headers=auth_headers,
        json={"snapshotType": "Memory"},
    )

    assert response.status_code == 422
