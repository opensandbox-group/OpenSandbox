#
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
#
"""Asynchronous Docker snapshot lifecycle and negative-path E2E coverage."""

from __future__ import annotations

import asyncio
import time
from datetime import timedelta
from uuid import uuid4

import pytest
from opensandbox import Sandbox, SandboxManager
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.sandboxes import SandboxImageSpec, SnapshotFilter, SnapshotInfo

from tests.base_e2e_test import (
    create_connection_config,
    get_e2e_sandbox_resource,
    get_sandbox_image,
    is_kubernetes_runtime,
)

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.skipif(
        is_kubernetes_runtime(),
        reason="Docker snapshot lifecycle E2E runs on the Docker backend",
    ),
]

SNAPSHOT_DIR = "/tmp/opensandbox-py-snapshot-e2e"
SNAPSHOT_FILE = f"{SNAPSHOT_DIR}/marker.txt"


async def _wait_for_snapshot_ready(
    manager: SandboxManager, snapshot_id: str, *, timeout_seconds: float = 180.0
) -> SnapshotInfo:
    deadline = time.monotonic() + timeout_seconds
    last: SnapshotInfo | None = None
    while time.monotonic() < deadline:
        last = await manager.get_snapshot(snapshot_id)
        if last.status.state == "Ready":
            return last
        if last.status.state == "Failed":
            pytest.fail(
                f"Snapshot {snapshot_id} failed: "
                f"reason={last.status.reason} message={last.status.message}"
            )
        await asyncio.sleep(1.0)
    pytest.fail(
        f"Snapshot {snapshot_id} did not reach Ready within {timeout_seconds}s "
        f"(last={last.status.state if last else None})"
    )


async def _wait_for_snapshot_deleted(
    manager: SandboxManager, snapshot_id: str, *, timeout_seconds: float = 120.0
) -> None:
    deadline = time.monotonic() + timeout_seconds
    while time.monotonic() < deadline:
        try:
            await manager.get_snapshot(snapshot_id)
        except SandboxApiException as exc:
            if exc.status_code == 404:
                return
            raise
        await asyncio.sleep(1.0)
    pytest.fail(f"Snapshot {snapshot_id} was not deleted within {timeout_seconds}s")


@pytest.mark.asyncio
async def test_snapshot_lifecycle_filters_restore_and_negative_paths() -> None:
    config = create_connection_config()
    manager = await SandboxManager.create(connection_config=config)
    source: Sandbox | None = None
    restored: Sandbox | None = None
    snapshot_id: str | None = None
    tag = f"py-snap-{uuid4().hex[:8]}"
    snap_name = f"{tag}-ready"
    marker = f"snapshot-marker-{uuid4()}"

    try:
        # Missing snapshot lookup must return 404.
        with pytest.raises(SandboxApiException) as missing_err:
            await manager.get_snapshot(f"missing-{uuid4().hex}")
        assert missing_err.value.status_code == 404

        source = await Sandbox.create(
            image=SandboxImageSpec(get_sandbox_image()),
            resource=get_e2e_sandbox_resource(),
            connection_config=config,
            timeout=timedelta(minutes=5),
            ready_timeout=timedelta(seconds=60),
            metadata={"tag": tag, "role": "source"},
            env={"E2E_TEST": "true"},
        )
        assert await source.is_healthy()

        # Docker commits full images only; rootfsOnly must fast-fail in preflight with 409.
        with pytest.raises(SandboxApiException) as mode_err:
            await source.create_snapshot(name=f"{tag}-rootfs", mode="rootfsOnly")
        assert mode_err.value.status_code == 409

        write_exec = await source.commands.run(
            f"mkdir -p {SNAPSHOT_DIR} && printf '%s' '{marker}' > {SNAPSHOT_FILE}"
        )
        assert write_exec.error is None

        accepted = await source.create_snapshot(name=snap_name)
        snapshot_id = accepted.id
        assert accepted.sandbox_id == source.id
        assert accepted.name == snap_name
        assert accepted.mode == "full"
        assert accepted.status.state in {"Creating", "Ready"}

        ready = await _wait_for_snapshot_ready(manager, snapshot_id)
        assert ready.id == snapshot_id
        assert ready.sandbox_id == source.id
        assert ready.name == snap_name
        assert ready.mode == "full"
        assert ready.created_at == accepted.created_at
        assert ready.status.last_transition_at >= accepted.status.last_transition_at

        by_sandbox = await manager.list_snapshots(
            SnapshotFilter(sandbox_id=source.id, page=1, page_size=20)
        )
        assert [s.id for s in by_sandbox.snapshot_infos] == [snapshot_id]

        by_name_and_multi_state = await manager.list_snapshots(
            SnapshotFilter(
                sandbox_id=source.id,
                name=snap_name,
                states=["Creating", "Ready"],
                page=1,
                page_size=20,
            )
        )
        assert [s.id for s in by_name_and_multi_state.snapshot_infos] == [snapshot_id]

        restored = await Sandbox.create(
            snapshot_id=snapshot_id,
            resource=get_e2e_sandbox_resource(),
            connection_config=config,
            timeout=timedelta(minutes=5),
            ready_timeout=timedelta(seconds=60),
            metadata={"tag": tag, "role": "restored"},
            env={"E2E_TEST": "true"},
        )
        assert await restored.is_healthy()
        read_exec = await restored.commands.run(
            f"test -f {SNAPSHOT_FILE} && cat {SNAPSHOT_FILE}"
        )
        assert read_exec.error is None
        assert "".join(m.text for m in read_exec.logs.stdout) == marker

        await restored.destroy()
        restored = None

        await manager.delete_snapshot(snapshot_id)
        await _wait_for_snapshot_deleted(manager, snapshot_id)
        deleted_id = snapshot_id
        snapshot_id = None

        after_delete = await manager.list_snapshots(
            SnapshotFilter(
                sandbox_id=source.id,
                states=["Ready"],
                page=1,
                page_size=20,
            )
        )
        assert all(s.id != deleted_id for s in after_delete.snapshot_infos)
    finally:
        if restored is not None:
            try:
                await restored.destroy()
            except Exception:
                pass
        if source is not None:
            try:
                await source.destroy()
            except Exception:
                pass
        if snapshot_id is not None:
            try:
                await manager.delete_snapshot(snapshot_id)
            except Exception:
                pass
        await manager.close()
