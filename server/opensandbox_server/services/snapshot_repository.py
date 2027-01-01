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

"""
Repository abstraction for persisted snapshot records.
"""

from dataclasses import dataclass, field
from datetime import datetime
from typing import Protocol

from opensandbox_server.services.snapshot_models import SnapshotRecord, SnapshotState


@dataclass(slots=True)
class SnapshotListQuery:
    """
    Filtering and pagination options for listing snapshot records.
    """

    page: int = 1
    page_size: int = 20
    source_sandbox_id: str | None = None
    name: str | None = None
    states: list[str] = field(default_factory=list)
    reason: str | None = None
    namespace: str | None = None
    # Keyset cursor: when set, only rows that sort strictly after
    # (after_created_at, after_id) in the listing order
    # (created_at DESC, id DESC) are returned. Unlike page offsets, this stays
    # stable when earlier rows stop matching the filter during a scan.
    after_created_at: datetime | None = None
    after_id: str | None = None


@dataclass(slots=True)
class SnapshotListResult:
    """
    Paginated snapshot record page returned by repository implementations.
    """

    items: list[SnapshotRecord]
    total_items: int


class SnapshotCreateOutcomeUnknown(RuntimeError):
    """The insert succeeded but the repository could not confirm the commit."""


class SnapshotRepository(Protocol):
    """
    Abstract persistence contract for snapshot records.
    """

    def create(self, record: SnapshotRecord) -> SnapshotRecord:
        """
        Persist a new snapshot record.
        """
        ...

    def get(self, snapshot_id: str) -> SnapshotRecord | None:
        """
        Fetch a snapshot record by id.
        """
        ...

    def list(self, query: SnapshotListQuery) -> SnapshotListResult:
        """
        List snapshot records with optional filtering and pagination.
        """
        ...

    def update(self, record: SnapshotRecord) -> SnapshotRecord:
        """
        Replace the persisted contents of an existing snapshot record.
        """
        ...

    def update_if_state(
        self,
        record: SnapshotRecord,
        expected_state: SnapshotState,
        *,
        expected_reason: str | None = None,
    ) -> bool:
        """
        Replace a snapshot record only if its current state (and optional reason)
        matches the expected values.
        """
        ...

    def delete(self, snapshot_id: str) -> None:
        """
        Delete a snapshot record by id.
        """
        ...

    def close(self) -> None:
        """
        Release resources owned by the repository.
        """
        ...


__all__ = [
    "SnapshotCreateOutcomeUnknown",
    "SnapshotRepository",
    "SnapshotListQuery",
    "SnapshotListResult",
]
