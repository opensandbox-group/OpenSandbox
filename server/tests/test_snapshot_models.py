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
from datetime import datetime, timezone

import pytest

from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
)


def test_snapshot_record_defaults_are_runtime_agnostic() -> None:
    record = SnapshotRecord(
        id="snap-001",
        source_sandbox_id="sbx-001",
        name="before-install",
        description="snapshot before dependency install",
    )

    assert record.id == "snap-001"
    assert record.source_sandbox_id == "sbx-001"
    assert record.restore_config.image is None
    assert record.status.state == SnapshotState.CREATING
    assert record.status.reason is None
    assert record.status.message is None
    assert isinstance(record.created_at, datetime)
    assert isinstance(record.updated_at, datetime)


def test_snapshot_record_supports_ready_restore_config() -> None:
    ready_at = datetime.now(timezone.utc)

    record = SnapshotRecord(
        id="snap-002",
        source_sandbox_id="sbx-002",
        restore_config=SnapshotRestoreConfig(
            image="registry.example.com/snapshots/snap-002:latest"
        ),
        status=SnapshotStatusRecord(
            state=SnapshotState.READY,
            reason="snapshot_ready",
            message="Snapshot is ready.",
            last_transition_at=ready_at,
        ),
    )

    assert record.restore_config.image == "registry.example.com/snapshots/snap-002:latest"
    assert record.status.state == SnapshotState.READY
    assert record.status.last_transition_at == ready_at


def test_snapshot_restore_config_serialization_ignores_unknown_fields() -> None:
    config = SnapshotRestoreConfig(image="registry.example.com/snapshots/snap-003:latest")

    assert config.to_dict() == {
        "image": "registry.example.com/snapshots/snap-003:latest",
        "backend": None,
        "limits": None,
        "runtime_envs": None,
        "execd_auth_enabled": False,
    }
    assert (
        SnapshotRestoreConfig.from_dict(
            {
                "image": "registry.example.com/snapshots/snap-003:latest",
                "future_field": "ignored",
            }
        )
        == config
    )


@pytest.mark.parametrize("envs", [None, {}, {"UNICODE": "你好 café", "EMPTY": ""}])
@pytest.mark.parametrize("auth_enabled", [False, True])
def test_snapshot_restore_config_json_roundtrip(envs, auth_enabled) -> None:
    config = SnapshotRestoreConfig(
        image="snapshot-template", backend="fsb",
        runtime_envs=envs, execd_auth_enabled=auth_enabled,
    )
    encoded = json.dumps(config.to_dict(), ensure_ascii=False)
    assert SnapshotRestoreConfig.from_dict(json.loads(encoded)) == config


def test_snapshot_restore_config_roundtrips_recorded_limits() -> None:
    config = SnapshotRestoreConfig(
        image="registry.example.com/fsb/snap-001:index",
        backend="fsb",
        limits={"cpu": "2", "memory": "1Gi"},
    )

    assert SnapshotRestoreConfig.from_dict(config.to_dict()) == config


def test_snapshot_restore_config_roundtrips_fsb_artifact_metadata() -> None:
    config = SnapshotRestoreConfig(
        image="osb-snap-11111111222243338444555555555555",
        backend="fsb",
        limits={"cpu": "500m", "memory": "2Gi"},
        manifest_ref="s3://snapshots/manifests/snap-001.json",
        artifact_digest="a" * 64,
        fsb_snapshot_id="fsb-snap-uuid-001",
        pool_ref="firecracker-pool",
    )

    serialized = config.to_dict()
    assert serialized == {
        "image": "osb-snap-11111111222243338444555555555555",
        "backend": "fsb",
        "limits": {"cpu": "500m", "memory": "2Gi"},
        "runtime_envs": None,
        "execd_auth_enabled": False,
        "manifest_ref": "s3://snapshots/manifests/snap-001.json",
        "artifact_digest": "a" * 64,
        "fsb_snapshot_id": "fsb-snap-uuid-001",
        "pool_ref": "firecracker-pool",
    }
    assert SnapshotRestoreConfig.from_dict(serialized) == config
