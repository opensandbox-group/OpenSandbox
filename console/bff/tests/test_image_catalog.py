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

import pytest

from app.config import Settings
from app.image_catalog import (
    ImageCatalogError,
    create_image,
    delete_image,
    ensure_unlisted_image,
    get_image,
    init_image_catalog,
    list_images,
    update_image,
)


def _settings(path: str) -> Settings:
    return Settings(
        tenants_toml_path="tenants.toml",
        bff_session_secret="x" * 32,
        bff_admin_token="token",
        bff_history_enabled=False,
        bff_image_catalog_path=path,
    )


def test_file_catalog_roundtrip(tmp_path):
    path = tmp_path / "catalog.json"
    init_image_catalog(_settings(str(path)))

    created = create_image(
        {
            "displayName": "Python 3.12",
            "imageUri": "hub.example.com/python:3.12",
            "scenarios": "数据分析, Agent",
            "systemPackages": ["git", "git", " curl "],
            "runtimePackages": ["Python 3.12"],
        },
        "tenant-b",
    )
    assert created["maintainer"] == "tenant-b"
    assert created["createdBy"] == "tenant-b"
    assert created["scenarios"] == ["数据分析", "Agent"]
    assert created["systemPackages"] == ["git", "curl"]

    listed = list_images()
    assert listed["persisted"] is True
    assert listed["source"] == "file"
    assert [item["id"] for item in listed["items"]] == [created["id"]]

    with pytest.raises(ImageCatalogError) as duplicate:
        create_image(
            {"displayName": "dup", "imageUri": "hub.example.com/python:3.12"},
            "tenant-b",
        )
    assert duplicate.value.status_code == 409

    updated = update_image(created["id"], {"displayName": "Python"}, "admin")
    assert updated["displayName"] == "Python"
    assert updated["imageUri"] == "hub.example.com/python:3.12"
    assert updated["updatedBy"] == "admin"
    assert updated["scenarios"] == ["数据分析", "Agent"]

    init_image_catalog(_settings(str(path)))
    reloaded = list_images()["items"]
    assert reloaded[0]["displayName"] == "Python"

    delete_image(created["id"])
    assert list_images()["items"] == []
    assert path.is_file()


def test_rejects_image_uri_with_whitespace(tmp_path):
    init_image_catalog(_settings(str(tmp_path / "catalog.json")))
    with pytest.raises(ImageCatalogError) as exc:
        create_image({"displayName": "x", "imageUri": "bad image"}, "tenant-b")
    assert exc.value.status_code == 400


def test_unlisted_snapshot_image_stays_out_of_the_shared_list(tmp_path):
    init_image_catalog(_settings(str(tmp_path / "catalog.json")))
    public = create_image(
        {"displayName": "Python", "imageUri": "hub.example.com/python:3.12"},
        "tenant-b",
    )
    hidden = ensure_unlisted_image(
        "hub.example.com/snapshots:tenant-a-sandbox",
        "tenant-a-sandbox",
        "tenant-a",
        "tenant-a",
    )
    again = ensure_unlisted_image(
        "hub.example.com/snapshots:tenant-a-sandbox",
        "tenant-a-sandbox",
        "tenant-a",
        "tenant-a",
    )

    assert "listed" not in public
    assert again["id"] == hidden["id"]
    assert [item["id"] for item in list_images()["items"]] == [public["id"]]
    init_image_catalog(_settings(str(tmp_path / "catalog.json")))
    assert [item["id"] for item in list_images()["items"]] == [public["id"]]
    stored = get_image(hidden["id"])
    assert stored is not None
    assert stored["listed"] is False
    assert stored["imageUri"] == "hub.example.com/snapshots:tenant-a-sandbox"


def test_readonly_without_store():
    init_image_catalog(_settings(""))
    assert list_images() == {"persisted": False, "source": "none", "items": []}
    with pytest.raises(ImageCatalogError) as exc:
        create_image({"displayName": "x", "imageUri": "python:3.12"}, "tenant-b")
    assert exc.value.status_code == 503


def test_admin_create_promotes_unlisted_snapshot_image(tmp_path):
    init_image_catalog(_settings(str(tmp_path / "catalog.json")))
    hidden = ensure_unlisted_image(
        "hub.example.com/snapshots:tenant-a-sbx1",
        "sbx1",
        "tenant-a",
        "tenant-a",
        owner_tenant="tenant-a",
    )
    assert get_image(hidden["id"])["ownerTenant"] == "tenant-a"
    promoted = create_image(
        {
            "displayName": "Published Snapshot",
            "imageUri": "hub.example.com/snapshots:tenant-a-sbx1",
            "scenarios": ["ML"],
        },
        "admin",
    )
    assert promoted["id"] == hidden["id"]
    listed = list_images()["items"]
    assert len(listed) == 1
    assert listed[0]["displayName"] == "Published Snapshot"


def test_postgres_catalog_row_converters_work_with_stub_pool(monkeypatch):
    from datetime import datetime, timezone
    from contextlib import contextmanager
    from app.history import store

    now = datetime(2026, 12, 31, 0, 0, tzinfo=timezone.utc)
    fake_row = {
        "id": "img-1",
        "display_name": "Python",
        "image_uri": "python:3.12",
        "scenarios": '["general"]',
        "system_packages": ["curl"],
        "runtime_packages": ["numpy"],
        "maintainer": "admin",
        "owner_tenant": "",
        "created_by": "admin",
        "updated_by": "admin",
        "created_at": now,
        "updated_at": now,
        "listed": True,
    }

    class FakeResult:
        def fetchone(self):
            return fake_row

        def fetchall(self):
            return [fake_row]

    class FakeConn:
        def execute(self, *_args, **_kwargs):
            return FakeResult()

    class FakePool:
        @contextmanager
        def connection(self):
            yield FakeConn()

    monkeypatch.setattr(store, "_pool", FakePool())
    inserted = store.insert_sandbox_image(
        {
            "id": "img-1",
            "displayName": "Python",
            "imageUri": "python:3.12",
            "scenarios": ["general"],
            "systemPackages": ["curl"],
            "runtimePackages": ["numpy"],
            "maintainer": "admin",
            "createdBy": "admin",
            "updatedBy": "admin",
        }
    )
    assert inserted["scenarios"] == ["general"]
    assert inserted["createdAt"] == "2026-12-31T00:00:00Z"
    assert store.list_sandbox_images()[0]["imageUri"] == "python:3.12"
