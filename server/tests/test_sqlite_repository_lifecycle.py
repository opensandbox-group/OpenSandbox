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

from contextlib import closing
import sqlite3

import pytest

from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.repositories.templates.sqlite import (
    SQLiteFastSandboxTemplateRepository,
)


@pytest.mark.parametrize(
    "repository_cls",
    [SQLiteSnapshotRepository, SQLiteFastSandboxTemplateRepository],
)
@pytest.mark.parametrize("failure", ["corrupt", "locked"])
def test_repository_closes_connection_on_wal_setup_failure(
    tmp_path, monkeypatch, repository_cls, failure
):
    db_path = tmp_path / "catalog.db"
    if failure == "corrupt":
        db_path.write_bytes(b"not a sqlite database")
        error_type, error_message = sqlite3.DatabaseError, "file is not a database"
        lock = None
    else:
        lock = sqlite3.connect(db_path)
        lock.execute("CREATE TABLE existing (value INTEGER)")
        lock.execute("BEGIN EXCLUSIVE")
        error_type, error_message = sqlite3.OperationalError, "database is locked"

    connections = []
    real_connect = sqlite3.connect

    def connect(*args, **kwargs):
        # Keep a reference so eventual GC cannot hide a missing explicit close.
        # Fail immediately on an exclusive lock to keep this case deterministic.
        conn = real_connect(*args, **kwargs, timeout=0)
        connections.append(conn)
        return conn

    monkeypatch.setattr(sqlite3, "connect", connect)
    try:
        with pytest.raises(error_type, match=error_message):
            repository_cls(db_path)
        assert len(connections) == 1
        with pytest.raises(sqlite3.ProgrammingError, match="closed database"):
            connections[0].cursor()

        # Repair the input, then repeat the actual repository entrypoint.
        if lock is None:
            db_path.unlink()
        else:
            lock.rollback()
            lock.close()
            lock = None
        repository_cls(db_path)
        with closing(real_connect(db_path)) as db:
            expected = "snapshots" if repository_cls is SQLiteSnapshotRepository else "templates"
            assert db.execute(
                "SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?",
                (expected,),
            ).fetchone() == (expected,)
    finally:
        if lock is not None:
            lock.close()
        for conn in connections:
            conn.close()
