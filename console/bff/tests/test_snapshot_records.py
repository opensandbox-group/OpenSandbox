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

import pytest

from app.snapshot_records import (
    SnapshotRecordError,
    apply_snapshot_view,
    description_from_body,
    split_snapshot_create_body,
    snapshot_image_uri,
)

_SANDBOX_ID = "11111111-1111-4111-8111-111111111111"


def test_snapshot_image_uri_uses_namespace_and_sandbox_id():
    assert (
        snapshot_image_uri("hub.example.com/snapshots", "tenant-a", _SANDBOX_ID)
        == f"hub.example.com/snapshots:tenant-a-{_SANDBOX_ID}"
    )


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