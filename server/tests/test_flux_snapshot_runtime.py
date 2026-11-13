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

from __future__ import annotations

from unittest.mock import MagicMock, patch

import grpc
import pytest

from opensandbox_server.services.snapshot_models import SnapshotState, SnapshotType
from opensandbox_server.services.snapshot_runtime import SnapshotCreateSpec


class _FakeRpcError(grpc.RpcError):
    """A grpc.RpcError test double with a working details() method."""

    def __init__(self, details: str) -> None:
        super().__init__(details)
        self._details = details

    def details(self) -> str:  # type: ignore[override]
        return self._details


def _make_runtime():
    with patch("grpc.insecure_channel"):
        from opensandbox_server.services.flux.snapshot_runtime import FluxSnapshotRuntime

        return FluxSnapshotRuntime(endpoint="localhost:9091", timeout_seconds=5.0)


def test_supports_create_snapshot():
    rt = _make_runtime()
    assert rt.supports_create_snapshot() is True


def test_create_snapshot_success():
    rt = _make_runtime()
    mock_resp = MagicMock()
    mock_resp.image = "snap-1"
    mock_resp.state = "ready"
    mock_resp.reason = "snapshot_runtime_ready"
    mock_resp.message = "ok"
    rt._stub = MagicMock()
    rt._stub.CreateSandboxSnapshot = MagicMock(return_value=mock_resp)

    result = rt.create_snapshot("snap-1", "sb-1")

    assert result is not None
    assert result.state == SnapshotState.READY
    assert result.image == "snap-1"
    assert result.reason == "snapshot_runtime_ready"


def test_create_snapshot_with_explicit_rootfs_spec_keeps_grpc_path():
    rt = _make_runtime()
    mock_resp = MagicMock()
    mock_resp.image = "snap-1"
    mock_resp.state = "ready"
    mock_resp.reason = "snapshot_runtime_ready"
    mock_resp.message = "ok"
    rt._stub = MagicMock()
    rt._stub.CreateSandboxSnapshot = MagicMock(return_value=mock_resp)

    result = rt.create_snapshot(
        "snap-1",
        "sb-1",
        spec=SnapshotCreateSpec(snapshot_type=SnapshotType.ROOTFS),
    )

    assert result is not None
    assert result.state == SnapshotState.READY
    assert result.image == "snap-1"
    rt._stub.CreateSandboxSnapshot.assert_called_once()


def test_create_snapshot_with_vm_spec_returns_capability_not_supported():
    rt = _make_runtime()
    rt._stub = MagicMock()
    rt._stub.CreateSandboxSnapshot = MagicMock(side_effect=AssertionError("must not call gRPC for VM snapshots"))

    result = rt.create_snapshot(
        "snap-vm",
        "sb-1",
        spec=SnapshotCreateSpec(snapshot_type=SnapshotType.VM_SNAPSHOT),
    )

    assert result is not None
    assert result.state == SnapshotState.FAILED
    assert result.error_code == "CAPABILITY_NOT_SUPPORTED"
    assert result.reason == "CAPABILITY_NOT_SUPPORTED"
    rt._stub.CreateSandboxSnapshot.assert_not_called()


def test_create_snapshot_maps_failed_state():
    rt = _make_runtime()
    mock_resp = MagicMock()
    mock_resp.image = ""
    mock_resp.state = "failed"
    mock_resp.reason = "snapshot_runtime_failed"
    mock_resp.message = "boom"
    rt._stub = MagicMock()
    rt._stub.CreateSandboxSnapshot = MagicMock(return_value=mock_resp)

    result = rt.create_snapshot("snap-1", "sb-1")

    assert result is not None
    assert result.state == SnapshotState.FAILED
    assert result.image is None
    assert result.reason == "snapshot_runtime_failed"


def test_create_snapshot_grpc_error():
    rt = _make_runtime()
    rt._stub = MagicMock()
    rt._stub.CreateSandboxSnapshot = MagicMock(side_effect=_FakeRpcError("internal error"))

    with pytest.raises(RuntimeError, match="internal error"):
        rt.create_snapshot("snap-1", "sb-1")


def test_delete_snapshot_success():
    rt = _make_runtime()
    rt._stub = MagicMock()
    rt._stub.DeleteSandboxSnapshot = MagicMock(return_value=MagicMock())

    rt.delete_snapshot("snap-1", image="snap-1")

    rt._stub.DeleteSandboxSnapshot.assert_called_once()


def test_delete_snapshot_grpc_error():
    rt = _make_runtime()
    rt._stub = MagicMock()
    rt._stub.DeleteSandboxSnapshot = MagicMock(side_effect=_FakeRpcError("delete failed"))

    with pytest.raises(RuntimeError, match="delete failed"):
        rt.delete_snapshot("snap-1", image="snap-1")


def test_delete_snapshot_without_image_is_noop():
    rt = _make_runtime()
    rt._stub = MagicMock()
    rt._stub.DeleteSandboxSnapshot = MagicMock(return_value=MagicMock())

    # A record without an image (e.g. a FAILED create, whose image is only
    # persisted on success) has nothing addressable on the Template Manager
    # side. Deleting must be a no-op instead of an "image is required"
    # InvalidArgument round-trip that sticks the record in Deleting forever.
    rt.delete_snapshot("snap-1", image=None)
    rt.delete_snapshot("snap-1", image="")

    rt._stub.DeleteSandboxSnapshot.assert_not_called()


def test_inspect_snapshot_with_image():
    rt = _make_runtime()
    result = rt.inspect_snapshot("snap-1", image="snap-1")
    assert result.state == SnapshotState.READY
    assert result.image == "snap-1"


def test_inspect_snapshot_without_image():
    rt = _make_runtime()
    result = rt.inspect_snapshot("snap-1", image=None)
    assert result.state == SnapshotState.CREATING


def test_get_snapshot_status_returns_none():
    rt = _make_runtime()
    assert rt.get_snapshot_status("snap-1") is None
