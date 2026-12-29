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

from datetime import datetime, timedelta, timezone
from unittest.mock import MagicMock

import pytest
from fastapi.exceptions import HTTPException
from fastapi.testclient import TestClient

from opensandbox_server.api import lifecycle
from opensandbox_server.services.async_adapter import AsyncSandboxServiceAdapter
from opensandbox_server.api.schema import RenewSandboxExpirationResponse


def test_renew_expiration_returns_updated_timestamp(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    target = datetime.now(timezone.utc) + timedelta(hours=2)
    calls: list[tuple[str, datetime]] = []

    class StubService:
        @staticmethod
        def renew_expiration(sandbox_id: str, request) -> RenewSandboxExpirationResponse:
            calls.append((sandbox_id, request.expires_at))
            return RenewSandboxExpirationResponse(expiresAt=target)

    monkeypatch.setattr(lifecycle, "sandbox_service", AsyncSandboxServiceAdapter(StubService()))

    response = client.post(
        "/v1/sandboxes/sbx-001/renew-expiration",
        headers=auth_headers,
        json={"expiresAt": target.isoformat()},
    )

    assert response.status_code == 200
    expires_at = datetime.fromisoformat(response.json()["expiresAt"].replace("Z", "+00:00"))
    assert expires_at == target
    assert calls == [("sbx-001", target)]


def test_renew_expiration_rejects_invalid_payload(
    client: TestClient,
    auth_headers: dict,
) -> None:
    response = client.post(
        "/v1/sandboxes/sbx-001/renew-expiration",
        headers=auth_headers,
        json={"expiresAt": "not-a-datetime"},
    )

    assert response.status_code == 400
    assert response.json()["code"] == "SANDBOX::INVALID_PARAMETER"


@pytest.mark.parametrize(
    ("body", "unknown_field"),
    [
        ({"expiresAt": "2030-01-01T00:00:00Z", "extra": 1}, "extra"),
        ({"expiresAt": "2030-01-01T00:00:00Z", "expires_at": "2000-01-01T00:00:00Z"}, "expires_at"),
    ],
)
def test_renew_expiration_rejects_unknown_fields(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
    body: dict,
    unknown_field: str,
) -> None:
    renew = MagicMock(
        return_value=RenewSandboxExpirationResponse(expiresAt=datetime.now(timezone.utc))
    )
    monkeypatch.setattr(lifecycle.sandbox_service, "renew_expiration", renew)

    response = client.post(
        "/v1/sandboxes/sbx-001/renew-expiration",
        headers=auth_headers,
        json=body,
    )

    assert response.status_code == 400
    assert response.json() == {
        "code": "SANDBOX::INVALID_PARAMETER",
        "message": f"body.{unknown_field}: Extra inputs are not permitted",
    }
    renew.assert_not_called()


def test_renew_expiration_accepts_the_snake_case_field_name(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    target = datetime.now(timezone.utc) + timedelta(hours=2)
    calls: list[datetime] = []

    class StubService:
        @staticmethod
        def renew_expiration(sandbox_id: str, request) -> RenewSandboxExpirationResponse:
            calls.append(request.expires_at)
            return RenewSandboxExpirationResponse(expiresAt=request.expires_at)

    monkeypatch.setattr(lifecycle, "sandbox_service", StubService())

    response = client.post(
        "/v1/sandboxes/sbx-001/renew-expiration",
        headers=auth_headers,
        json={"expires_at": target.isoformat()},
    )

    assert response.status_code == 200
    assert calls == [target]


def test_renew_expiration_propagates_service_http_error(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    class StubService:
        @staticmethod
        def renew_expiration(sandbox_id: str, request) -> RenewSandboxExpirationResponse:
            raise HTTPException(
                status_code=409,
                detail={
                    "code": "INVALID_EXPIRES_AT",
                    "message": f"Requested expiresAt is not valid for sandbox {sandbox_id}",
                },
            )

    monkeypatch.setattr(lifecycle, "sandbox_service", AsyncSandboxServiceAdapter(StubService()))

    response = client.post(
        "/v1/sandboxes/sbx-001/renew-expiration",
        headers=auth_headers,
        json={"expiresAt": "2030-01-01T00:00:00Z"},
    )

    assert response.status_code == 409
    assert response.json() == {
        "code": "INVALID_EXPIRES_AT",
        "message": "Requested expiresAt is not valid for sandbox sbx-001",
    }


def test_renew_expiration_returns_409_for_manual_cleanup_sandbox(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    class StubService:
        @staticmethod
        def renew_expiration(sandbox_id: str, request) -> RenewSandboxExpirationResponse:
            raise HTTPException(
                status_code=409,
                detail={
                    "code": "DOCKER::INVALID_EXPIRATION",
                    "message": f"Sandbox {sandbox_id} does not have automatic expiration enabled.",
                },
            )

    monkeypatch.setattr(lifecycle, "sandbox_service", AsyncSandboxServiceAdapter(StubService()))

    response = client.post(
        "/v1/sandboxes/sbx-manual/renew-expiration",
        headers=auth_headers,
        json={"expiresAt": "2030-01-01T00:00:00Z"},
    )

    assert response.status_code == 409
    assert response.json() == {
        "code": "DOCKER::INVALID_EXPIRATION",
        "message": "Sandbox sbx-manual does not have automatic expiration enabled.",
    }


def test_renew_expiration_records_new_deadline_in_lifecycle_history(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    from opensandbox_server.services import lifecycle_history as history_module

    target = datetime.now(timezone.utc) + timedelta(hours=3)
    written: list[tuple[str, datetime]] = []

    class StubService:
        @staticmethod
        def renew_expiration(sandbox_id: str, request) -> RenewSandboxExpirationResponse:
            return RenewSandboxExpirationResponse(expiresAt=target)

    class Repo:
        def update_expiration(self, sandbox_id: str, expires_at: datetime) -> None:
            written.append((sandbox_id, expires_at))

    monkeypatch.setattr(lifecycle, "sandbox_service", StubService())
    monkeypatch.setattr(history_module, "lifecycle_history_enabled", lambda: True)
    monkeypatch.setattr(history_module, "get_lifecycle_history_repository", lambda: Repo())

    response = client.post(
        "/v1/sandboxes/sbx-001/renew-expiration",
        headers=auth_headers,
        json={"expiresAt": target.isoformat()},
    )

    assert response.status_code == 200
    history_module.drain_lifecycle_history_renewals()
    assert written == [("sbx-001", target)]


def test_renew_expiration_does_not_wait_for_the_history_write(monkeypatch) -> None:
    """OSEP-0029 Goal 4: a slow or unreachable PostgreSQL must not delay the response."""
    import threading

    from opensandbox_server.api.schema import RenewSandboxExpirationRequest
    from opensandbox_server.services import lifecycle_history as history_module

    target = datetime.now(timezone.utc) + timedelta(hours=3)
    written: list[tuple[str, datetime]] = []
    release = threading.Event()

    class StubService:
        @staticmethod
        def renew_expiration(sandbox_id: str, request) -> RenewSandboxExpirationResponse:
            return RenewSandboxExpirationResponse(expiresAt=target)

    class Repo:
        def update_expiration(self, sandbox_id: str, expires_at: datetime) -> None:
            assert release.wait(timeout=10)
            written.append((sandbox_id, expires_at))

    monkeypatch.setattr(lifecycle, "sandbox_service", StubService())
    monkeypatch.setattr(history_module, "lifecycle_history_enabled", lambda: True)
    monkeypatch.setattr(history_module, "get_lifecycle_history_repository", lambda: Repo())

    try:
        result = lifecycle.renew_sandbox_expiration(
            "sbx-001",
            RenewSandboxExpirationRequest(expiresAt=target),
            x_request_id=None,
        )
        assert result.expires_at == target
        assert written == []
    finally:
        release.set()
        history_module.drain_lifecycle_history_renewals()
    assert written == [("sbx-001", target)]
