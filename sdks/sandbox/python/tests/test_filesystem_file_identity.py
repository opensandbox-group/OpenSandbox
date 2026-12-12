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
from __future__ import annotations

from datetime import datetime, timezone
from typing import Any

from opensandbox.adapters.converter.filesystem_model_converter import (
    FilesystemModelConverter,
)
from opensandbox.api.execd.models import FileInfo


def _api_file_info(**identity: Any) -> FileInfo:
    return FileInfo.from_dict(
        {
            "path": "/workspace/file.txt",
            "type": "file",
            "size": 7,
            "modified_at": "2025-11-16T14:30:45Z",
            "created_at": "2025-11-16T14:30:45Z",
            "owner": "root",
            "group": "root",
            "mode": 644,
            **identity,
        }
    )


def test_entry_info_carries_file_identity() -> None:
    entry = FilesystemModelConverter.to_entry_info(
        _api_file_info(
            changed_at="2025-11-16T14:31:02.123456Z", inode=1048602, device=2049
        )
    )

    assert entry.inode == 1048602
    assert entry.device == 2049
    assert entry.changed_at == datetime(
        2025, 11, 16, 14, 31, 2, 123456, tzinfo=timezone.utc
    )


def test_entry_info_without_file_identity() -> None:
    entry = FilesystemModelConverter.to_entry_info(_api_file_info())

    assert entry.changed_at is None
    assert entry.inode is None
    assert entry.device is None


def test_file_identity_round_trips_through_the_api_model() -> None:
    api_info = _api_file_info(
        changed_at="2025-11-16T14:31:02.123456Z", inode=2**63 + 5, device=2049
    )

    assert api_info.to_dict()["inode"] == 2**63 + 5
    assert api_info.to_dict()["device"] == 2049
