# Copyright 2025 Alibaba Group Holding Ltd.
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

"""Snapshot persistence backends with lazy exports to avoid service import cycles."""

from __future__ import annotations

from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:
    from opensandbox_server.repositories.snapshots.factory import (
        close_snapshot_repository,
        close_snapshot_repositories,
        create_snapshot_repository,
        get_snapshot_repository,
    )
    from opensandbox_server.repositories.snapshots.postgresql import PostgreSQLSnapshotRepository
    from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository

__all__ = [
    "PostgreSQLSnapshotRepository",
    "SQLiteSnapshotRepository",
    "close_snapshot_repository",
    "close_snapshot_repositories",
    "create_snapshot_repository",
    "get_snapshot_repository",
]


def __getattr__(name: str) -> Any:
    if name == "SQLiteSnapshotRepository":
        from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository

        return SQLiteSnapshotRepository
    if name == "PostgreSQLSnapshotRepository":
        from opensandbox_server.repositories.snapshots.postgresql import PostgreSQLSnapshotRepository

        return PostgreSQLSnapshotRepository
    if name in {
        "close_snapshot_repository",
        "close_snapshot_repositories",
        "create_snapshot_repository",
        "get_snapshot_repository",
    }:
        from opensandbox_server.repositories.snapshots import factory

        return getattr(factory, name)
    raise AttributeError(f"module {__name__!r} has no attribute {name!r}")
