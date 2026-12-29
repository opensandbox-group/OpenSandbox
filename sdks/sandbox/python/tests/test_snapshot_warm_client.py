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

"""Exercise generated warm clients through the real httpx transport boundary."""

import json

import httpx
import pytest

from opensandbox.api.lifecycle.api.snapshots import (
    get_snapshots_snapshot_id_warm as get_warm,
)
from opensandbox.api.lifecycle.api.snapshots import (
    post_snapshots_snapshot_id_warm as post_warm,
)
from opensandbox.api.lifecycle.client import Client
from opensandbox.api.lifecycle.models.snapshot_warm_response import SnapshotWarmResponse
from opensandbox.api.lifecycle.models.warm_snapshot_request import WarmSnapshotRequest


@pytest.mark.parametrize("method", ["post", "get"])
def test_generated_warm_client_preserves_wire_contract(method):
    def handler(request):
        assert request.url.path == "/v1/snapshots/snapshot-id/warm"
        assert request.headers["OPEN-SANDBOX-API-KEY"] == "unit-test-key"
        assert request.method == method.upper()
        if method == "post":
            assert json.loads(request.content) == {"targetNodes": ["node-221"]}
        return httpx.Response(
            202 if method == "post" else 200,
            json={
                "mappings": [
                    {
                        "nodeName": "node-221",
                        "state": "Pending",
                        "sizeBytes": 0,
                        "cleanupPending": False,
                    }
                ]
            },
        )

    with httpx.Client(
        base_url="http://unit.test/v1",
        headers={"OPEN-SANDBOX-API-KEY": "unit-test-key"},
        transport=httpx.MockTransport(handler),
    ) as transport:
        client = Client(base_url="http://unit.test/v1").set_httpx_client(transport)
        if method == "post":
            response = post_warm.sync_detailed(
                "snapshot-id",
                client=client,
                body=WarmSnapshotRequest(target_nodes=["node-221"]),
            )
        else:
            response = get_warm.sync_detailed("snapshot-id", client=client)
        assert response.status_code == (202 if method == "post" else 200)
        assert isinstance(response.parsed, SnapshotWarmResponse)
        assert response.parsed.mappings[0].node_name == "node-221"
        assert response.parsed.mappings[0].size_bytes == 0


@pytest.mark.asyncio
async def test_generated_async_warm_decodes_current_ready():
    def handler(request):
        assert request.url.path == "/v1/snapshots/snapshot-id/warm"
        return httpx.Response(
            200,
            json={
                "mappings": [
                    {
                        "nodeName": "node-221",
                        "state": "Ready",
                        "sizeBytes": 5000000000,
                        "cleanupPending": False,
                    }
                ]
            },
        )

    async with httpx.AsyncClient(
        base_url="http://unit.test/v1", transport=httpx.MockTransport(handler)
    ) as transport:
        client = Client(base_url="http://unit.test/v1").set_async_httpx_client(
            transport
        )
        response = await get_warm.asyncio_detailed("snapshot-id", client=client)
        assert isinstance(response.parsed, SnapshotWarmResponse)
        assert response.parsed.mappings[0].state.value == "Ready"
        assert response.parsed.mappings[0].size_bytes == 5000000000
