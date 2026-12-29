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

"""Real SQLite races for the metadata contract; not Kubernetes/VM acceptance."""

from concurrent.futures import ThreadPoolExecutor
from dataclasses import replace
from datetime import datetime, timezone
import sqlite3
from threading import Barrier

import pytest

from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.snapshot_models import SnapshotRecord, SnapshotRestoreReference, SnapshotState, SnapshotStatusRecord
from opensandbox_server.services.snapshot_repository import SnapshotListQuery


def record():
    now = datetime(2026, 11, 16, tzinfo=timezone.utc)
    return SnapshotRecord(
        id="public-id", source_sandbox_id="source", created_at=now, updated_at=now
    )


def test_create_returns_persisted_identity_without_mutating_input(tmp_path):
    first = SQLiteSnapshotRepository(tmp_path / "metadata.db")
    original = record()
    saved = first.create(original)
    version = getattr(saved, "metadata_version", None)
    assert version is not None, "persisted metadata needs its own UID and revision"
    assert version.uid
    assert version.revision == "1"
    assert getattr(original, "metadata_version", None) is None
    second = SQLiteSnapshotRepository(first.db_path)
    assert second.get(saved.id).metadata_version == version
    assert second.list(SnapshotListQuery()).items[0].metadata_version == version


@pytest.mark.parametrize("conditional", [False, True])
def test_stale_same_state_writer_cannot_overwrite_newer_metadata(tmp_path, conditional):
    first = SQLiteSnapshotRepository(tmp_path / "metadata.db")
    second = SQLiteSnapshotRepository(first.db_path)
    saved = first.create(record())
    stale = second.get(saved.id)
    winner = first.update(replace(saved, name="winner"))
    assert winner is not None
    loser = replace(stale, name="late")
    result = (
        second.update_if_state(loser, SnapshotState.CREATING)
        if conditional
        else second.update(loser)
    )
    assert result is None, "matching state alone cannot protect a metadata update"
    assert second.get(saved.id).name == "winner"
    assert winner.metadata_version.uid == saved.metadata_version.uid
    assert int(winner.metadata_version.revision) == int(saved.metadata_version.revision) + 1


def test_parallel_instances_only_one_same_revision_update_wins(tmp_path):
    first = SQLiteSnapshotRepository(tmp_path / "metadata.db")
    second = SQLiteSnapshotRepository(first.db_path)
    saved = first.create(record())
    barrier = Barrier(2)

    def write(repo, name):
        candidate = replace(repo.get(saved.id), name=name)
        barrier.wait()
        return repo.update_if_state(candidate, SnapshotState.CREATING)

    with ThreadPoolExecutor(max_workers=2) as executor:
        futures = [
            executor.submit(write, repo, name) for repo, name in [(first, "a"), (second, "b")]
        ]
        results = [future.result() for future in futures]
    assert sum(result is not None for result in results) == 1
    assert first.get(saved.id).name in {"a", "b"}


def test_delete_requires_original_revision_and_is_idempotent_when_missing(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "metadata.db")
    saved = repo.create(record())
    version = getattr(saved, "metadata_version", None)
    assert version is not None, "delete must carry an observed version"
    newer = repo.update(replace(saved, name="newer"))
    assert repo.delete(saved.id, expected_version=version) is False
    assert repo.get(saved.id).name == "newer"
    assert repo.delete(newer.id, expected_version=newer.metadata_version) is True
    assert repo.delete(newer.id, expected_version=newer.metadata_version) is True


def test_same_id_recreation_rejects_old_write_and_delete(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "metadata.db")
    saved = repo.create(record())
    version = getattr(saved, "metadata_version", None)
    assert version is not None, "recreated IDs require distinct metadata identities"
    assert repo.delete(saved.id, expected_version=version)
    replacement = repo.create(record())
    assert replacement.metadata_version.uid != version.uid
    assert repo.update(replace(saved, name="stale")) is None
    assert repo.update_if_state(replace(saved, name="stale"), SnapshotState.CREATING) is None
    assert repo.delete(saved.id, expected_version=version) is False
    assert repo.get(saved.id) == replacement


def test_unversioned_write_fails_closed(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "metadata.db")
    repo.create(record())
    with pytest.raises(ValueError, match="version"):
        repo.update(record())
    with pytest.raises(ValueError, match="version"):
        repo.update_if_state(record(), SnapshotState.CREATING)
    with pytest.raises(ValueError, match="version"):
        repo.delete("public-id", expected_version=None)


def test_legacy_schema_assigns_stable_per_record_versions(tmp_path):
    path = tmp_path / "legacy.db"
    with sqlite3.connect(path) as conn:
        conn.execute("""CREATE TABLE snapshots (
            id TEXT PRIMARY KEY, source_sandbox_id TEXT NOT NULL, name TEXT, description TEXT,
            restore_config TEXT NOT NULL, state TEXT NOT NULL, reason TEXT, message TEXT,
            last_transition_at TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL)""")
        for public_id in ("old-a", "old-b"):
            conn.execute(
                "INSERT INTO snapshots VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
                (
                    public_id,
                    "source",
                    None,
                    None,
                    '{"image":"old:image"}',
                    "Ready",
                    None,
                    None,
                    None,
                    "2026-01-01T00:00:00",
                    "2026-01-01T00:00:00",
                ),
            )
    first = SQLiteSnapshotRepository(path)
    a, b = first.get("old-a"), first.get("old-b")
    version = getattr(a, "metadata_version", None)
    assert version is not None, "legacy records must gain persistent CAS identity"
    assert version.uid != b.metadata_version.uid
    reopened = SQLiteSnapshotRepository(path)
    assert reopened.get(a.id).metadata_version == version
    updated = reopened.update(replace(a, name="after migration"))
    assert updated is not None
    assert reopened.get(a.id).restore_config.image == "old:image"
    assert first.update(replace(a, name="stale legacy writer")) is None



def test_restore_reference_blocks_delete_until_released(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "metadata.db")
    saved = repo.create(replace(record(), status=SnapshotStatusRecord(state=SnapshotState.READY)))
    ref = SnapshotRestoreReference(sandbox_id="sandbox-a", acquired_at=datetime.now(timezone.utc))

    acquired = repo.acquire_restore_reference(saved.id, ref)
    assert acquired is not None
    assert acquired.active_restore_references == (ref,)
    assert repo.delete(saved.id, expected_version=acquired.metadata_version) is False

    released = repo.release_restore_reference(saved.id, ref.sandbox_id)
    assert released is not None
    assert released.active_restore_references == ()
    assert repo.delete(saved.id, expected_version=released.metadata_version) is True


def test_restore_reference_acquire_is_idempotent_and_distinct_refs_coexist(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "metadata.db")
    saved = repo.create(replace(record(), status=SnapshotStatusRecord(state=SnapshotState.READY)))
    first = SnapshotRestoreReference("sandbox-a", datetime.now(timezone.utc))
    second = SnapshotRestoreReference("sandbox-b", datetime.now(timezone.utc))

    one = repo.acquire_restore_reference(saved.id, first)
    again = repo.acquire_restore_reference(saved.id, first)
    two = repo.acquire_restore_reference(saved.id, second)

    assert one is not None and again is not None and two is not None
    assert [ref.sandbox_id for ref in two.active_restore_references] == ["sandbox-a", "sandbox-b"]
    assert repo.release_restore_reference(saved.id, "missing") is not None
    assert repo.get(saved.id).active_restore_references == two.active_restore_references
