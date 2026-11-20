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

from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreReference,
    SnapshotState,
    SnapshotVersion,
)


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

    def update(self, record: SnapshotRecord) -> SnapshotRecord | None:
        """
        Replace only the record's observed metadata version; return the new version.
        None means the record disappeared or its UID/revision changed.
        """
        ...

    def update_if_state(
        self,
        record: SnapshotRecord,
        expected_state: SnapshotState,
    ) -> SnapshotRecord | None:
        """
        Compare metadata UID/revision and state; return the new record or None.
        """
        ...

    def delete(self, snapshot_id: str, *, expected_version: SnapshotVersion | None) -> bool:
        """
        Delete only the observed identity/revision. Missing is True; conflict False.
        An explicit None is rejected, never interpreted as an unconditional delete.
        """
        ...

    def acquire_restore_reference(
        self, snapshot_id: str, reference: SnapshotRestoreReference
    ) -> SnapshotRecord | None:
        """Atomically retain a live restore reference, or return None on a CAS race."""
        ...

    def release_restore_reference(
        self, snapshot_id: str, sandbox_id: str
    ) -> SnapshotRecord | None:
        """Atomically release a live restore reference."""
        ...


__all__ = [
    "SnapshotRepository",
    "SnapshotListQuery",
    "SnapshotListResult",
]
