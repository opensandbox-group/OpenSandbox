#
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
#
from __future__ import annotations

import asyncio
from datetime import datetime, timedelta, timezone
from uuid import uuid4

import httpx
import pytest

from opensandbox.adapters.sandboxes_adapter import SandboxesAdapter
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.sandboxes import (
    CreateSnapshotRequest,
    NetworkPolicy,
    NetworkRule,
    SandboxEndpoint,
    SandboxFilter,
    SandboxImageSpec,
    SnapshotFilter,
)
from opensandbox.sync.adapters.sandboxes_adapter import (
    SandboxesAdapterSync as SyncSandboxesAdapter,
)


class _Resp:
    def __init__(self, *, status_code: int, parsed) -> None:
        self.status_code = status_code
        self.parsed = parsed


def _api_create_sandbox_response(sandbox_id: str):
    from opensandbox.api.lifecycle.models.create_sandbox_response import (
        CreateSandboxResponse,
    )
    from opensandbox.api.lifecycle.models.sandbox_status import SandboxStatus

    return CreateSandboxResponse(
        id=sandbox_id,
        status=SandboxStatus(state="Running"),
        expires_at=datetime(2025, 1, 2, tzinfo=timezone.utc),
        created_at=datetime(2025, 1, 1, tzinfo=timezone.utc),
        entrypoint=["/bin/sh"],
    )


def _api_list_sandboxes_response():
    from opensandbox.api.lifecycle.models.image_spec import ImageSpec
    from opensandbox.api.lifecycle.models.list_sandboxes_response import (
        ListSandboxesResponse,
    )
    from opensandbox.api.lifecycle.models.pagination_info import PaginationInfo
    from opensandbox.api.lifecycle.models.sandbox import Sandbox
    from opensandbox.api.lifecycle.models.sandbox_status import SandboxStatus

    sbx = Sandbox(
        id=str(uuid4()),
        image=ImageSpec(uri="python:3.11"),
        status=SandboxStatus(state="Running"),
        entrypoint=["/bin/sh"],
        expires_at=datetime(2025, 1, 2, tzinfo=timezone.utc),
        created_at=datetime(2025, 1, 1, tzinfo=timezone.utc),
    )
    return ListSandboxesResponse(
        items=[sbx],
        pagination=PaginationInfo(
            page=0,
            page_size=10,
            total_items=1,
            total_pages=1,
            has_next_page=False,
        ),
    )


def _api_snapshot(snapshot_id: str, mode=None):
    from opensandbox.api.lifecycle.models.snapshot import Snapshot
    from opensandbox.api.lifecycle.models.snapshot_status import SnapshotStatus
    from opensandbox.api.lifecycle.types import UNSET

    return Snapshot(
        id=snapshot_id,
        sandbox_id="sbx-1",
        name="before-upgrade",
        status=SnapshotStatus(state="Ready"),
        created_at=datetime(2025, 1, 1, tzinfo=timezone.utc),
        mode=UNSET if mode is None else mode,
    )


def _api_sandbox(sandbox_id: str):
    from opensandbox.api.lifecycle.models.sandbox import Sandbox
    from opensandbox.api.lifecycle.models.sandbox_metadata import SandboxMetadata
    from opensandbox.api.lifecycle.models.sandbox_status import SandboxStatus

    metadata = SandboxMetadata.from_dict({"team": "platform"})
    return Sandbox(
        id=sandbox_id,
        status=SandboxStatus(state="Running"),
        metadata=metadata,
        entrypoint=["/bin/sh"],
        expires_at=datetime(2025, 1, 2, tzinfo=timezone.utc),
        created_at=datetime(2025, 1, 1, tzinfo=timezone.utc),
    )


@pytest.mark.asyncio
async def test_create_sandbox_success(monkeypatch: pytest.MonkeyPatch) -> None:
    called = {}

    async def _fake_asyncio_detailed(*, client, body):
        called["body"] = body
        return _Resp(status_code=200, parsed=_api_create_sandbox_response(str(uuid4())))

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.sandboxes.post_sandboxes.asyncio_detailed",
        _fake_asyncio_detailed,
    )

    cfg = ConnectionConfig(domain="example.com:8080", api_key="k")
    adapter = SandboxesAdapter(cfg)

    out = await adapter.create_sandbox(
        spec=SandboxImageSpec("python:3.11"),
        entrypoint=["/bin/sh"],
        env={},
        metadata={},
        timeout=timedelta(seconds=3),
        resource={"cpu": "100m"},
        platform=None,
        network_policy=NetworkPolicy(
            defaultAction="deny",
            egress=[NetworkRule(action="allow", target="pypi.org")],
        ),
        extensions={"storage.id": "abc123", "debug": "true"},
        volumes=None,
        secure_access=True,
    )
    assert isinstance(out.id, str)
    assert "image" in called["body"].to_dict()
    assert called["body"].to_dict()["secureAccess"] is True
    assert called["body"].to_dict()["extensions"] == {
        "storage.id": "abc123",
        "debug": "true",
    }
    assert called["body"].to_dict()["extensions"] == {
        "storage.id": "abc123",
        "debug": "true",
    }
    network_policy = called["body"].to_dict()["networkPolicy"]
    assert network_policy["defaultAction"] == "deny"
    assert network_policy["egress"] == [{"action": "allow", "target": "pypi.org"}]


@pytest.mark.asyncio
async def test_create_sandbox_manual_cleanup_preserves_null_timeout(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    called = {}

    async def _fake_asyncio_detailed(*, client, body):
        called["body"] = body
        return _Resp(status_code=200, parsed=_api_create_sandbox_response(str(uuid4())))

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.sandboxes.post_sandboxes.asyncio_detailed",
        _fake_asyncio_detailed,
    )

    adapter = SandboxesAdapter(ConnectionConfig(domain="example.com:8080", api_key="k"))
    await adapter.create_sandbox(
        spec=SandboxImageSpec("python:3.11"),
        entrypoint=["/bin/sh"],
        env={},
        metadata={},
        timeout=None,
        resource={"cpu": "100m"},
        platform=None,
        network_policy=None,
        extensions={},
        volumes=None,
    )

    assert called["body"].to_dict()["timeout"] is None


@pytest.mark.asyncio
async def test_create_sandbox_restore_from_snapshot(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    called = {}

    async def _fake_asyncio_detailed(*, client, body):
        called["body"] = body
        return _Resp(status_code=200, parsed=_api_create_sandbox_response(str(uuid4())))

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.sandboxes.post_sandboxes.asyncio_detailed",
        _fake_asyncio_detailed,
    )

    adapter = SandboxesAdapter(ConnectionConfig(domain="example.com:8080", api_key="k"))
    await adapter.create_sandbox(
        spec=None,
        entrypoint=None,
        env={},
        metadata={},
        timeout=None,
        resource={"cpu": "100m"},
        platform=None,
        network_policy=None,
        extensions={},
        volumes=None,
        snapshot_id="snap-123",
    )

    dumped = called["body"].to_dict()
    assert dumped["snapshotId"] == "snap-123"
    assert "image" not in dumped
    assert "entrypoint" not in dumped


@pytest.mark.asyncio
async def test_create_sandbox_http_error_preserves_wrapped_error_detail(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from opensandbox.api.lifecycle.models.error_response import ErrorResponse

    async def _fake_asyncio_detailed(*, client, body):
        return _Resp(
            status_code=409,
            parsed=ErrorResponse(
                code="K8S_API_ERROR",
                message="Failed to create sandbox: pool exhausted",
            ),
        )

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.sandboxes.post_sandboxes.asyncio_detailed",
        _fake_asyncio_detailed,
    )

    adapter = SandboxesAdapter(ConnectionConfig(domain="example.com:8080", api_key="k"))

    with pytest.raises(SandboxApiException) as exc_info:
        await adapter.create_sandbox(
            spec=SandboxImageSpec("python:3.11"),
            entrypoint=["/bin/sh"],
            env={},
            metadata={},
            timeout=timedelta(seconds=3),
            resource={"cpu": "100m"},
            platform=None,
            network_policy=None,
            extensions={},
            volumes=None,
        )

    exc = exc_info.value
    assert exc.status_code == 409
    assert exc.error.code == "K8S_API_ERROR"
    assert exc.error.message == "Failed to create sandbox: pool exhausted"
    assert "pool exhausted" in str(exc)


@pytest.mark.asyncio
async def test_create_sandbox_unexpected_status_preserves_fastapi_detail_payload(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from opensandbox.api.lifecycle.errors import UnexpectedStatus

    async def _fake_asyncio_detailed(*, client, body):
        raise UnexpectedStatus(
            409,
            b'{"detail":{"code":"K8S_API_ERROR","message":"Failed to create sandbox: pool exhausted"}}',
        )

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.sandboxes.post_sandboxes.asyncio_detailed",
        _fake_asyncio_detailed,
    )

    adapter = SandboxesAdapter(ConnectionConfig(domain="example.com:8080", api_key="k"))

    with pytest.raises(SandboxApiException) as exc_info:
        await adapter.create_sandbox(
            spec=SandboxImageSpec("python:3.11"),
            entrypoint=["/bin/sh"],
            env={},
            metadata={},
            timeout=timedelta(seconds=3),
            resource={"cpu": "100m"},
            platform=None,
            network_policy=None,
            extensions={},
            volumes=None,
        )

    exc = exc_info.value
    assert exc.status_code == 409
    assert exc.error is not None
    assert exc.error.code == "K8S_API_ERROR"
    assert exc.error.message == "Failed to create sandbox: pool exhausted"
    assert "HTTP 409" in str(exc)


@pytest.mark.asyncio
async def test_create_sandbox_empty_response_raises(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    async def _fake_asyncio_detailed(*, client, body):
        return _Resp(status_code=200, parsed=None)

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.sandboxes.post_sandboxes.asyncio_detailed",
        _fake_asyncio_detailed,
    )

    adapter = SandboxesAdapter(ConnectionConfig())
    with pytest.raises(SandboxApiException):
        await adapter.create_sandbox(
            spec=SandboxImageSpec("python:3.11"),
            entrypoint=["/bin/sh"],
            env={},
            metadata={},
            timeout=timedelta(seconds=1),
            resource={"cpu": "100m"},
            platform=None,
            extensions={"debug": "true"},
            network_policy=NetworkPolicy(),
            volumes=None,
        )


@pytest.mark.asyncio
async def test_list_sandboxes_metadata_percent_encoded(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from urllib.parse import parse_qsl

    from opensandbox.api.lifecycle.types import UNSET as API_UNSET

    captured = {}

    async def _fake_asyncio_detailed(*, client, state, metadata, page, page_size):
        captured.update(
            {"state": state, "metadata": metadata, "page": page, "page_size": page_size}
        )
        return _Resp(status_code=200, parsed=_api_list_sandboxes_response())

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.sandboxes.get_sandboxes.asyncio_detailed",
        _fake_asyncio_detailed,
    )

    adapter = SandboxesAdapter(ConnectionConfig())
    raw = {"k k": "v/v", "a": "x&y=b", "p": "50%"}
    await adapter.list_sandboxes(SandboxFilter(metadata=raw))

    # The server decodes the query layer then splits with parse_qsl, so the
    # encoded filter must round-trip through parse_qsl losslessly.
    assert dict(parse_qsl(captured["metadata"])) == raw
    assert captured["state"] is API_UNSET


@pytest.mark.asyncio
async def test_pause_resume_kill_call_openapi(monkeypatch: pytest.MonkeyPatch) -> None:
    sbx_id = str(uuid4())
    calls: list[tuple[str, str]] = []

    async def _ok_pause(*, client, sandbox_id):
        calls.append(("pause", sandbox_id))
        return _Resp(status_code=204, parsed=None)

    async def _ok_resume(*, client, sandbox_id, body):
        from opensandbox.api.lifecycle.types import UNSET

        assert body is UNSET
        calls.append(("resume", sandbox_id))
        return _Resp(status_code=204, parsed=None)

    async def _ok_kill(*, client, sandbox_id):
        calls.append(("kill", sandbox_id))
        return _Resp(status_code=204, parsed=None)

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.sandboxes.post_sandboxes_sandbox_id_pause.asyncio_detailed",
        _ok_pause,
    )
    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.sandboxes.post_sandboxes_sandbox_id_resume.asyncio_detailed",
        _ok_resume,
    )
    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.sandboxes.delete_sandboxes_sandbox_id.asyncio_detailed",
        _ok_kill,
    )

    adapter = SandboxesAdapter(ConnectionConfig())
    await adapter.pause_sandbox(sbx_id)
    await adapter.resume_sandbox(sbx_id)
    await adapter.kill_sandbox(sbx_id)

    assert calls == [("pause", sbx_id), ("resume", sbx_id), ("kill", sbx_id)]


@pytest.mark.asyncio
async def test_patch_sandbox_metadata_sends_metadata_body(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    sbx_id = str(uuid4())
    captured = {}

    async def _patch_metadata(*, client, sandbox_id, body):
        captured["sandbox_id"] = sandbox_id
        captured["body"] = body.to_dict()
        return _Resp(status_code=200, parsed=_api_sandbox(sbx_id))

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.sandboxes.patch_sandboxes_sandbox_id_metadata.asyncio_detailed",
        _patch_metadata,
    )

    adapter = SandboxesAdapter(ConnectionConfig())
    result = await adapter.patch_sandbox_metadata(
        sbx_id,
        {"team": "platform", "old": None},
    )

    assert captured == {
        "sandbox_id": sbx_id,
        "body": {"team": "platform", "old": None},
    }
    assert result.metadata == {"team": "platform"}


@pytest.mark.asyncio
async def test_renew_sandbox_expiration_sends_timezone_aware(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    captured = {}

    async def _fake_asyncio_detailed(*, client, sandbox_id, body):
        from opensandbox.api.lifecycle.models.renew_sandbox_expiration_response import (
            RenewSandboxExpirationResponse,
        )

        captured["expires_at"] = body.expires_at
        return _Resp(
            status_code=200,
            parsed=RenewSandboxExpirationResponse(expires_at=body.expires_at),
        )

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.sandboxes.post_sandboxes_sandbox_id_renew_expiration.asyncio_detailed",
        _fake_asyncio_detailed,
    )

    adapter = SandboxesAdapter(ConnectionConfig())
    await adapter.renew_sandbox_expiration(str(uuid4()), datetime(2025, 1, 1))  # naive

    assert captured["expires_at"].tzinfo is timezone.utc


@pytest.mark.asyncio
async def test_snapshot_lifecycle_calls_openapi(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    calls: list[tuple[str, object]] = []

    async def _create_snapshot(*, client, sandbox_id, body):
        calls.append(("create", (sandbox_id, body.name)))
        return _Resp(status_code=202, parsed=_api_snapshot("snap-1"))

    async def _get_snapshot(*, client, snapshot_id):
        calls.append(("get", snapshot_id))
        return _Resp(status_code=200, parsed=_api_snapshot(snapshot_id))

    async def _list_snapshots(*, client, sandbox_id, name, state, page, page_size):
        calls.append(("list", (sandbox_id, name, state, page, page_size)))
        from opensandbox.api.lifecycle.models.list_snapshots_response import (
            ListSnapshotsResponse,
        )
        from opensandbox.api.lifecycle.models.pagination_info import PaginationInfo

        return _Resp(
            status_code=200,
            parsed=ListSnapshotsResponse(
                items=[_api_snapshot("snap-1")],
                pagination=PaginationInfo(
                    page=1,
                    page_size=10,
                    total_items=1,
                    total_pages=1,
                    has_next_page=False,
                ),
            ),
        )

    async def _delete_snapshot(*, client, snapshot_id):
        calls.append(("delete", snapshot_id))
        return _Resp(status_code=204, parsed=None)

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.snapshots.post_sandboxes_sandbox_id_snapshots.asyncio_detailed",
        _create_snapshot,
    )
    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.snapshots.get_snapshots_snapshot_id.asyncio_detailed",
        _get_snapshot,
    )
    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.snapshots.get_snapshots.asyncio_detailed",
        _list_snapshots,
    )
    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.snapshots.delete_snapshots_snapshot_id.asyncio_detailed",
        _delete_snapshot,
    )

    adapter = SandboxesAdapter(ConnectionConfig())
    created = await adapter.create_snapshot(
        "sbx-1", CreateSnapshotRequest(name="before-upgrade")
    )
    loaded = await adapter.get_snapshot("snap-1")
    listed = await adapter.list_snapshots(
        SnapshotFilter(
            sandbox_id="sbx-1",
            name="toolchain:python@rev-1",
            states=["Ready"],
            page=1,
            page_size=10,
        )
    )
    await adapter.delete_snapshot("snap-1")

    assert created.id == "snap-1"
    assert loaded.id == "snap-1"
    assert listed.snapshot_infos[0].id == "snap-1"
    assert calls == [
        ("create", ("sbx-1", "before-upgrade")),
        ("get", "snap-1"),
        ("list", ("sbx-1", "toolchain:python@rev-1", ["Ready"], 1, 10)),
        ("delete", "snap-1"),
    ]


@pytest.mark.asyncio
async def test_adapter_create_snapshot_sends_mode_and_maps_response(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from opensandbox.api.lifecycle.models.snapshot_mode import SnapshotMode

    seen: list[object] = []

    async def _create_snapshot(*, client, sandbox_id, body):
        seen.append(body)
        return _Resp(
            status_code=202,
            parsed=_api_snapshot("snap-rootfs", mode=SnapshotMode.ROOTFSONLY),
        )

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.snapshots.post_sandboxes_sandbox_id_snapshots.asyncio_detailed",
        _create_snapshot,
    )

    adapter = SandboxesAdapter(ConnectionConfig())
    created = await adapter.create_snapshot(
        "sbx-1", CreateSnapshotRequest(name="workspace-state", mode="rootfsOnly")
    )

    assert seen[0].mode.value == "rootfsOnly"
    assert created.mode == "rootfsOnly"


@pytest.mark.asyncio
async def test_adapter_create_snapshot_omits_mode_by_default(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    seen: list[object] = []

    async def _create_snapshot(*, client, sandbox_id, body):
        seen.append(body)
        return _Resp(status_code=202, parsed=_api_snapshot("snap-full"))

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.snapshots.post_sandboxes_sandbox_id_snapshots.asyncio_detailed",
        _create_snapshot,
    )

    adapter = SandboxesAdapter(ConnectionConfig())
    created = await adapter.create_snapshot("sbx-1")

    # Omitted mode serializes to nothing: legacy servers never see the field.
    assert "mode" not in seen[0].to_dict()
    assert created.mode == "full"


def test_sync_list_snapshots_forwards_name_filter(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    calls: list[tuple[object, ...]] = []

    def _list_snapshots(*, client, sandbox_id, name, state, page, page_size):
        calls.append((sandbox_id, name, state, page, page_size))
        from opensandbox.api.lifecycle.models.list_snapshots_response import (
            ListSnapshotsResponse,
        )
        from opensandbox.api.lifecycle.models.pagination_info import PaginationInfo

        return _Resp(
            status_code=200,
            parsed=ListSnapshotsResponse(
                items=[_api_snapshot("snap-1")],
                pagination=PaginationInfo(
                    page=1,
                    page_size=20,
                    total_items=1,
                    total_pages=1,
                    has_next_page=False,
                ),
            ),
        )

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.snapshots.get_snapshots.sync_detailed",
        _list_snapshots,
    )

    adapter = SyncSandboxesAdapter(ConnectionConfigSync())
    listed = adapter.list_snapshots(
        SnapshotFilter(name="toolchain:python@rev-1")
    )

    assert listed.snapshot_infos[0].id == "snap-1"
    assert len(calls) == 1
    assert calls[0][1] == "toolchain:python@rev-1"


async def test_get_sandbox_endpoint_logs_warning_and_not_error_on_failure(
    monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    async def _boom(*, client, sandbox_id, port, use_server_proxy=False):
        raise RuntimeError("endpoint exploded")

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.sandboxes.get_sandboxes_sandbox_id_endpoints_port.asyncio_detailed",
        _boom,
    )

    adapter = SandboxesAdapter(ConnectionConfig())

    with caplog.at_level("WARNING", logger="opensandbox.adapters.sandboxes_adapter"):
        with pytest.raises(Exception) as exc_info:
            await adapter.get_sandbox_endpoint("sbx-1", 8080)

    assert "endpoint exploded" in str(exc_info.value)
    assert not [r for r in caplog.records if r.levelname == "ERROR"]
    debug_messages = [
        r.getMessage() for r in caplog.records if r.levelname == "WARNING"
    ]
    assert any(
        "Failed to retrieve sandbox endpoint for sandbox sbx-1" in msg
        for msg in debug_messages
    )


@pytest.mark.asyncio
async def test_resume_sandbox_logs_warning_and_not_error_on_failure(
    monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    async def _boom(*, client, sandbox_id, body):
        from opensandbox.api.lifecycle.types import UNSET

        assert body is UNSET
        raise RuntimeError("resume exploded")

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.sandboxes.post_sandboxes_sandbox_id_resume.asyncio_detailed",
        _boom,
    )

    adapter = SandboxesAdapter(ConnectionConfig())

    with caplog.at_level("WARNING", logger="opensandbox.adapters.sandboxes_adapter"):
        with pytest.raises(Exception) as exc_info:
            await adapter.resume_sandbox("sbx-2")

    assert "resume exploded" in str(exc_info.value)
    assert not [r for r in caplog.records if r.levelname == "ERROR"]
    debug_messages = [
        r.getMessage() for r in caplog.records if r.levelname == "WARNING"
    ]
    assert any(
        "Failed to resume sandbox sbx-2: resume exploded" in msg
        for msg in debug_messages
    )
    assert all(r.exc_info is None for r in caplog.records if r.levelname == "WARNING")


@pytest.mark.asyncio
async def test_resume_sandbox_invalidates_cached_and_overlapping_endpoints() -> None:
    resumed = False
    get_count = 0

    def handle(request: httpx.Request) -> httpx.Response:
        nonlocal get_count
        if request.url.path.endswith("/sandboxes/sbx-1/endpoints/8080"):
            get_count += 1
            endpoint = "resumed:8080" if resumed else "stale:8080"
            return httpx.Response(200, json={"endpoint": endpoint})
        if request.url.path.endswith("/sandboxes/sbx-2/endpoints/8080"):
            return httpx.Response(200, json={"endpoint": "other:8080"})
        if request.url.path.endswith("/sandboxes/sbx-1/resume"):
            return httpx.Response(202)
        if request.url.path.endswith("/sandboxes/sbx-fail/resume"):
            return httpx.Response(500, json={"code": "Internal", "message": "boom"})
        raise AssertionError(f"unexpected request: {request.method} {request.url}")

    adapter = SandboxesAdapter(
        ConnectionConfig(
            domain="sandbox.test",
            protocol="http",
            transport=httpx.MockTransport(handle),
        )
    )
    try:
        assert await adapter.get_sandbox_endpoint("sbx-1", 8080) == SandboxEndpoint(
            endpoint="stale:8080"
        )
        assert await adapter.get_sandbox_endpoint("sbx-2", 8080) == SandboxEndpoint(
            endpoint="other:8080"
        )

        # A failed resume must leave cached endpoints intact.
        with pytest.raises(SandboxApiException):
            await adapter.resume_sandbox("sbx-fail")
        assert await adapter.get_sandbox_endpoint("sbx-1", 8080) == SandboxEndpoint(
            endpoint="stale:8080"
        )
        assert get_count == 1

        # A successful resume must evict sbx-1's cached route without affecting sbx-2.
        resumed = True
        await adapter.resume_sandbox("sbx-1")
        assert await adapter.get_sandbox_endpoint("sbx-1", 8080) == SandboxEndpoint(
            endpoint="resumed:8080"
        )
        assert get_count == 2
        assert await adapter.get_sandbox_endpoint("sbx-2", 8080) == SandboxEndpoint(
            endpoint="other:8080"
        )
    finally:
        await adapter.aclose()


@pytest.mark.asyncio
async def test_late_endpoint_lookup_during_resume_cannot_repopulate_cache() -> None:
    resume_started = asyncio.Event()
    lookup_started = asyncio.Event()
    resume_finished = asyncio.Event()

    async def handle(request: httpx.Request) -> httpx.Response:
        if request.url.path.endswith("/sandboxes/sbx-1/resume"):
            resume_started.set()
            await lookup_started.wait()
            return httpx.Response(202)
        if request.url.path.endswith("/sandboxes/sbx-1/endpoints/8080"):
            if resume_finished.is_set():
                return httpx.Response(200, json={"endpoint": "resumed:8080"})
            if resume_started.is_set():
                lookup_started.set()
                await resume_finished.wait()
            return httpx.Response(200, json={"endpoint": "stale:8080"})
        raise AssertionError(f"unexpected request: {request.method} {request.url}")

    adapter = SandboxesAdapter(
        ConnectionConfig(
            domain="sandbox.test",
            protocol="http",
            transport=httpx.MockTransport(handle),
        )
    )
    try:

        async def do_resume() -> None:
            await adapter.resume_sandbox("sbx-1")
            resume_finished.set()

        async def overlapping_lookup() -> SandboxEndpoint:
            await resume_started.wait()
            return await adapter.get_sandbox_endpoint("sbx-1", 8080)

        _, late = await asyncio.wait_for(
            asyncio.gather(do_resume(), overlapping_lookup()), timeout=2
        )
        assert late == SandboxEndpoint(endpoint="stale:8080")

        fresh = await adapter.get_sandbox_endpoint("sbx-1", 8080)
        assert fresh == SandboxEndpoint(endpoint="resumed:8080")
    finally:
        resume_finished.set()
        await adapter.aclose()
