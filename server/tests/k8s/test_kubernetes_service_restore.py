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

import asyncio
from dataclasses import replace
from datetime import datetime, timezone
from threading import Event

import pytest
from fastapi import HTTPException

from opensandbox_server.api.schema import CreateSandboxRequest, ResourceLimits
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.repositories.snapshots.kubernetes import KubernetesSnapshotRepository
from opensandbox_server.repositories.snapshots.kubernetes_api import KubernetesSnapshotAPI
from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
    SnapshotType,
)
from opensandbox_server.services.snapshot_restore import resolve_sandbox_image_from_request
from tests.snapshot_fixtures import vm_restore_config, vm_snapshot_cr
from tests.test_snapshot_repository_kubernetes import LegacyReferenceAPI, RawAPI


@pytest.mark.asyncio
@pytest.mark.parametrize("boundary", ["strict", "prune", "deleting"])
async def test_unpersisted_restore_claim_never_creates_workload(k8s_service, monkeypatch, boundary):
    raw = RawAPI() if boundary == "deleting" else LegacyReferenceAPI(boundary)
    repo = KubernetesSnapshotRepository(KubernetesSnapshotAPI(raw, "metadata-test"))
    saved = repo.create(SnapshotRecord(
        id="fenced-restore", source_sandbox_id="source-001",
        snapshot_type=SnapshotType.VM_SNAPSHOT, restore_config=vm_restore_config(),
        status=SnapshotStatusRecord(state=SnapshotState.READY),
    ))
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.create_snapshot_repository", lambda: repo,
    )
    k8s_service.app_config.kubernetes.enable_vm_snapshot_restore = True
    k8s_service.k8s_client.get_custom_object.return_value = vm_snapshot_cr(saved)
    if boundary == "deleting":
        acquire = repo.acquire_restore_reference

        def delete_then_acquire(snapshot_id, reference):
            current = repo.get(snapshot_id)
            assert repo.update_if_state(
                replace(current, status=SnapshotStatusRecord(state=SnapshotState.DELETING)),
                SnapshotState.READY,
            ) is not None
            return acquire(snapshot_id, reference)

        monkeypatch.setattr(repo, "acquire_restore_reference", delete_then_acquire)

    with pytest.raises(HTTPException) as caught:
        await k8s_service.create_sandbox(CreateSandboxRequest(
            snapshotId=saved.id, resourceLimits=ResourceLimits(root={}),
        ))
    assert caught.value.status_code == (409 if boundary == "deleting" else 500)
    assert repo.get(saved.id).active_restore_references == ()
    k8s_service.workload_provider.create_workload.assert_not_called()
    k8s_service.workload_provider.delete_workload.assert_not_called()


@pytest.mark.asyncio
async def test_vm_restore_cr_read_leaves_event_loop_responsive(
    k8s_service, mock_workload, monkeypatch, tmp_path
):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = SnapshotRecord(
        id="slow-cr", source_sandbox_id="source-001",
        snapshot_type=SnapshotType.VM_SNAPSHOT,
        restore_config=vm_restore_config(),
        status=SnapshotStatusRecord(state=SnapshotState.READY),
    )
    repo.create(record)
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.create_snapshot_repository", lambda: repo,
    )
    k8s_service.app_config.kubernetes.enable_vm_snapshot_restore = True
    release = Event()
    read_observed_loop_progress = []

    def slow_read(**kwargs):
        read_observed_loop_progress.append(release.wait(timeout=1))
        return vm_snapshot_cr(record)

    k8s_service.k8s_client.get_custom_object.side_effect = slow_read
    k8s_service.workload_provider.create_workload.return_value = {"name": "new", "uid": "new-uid"}
    k8s_service.workload_provider.get_workload.return_value = mock_workload
    k8s_service.workload_provider.get_status.return_value = {
        "state": "Running", "reason": "", "message": "running",
        "last_transition_at": datetime.now(timezone.utc),
    }
    heartbeat = asyncio.get_running_loop().call_later(0.01, release.set)
    try:
        await k8s_service.create_sandbox(CreateSandboxRequest(
            snapshotId=record.id, resourceLimits=ResourceLimits(root={}),
        ))
    finally:
        heartbeat.cancel()
        release.set()

    assert read_observed_loop_progress == [True], "CR network read blocked the API event loop"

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
            restore_config=vm_restore_config(),
            status=SnapshotStatusRecord(state=SnapshotState.READY),
        )
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.create_snapshot_repository",
        lambda: repo,
    )
    k8s_service.app_config.kubernetes.enable_vm_snapshot_restore = True
    k8s_service.k8s_client.get_custom_object.return_value = vm_snapshot_cr(repo.get("snap-vm-001"))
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
    assert kwargs["annotations"]["sandbox.opensandbox.io/restore-snapshot-uid"] == "synthetic-cr-uid"
    assert kwargs["annotations"]["sandbox.opensandbox.io/restore-snapshot-generation"] == "1"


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
