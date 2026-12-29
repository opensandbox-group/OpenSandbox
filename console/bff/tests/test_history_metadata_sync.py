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

import json

from app.config import Settings
from app.history import store


def _settings() -> Settings:
    return Settings(
        lifecycle_api_base="http://lifecycle.test/v1",
        tenants_toml_path="/tmp/tenants.toml",
        bff_session_secret="x" * 32,
        bff_admin_token="admin",
        bff_history_enabled=True,
    )


class _Conn:
    def __init__(self) -> None:
        self.calls: list[tuple[str, object]] = []

    def execute(self, sql: str, params=None):  # type: ignore[no-untyped-def]
        self.calls.append((sql, params))
        return self

    def fetchone(self):
        return None


class _Pool:
    def __init__(self, conn: _Conn) -> None:
        self._conn = conn

    def connection(self):
        conn = self._conn
        return _Ctx(conn)


class _Ctx:
    def __init__(self, conn: _Conn) -> None:
        self._conn = conn

    def __enter__(self) -> _Conn:
        return self._conn

    def __exit__(self, *args: object) -> bool:
        return False


def _insert(conn: _Conn) -> tuple[str, tuple]:
    for sql, params in conn.calls:
        if "INSERT INTO sandbox_lifecycle_history" in sql:
            assert isinstance(params, tuple)
            return sql, params
    raise AssertionError("history insert was not executed")


def test_reconcile_upsert_writes_current_metadata(monkeypatch) -> None:
    conn = _Conn()
    monkeypatch.setattr(store, "_pool", _Pool(conn))
    labels = {
        "app": "ai-agent-service",
        "sandbox.pool": "prewarm",
        "sandbox.agentId": "1216497457188864",
    }

    store.upsert_from_sandbox(
        _settings(),
        tenant_name="tenant-a",
        namespace="ns-tenant-a",
        sandbox={"id": "sbx-1", "status": {"state": "Running"}, "metadata": labels},
        source="lifecycle-reconcile",
    )

    sql, params = _insert(conn)
    assert "metadata" in sql.split("ON CONFLICT", 1)[0]
    assert "COALESCE(EXCLUDED.metadata, sandbox_lifecycle_history.metadata)" in sql
    assert params[-1] == json.dumps(labels)


def test_reconcile_upsert_keeps_stored_metadata_when_live_payload_omits_it(monkeypatch) -> None:
    conn = _Conn()
    monkeypatch.setattr(store, "_pool", _Pool(conn))

    store.upsert_from_sandbox(
        _settings(),
        tenant_name="tenant-a",
        namespace="ns-tenant-a",
        sandbox={"id": "sbx-1", "status": {"state": "Running"}},
        source="lifecycle-reconcile",
    )

    sql, params = _insert(conn)
    assert "COALESCE(EXCLUDED.metadata, sandbox_lifecycle_history.metadata)" in sql
    assert params[-1] is None
