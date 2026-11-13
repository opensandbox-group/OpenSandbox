from datetime import datetime, timezone

import pytest

from opensandbox_server.api.schema import CreateSandboxRequest, ImageSpec, ResourceLimits
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
    SnapshotType,
)
from opensandbox_server.services.snapshot_restore import resolve_sandbox_image_from_request

@pytest.mark.asyncio
async def test_vm_snapshot_restore_passes_marker_to_batchsandbox_provider(
    k8s_service, mock_workload, monkeypatch, tmp_path
):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(
        SnapshotRecord(
            id="snap-vm-001",
            source_sandbox_id="source-001",
            snapshot_type=SnapshotType.VM_SNAPSHOT,
            restore_config=SnapshotRestoreConfig(runtime_class_name="kata-firecracker"),
            status=SnapshotStatusRecord(state=SnapshotState.READY),
        )
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.create_snapshot_repository",
        lambda: repo,
    )
    k8s_service.app_config.kubernetes.enable_vm_snapshot_restore = True
    request = CreateSandboxRequest(
        snapshotId="snap-vm-001",
        resourceLimits=ResourceLimits(root={"cpu": "2", "memory": "4Gi"}),
        extensions={"snapshotType": "VMSnapshot"},
    )
    k8s_service.workload_provider.create_workload.return_value = {
        "name": "sandbox-id",
        "uid": "uid",
    }
    k8s_service.workload_provider.get_workload.return_value = mock_workload
    k8s_service.workload_provider.get_status.return_value = {
        "state": "Running",
        "reason": "",
        "message": "running",
        "last_transition_at": datetime.now(timezone.utc),
    }

    await k8s_service.create_sandbox(request)

    kwargs = k8s_service.workload_provider.create_workload.call_args.kwargs
    # The provider receives the raw server snapshot id and maps it to the
    # public SandboxSnapshot CR name itself.
    assert kwargs["restore_from_snapshot"] == "snap-vm-001"
    assert kwargs["image_spec"] is None


def test_rootfs_snapshot_cannot_be_upgraded_to_vm_restore_by_extension(
    monkeypatch, tmp_path
):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(
        SnapshotRecord(
            id="snap-rootfs-001",
            source_sandbox_id="source-001",
            restore_config=SnapshotRestoreConfig(
                image="registry.example.com/snapshots/snap-rootfs-001:latest"
            ),
            status=SnapshotStatusRecord(state=SnapshotState.READY),
        )
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.create_snapshot_repository",
        lambda: repo,
    )

    request = CreateSandboxRequest(
        snapshotId="snap-rootfs-001",
        resourceLimits=ResourceLimits(root={"cpu": "1"}),
        extensions={"snapshotType": "VMSnapshot"},
    )

    resolved = resolve_sandbox_image_from_request(request)

    assert not resolved.extensions or "snapshotType" not in resolved.extensions


@pytest.mark.asyncio
async def test_regular_image_creation_does_not_pass_restore_marker(
    k8s_service, create_sandbox_request, mock_workload
):
    k8s_service.workload_provider.create_workload.return_value = {
        "name": "sandbox-id",
        "uid": "uid",
    }
    k8s_service.workload_provider.get_workload.return_value = mock_workload
    k8s_service.workload_provider.get_status.return_value = {
        "state": "Running",
        "reason": "",
        "message": "running",
        "last_transition_at": datetime.now(timezone.utc),
    }

    await k8s_service.create_sandbox(create_sandbox_request)

    kwargs = k8s_service.workload_provider.create_workload.call_args.kwargs
    assert kwargs["restore_from_snapshot"] is None
