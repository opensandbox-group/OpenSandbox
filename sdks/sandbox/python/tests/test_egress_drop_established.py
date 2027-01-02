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

import re
from collections.abc import Callable

import httpx
import pytest

from opensandbox.adapters.egress_adapter import EgressAdapter
from opensandbox.adapters.network_policy_adapter import NetworkPolicyAdapter
from opensandbox.config import ConnectionConfig, ConnectionConfigSync
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.sandboxes import NetworkRule, SandboxEndpoint
from opensandbox.sync.adapters.egress_adapter import EgressAdapterSync
from opensandbox.sync.adapters.network_policy_adapter import (
    NetworkPolicyAdapterSync,
)

_Handler = Callable[[httpx.Request], httpx.Response]

_RULES = [NetworkRule(action="deny", target="example.org")]
_TARGETS = ["example.org"]
_ENDPOINT = SandboxEndpoint(endpoint="sandbox.example.com:18080")
_SIDECAR_PATH = "/policy"
_SERVER_PATH = "/v1/sandboxes/sbx-1/networkpolicy"


class _Recorder:
    """Accepts every policy change and keeps the requests it saw."""

    def __init__(self) -> None:
        self.requests: list[httpx.Request] = []

    def __call__(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        return httpx.Response(200, json={"status": "ok"})

    def sent(self) -> list[tuple[str, str, str | None]]:
        return [
            (r.method, r.url.path, r.url.params.get("dropEstablished"))
            for r in self.requests
        ]


def _async_adapter(
    kind: str, handler: _Handler
) -> EgressAdapter | NetworkPolicyAdapter:
    config = ConnectionConfig(
        domain="example.com:8080", transport=httpx.MockTransport(handler)
    )
    if kind == "sidecar":
        return EgressAdapter(config, _ENDPOINT)
    return NetworkPolicyAdapter(config, "sbx-1")


def _sync_adapter(
    kind: str, handler: _Handler
) -> EgressAdapterSync | NetworkPolicyAdapterSync:
    config = ConnectionConfigSync(
        domain="example.com:8080", transport=httpx.MockTransport(handler)
    )
    if kind == "sidecar":
        return EgressAdapterSync(config, _ENDPOINT)
    return NetworkPolicyAdapterSync(config, "sbx-1")


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("kind", "path"), [("sidecar", _SIDECAR_PATH), ("server", _SERVER_PATH)]
)
async def test_drop_established_is_sent_on_patch_and_delete(
    kind: str, path: str
) -> None:
    recorder = _Recorder()
    adapter = _async_adapter(kind, recorder)

    await adapter.patch_rules(_RULES, drop_established=True)
    await adapter.delete_rules(_TARGETS, drop_established=True)

    assert recorder.sent() == [("PATCH", path, "true"), ("DELETE", path, "true")]


@pytest.mark.parametrize(
    ("kind", "path"), [("sidecar", _SIDECAR_PATH), ("server", _SERVER_PATH)]
)
def test_sync_drop_established_is_sent_on_patch_and_delete(
    kind: str, path: str
) -> None:
    recorder = _Recorder()
    adapter = _sync_adapter(kind, recorder)

    adapter.patch_rules(_RULES, drop_established=True)
    adapter.delete_rules(_TARGETS, drop_established=True)

    assert recorder.sent() == [("PATCH", path, "true"), ("DELETE", path, "true")]


# The server route leaves the parameter out when it is off. For the sidecar an
# explicit false means the same.
@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("kind", "off"), [("sidecar", {None, "false"}), ("server", {None})]
)
async def test_drop_established_is_off_by_default(
    kind: str, off: set[str | None]
) -> None:
    recorder = _Recorder()
    adapter = _async_adapter(kind, recorder)

    await adapter.patch_rules(_RULES)
    await adapter.delete_rules(_TARGETS)

    assert len(recorder.requests) == 2
    assert {value for _, _, value in recorder.sent()} <= off


@pytest.mark.parametrize(
    ("kind", "off"), [("sidecar", {None, "false"}), ("server", {None})]
)
def test_sync_drop_established_is_off_by_default(
    kind: str, off: set[str | None]
) -> None:
    recorder = _Recorder()
    adapter = _sync_adapter(kind, recorder)

    adapter.patch_rules(_RULES)
    adapter.delete_rules(_TARGETS)

    assert len(recorder.requests) == 2
    assert {value for _, _, value in recorder.sent()} <= off


@pytest.mark.asyncio
@pytest.mark.parametrize("kind", ["sidecar", "server"])
async def test_unsupported_drop_established_raises_501(kind: str) -> None:
    message = "dropEstablished requires dns+nft enforcement"
    adapter = _async_adapter(kind, lambda _: httpx.Response(501, text=message))

    for change in (
        adapter.patch_rules(_RULES, drop_established=True),
        adapter.delete_rules(_TARGETS, drop_established=True),
    ):
        with pytest.raises(SandboxApiException, match=re.escape(message)) as raised:
            await change
        assert raised.value.status_code == 501
