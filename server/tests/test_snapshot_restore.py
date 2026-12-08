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

import pytest
from fastapi import HTTPException

from opensandbox_server.api.schema import CreateSandboxRequest, ImageSpec, ResourceLimits
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
)
from opensandbox_server.services.snapshot_restore import (
    DEFAULT_SNAPSHOT_RESTORE_ENTRYPOINT,
    resolve_sandbox_image_from_request,
)


@pytest.mark.asyncio
async def test_snapshot_restore_resolves_effective_image(monkeypatch, tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(
        SnapshotRecord(
            id="snap-001",
            source_sandbox_id="sbx-001",
            restore_config=SnapshotRestoreConfig(image="registry.example.com/snapshots/snap-001:latest"),
            status=SnapshotStatusRecord(
                state=SnapshotState.READY,
                last_transition_at=datetime.now(timezone.utc),
            ),
        )
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository",
        lambda: repo,
    )

    request = CreateSandboxRequest(
        snapshotId="snap-001",
        resourceLimits=ResourceLimits(root={"cpu": "500m"}),
    )

    resolved = await resolve_sandbox_image_from_request(request)
    assert resolved.image is not None
    assert resolved.image.uri == "registry.example.com/snapshots/snap-001:latest"
    assert resolved.snapshot_id == "snap-001"
    assert resolved.entrypoint == DEFAULT_SNAPSHOT_RESTORE_ENTRYPOINT
    assert resolved.resolved_snapshot_backend is None


@pytest.mark.asyncio
async def test_snapshot_restore_records_fsb_backend_hint(monkeypatch, tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(
        SnapshotRecord(
            id="snap-fsb-001",
            source_sandbox_id="fsb-001",
            restore_config=SnapshotRestoreConfig(
                image="registry.example.com/fsb/snap-001:index",
                backend="fsb",
            ),
            status=SnapshotStatusRecord(
                state=SnapshotState.READY,
                last_transition_at=datetime.now(timezone.utc),
            ),
        )
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository",
        lambda: repo,
    )

    request = CreateSandboxRequest(
        snapshotId="snap-fsb-001",
        resourceLimits=ResourceLimits(root={"cpu": "500m"}),
    )

    resolved = await resolve_sandbox_image_from_request(request)
    assert resolved.image is not None
    assert resolved.image.uri == "registry.example.com/fsb/snap-001:index"
    assert resolved.resolved_snapshot_backend == "fsb"


@pytest.mark.asyncio
async def test_snapshot_restore_preserves_explicit_entrypoint(monkeypatch, tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(
        SnapshotRecord(
            id="snap-003",
            source_sandbox_id="sbx-001",
            restore_config=SnapshotRestoreConfig(image="registry.example.com/snapshots/snap-003:latest"),
            status=SnapshotStatusRecord(
                state=SnapshotState.READY,
                last_transition_at=datetime.now(timezone.utc),
            ),
        )
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository",
        lambda: repo,
    )

    request = CreateSandboxRequest(
        snapshotId="snap-003",
        resourceLimits=ResourceLimits(root={"cpu": "500m"}),
        entrypoint=["python", "app.py"],
    )

    resolved = await resolve_sandbox_image_from_request(request)
    assert resolved.image is not None
    assert resolved.image.uri == "registry.example.com/snapshots/snap-003:latest"
    assert resolved.snapshot_id == "snap-003"
    assert resolved.entrypoint == ["python", "app.py"]


@pytest.mark.asyncio
async def test_snapshot_restore_rejects_unready_snapshot(monkeypatch, tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(
        SnapshotRecord(
            id="snap-002",
            source_sandbox_id="sbx-001",
            restore_config=SnapshotRestoreConfig(image="registry.example.com/snapshots/snap-002:latest"),
            status=SnapshotStatusRecord(
                state=SnapshotState.CREATING,
                last_transition_at=datetime.now(timezone.utc),
            ),
        )
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository",
        lambda: repo,
    )

    request = CreateSandboxRequest(
        snapshotId="snap-002",
        resourceLimits=ResourceLimits(root={"cpu": "500m"}),
    )

    with pytest.raises(HTTPException) as exc_info:
        await resolve_sandbox_image_from_request(request)
    assert exc_info.value.status_code == 409


@pytest.mark.asyncio
async def test_snapshot_restore_requires_resource_limits(monkeypatch, tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(
        SnapshotRecord(
            id="snap-004",
            source_sandbox_id="sbx-001",
            restore_config=SnapshotRestoreConfig(image="registry.example.com/snapshots/snap-004:latest"),
            status=SnapshotStatusRecord(
                state=SnapshotState.READY,
                last_transition_at=datetime.now(timezone.utc),
            ),
        )
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository",
        lambda: repo,
    )

    with pytest.raises(HTTPException) as exc_info:
        await resolve_sandbox_image_from_request(
            CreateSandboxRequest.model_validate({"snapshotId": "snap-004"})
        )
    assert exc_info.value.status_code == 400
    assert exc_info.value.detail == {
        "code": "SANDBOX::INVALID_PARAMETER",
        "message": "resourceLimits required for this snapshot",
    }


@pytest.mark.asyncio
async def test_snapshot_restore_passthrough_without_snapshot_id(monkeypatch, tmp_path) -> None:
    """Pool-only and image-backed creates pass through: no repo access, no 400."""
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository",
        lambda: repo,
    )

    pool_only = CreateSandboxRequest(
        resourceLimits=ResourceLimits(root={"cpu": "1"}),
        extensions={"poolRef": "pool-a"},
        timeout=3600,
        entrypoint=["tail", "-f", "/dev/null"],
    )
    resolved = await resolve_sandbox_image_from_request(pool_only)
    assert resolved is pool_only
    assert resolved.resolved_snapshot_backend is None

    image_backed = CreateSandboxRequest(
        image=ImageSpec(uri="registry.example.com/app:1"),
        resourceLimits=ResourceLimits(root={"cpu": "1"}),
        timeout=3600,
        entrypoint=["tail", "-f", "/dev/null"],
    )
    resolved = await resolve_sandbox_image_from_request(image_backed)
    assert resolved is image_backed
    assert resolved.resolved_snapshot_backend is None


@pytest.mark.asyncio
async def test_snapshot_restore_replays_recorded_fsb_limits(monkeypatch, tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(
        SnapshotRecord(
            id="snap-fsb-002",
            source_sandbox_id="fsb-002",
            restore_config=SnapshotRestoreConfig(
                image="registry.example.com/fsb/snap-002:index",
                backend="fsb",
                limits={"cpu": "2", "memory": "1Gi"},
            ),
            status=SnapshotStatusRecord(
                state=SnapshotState.READY,
                last_transition_at=datetime.now(timezone.utc),
            ),
        )
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository",
        lambda: repo,
    )

    request = CreateSandboxRequest(
        snapshotId="snap-fsb-002",
        resourceLimits=ResourceLimits(root={"cpu": "2", "memory": "1Gi"}),
    )

    resolved = await resolve_sandbox_image_from_request(request)
    assert resolved.resolved_snapshot_backend == "fsb"
    assert resolved.resolved_snapshot_limits == {"cpu": "2", "memory": "1Gi"}


@pytest.mark.asyncio
async def test_snapshot_restore_without_recorded_limits_keeps_none(monkeypatch, tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(
        SnapshotRecord(
            id="snap-fsb-003",
            source_sandbox_id="fsb-003",
            restore_config=SnapshotRestoreConfig(
                image="registry.example.com/fsb/snap-003:index",
                backend="fsb",
            ),
            status=SnapshotStatusRecord(
                state=SnapshotState.READY,
                last_transition_at=datetime.now(timezone.utc),
            ),
        )
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository",
        lambda: repo,
    )

    request = CreateSandboxRequest(
        snapshotId="snap-fsb-003",
        resourceLimits=ResourceLimits(root={"cpu": "500m"}),
    )

    resolved = await resolve_sandbox_image_from_request(request)
    assert resolved.resolved_snapshot_backend == "fsb"
    assert resolved.resolved_snapshot_limits is None


@pytest.mark.asyncio
async def test_snapshot_restore_revalidates_publishing_snapshot_and_rejects_if_failed(
    monkeypatch, tmp_path
) -> None:
    from opensandbox_server.services.snapshot_runtime import (
        SNAPSHOT_PUBLISHING_REASON,
        SnapshotRuntimeStatus,
    )
    from opensandbox_server.services.snapshot_service import PersistedSnapshotService

    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    now = datetime.now(timezone.utc)
    repo.create(
        SnapshotRecord(
            id="snap-pub-fail",
            source_sandbox_id="fsb-001",
            restore_config=SnapshotRestoreConfig(
                image="oci://registry.example.com/snapshots@sha256:stale",
                backend="fsb",
            ),
            status=SnapshotStatusRecord(
                state=SnapshotState.READY,
                reason=SNAPSHOT_PUBLISHING_REASON,
                last_transition_at=now,
            ),
            created_at=now,
            updated_at=now,
        )
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository",
        lambda: repo,
    )

    class _WatchRuntime:
        def start_status_watch(self, on_change, namespaces=()):
            pass

        def inspect_snapshot(self, snapshot_id, **kwargs):
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_runtime_failed",
                message="background OCI upload failed",
                backend="fsb",
            )

    service = PersistedSnapshotService(
        repo,
        object(),
        snapshot_runtime=_WatchRuntime(),  # type: ignore[arg-type]
        recover_unfinished_snapshots=False,
    )
    try:
        request = CreateSandboxRequest(
            snapshotId="snap-pub-fail",
            resourceLimits=ResourceLimits(root={"cpu": "500m"}),
        )
        with pytest.raises(HTTPException) as exc_info:
            await resolve_sandbox_image_from_request(request)
        assert exc_info.value.status_code == 409
        assert exc_info.value.detail["code"] == "SNAPSHOT::NOT_READY"
        persisted = repo.get("snap-pub-fail")
        assert persisted is not None
        assert persisted.status.state == SnapshotState.FAILED
    finally:
        service.close()


@pytest.mark.asyncio
async def test_snapshot_restore_allows_publishing_snapshot_while_still_local_consumable(
    monkeypatch, tmp_path
) -> None:
    from opensandbox_server.services.snapshot_runtime import (
        SNAPSHOT_PUBLISHING_REASON,
        SnapshotRuntimeStatus,
    )
    from opensandbox_server.services.snapshot_service import PersistedSnapshotService

    manifest_ref = "oci://registry.example.com/snapshots@sha256:live"
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    now = datetime.now(timezone.utc)
    repo.create(
        SnapshotRecord(
            id="snap-pub-live",
            source_sandbox_id="fsb-001",
            restore_config=SnapshotRestoreConfig(
                image=manifest_ref,
                backend="fsb",
            ),
            status=SnapshotStatusRecord(
                state=SnapshotState.READY,
                reason=SNAPSHOT_PUBLISHING_REASON,
                last_transition_at=now,
            ),
            created_at=now,
            updated_at=now,
        )
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository",
        lambda: repo,
    )

    class _WatchRuntime:
        def start_status_watch(self, on_change, namespaces=()):
            pass

        def inspect_snapshot(self, snapshot_id, **kwargs):
            return SnapshotRuntimeStatus(
                state=SnapshotState.READY,
                image=manifest_ref,
                reason=SNAPSHOT_PUBLISHING_REASON,
                backend="fsb",
            )

    service = PersistedSnapshotService(
        repo,
        object(),
        snapshot_runtime=_WatchRuntime(),  # type: ignore[arg-type]
        recover_unfinished_snapshots=False,
    )
    try:
        request = CreateSandboxRequest(
            snapshotId="snap-pub-live",
            resourceLimits=ResourceLimits(root={"cpu": "500m"}),
        )
        resolved = await resolve_sandbox_image_from_request(request)
        assert resolved.image is not None
        assert resolved.image.uri == manifest_ref
    finally:
        service.close()
