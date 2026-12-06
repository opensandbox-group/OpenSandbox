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
"""Tests for pre-warmed Kubernetes resource pool management in async and sync SDKs."""

from __future__ import annotations

import json
from typing import Any

import httpx
import pytest
from pydantic import ValidationError

from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import InvalidArgumentException, SandboxApiException
from opensandbox.manager import SandboxManager
from opensandbox.models.pools import (
    CreatePoolRequest,
    PoolCapacitySpec,
    UpdatePoolRequest,
)
from opensandbox.sync.manager import SandboxManagerSync


def _pool_json(
    name: str = "py-pool",
    *,
    buffer_min: int = 1,
    buffer_max: int = 3,
    pool_min: int = 0,
    pool_max: int = 10,
    with_status: bool = True,
) -> dict[str, Any]:
    data: dict[str, Any] = {
        "name": name,
        "capacitySpec": {
            "bufferMax": buffer_max,
            "bufferMin": buffer_min,
            "poolMax": pool_max,
            "poolMin": pool_min,
        },
        "createdAt": "2026-01-02T03:04:05Z",
    }
    if with_status:
        data["status"] = {
            "total": 2,
            "allocated": 1,
            "available": 1,
            "revision": "rev-1",
        }
    return data


def test_pool_request_validation() -> None:
    with pytest.raises(ValidationError, match="bufferMin must not exceed"):
        CreatePoolRequest(
            name="py-pool",
            template={"spec": {}},
            capacitySpec=PoolCapacitySpec(
                bufferMax=1, bufferMin=3, poolMax=5, poolMin=0
            ),
        )

    with pytest.raises(ValidationError, match="bufferMin must not exceed"):
        UpdatePoolRequest(
            capacitySpec=PoolCapacitySpec(
                bufferMax=1, bufferMin=2, poolMax=5, poolMin=0
            )
        )

    # Response model allows arbitrary observed pool state from kubectl-applied CRs.
    spec = PoolCapacitySpec(bufferMax=1, bufferMin=3, poolMax=5, poolMin=0)
    assert spec.buffer_min == 3


def test_sync_pool_crud_and_error_mapping() -> None:
    calls: list[tuple[str, str, dict[str, Any] | None]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        raw_path = request.url.raw_path.decode("ascii")
        body = (
            json.loads(request.content.decode("utf-8"))
            if request.content
            else None
        )
        calls.append((request.method, raw_path, body))

        if request.method == "POST" and raw_path == "/v1/pools":
            assert body is not None
            return httpx.Response(201, json=_pool_json(body["name"]))
        if request.method == "GET" and raw_path == "/v1/pools":
            return httpx.Response(
                200,
                json={
                    "items": [
                        _pool_json("py-pool"),
                        _pool_json("bare-pool", with_status=False),
                    ]
                },
            )
        if request.method == "GET" and raw_path == "/v1/pools/pool%3Av1":
            return httpx.Response(200, json=_pool_json("pool:v1"))
        if request.method == "PUT" and raw_path == "/v1/pools/py-pool":
            return httpx.Response(
                200, json=_pool_json("py-pool", buffer_min=2, buffer_max=6)
            )
        if request.method == "DELETE" and raw_path == "/v1/pools/py-pool":
            return httpx.Response(204)
        return httpx.Response(
            404, json={"code": "KUBERNETES::POOL_NOT_FOUND", "message": "not found"}
        )

    cfg = ConnectionConfigSync(
        api_key="test-key",
        domain="sandbox.local:8080",
        protocol="http",
        transport=httpx.MockTransport(handler),
    )
    with SandboxManagerSync.create(connection_config=cfg) as mgr:
        created = mgr.create_pool(
            CreatePoolRequest(
                name="py-pool",
                template={"spec": {"containers": [{"name": "c", "image": "python:3.12"}]}},
                capacitySpec=PoolCapacitySpec(
                    bufferMax=3, bufferMin=1, poolMax=10, poolMin=0
                ),
            )
        )
        assert created.name == "py-pool"
        assert created.status is not None and created.status.available == 1

        listed = mgr.list_pools()
        assert [p.name for p in listed.items] == ["py-pool", "bare-pool"]
        assert listed.items[1].status is None

        fetched = mgr.get_pool("pool:v1")
        assert fetched.name == "pool:v1"

        updated = mgr.update_pool(
            "py-pool",
            UpdatePoolRequest(
                capacitySpec=PoolCapacitySpec(
                    bufferMax=6, bufferMin=2, poolMax=10, poolMin=0
                )
            ),
        )
        assert updated.capacity_spec.buffer_max == 6

        mgr.delete_pool("py-pool")

        with pytest.raises(SandboxApiException) as exc_info:
            mgr.get_pool("missing-pool")
        assert exc_info.value.status_code == 404

        for bad_name in ("", "  ", "../escape", "a/b", "bad name"):
            with pytest.raises(InvalidArgumentException):
                mgr.get_pool(bad_name)

    assert [c[:2] for c in calls[:5]] == [
        ("POST", "/v1/pools"),
        ("GET", "/v1/pools"),
        ("GET", "/v1/pools/pool%3Av1"),
        ("PUT", "/v1/pools/py-pool"),
        ("DELETE", "/v1/pools/py-pool"),
    ]


@pytest.mark.asyncio
async def test_async_pool_crud() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        raw_path = request.url.raw_path.decode("ascii")
        if request.method == "POST" and raw_path == "/v1/pools":
            body = json.loads(request.content.decode("utf-8"))
            return httpx.Response(201, json=_pool_json(body["name"]))
        if request.method == "GET" and raw_path == "/v1/pools":
            return httpx.Response(200, json={"items": [_pool_json("async-pool")]})
        if request.method == "GET" and raw_path == "/v1/pools/async-pool":
            return httpx.Response(200, json=_pool_json("async-pool"))
        if request.method == "PUT" and raw_path == "/v1/pools/async-pool":
            return httpx.Response(
                200, json=_pool_json("async-pool", buffer_min=2, buffer_max=5)
            )
        if request.method == "DELETE" and raw_path == "/v1/pools/async-pool":
            return httpx.Response(204)
        return httpx.Response(500, json={"code": "ERR", "message": "unexpected"})

    cfg = ConnectionConfig(
        api_key="test-key",
        domain="sandbox.local:8080",
        protocol="http",
        transport=httpx.MockTransport(handler),
    )
    async with await SandboxManager.create(connection_config=cfg) as mgr:
        created = await mgr.create_pool(
            CreatePoolRequest(
                name="async-pool",
                template={"spec": {"containers": [{"name": "c", "image": "python:3.12"}]}},
                capacitySpec=PoolCapacitySpec(
                    bufferMax=3, bufferMin=1, poolMax=10, poolMin=0
                ),
            )
        )
        assert created.name == "async-pool"

        listed = await mgr.list_pools()
        assert len(listed.items) == 1

        got = await mgr.get_pool("async-pool")
        assert got.capacity_spec.pool_max == 10

        upd = await mgr.update_pool(
            "async-pool",
            UpdatePoolRequest(
                capacitySpec=PoolCapacitySpec(
                    bufferMax=5, bufferMin=2, poolMax=10, poolMin=0
                )
            ),
        )
        assert upd.capacity_spec.buffer_max == 5

        await mgr.delete_pool("async-pool")

        with pytest.raises(InvalidArgumentException):
            await mgr.delete_pool("a/b")
