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

import asyncio

import httpx
import pytest
from fastapi.testclient import TestClient
from starlette.websockets import WebSocketDisconnect

from app.config import get_settings
from app.session import admin_session, encode_session, tenant_session

CONSOLE = "https://console.example.com"
# Same site as the console, different origin: a sandbox app behind the wildcard ingress.
SANDBOX_APP = "https://sbx-1-8080.sandbox.example.com"


class FakeExecdSocket:
    def __init__(self) -> None:
        self._announced = False

    async def send(self, data: bytes | str) -> None:
        pass

    async def __aenter__(self) -> FakeExecdSocket:
        return self

    async def __aexit__(self, exc_type, exc, tb) -> bool:
        return False

    def __aiter__(self) -> FakeExecdSocket:
        return self

    async def __anext__(self) -> bytes:
        if not self._announced:
            self._announced = True
            return b"\x01hi"
        await asyncio.sleep(3600)
        raise AssertionError("idle wait should be cancelled")


@pytest.fixture
def client(tmp_path, monkeypatch: pytest.MonkeyPatch):
    tenants = tmp_path / "tenants.toml"
    tenants.write_text(
        '[[tenants]]\nname = "acme"\nnamespace = "acme-ns"\napi_keys = ["tenant-key"]\n',
        encoding="utf-8",
    )
    monkeypatch.setenv("TENANTS_TOML_PATH", str(tenants))
    monkeypatch.setenv("BFF_SESSION_SECRET", "x" * 32)
    monkeypatch.setenv("BFF_ADMIN_TOKEN", "admin-token")
    monkeypatch.setenv("LIFECYCLE_API_BASE", "http://lifecycle.test/v1")
    monkeypatch.setenv("BFF_EXECD_PROTOCOL", "http")
    monkeypatch.setenv("BFF_CORS_ORIGINS", CONSOLE)
    get_settings.cache_clear()

    calls: list[tuple[str, str, str]] = []

    async def lifecycle_request(self, api_key: str, method: str, path: str, **kwargs):
        calls.append((api_key, method, path))
        if path.endswith("/endpoints/44772"):
            return httpx.Response(200, json={"endpoint": "10.0.0.8:44772", "headers": {}})
        return httpx.Response(200, json={})

    async def create_pty_session(http_base: str, headers: dict[str, str]) -> str:
        return "pty-1"

    async def delete_pty_session(http_base: str, session_id: str, headers: dict[str, str]) -> None:
        pass

    monkeypatch.setattr("app.lifecycle.LifecycleClient.request", lifecycle_request)
    monkeypatch.setattr("app.shell.create_pty_session", create_pty_session)
    monkeypatch.setattr("app.shell.delete_pty_session", delete_pty_session)
    monkeypatch.setattr("app.shell.connect_execd", lambda url, headers: FakeExecdSocket())

    from app.main import app

    with TestClient(app) as test_client:
        test_client.lifecycle_calls = calls
        yield test_client
    get_settings.cache_clear()


def _sign_in(client: TestClient, payload: dict) -> None:
    settings = get_settings()
    client.cookies.set(settings.bff_session_cookie_name, encode_session(settings, payload))


TENANT_SHELL = ("/api/sandboxes/sbx-1/shell/ws", tenant_session("acme", "acme-ns"))
ADMIN_SHELL = ("/api/admin/sandboxes/sbx-1/shell/ws?tenant=acme", admin_session())


@pytest.mark.parametrize(("path", "session"), [TENANT_SHELL, ADMIN_SHELL])
def test_shell_handshake_from_another_origin_is_refused(client: TestClient, path: str, session: dict):
    _sign_in(client, session)
    with pytest.raises(WebSocketDisconnect) as refused:
        with client.websocket_connect(path, headers={"Origin": SANDBOX_APP}):
            pass

    assert refused.value.code == 1008
    assert client.lifecycle_calls == []


@pytest.mark.parametrize(("path", "session"), [TENANT_SHELL, ADMIN_SHELL])
def test_shell_handshake_from_the_console_origin_connects(client: TestClient, path: str, session: dict):
    _sign_in(client, session)
    with client.websocket_connect(path, headers={"Origin": CONSOLE}) as ws:
        assert ws.receive_bytes() == b"\x01hi"

    assert client.lifecycle_calls == [("tenant-key", "GET", "/sandboxes/sbx-1/endpoints/44772")]


@pytest.mark.parametrize(
    "path",
    [
        "/api/sandboxes/sbx-1/pause",
        "/api/sandboxes/sbx-1/resume",
        "/api/sandboxes/sbx-1/snapshots",
        "/api/admin/sandboxes/sbx-1/pause?tenant=acme",
    ],
)
@pytest.mark.parametrize("origin", [SANDBOX_APP, "http://testserver:9000", "null"])
def test_state_changing_request_from_another_origin_is_refused(client: TestClient, path: str, origin: str):
    _sign_in(client, admin_session() if "/admin/" in path else tenant_session("acme", "acme-ns"))
    response = client.post(path, headers={"Origin": origin, "Content-Type": "text/plain"})

    assert response.status_code == 403
    assert response.json()["detail"]["code"] == "ORIGIN_NOT_ALLOWED"
    assert client.lifecycle_calls == []


def test_login_from_another_origin_sets_no_session(client: TestClient):
    response = client.post("/api/auth/tenant", json={"apiKey": "tenant-key"}, headers={"Origin": SANDBOX_APP})

    assert response.status_code == 403
    assert "set-cookie" not in response.headers


@pytest.mark.parametrize(
    "headers",
    [
        {"Origin": CONSOLE},
        # Same origin as the Host the request was sent to, as behind the console web proxy.
        {"Origin": "http://testserver"},
        # Non-browser clients send no Origin.
        {},
    ],
)
def test_console_and_non_browser_requests_pass(client: TestClient, headers: dict[str, str]):
    _sign_in(client, tenant_session("acme", "acme-ns"))
    response = client.post("/api/sandboxes/sbx-1/pause", headers=headers)

    assert response.status_code == 200
    assert client.lifecycle_calls == [("tenant-key", "POST", "/sandboxes/sbx-1/pause")]
