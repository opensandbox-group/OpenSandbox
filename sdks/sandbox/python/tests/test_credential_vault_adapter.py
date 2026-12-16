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
from typing import Literal

import httpx
import pytest

from opensandbox.adapters.egress_adapter import EgressAdapter
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.sandboxes import (
    CredentialAuth,
    CredentialRequestHeaderSelector,
    SandboxEndpoint,
)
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
                            "match": {
                                "hosts": ["code.example.com"],
                                "requestHeaders": [{"name": "X-Tenant"}],
                            },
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
                "match": {
                    "hosts": ["code.example.com"],
                    "requestHeaders": [{"name": "X-Tenant", "value": "selector-private-marker"}],
                },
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
    assert state.bindings[0].match is not None
    assert state.bindings[0].match.request_headers is not None
    assert state.bindings[0].match.request_headers[0].value is None

    post_body = json.loads(transport.requests[0].content)
    assert post_body["credentials"][0]["source"] == {
        "type": "inline",
        "value": "secret-token",
    }
    assert post_body["bindings"][0]["auth"]["type"] == "apiKey"
    selector_payload = post_body["bindings"][0]["match"]["requestHeaders"]
    assert selector_payload == [
        {"name": "X-Tenant", "value": "selector-private-marker"}
    ]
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


def test_request_header_selector_repr_hides_value() -> None:
    selector = CredentialRequestHeaderSelector(
        name="X-Tenant", value="selector-private-marker"
    )
    assert "selector-private-marker" not in repr(selector)
    assert selector.model_dump(by_alias=True, exclude_none=True) == {
        "name": "X-Tenant",
        "value": "selector-private-marker",
    }


def test_generated_api_models_decode_sanitized_selector_metadata() -> None:
    from opensandbox.api.egress.models.credential_binding_metadata import (
        CredentialBindingMetadata as EgressCredentialBindingMetadata,
    )
    from opensandbox.api.egress.models.credential_request_header_selector import (
        CredentialRequestHeaderSelector as EgressSelector,
    )
    from opensandbox.api.lifecycle.models.credential_binding_metadata import (
        CredentialBindingMetadata as LifecycleCredentialBindingMetadata,
    )
    from opensandbox.api.lifecycle.models.credential_request_header_selector import (
        CredentialRequestHeaderSelector as LifecycleSelector,
    )

    sanitized = {
        "name": "api",
        "revision": 3,
        "match": {
            "hosts": ["api.example.com"],
            "requestHeaders": [{"name": "X-Tenant"}],
        },
        "auth": {"type": "bearer"},
    }
    for model in (EgressCredentialBindingMetadata, LifecycleCredentialBindingMetadata):
        decoded = model.from_dict(sanitized)
        assert decoded.match.request_headers[0].name == "X-Tenant"
        assert "value" not in decoded.to_dict()["match"]["requestHeaders"][0]

    for selector_cls in (EgressSelector, LifecycleSelector):
        selector = selector_cls.from_dict({"name": "X-Tenant", "value": "tenant-a"})
        assert selector.to_dict() == {"name": "X-Tenant", "value": "tenant-a"}
        with pytest.raises(KeyError):
            selector_cls.from_dict({"name": "X-Tenant"})
