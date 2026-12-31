# Copyright 2026 The OpenSandbox Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

from contextlib import contextmanager

import pytest
from fastapi.responses import JSONResponse, Response

from app.config import Settings
from app.image_catalog import get_image, init_image_catalog, list_images
from app.snapshot_records import (
    SnapshotRecordError,
    apply_snapshot_view,
    catalog_image_for_ready_snapshot,
    description_from_body,
    split_snapshot_create_body,
    backfill_snapshot_image,
    forget_snapshot_if_deleted,
    load_snapshot_restore_images,
    snapshot_image_uri,
)

_SANDBOX_ID = "11111111-1111-4111-8111-111111111111"


def test_snapshot_image_uri_uses_namespace_and_sandbox_id():
    assert (
        snapshot_image_uri("hub.example.com/snapshots", "tenant-a", _SANDBOX_ID)
        == f"hub.example.com/snapshots:tenant-a-{_SANDBOX_ID}"
    )
    assert snapshot_image_uri(" hub.example/snapshots/ ", "tenant-b", _SANDBOX_ID) == (
        f"hub.example/snapshots:tenant-b-{_SANDBOX_ID}"
    )
    assert snapshot_image_uri("", "tenant-a", _SANDBOX_ID) == ""


def test_split_snapshot_create_body():
    upstream, description = split_snapshot_create_body(
        {"name": "snap-a", "mode": "shared", "description": "  note  "},
    )
    assert upstream == {"name": "snap-a", "mode": "shared"}
    assert description == "note"


def test_description_from_body():
    assert description_from_body(None) == ""
    assert description_from_body({"description": "  发布前  "}) == "发布前"
    with pytest.raises(SnapshotRecordError):
        description_from_body({"description": 1})
    with pytest.raises(SnapshotRecordError):
        description_from_body({"description": "x" * 2001})


def test_apply_snapshot_view_prefers_stored_remark_and_default_image():
    item = {"id": "snap-1", "sandboxId": _SANDBOX_ID, "image": "registry.example/other:tag"}
    got = apply_snapshot_view(
        item,
        stored={
            "description": "回滚点",
            "image_uri": "",
            "namespace": "tenant-a",
            "sandbox_id": _SANDBOX_ID,
        },
        registry="hub.example.com/snapshots",
        namespace="other",
    )
    assert got["description"] == "回滚点"
    assert got["image"] == f"hub.example.com/snapshots:tenant-a-{_SANDBOX_ID}"


def test_apply_snapshot_view_fills_image_without_a_stored_row():
    item = {"id": "snap-1", "sourceSandboxId": _SANDBOX_ID}
    got = apply_snapshot_view(
        item,
        stored=None,
        registry="hub.example.com/snapshots",
        namespace="tenant-b",
    )
    assert got["sandboxId"] == _SANDBOX_ID
    assert got["image"] == f"hub.example.com/snapshots:tenant-b-{_SANDBOX_ID}"
    assert "description" not in got


def test_apply_snapshot_view_prefers_committed_restore_image():
    got = apply_snapshot_view(
        {"id": "snap-1", "sandboxId": _SANDBOX_ID, "status": {"state": "Ready"}},
        stored={"image_uri": "hub.example/snapshots:stored"},
        registry="hub.example/snapshots",
        namespace="tenant-a",
        restore_image="hub.example.com/snapshots:tenant-a-restored",
    )
    assert got["image"] == "hub.example.com/snapshots:tenant-a-restored"


def test_load_snapshot_restore_images_reads_restore_config(monkeypatch):
    class _Result:
        def fetchall(self):
            return [
                {"id": "snap-1", "restore_config": {"image": " hub.example/snap:ready ", "backend": None}},
                {"id": "snap-2", "restore_config": {"image": None}},
            ]

    class _Conn:
        def execute(self, _sql, _params):
            return _Result()

    @contextmanager
    def _connection():
        yield _Conn()

    monkeypatch.setattr("app.snapshot_records.history_pool_available", lambda: True)
    monkeypatch.setattr("app.snapshot_records.history_connection", _connection)
    assert load_snapshot_restore_images(["snap-1", "snap-2"]) == {"snap-1": "hub.example/snap:ready"}


def test_backfill_snapshot_image_updates_empty_row(monkeypatch):
    updated: list[tuple] = []

    class _Conn:
        def execute(self, _sql, params):
            updated.append(params)

    @contextmanager
    def _connection():
        yield _Conn()

    monkeypatch.setattr("app.snapshot_records.history_pool_available", lambda: True)
    monkeypatch.setattr("app.snapshot_records.history_connection", _connection)
    backfill_snapshot_image(
        snapshot_id="snap-1",
        tenant_name="tenant-a",
        namespace="tenant-a",
        sandbox_id=_SANDBOX_ID,
        image_uri="hub.example/snapshots:tenant-a-restored",
        stored={"image_uri": ""},
    )
    backfill_snapshot_image(
        snapshot_id="snap-1",
        tenant_name="tenant-a",
        namespace="tenant-a",
        sandbox_id=_SANDBOX_ID,
        image_uri="hub.example/snapshots:other",
        stored={"image_uri": "hub.example/snapshots:kept"},
    )
    assert updated == [("hub.example/snapshots:tenant-a-restored", "snap-1")]


def test_forget_snapshot_keeps_row_when_delete_fails(monkeypatch):
    deleted: list[str] = []
    monkeypatch.setattr(
        "app.snapshot_records.delete_snapshot_record",
        lambda snapshot_id: deleted.append(snapshot_id),
    )
    forget_snapshot_if_deleted("snap-1", JSONResponse(status_code=409, content={"code": "CONFLICT"}))
    assert deleted == []
    forget_snapshot_if_deleted("snap-1", Response(status_code=204))
    forget_snapshot_if_deleted("snap-1", {"ok": True})
    assert deleted == ["snap-1", "snap-1"]


def test_catalog_image_requires_ready_snapshot(tmp_path):
    init_image_catalog(
        Settings(
            tenants_toml_path="tenants.toml",
            bff_session_secret="x" * 32,
            bff_admin_token="token",
            bff_history_enabled=False,
            bff_image_catalog_path=str(tmp_path / "catalog.json"),
        )
    )
    image = f"hub.example/snapshots:tenant-a-{_SANDBOX_ID}"
    with pytest.raises(SnapshotRecordError) as creating:
        catalog_image_for_ready_snapshot(
            {"status": {"state": "Creating"}, "image": image},
            actor="tenant-a",
            maintainer="tenant-a",
        )
    assert creating.value.code == "SNAPSHOT_NOT_READY"
    assert list_images()["items"] == []

    created = catalog_image_for_ready_snapshot(
        {"status": {"state": "Ready"}, "image": image},
        actor="tenant-a",
        maintainer="tenant-a",
    )
    assert list_images()["items"] == []
    stored = get_image(created["id"])
    assert stored is not None
    assert stored["listed"] is False
    assert stored["imageUri"] == image


def test_create_snapshot_returns_400_on_invalid_description():
    import asyncio
    from fastapi import HTTPException
    from app.routes.sandboxes import create_snapshot

    with pytest.raises(HTTPException) as exc:
        asyncio.run(
            create_snapshot(
                "sbx-1",
                body={"description": 123},
                payload={"role": "tenant", "tenant": "acme", "namespace": "acme-ns"},
            )
        )
    assert exc.value.status_code == 400
    assert exc.value.detail["code"] == "INVALID_SNAPSHOT"


def test_load_lifecycle_snapshot_images_reads_restore_config(monkeypatch):
    from contextlib import contextmanager
    from app import snapshot_records
    from app.history import store

    executed_sql: list[str] = []

    class FakeResult:
        def fetchall(self):
            return [
                {
                    "id": "snap-1",
                    "restore_config": '{"image":"hub.example/snapshots:ns-sbx"}',
                }
            ]

    class FakeConn:
        def execute(self, sql, *_args, **_kwargs):
            executed_sql.append(sql)
            return FakeResult()

    class FakePool:
        @contextmanager
        def connection(self):
            yield FakeConn()

    monkeypatch.setattr(store, "_pool", FakePool())
    mapping = snapshot_records.load_snapshot_restore_images(["snap-1"])
    assert mapping == {"snap-1": "hub.example/snapshots:ns-sbx"}
    assert "FROM snapshots" in executed_sql[0]
    assert "restore_config" in executed_sql[0]
