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

"""
VM snapshot restore Mock flow tests (OSEP-0015 Phase 1 Task 5).

These tests pin the server-side restore contract against the Kubernetes
BatchSandbox workload provider:

- VM restore creates a NEW BatchSandbox carrying the restoreFromSnapshot
  marker and never a fake OCI snapshot image on the create path.
- The same VM snapshot template can back multiple independent restores.
- The Mock restore state machine (the injectable control-plane skeleton)
  advances a BatchSandbox to Running on success and to Failed on
  failure/timeout, and a failed restore is retryable/cleanable.

The real restore execution (containerd import, Kata RestoreTask, S3/GCS
download, execd health check) is intentionally NOT exercised here; only the
control-plane validation and the Mock executor state skeleton are.
"""

from datetime import datetime, timedelta, timezone
from types import SimpleNamespace

import pytest

from opensandbox_server.api.schema import CreateSandboxRequest, ResourceLimits
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotState,
    SnapshotStatusRecord,
    SnapshotType,
)
from opensandbox_server.services.snapshot_restore import resolve_sandbox_image_from_request
from opensandbox_server.services.k8s.mock_restore import (
    MockRestoreExecutor,
    MockRestoreOutcome,
)
from tests.snapshot_fixtures import status_from_record, vm_restore_config, vm_snapshot_cr

# Reuse the shared k8s fixtures from the k8s fixture module; this file lives
# at tests/ level so the k8s conftest that normally publishes them (and the
# fixtures k8s_service transitively depends on) is not in scope here.
from tests.k8s.fixtures.k8s_fixtures import (  # noqa: F401
    k8s_app_config,
    k8s_runtime_config,
    k8s_service,
    mock_workload,
)


VM_SNAPSHOT_ID = "snap-vm-mock-001"


def _seed_vm_snapshot(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(
        SnapshotRecord(
            id=VM_SNAPSHOT_ID,
            source_sandbox_id="sbx-source-001",
            snapshot_type=SnapshotType.VM_SNAPSHOT,
            restore_config=vm_restore_config(),
            status=SnapshotStatusRecord(
                state=SnapshotState.READY,
                reason="snapshot_runtime_ready",
                last_transition_at=datetime.now(timezone.utc),
            ),
        )
    )
    return repo


def _patch_repo(monkeypatch, repo):
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.create_snapshot_repository",
        lambda: repo,
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.create_snapshot_runtime",
        lambda: SimpleNamespace(inspect_snapshot=lambda snapshot_id: status_from_record(repo.get(snapshot_id))),
    )


def _restore_request():
    return CreateSandboxRequest(
        snapshotId=VM_SNAPSHOT_ID,
        resourceLimits=ResourceLimits(root={"cpu": "2000m", "memory": "4Gi"}),
    )


# ---------- resolver contract ----------


def test_vm_restore_resolver_returns_marker_context_without_image(monkeypatch, tmp_path) -> None:
    repo = _seed_vm_snapshot(tmp_path)
    _patch_repo(monkeypatch, repo)

    resolved = resolve_sandbox_image_from_request(
        _restore_request(),
        runtime_type="kubernetes",
        vm_snapshot_restore_enabled=True,
    )

    assert resolved.snapshot_id == VM_SNAPSHOT_ID
    assert resolved.image is None
    assert resolved.extensions["snapshotType"] == SnapshotType.VM_SNAPSHOT.value
    # Frozen sizing: explicit caller values equal the frozen values pass.
    assert resolved.resource_limits.root["cpu"] == "2000m"
    assert resolved.resource_limits.root["memory"] == "4Gi"


def test_vm_restore_resolver_yields_distinct_contexts_for_same_template(monkeypatch, tmp_path) -> None:
    """Restores are stateless resolutions: the same template can back many independent restores."""
    repo = _seed_vm_snapshot(tmp_path)
    _patch_repo(monkeypatch, repo)

    first = resolve_sandbox_image_from_request(
        _restore_request(),
        runtime_type="kubernetes",
        vm_snapshot_restore_enabled=True,
    )
    second = resolve_sandbox_image_from_request(
        _restore_request(),
        runtime_type="kubernetes",
        vm_snapshot_restore_enabled=True,
    )

    assert first is not second
    assert first.snapshot_id == second.snapshot_id == VM_SNAPSHOT_ID
    assert first.image is None and second.image is None


@pytest.mark.asyncio
async def test_vm_restore_creates_new_batchsandbox_with_marker(
    k8s_service, mock_workload, monkeypatch, tmp_path  # noqa: F811
):
    """The create flow passes the marker to the provider and no OCI image is fabricated."""
    repo = _seed_vm_snapshot(tmp_path)
    _patch_repo(monkeypatch, repo)
    k8s_service.app_config.kubernetes.enable_vm_snapshot_restore = True
    k8s_service.k8s_client.get_custom_object.return_value = vm_snapshot_cr(repo.get(VM_SNAPSHOT_ID))
    k8s_service.workload_provider.create_workload.return_value = {
        "name": "restore-sbx-1",
        "uid": "uid-1",
    }
    k8s_service.workload_provider.get_workload.return_value = mock_workload
    k8s_service.workload_provider.get_status.return_value = {
        "state": "Running",
        "reason": "RUNNING",
        "message": "running",
        "last_transition_at": datetime.now(timezone.utc),
    }

    response = await k8s_service.create_sandbox(_restore_request())

    kwargs = k8s_service.workload_provider.create_workload.call_args.kwargs
    assert kwargs["restore_from_snapshot"] == VM_SNAPSHOT_ID
    assert kwargs["image_spec"] is None
    assert response.id


@pytest.mark.asyncio
async def test_same_template_can_create_multiple_independent_instances(
    k8s_service, mock_workload, monkeypatch, tmp_path  # noqa: F811
):
    repo = _seed_vm_snapshot(tmp_path)
    _patch_repo(monkeypatch, repo)
    k8s_service.app_config.kubernetes.enable_vm_snapshot_restore = True
    k8s_service.k8s_client.get_custom_object.return_value = vm_snapshot_cr(repo.get(VM_SNAPSHOT_ID))
    k8s_service.workload_provider.get_workload.return_value = mock_workload
    k8s_service.workload_provider.get_status.return_value = {
        "state": "Running",
        "reason": "RUNNING",
        "message": "running",
        "last_transition_at": datetime.now(timezone.utc),
    }
    created_ids = []
    for i in range(2):
        k8s_service.workload_provider.create_workload.return_value = {
            "name": f"restore-sbx-{i}",
            "uid": f"uid-{i}",
        }
        response = await k8s_service.create_sandbox(_restore_request())
        created_ids.append(response.id)

    assert created_ids[0] != created_ids[1]
    marker_calls = [
        call.kwargs["restore_from_snapshot"]
        for call in k8s_service.workload_provider.create_workload.call_args_list
    ]
    assert marker_calls == [VM_SNAPSHOT_ID, VM_SNAPSHOT_ID]


# ---------- cross-layer naming contract ----------


def test_vm_restore_marker_and_image_use_public_snapshot_cr_name(monkeypatch, tmp_path) -> None:
    """The BatchSandbox restoreFromSnapshot marker and the derived pod-template
    image must both use the public SandboxSnapshot CR name
    (build_public_snapshot_name), because the controller resolves the marker
    directly as the SandboxSnapshot CR name."""
    from opensandbox_server.services.k8s.snapshot_runtime import build_public_snapshot_name

    repo = _seed_vm_snapshot(tmp_path)
    _patch_repo(monkeypatch, repo)

    resolved = resolve_sandbox_image_from_request(
        _restore_request(),
        runtime_type="kubernetes",
        vm_snapshot_restore_enabled=True,
    )

    public_name = build_public_snapshot_name(VM_SNAPSHOT_ID)
    # Pinned vector shared with the Go controller contract test
    # (TestDispatchRestore_MarkerUsesPublicSnapshotCRName).
    assert public_name == "osb-snap-6f07687c5bacf8791b1f75d050c3a2dc"
    # The resolver still carries the raw server snapshot id: the provider
    # layer performs the raw-id -> public-CR-name mapping.
    assert resolved.snapshot_id == VM_SNAPSHOT_ID
    assert resolved.image is None


# ---------- Mock restore executor state skeleton ----------


def _mock_restore_batch_sandbox(name="restore-sbx-1", started_ago_seconds=0):
    from opensandbox_server.services.k8s import mock_restore

    created_at = datetime.now(timezone.utc) - timedelta(seconds=started_ago_seconds)
    return mock_restore.MockBatchSandbox(
        name=name,
        restore_from_snapshot=VM_SNAPSHOT_ID,
        created_at=created_at,
    )


def test_mock_restore_success_advances_batch_sandbox_to_running() -> None:
    executor = MockRestoreExecutor(outcome=MockRestoreOutcome.SUCCEED)
    sandbox = _mock_restore_batch_sandbox()

    status = executor.reconcile(sandbox)

    assert status.state == "Running"
    assert sandbox.attempts == 1


def test_mock_restore_failure_advances_batch_sandbox_to_failed() -> None:
    executor = MockRestoreExecutor(outcome=MockRestoreOutcome.FAIL)
    sandbox = _mock_restore_batch_sandbox()

    status = executor.reconcile(sandbox)

    assert status.state == "Failed"
    assert status.error_code == "SNAPSHOT::RESTORE_FAILED"


def test_mock_restore_failure_is_retryable() -> None:
    executor = MockRestoreExecutor(outcome=MockRestoreOutcome.FAIL)
    sandbox = _mock_restore_batch_sandbox()

    executor.reconcile(sandbox)
    assert sandbox.phase == "Failed"

    # Retrying resets the attempt and can reach Running under a recovering executor.
    recovering = MockRestoreExecutor(outcome=MockRestoreOutcome.SUCCEED)
    sandbox.retry()
    assert sandbox.phase == "Pending"
    assert sandbox.attempts == 0

    status = recovering.reconcile(sandbox)
    assert status.state == "Running"


def test_mock_restore_failed_sandbox_is_terminal_until_explicit_retry() -> None:
    """A Failed target is terminal: watch-driven reconciles must not re-execute
    the restore or churn state; only an explicit retry() re-arms it."""
    executor = MockRestoreExecutor(outcome=MockRestoreOutcome.FAIL)
    sandbox = _mock_restore_batch_sandbox()

    first = executor.reconcile(sandbox)
    assert first.state == "Failed"

    # Watch-driven re-reconciles on the terminal state: same observed state,
    # no new attempt, no state churn.
    for _ in range(3):
        status = executor.reconcile(sandbox)
        assert status.state == "Failed"
        assert status.error_code == "SNAPSHOT::RESTORE_FAILED"
    assert sandbox.attempts == 1

    # Explicit retry re-arms the restore.
    sandbox.retry()
    recovering = MockRestoreExecutor(outcome=MockRestoreOutcome.SUCCEED)
    assert recovering.reconcile(sandbox).state == "Running"


def test_mock_restore_timeout_advances_batch_sandbox_to_failed() -> None:
    executor = MockRestoreExecutor(
        outcome=MockRestoreOutcome.TIMEOUT,
        timeout_seconds=300,
    )
    # The sandbox was created 10 minutes ago; the 300s budget has expired.
    sandbox = _mock_restore_batch_sandbox(started_ago_seconds=600)

    status = executor.reconcile(sandbox)

    assert status.state == "Failed"
    assert status.error_code == "SNAPSHOT::RESTORE_TIMEOUT"


def test_mock_restore_timeout_is_retryable_after_reset() -> None:
    executor = MockRestoreExecutor(
        outcome=MockRestoreOutcome.TIMEOUT,
        timeout_seconds=300,
    )
    sandbox = _mock_restore_batch_sandbox(started_ago_seconds=600)
    executor.reconcile(sandbox)
    assert sandbox.phase == "Failed"

    sandbox.retry()
    status = executor.reconcile(sandbox)
    # Fresh retry re-arms the deadline from the retry timestamp.
    assert status.state in ("Running", "Pending")


def test_mock_restore_failure_is_cleanable() -> None:
    executor = MockRestoreExecutor(outcome=MockRestoreOutcome.FAIL)
    sandbox = _mock_restore_batch_sandbox()
    executor.reconcile(sandbox)

    assert sandbox.cleanup() is True
    assert sandbox.cleaned is True
    # Cleanup is idempotent.
    assert sandbox.cleanup() is False


def test_mock_restore_running_sandbox_is_idempotent() -> None:
    executor = MockRestoreExecutor(outcome=MockRestoreOutcome.SUCCEED)
    sandbox = _mock_restore_batch_sandbox()
    first = executor.reconcile(sandbox)
    second = executor.reconcile(sandbox)

    assert first.state == second.state == "Running"
    assert sandbox.attempts == 1
