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
    SnapshotType,
)
from opensandbox_server.services.snapshot_restore import (
    DEFAULT_SNAPSHOT_RESTORE_ENTRYPOINT,
    ensure_vm_snapshot_restore_supported,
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
@pytest.mark.parametrize("backend", ["fsb", None])
@pytest.mark.parametrize("runtime_envs,auth", [
    (None, False), ({}, False), ({}, True), ({"CAPTURED": "你好", "EMPTY": ""}, True),
])
async def test_snapshot_restore_private_runtime_metadata_from_sqlite(
    monkeypatch, tmp_path, backend, runtime_envs, auth,
) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(SnapshotRecord(
        id="snap-runtime", source_sandbox_id="deleted-source",
        restore_config=SnapshotRestoreConfig(
            image="registry.example.com/snapshot:index", backend=backend,
            runtime_envs=runtime_envs, execd_auth_enabled=auth,
        ),
        status=SnapshotStatusRecord(state=SnapshotState.READY),
    ))
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository", lambda: repo,
    )
    request = CreateSandboxRequest.model_validate({
        "snapshotId": "snap-runtime", "resourceLimits": {"cpu": "500m"},
        "env": {"REQUEST": "override"},
        "_resolved_snapshot_runtime_envs": {"FORGED": "untrusted"},
        "resolvedSnapshotRuntimeEnvs": {"FORGED": "untrusted"},
        "_resolved_snapshot_execd_auth_enabled": not auth,
        "resolvedSnapshotExecdAuthEnabled": not auth,
    })
    assert request._resolved_snapshot_runtime_envs is None
    assert request._resolved_snapshot_execd_auth_enabled is False

    resolved = await resolve_sandbox_image_from_request(request)
    assert resolved._resolved_snapshot_runtime_envs == (runtime_envs if backend == "fsb" else None)
    assert resolved._resolved_snapshot_execd_auth_enabled is (auth if backend == "fsb" else False)
    assert resolved.env == {"REQUEST": "override"}
    for by_alias in (False, True):
        public = resolved.model_dump_json(by_alias=by_alias)
        for private in ("runtime_envs", "runtimeEnvs", "execd_auth_enabled", "execdAuthEnabled",
                        "resolved_snapshot", "resolvedSnapshot", "FORGED", "CAPTURED"):
            assert private not in public
    if backend == "fsb" and runtime_envs is not None:
        resolved._resolved_snapshot_runtime_envs["LOCAL"] = "changed"
        assert repo.get("snap-runtime").restore_config.runtime_envs == runtime_envs


@pytest.mark.asyncio
async def test_snapshot_restore_copies_runtime_env_from_record(monkeypatch) -> None:
    from unittest.mock import Mock

    record = SnapshotRecord(
        id="snap-copy", source_sandbox_id="deleted-source",
        restore_config=SnapshotRestoreConfig(image="native-source", backend="fsb", runtime_envs={}),
        status=SnapshotStatusRecord(state=SnapshotState.READY),
    )
    repo = Mock()
    repo.get.return_value = record
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository", lambda: repo,
    )
    request = CreateSandboxRequest(snapshotId=record.id, resourceLimits={"cpu": "500m"})
    resolved = await resolve_sandbox_image_from_request(request)
    assert resolved._resolved_snapshot_runtime_envs == {}
    assert resolved._resolved_snapshot_runtime_envs is not record.restore_config.runtime_envs
    resolved._resolved_snapshot_runtime_envs["LOCAL"] = "changed"
    assert record.restore_config.runtime_envs == {}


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


def test_vm_snapshot_restore_is_disabled_by_default(monkeypatch, tmp_path) -> None:
    monkeypatch.delenv("OPENSANDBOX_ENABLE_VM_SNAPSHOT_RESTORE", raising=False)

    with pytest.raises(HTTPException) as exc_info:
        ensure_vm_snapshot_restore_supported("kubernetes", False)

    assert exc_info.value.status_code == 501
    assert exc_info.value.detail["code"] == "SNAPSHOT::CAPABILITY_NOT_SUPPORTED"


def test_vm_snapshot_restore_rejects_non_kubernetes_runtime() -> None:
    with pytest.raises(HTTPException) as exc_info:
        ensure_vm_snapshot_restore_supported("docker", True)

    assert exc_info.value.status_code == 501
    assert exc_info.value.detail["code"] == "SNAPSHOT::CAPABILITY_NOT_SUPPORTED"


def _vm_snapshot_repo(tmp_path, *, state=SnapshotState.READY, resources=None, runtime_fingerprint=None, runtime_class_name="kata-firecracker"):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(
        SnapshotRecord(
            id="snap-vm-001",
            source_sandbox_id="sbx-001",
            snapshot_type=SnapshotType.VM_SNAPSHOT,
            restore_config=SnapshotRestoreConfig(
                artifact=None,
                runtime_fingerprint=runtime_fingerprint,
                resources=resources,
                runtime_class_name=runtime_class_name,
            ),
            status=SnapshotStatusRecord(
                state=state,
                last_transition_at=datetime.now(timezone.utc),
            ),
        )
    )
    return repo


def _vm_restore_request(**resource_limits):
    limits = resource_limits or {"cpu": "2"}
    return CreateSandboxRequest(
        snapshotId="snap-vm-001",
        resourceLimits=ResourceLimits(root=limits),
    )


def _patch_repo(monkeypatch, repo):
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.create_snapshot_repository",
        lambda: repo,
    )


def test_vm_snapshot_restore_uses_restore_marker_without_oci_snapshot_image(monkeypatch, tmp_path) -> None:
    repo = _vm_snapshot_repo(
        tmp_path,
        resources={"cpu": 2000, "memory": 4096},
        runtime_fingerprint={"runtimeClassName": "kata-firecracker"},
    )
    _patch_repo(monkeypatch, repo)

    request = _vm_restore_request(cpu="2000m", memory="4Gi")

    resolved = resolve_sandbox_image_from_request(
        request,
        runtime_type="kubernetes",
        vm_snapshot_restore_enabled=True,
    )
    assert resolved.snapshot_id == "snap-vm-001"
    assert resolved.extensions == {"snapshotType": "VMSnapshot"}
    # The VM restore path must never fill request.image: the restore contract
    # is carried by the restoreFromSnapshot marker, not a fake OCI image.
    assert resolved.image is None
    assert resolved.entrypoint == DEFAULT_SNAPSHOT_RESTORE_ENTRYPOINT
    # Explicit caller values that equal the frozen values are preserved.
    assert resolved.resource_limits.root["cpu"] == "2000m"
    assert resolved.resource_limits.root["memory"] == "4Gi"


def test_vm_snapshot_restore_rejects_snapshot_still_creating(monkeypatch, tmp_path) -> None:
    repo = _vm_snapshot_repo(tmp_path, state=SnapshotState.CREATING)
    _patch_repo(monkeypatch, repo)

    with pytest.raises(HTTPException) as exc_info:
        resolve_sandbox_image_from_request(
            _vm_restore_request(),
            runtime_type="kubernetes",
            vm_snapshot_restore_enabled=True,
        )
    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "SNAPSHOT::NOT_READY"


def test_vm_snapshot_restore_rejects_failed_snapshot(monkeypatch, tmp_path) -> None:
    repo = _vm_snapshot_repo(tmp_path, state=SnapshotState.FAILED)
    _patch_repo(monkeypatch, repo)

    with pytest.raises(HTTPException) as exc_info:
        resolve_sandbox_image_from_request(
            _vm_restore_request(),
            runtime_type="kubernetes",
            vm_snapshot_restore_enabled=True,
        )
    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "SNAPSHOT::NOT_READY"


def test_vm_snapshot_restore_rejects_deleting_snapshot(monkeypatch, tmp_path) -> None:
    repo = _vm_snapshot_repo(tmp_path, state=SnapshotState.DELETING)
    _patch_repo(monkeypatch, repo)

    with pytest.raises(HTTPException) as exc_info:
        resolve_sandbox_image_from_request(
            _vm_restore_request(),
            runtime_type="kubernetes",
            vm_snapshot_restore_enabled=True,
        )
    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "SNAPSHOT::NOT_READY"


def test_vm_snapshot_restore_rejects_missing_snapshot(monkeypatch, tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    _patch_repo(monkeypatch, repo)

    with pytest.raises(HTTPException) as exc_info:
        resolve_sandbox_image_from_request(
            _vm_restore_request(),
            runtime_type="kubernetes",
            vm_snapshot_restore_enabled=True,
        )
    assert exc_info.value.status_code == 404
    assert exc_info.value.detail["code"] == "SNAPSHOT::NOT_FOUND"


def test_vm_snapshot_restore_rejects_cpu_mismatch_with_stable_code(monkeypatch, tmp_path) -> None:
    repo = _vm_snapshot_repo(tmp_path, resources={"cpu": 2000, "memory": 4096})
    _patch_repo(monkeypatch, repo)

    with pytest.raises(HTTPException) as exc_info:
        resolve_sandbox_image_from_request(
            _vm_restore_request(cpu="4000m", memory="4Gi"),
            runtime_type="kubernetes",
            vm_snapshot_restore_enabled=True,
        )
    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "SNAPSHOT::RUNTIME_INCOMPATIBLE"
    assert "cpu" in (exc_info.value.detail["message"] or "").lower()


def test_vm_snapshot_restore_rejects_memory_mismatch_with_stable_code(monkeypatch, tmp_path) -> None:
    repo = _vm_snapshot_repo(tmp_path, resources={"cpu": 2000, "memory": 4096})
    _patch_repo(monkeypatch, repo)

    with pytest.raises(HTTPException) as exc_info:
        resolve_sandbox_image_from_request(
            _vm_restore_request(cpu="2000m", memory="8Gi"),
            runtime_type="kubernetes",
            vm_snapshot_restore_enabled=True,
        )
    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "SNAPSHOT::RUNTIME_INCOMPATIBLE"
    assert "memory" in (exc_info.value.detail["message"] or "").lower()


def test_vm_snapshot_restore_rejects_runtime_fingerprint_mismatch(monkeypatch, tmp_path) -> None:
    repo = _vm_snapshot_repo(
        tmp_path,
        runtime_fingerprint={
            "runtimeClassName": "kata-firecracker",
            "kataCommit": "approved-bom-1",
        },
    )
    _patch_repo(monkeypatch, repo)

    request = CreateSandboxRequest(
        snapshotId="snap-vm-001",
        resourceLimits=ResourceLimits(root={"cpu": "1"}),
        extensions={"runtimeFingerprint": '{"runtimeClassName":"kata-firecracker","kataCommit":"approved-bom-2"}'},
    )

    with pytest.raises(HTTPException) as exc_info:
        resolve_sandbox_image_from_request(
            request,
            runtime_type="kubernetes",
            vm_snapshot_restore_enabled=True,
        )
    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "SNAPSHOT::RUNTIME_INCOMPATIBLE"
    assert "fingerprint" in (exc_info.value.detail["message"] or "").lower()


def test_vm_snapshot_restore_accepts_exact_fingerprint_key_set(monkeypatch, tmp_path) -> None:
    """A caller fingerprint with exactly the frozen keys and matching values passes."""
    repo = _vm_snapshot_repo(
        tmp_path,
        runtime_fingerprint={
            "runtimeClassName": "kata-firecracker",
            "kataCommit": "approved-bom-1",
        },
    )
    _patch_repo(monkeypatch, repo)

    request = CreateSandboxRequest(
        snapshotId="snap-vm-001",
        resourceLimits=ResourceLimits(root={"cpu": "1"}),
        extensions={"runtimeFingerprint": '{"kataCommit":"approved-bom-1","runtimeClassName":"kata-firecracker"}'},
    )

    resolved = resolve_sandbox_image_from_request(
        request,
        runtime_type="kubernetes",
        vm_snapshot_restore_enabled=True,
    )
    assert resolved.image is None
    assert resolved.snapshot_id == "snap-vm-001"


def test_vm_snapshot_restore_inherits_frozen_resources_when_absent(monkeypatch, tmp_path) -> None:
    repo = _vm_snapshot_repo(tmp_path, resources={"cpu": 2000, "memory": 4096})
    _patch_repo(monkeypatch, repo)

    # The caller supplies neither cpu nor memory: the frozen template values
    # are inherited so the restored VM layout matches the checkpoint.
    request = _vm_restore_request(gpu="1")

    resolved = resolve_sandbox_image_from_request(
        request,
        runtime_type="kubernetes",
        vm_snapshot_restore_enabled=True,
    )
    assert resolved.image is None
    assert resolved.resource_limits.root["cpu"] == "2"
    assert resolved.resource_limits.root["memory"] == "4Gi"
    assert resolved.resource_limits.root["gpu"] == "1"


def test_vm_snapshot_restore_rejects_unparseable_cpu_with_stable_code(monkeypatch, tmp_path) -> None:
    """An explicit but unparseable cpu must not fail-open into inheritance."""
    repo = _vm_snapshot_repo(tmp_path, resources={"cpu": 2000, "memory": 4096})
    _patch_repo(monkeypatch, repo)

    with pytest.raises(HTTPException) as exc_info:
        resolve_sandbox_image_from_request(
            _vm_restore_request(cpu="two-cores", memory="4Gi"),
            runtime_type="kubernetes",
            vm_snapshot_restore_enabled=True,
        )
    assert exc_info.value.status_code == 400
    assert exc_info.value.detail["code"] == "SANDBOX::INVALID_PARAMETER"
    assert "cpu" in (exc_info.value.detail["message"] or "").lower()


def test_vm_snapshot_restore_rejects_unparseable_memory_with_stable_code(monkeypatch, tmp_path) -> None:
    """An explicit but unparseable memory must not fail-open into inheritance."""
    repo = _vm_snapshot_repo(tmp_path, resources={"cpu": 2000, "memory": 4096})
    _patch_repo(monkeypatch, repo)

    with pytest.raises(HTTPException) as exc_info:
        resolve_sandbox_image_from_request(
            _vm_restore_request(cpu="2000m", memory="4 bananas"),
            runtime_type="kubernetes",
            vm_snapshot_restore_enabled=True,
        )
    assert exc_info.value.status_code == 400
    assert exc_info.value.detail["code"] == "SANDBOX::INVALID_PARAMETER"
    assert "memory" in (exc_info.value.detail["message"] or "").lower()


def test_vm_snapshot_restore_rejects_fingerprint_subset_of_frozen_keys(monkeypatch, tmp_path) -> None:
    """The caller fingerprint must cover every frozen key: a subset would let a
    caller silently skip gating on the fields it omitted."""
    repo = _vm_snapshot_repo(
        tmp_path,
        runtime_fingerprint={
            "runtimeClassName": "kata-firecracker",
            "kataCommit": "approved-bom-1",
        },
    )
    _patch_repo(monkeypatch, repo)

    request = CreateSandboxRequest(
        snapshotId="snap-vm-001",
        resourceLimits=ResourceLimits(root={"cpu": "1"}),
        # Matches on the provided key but omits kataCommit entirely.
        extensions={"runtimeFingerprint": '{"runtimeClassName":"kata-firecracker"}'},
    )

    with pytest.raises(HTTPException) as exc_info:
        resolve_sandbox_image_from_request(
            request,
            runtime_type="kubernetes",
            vm_snapshot_restore_enabled=True,
        )
    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "SNAPSHOT::RUNTIME_INCOMPATIBLE"
    assert "fingerprint" in (exc_info.value.detail["message"] or "").lower()


def test_vm_snapshot_restore_rejects_fingerprint_extra_keys(monkeypatch, tmp_path) -> None:
    """Extra caller keys are equally incompatible: the fingerprints differ."""
    repo = _vm_snapshot_repo(
        tmp_path,
        runtime_fingerprint={
            "runtimeClassName": "kata-firecracker",
            "kataCommit": "approved-bom-1",
        },
    )
    _patch_repo(monkeypatch, repo)

    request = CreateSandboxRequest(
        snapshotId="snap-vm-001",
        resourceLimits=ResourceLimits(root={"cpu": "1"}),
        extensions={
            "runtimeFingerprint": '{"runtimeClassName":"kata-firecracker","kataCommit":"approved-bom-1","kernelVersion":"6.1"}'
        },
    )

    with pytest.raises(HTTPException) as exc_info:
        resolve_sandbox_image_from_request(
            request,
            runtime_type="kubernetes",
            vm_snapshot_restore_enabled=True,
        )
    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "SNAPSHOT::RUNTIME_INCOMPATIBLE"


def test_vm_snapshot_restore_rejects_invalid_fingerprint_json(monkeypatch, tmp_path) -> None:
    """A malformed fingerprint extension must be a stable parameter error, not
    a silent skip of the fingerprint gate."""
    repo = _vm_snapshot_repo(
        tmp_path,
        runtime_fingerprint={
            "runtimeClassName": "kata-firecracker",
            "kataCommit": "approved-bom-1",
        },
    )
    _patch_repo(monkeypatch, repo)

    request = CreateSandboxRequest(
        snapshotId="snap-vm-001",
        resourceLimits=ResourceLimits(root={"cpu": "1"}),
        extensions={"runtimeFingerprint": "{not-json"},
    )

    with pytest.raises(HTTPException) as exc_info:
        resolve_sandbox_image_from_request(
            request,
            runtime_type="kubernetes",
            vm_snapshot_restore_enabled=True,
        )
    assert exc_info.value.status_code == 400
    assert exc_info.value.detail["code"] == "SANDBOX::INVALID_PARAMETER"
    assert "runtimefingerprint" in (exc_info.value.detail["message"] or "").lower()


def test_snapshot_restore_rejects_unready_snapshot(monkeypatch, tmp_path) -> None:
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
@pytest.mark.parametrize("runtime_failed", [True, False])
async def test_snapshot_restore_revalidates_publishing_snapshot(
    monkeypatch, tmp_path, runtime_failed: bool
) -> None:
    from opensandbox_server.services.snapshot_runtime import (
        SNAPSHOT_PUBLISHING_REASON,
        SnapshotRuntimeStatus,
    )
    from opensandbox_server.services.snapshot_service import PersistedSnapshotService

    manifest_ref = "oci://registry.example.com/snapshots@sha256:pub"
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    now = datetime.now(timezone.utc)
    repo.create(
        SnapshotRecord(
            id="snap-pub",
            source_sandbox_id="fsb-001",
            restore_config=SnapshotRestoreConfig(image=manifest_ref, backend="fsb"),
            status=SnapshotStatusRecord(
                state=SnapshotState.READY, reason=SNAPSHOT_PUBLISHING_REASON, last_transition_at=now
            ),
            created_at=now,
            updated_at=now,
        )
    )
    monkeypatch.setattr("opensandbox_server.services.snapshot_restore.get_snapshot_repository", lambda: repo)

    observed = (
        SnapshotRuntimeStatus(state=SnapshotState.FAILED, reason="snapshot_runtime_failed", backend="fsb")
        if runtime_failed
        else SnapshotRuntimeStatus(state=SnapshotState.READY, image=manifest_ref, reason=SNAPSHOT_PUBLISHING_REASON, backend="fsb")
    )

    class _WatchRuntime:
        start_status_watch = lambda self, on_change, namespaces=(): None  # noqa: E731
        inspect_snapshot = lambda self, snapshot_id, **kwargs: observed  # noqa: E731

    service = PersistedSnapshotService(repo, object(), snapshot_runtime=_WatchRuntime(), recover_unfinished_snapshots=False)  # type: ignore[arg-type]
    try:
        request = CreateSandboxRequest(snapshotId="snap-pub", resourceLimits=ResourceLimits(root={"cpu": "500m"}))
        if runtime_failed:
            with pytest.raises(HTTPException) as exc_info:
                await resolve_sandbox_image_from_request(request)
            assert exc_info.value.status_code == 409 and exc_info.value.detail["code"] == "SNAPSHOT::NOT_READY"
            persisted = repo.get("snap-pub")
            assert persisted is not None and persisted.status.state == SnapshotState.FAILED
        else:
            resolved = await resolve_sandbox_image_from_request(request)
            assert resolved.image is not None and resolved.image.uri == manifest_ref
    finally:
        service.close()
