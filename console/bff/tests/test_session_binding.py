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

from __future__ import annotations

import httpx
import pytest
from fastapi.testclient import TestClient

from app.config import get_settings
from app.session import encode_session
from app.tenants import clear_tenant_cache


def _write_tenants(path, keys: list[str]) -> None:
    quoted = ", ".join(f'"{key}"' for key in keys)
    path.write_text(
        f'[[tenants]]\nname = "acme"\nnamespace = "acme-ns"\napi_keys = [{quoted}]\n',
        encoding="utf-8",
    )
    clear_tenant_cache()


@pytest.fixture
def tenants(tmp_path):
    path = tmp_path / "tenants.toml"
    _write_tenants(path, ["key-one", "key-two"])
    return path


@pytest.fixture
def client(tenants, monkeypatch: pytest.MonkeyPatch):
    monkeypatch.setenv("TENANTS_TOML_PATH", str(tenants))
    monkeypatch.setenv("BFF_SESSION_SECRET", "x" * 32)
    monkeypatch.setenv("BFF_ADMIN_TOKEN", "admin-token")
    monkeypatch.setenv("LIFECYCLE_API_BASE", "http://lifecycle.test/v1")
    get_settings.cache_clear()

    calls: list[tuple[str, str, str]] = []

    async def lifecycle_request(self, api_key: str, method: str, path: str, **kwargs):
        calls.append((api_key, method, path))
        return httpx.Response(200, json={"items": []})

    monkeypatch.setattr("app.lifecycle.LifecycleClient.request", lifecycle_request)

    from app.main import app

    with TestClient(app) as test_client:
        test_client.lifecycle_calls = calls
        yield test_client
    get_settings.cache_clear()
    clear_tenant_cache()


def _login(client: TestClient, api_key: str) -> None:
    assert client.post("/api/auth/tenant", json={"apiKey": api_key}).status_code == 200


def test_session_ends_when_its_login_key_is_removed(client: TestClient, tenants):
    _login(client, "key-one")
    assert client.get("/api/sandboxes").status_code == 200

    _write_tenants(tenants, ["key-two"])
    client.lifecycle_calls.clear()

    assert client.get("/api/sandboxes").status_code == 401
    assert client.get("/api/auth/me").status_code == 401
    assert client.lifecycle_calls == []


def test_session_survives_removal_of_another_key(client: TestClient, tenants):
    _login(client, "key-two")
    _write_tenants(tenants, ["key-two"])

    assert client.get("/api/sandboxes").status_code == 200


def test_admin_session_ends_when_the_admin_token_changes(client: TestClient, monkeypatch: pytest.MonkeyPatch):
    assert client.post("/api/auth/admin", json={"adminToken": "admin-token"}).status_code == 200
    assert client.get("/api/admin/tenants").status_code == 200

    monkeypatch.setenv("BFF_ADMIN_TOKEN", "rotated-admin-token")
    get_settings.cache_clear()

    assert client.get("/api/admin/tenants").status_code == 401


@pytest.mark.parametrize(
    "payload",
    [
        {"role": "tenant", "tenant": "acme", "namespace": "acme-ns"},
        {"role": "admin"},
        {"role": "tenant", "tenant": "acme", "namespace": "acme-ns", "credential": "0" * 64},
    ],
)
def test_session_without_a_matching_credential_is_refused(client: TestClient, payload: dict):
    settings = get_settings()
    client.cookies.set(settings.bff_session_cookie_name, encode_session(settings, payload))

    assert client.get("/api/auth/me").status_code == 401


def test_shell_refuses_a_session_whose_key_was_removed(client: TestClient, tenants):
    _login(client, "key-one")
    _write_tenants(tenants, ["key-two"])

    with client.websocket_connect("/api/sandboxes/sbx-1/shell/ws") as ws:
        message = ws.receive_json()

    assert message["code"] == "UNAUTHORIZED"
    assert client.lifecycle_calls == []


def test_unreadable_tenants_file_is_reported_not_treated_as_logout(client: TestClient, tenants):
    _login(client, "key-one")
    tenants.unlink()
    clear_tenant_cache()

    response = client.get("/api/sandboxes")
    assert response.status_code == 503
    assert response.json()["detail"]["code"] == "TENANTS_UNAVAILABLE"

    with client.websocket_connect("/api/sandboxes/sbx-1/shell/ws") as ws:
        assert ws.receive_json()["code"] == "TENANTS_UNAVAILABLE"


def test_admin_session_does_not_depend_on_the_tenants_file(client: TestClient, tenants):
    assert client.post("/api/auth/admin", json={"adminToken": "admin-token"}).status_code == 200
    tenants.unlink()
    clear_tenant_cache()

    assert client.get("/api/auth/me").json() == {"role": "admin"}
