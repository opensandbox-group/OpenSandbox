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

import json
import logging
from typing import Literal

import httpx
import pytest
from pydantic import ValidationError

from opensandbox.adapters.egress_adapter import EgressAdapter
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import (
    InvalidArgumentException,
    SandboxApiException,
    SandboxError,
)
from opensandbox.models.sandboxes import CredentialAuth, SandboxEndpoint
from opensandbox.sync.adapters.egress_adapter import EgressAdapterSync


class _CredentialVaultAsyncTransport(httpx.AsyncBaseTransport):
    def __init__(self, vault_state: dict | None = None) -> None:
        self.requests: list[httpx.Request] = []
        self._vault_state = vault_state

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        if (
            request.url.path == "/credential-vault"
            and request.method in {"POST", "GET"}
            and self._vault_state is not None
        ):
            return httpx.Response(
                201 if request.method == "POST" else 200,
                json=self._vault_state,
                request=request,
            )
        if request.method == "POST" and request.url.path == "/credential-vault":
            return httpx.Response(
                201,
                json={
                    "revision": 1,
                    "credentials": [
                        {"name": "gitlab-token", "sourceType": "inline", "revision": 1}
                    ],
                    "bindings": [
                        {
                            "name": "gitlab-api",
                            "revision": 1,
                            "auth": {"type": "apiKey", "name": "PRIVATE-TOKEN"},
                            "match": {"hosts": ["code.example.com"]},
                        }
                    ],
                },
                request=request,
            )
        if request.method == "PATCH" and request.url.path == "/credential-vault":
            return httpx.Response(
                200,
                json={"revision": 2, "credentials": [], "bindings": []},
                request=request,
            )
        if request.method == "GET" and request.url.path == "/credential-vault/bindings":
            return httpx.Response(
                200,
                json={
                    "revision": 2,
                    "bindings": [{"name": "gitlab-api", "revision": 2}],
                },
                request=request,
            )
        if request.method == "GET" and request.url.path == "/credential-vault/credentials/missing":
            return httpx.Response(404, text="credential not found", request=request)
        return httpx.Response(204, request=request)


class _CredentialVaultSyncTransport(httpx.BaseTransport):
    def __init__(self) -> None:
        self.requests: list[httpx.Request] = []

    def handle_request(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        if request.method == "GET" and request.url.path == "/credential-vault":
            return httpx.Response(
                200,
                json={"revision": 7, "credentials": [], "bindings": []},
                request=request,
            )
        if request.method == "GET" and request.url.path == "/credential-vault/credentials/missing":
            return httpx.Response(404, text="credential not found", request=request)
        return httpx.Response(204, request=request)


@pytest.mark.asyncio
async def test_async_credential_vault_create_patch_and_list_bindings() -> None:
    transport = _CredentialVaultAsyncTransport()
    adapter = EgressAdapter(
        ConnectionConfig(transport=transport),
        SandboxEndpoint(endpoint="sandbox.internal:18080", headers={"X-Egress": "1"}),
    )

    state = await adapter.create(
        credentials=[
            {
                "name": "gitlab-token",
                "source": {"value": "secret-token"},
            }
        ],
        bindings=[
            {
                "name": "gitlab-api",
                "match": {"hosts": ["code.example.com"]},
                "auth": {
                    "type": "apiKey",
                    "name": "PRIVATE-TOKEN",
                    "credential": "gitlab-token",
                },
            }
        ],
    )
    assert state.revision == 1
    assert state.credentials[0].source_type == "inline"

    post_body = json.loads(transport.requests[0].content)
    assert post_body["credentials"][0]["source"] == {
        "type": "inline",
        "value": "secret-token",
    }
    assert post_body["bindings"][0]["auth"]["type"] == "apiKey"
    assert transport.requests[0].headers["X-Egress"] == "1"

    patched = await adapter.patch(
        expected_revision=1,
        credentials={"delete": ["gitlab-token"]},
        bindings={"delete": ["gitlab-api"]},
    )
    assert patched.revision == 2
    patch_body = json.loads(transport.requests[1].content)
    assert patch_body == {
        "expectedRevision": 1,
        "credentials": {"delete": ["gitlab-token"]},
        "bindings": {"delete": ["gitlab-api"]},
    }

    bindings = await adapter.list_bindings()
    assert bindings[0].name == "gitlab-api"

    with pytest.raises(SandboxApiException) as exc_info:
        await adapter.get_credential("missing")
    assert exc_info.value.status_code == 404


def test_sync_credential_vault_get_and_delete() -> None:
    transport = _CredentialVaultSyncTransport()
    adapter = EgressAdapterSync(
        ConnectionConfigSync(transport=transport),
        SandboxEndpoint(endpoint="sandbox.internal:18080"),
    )

    state = adapter.get()
    assert state.revision == 7

    adapter.delete()
    assert [request.method for request in transport.requests] == ["GET", "DELETE"]

    with pytest.raises(SandboxApiException) as exc_info:
        adapter.get_credential("missing")
    assert exc_info.value.status_code == 404


@pytest.mark.asyncio
@pytest.mark.parametrize("body_digest", [None, "sha256"], ids=["omitted", "sha256"])
async def test_async_credential_vault_exchange_round_trip(
    body_digest: Literal["sha256"] | None,
) -> None:
    expected_auth = {"credential": "spi-signer"}
    if body_digest is not None:
        expected_auth["bodyDigest"] = body_digest
    transport = _CredentialVaultAsyncTransport(
        vault_state={
            "revision": 1,
            "credentials": [
                {"name": "spi-signer", "sourceType": "exchange", "revision": 1}
            ],
            "bindings": [
                {
                    "name": "internal-api",
                    "revision": 1,
                    "auth": expected_auth,
                    "match": {"hosts": ["*.internal.example.com"]},
                }
            ],
        }
    )
    adapter = EgressAdapter(
        ConnectionConfig(transport=transport),
        SandboxEndpoint(endpoint="sandbox.internal:18080"),
    )

    state = await adapter.create(
        credentials=[
            {
                "name": "spi-signer",
                "source": {"type": "exchange", "endpoint": "unix:///run/spi/spi.sock"},
            }
        ],
        bindings=[
            {
                "name": "internal-api",
                "match": {"hosts": ["*.internal.example.com"]},
                "auth": expected_auth.copy(),
            }
        ],
    )

    post_body = json.loads(transport.requests[0].content)
    assert post_body["credentials"][0] == {
        "name": "spi-signer",
        "source": {"type": "exchange", "endpoint": "unix:///run/spi/spi.sock"},
    }
    assert post_body["bindings"][0]["auth"] == expected_auth

    assert state.credentials[0].source_type == "exchange"
    read_state = await adapter.get()
    assert [request.method for request in transport.requests] == ["POST", "GET"]
    for result in (state, read_state):
        typeless = result.bindings[0].auth
        assert typeless is not None
        assert typeless.body_digest == body_digest
        assert typeless.model_dump(by_alias=True, exclude_none=True) == expected_auth


@pytest.mark.parametrize(
    "auth",
    [
        {"credential": "spi-signer", "bodyDigest": "sha512"},
        {"type": "bearer", "credential": "token", "bodyDigest": "sha256"},
    ],
    ids=["unsupported-digest", "static-auth"],
)
def test_credential_auth_rejects_unsupported_body_digest(auth: dict[str, str]) -> None:
    with pytest.raises(ValueError, match=r"bodyDigest|body_digest"):
        CredentialAuth.model_validate(auth)


_SENTINEL_SECRET = "super-secret-value"

_MALFORMED_VAULT_RESPONSES = [
    pytest.param(200, b"not-json", ValueError, "invalid JSON", id="invalid-json"),
    pytest.param(200, b"\xff\xfe", ValueError, "invalid JSON", id="invalid-utf8"),
    pytest.param(
        200,
        b"[" * 5000 + b"]" * 5000,
        RecursionError,
        "invalid JSON",
        id="deeply-nested-json",
    ),
    pytest.param(200, b"", type(None), "empty response", id="empty-200"),
    pytest.param(204, b"", type(None), "empty response", id="no-content-204"),
    pytest.param(
        200,
        f'{{"secret": "{_SENTINEL_SECRET}"}}'.encode(),
        ValidationError,
        "unexpected response shape",
        id="unexpected-object",
    ),
    pytest.param(
        200, b"null", ValidationError, "unexpected response shape", id="json-null"
    ),
    pytest.param(
        200, b"[]", ValidationError, "unexpected response shape", id="json-array"
    ),
]


class _StaticAsyncTransport(httpx.AsyncBaseTransport):
    def __init__(self, status_code: int, body: bytes, request_id: str) -> None:
        self.status_code = status_code
        self.body = body
        self.request_id = request_id
        self.requests: list[httpx.Request] = []

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        return httpx.Response(
            self.status_code,
            content=self.body,
            headers={"X-Request-ID": self.request_id},
            request=request,
        )


class _StaticSyncTransport(httpx.BaseTransport):
    def __init__(self, status_code: int, body: bytes, request_id: str) -> None:
        self.status_code = status_code
        self.body = body
        self.request_id = request_id
        self.requests: list[httpx.Request] = []

    def handle_request(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        return httpx.Response(
            self.status_code,
            content=self.body,
            headers={"X-Request-ID": self.request_id},
            request=request,
        )


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("status_code", "body", "cause_type", "expected_message"),
    _MALFORMED_VAULT_RESPONSES,
)
async def test_async_egress_malformed_vault_response_maps_to_api_exception(
    caplog: pytest.LogCaptureFixture,
    status_code: int,
    body: bytes,
    cause_type: type[BaseException],
    expected_message: str,
) -> None:
    transport = _StaticAsyncTransport(status_code, body, "req-async-vault")
    adapter = EgressAdapter(
        ConnectionConfig(transport=transport),
        SandboxEndpoint(endpoint="sandbox.internal:18080"),
    )
    try:
        with caplog.at_level(logging.DEBUG):
            with pytest.raises(SandboxApiException) as exc_info:
                await adapter.get()
    finally:
        await adapter.aclose()

    exc = exc_info.value
    assert exc.status_code == status_code
    assert exc.request_id == "req-async-vault"
    assert exc.error.code == SandboxError.UNEXPECTED_RESPONSE
    assert exc.response_body == body
    assert expected_message in str(exc)
    assert _SENTINEL_SECRET not in str(exc)
    assert _SENTINEL_SECRET not in caplog.text
    if cause_type is type(None):
        assert exc.__cause__ is None
    else:
        assert isinstance(exc.__cause__, cause_type)


@pytest.mark.parametrize(
    ("status_code", "body", "cause_type", "expected_message"),
    _MALFORMED_VAULT_RESPONSES,
)
def test_sync_egress_malformed_vault_response_maps_to_api_exception(
    caplog: pytest.LogCaptureFixture,
    status_code: int,
    body: bytes,
    cause_type: type[BaseException],
    expected_message: str,
) -> None:
    transport = _StaticSyncTransport(status_code, body, "req-sync-vault")
    adapter = EgressAdapterSync(
        ConnectionConfigSync(transport=transport),
        SandboxEndpoint(endpoint="sandbox.internal:18080"),
    )
    try:
        with caplog.at_level(logging.DEBUG):
            with pytest.raises(SandboxApiException) as exc_info:
                adapter.get()
    finally:
        adapter.close()

    exc = exc_info.value
    assert exc.status_code == status_code
    assert exc.request_id == "req-sync-vault"
    assert exc.error.code == SandboxError.UNEXPECTED_RESPONSE
    assert exc.response_body == body
    assert expected_message in str(exc)
    assert _SENTINEL_SECRET not in str(exc)
    assert _SENTINEL_SECRET not in caplog.text
    if cause_type is type(None):
        assert exc.__cause__ is None
    else:
        assert isinstance(exc.__cause__, cause_type)


@pytest.mark.asyncio
async def test_async_egress_all_vault_read_write_methods_map_bad_responses() -> None:
    transport = _StaticAsyncTransport(200, b"not-json", "req-all-async")
    adapter = EgressAdapter(
        ConnectionConfig(transport=transport),
        SandboxEndpoint(endpoint="sandbox.internal:18080"),
    )
    try:
        calls = [
            lambda: adapter.create(credentials=[], bindings=[]),
            lambda: adapter.get(),
            lambda: adapter.patch(expected_revision=1),
            lambda: adapter.list_credentials(),
            lambda: adapter.get_credential("tok"),
            lambda: adapter.list_bindings(),
            lambda: adapter.get_binding("bind"),
        ]
        for call in calls:
            with pytest.raises(SandboxApiException) as exc_info:
                await call()
            assert exc_info.value.status_code == 200
            assert exc_info.value.request_id == "req-all-async"
            assert exc_info.value.error.code == SandboxError.UNEXPECTED_RESPONSE
    finally:
        await adapter.aclose()


def test_sync_egress_all_vault_read_write_methods_map_bad_responses() -> None:
    transport = _StaticSyncTransport(200, b"not-json", "req-all-sync")
    adapter = EgressAdapterSync(
        ConnectionConfigSync(transport=transport),
        SandboxEndpoint(endpoint="sandbox.internal:18080"),
    )
    try:
        calls = [
            lambda: adapter.create(credentials=[], bindings=[]),
            lambda: adapter.get(),
            lambda: adapter.patch(expected_revision=1),
            lambda: adapter.list_credentials(),
            lambda: adapter.get_credential("tok"),
            lambda: adapter.list_bindings(),
            lambda: adapter.get_binding("bind"),
        ]
        for call in calls:
            with pytest.raises(SandboxApiException) as exc_info:
                call()
            assert exc_info.value.status_code == 200
            assert exc_info.value.request_id == "req-all-sync"
            assert exc_info.value.error.code == SandboxError.UNEXPECTED_RESPONSE
    finally:
        adapter.close()


@pytest.mark.asyncio
@pytest.mark.parametrize("status_code", [200, 204])
async def test_async_egress_delete_allows_empty_2xx(status_code: int) -> None:
    transport = _StaticAsyncTransport(status_code, b"", "req-del")
    adapter = EgressAdapter(
        ConnectionConfig(transport=transport),
        SandboxEndpoint(endpoint="sandbox.internal:18080"),
    )
    try:
        await adapter.delete()
    finally:
        await adapter.aclose()
    assert len(transport.requests) == 1
    assert transport.requests[0].method == "DELETE"


@pytest.mark.parametrize("status_code", [200, 204])
def test_sync_egress_delete_allows_empty_2xx(status_code: int) -> None:
    transport = _StaticSyncTransport(status_code, b"", "req-del")
    adapter = EgressAdapterSync(
        ConnectionConfigSync(transport=transport),
        SandboxEndpoint(endpoint="sandbox.internal:18080"),
    )
    try:
        adapter.delete()
    finally:
        adapter.close()
    assert len(transport.requests) == 1
    assert transport.requests[0].method == "DELETE"


@pytest.mark.asyncio
async def test_egress_invalid_input_still_raises_invalid_argument_without_request() -> None:
    async_transport = _StaticAsyncTransport(200, b"{}", "req-unused")
    async_adapter = EgressAdapter(
        ConnectionConfig(transport=async_transport),
        SandboxEndpoint(endpoint="sandbox.internal:18080"),
    )
    try:
        with pytest.raises(InvalidArgumentException):
            await async_adapter.create(
                credentials=[{"name": "   ", "source": {"value": "secret"}}],
                bindings=[],
            )
    finally:
        await async_adapter.aclose()
    assert async_transport.requests == []

    sync_transport = _StaticSyncTransport(200, b"{}", "req-unused")
    sync_adapter = EgressAdapterSync(
        ConnectionConfigSync(transport=sync_transport),
        SandboxEndpoint(endpoint="sandbox.internal:18080"),
    )
    try:
        with pytest.raises(InvalidArgumentException):
            sync_adapter.patch(
                credentials={"add": [{"name": "tok", "source": {"value": ""}}]}
            )
    finally:
        sync_adapter.close()
    assert sync_transport.requests == []
