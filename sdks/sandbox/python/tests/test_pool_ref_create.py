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
import json
from datetime import timedelta

import httpx
import pytest

from opensandbox import Sandbox, SandboxSync
from opensandbox.config import ConnectionConfig, ConnectionConfigSync
from opensandbox.exceptions import InvalidArgumentException, SandboxInternalException

# Older servers omit entrypoint when the pool supplies the workload command.
LEGACY_CREATED = {"id": "allocated-id", "status": {"state": "Running"}, "createdAt": "2026-01-01T00:00:00Z"}


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
@pytest.mark.parametrize(("pool_ref", "options", "expected"), [
    ("python-pool", {}, {}),
    ("python-pool", {"snapshot_id": " "}, {}),
    (
        "*",
        {"entrypoint": ["sleep", "30"], "resource": {"cpu": "2"}},
        {"entrypoint": ["sleep", "30"], "resourceLimits": {"cpu": "2"}},
    ),
    (
        "python-pool",
        {"image": "python:3.11"},
        {
            "image": {"uri": "python:3.11"},
            "entrypoint": ["tail", "-f", "/dev/null"],
            "resourceLimits": {"cpu": "1", "memory": "2Gi"},
        },
    ),
], ids=["pool-only", "blank-snapshot", "explicit-fields", "image-with-pool"])
async def test_create_and_destroy_pooled_sandbox(sync, pool_ref, options, expected):
    calls = []

    def handle(request):
        calls.append(request)
        if request.method == "POST":
            payload = LEGACY_CREATED.copy()
            if "entrypoint" in expected:
                payload["entrypoint"] = expected["entrypoint"]
            return httpx.Response(202, json=payload)
        if request.method == "DELETE":
            return httpx.Response(204)
        return httpx.Response(200, json={"endpoint": "localhost:44772"})

    config = ConnectionConfigSync if sync else ConnectionConfig
    kwargs = dict(
        extensions={"poolRef": pool_ref},
        skip_health_check=True,
        connection_config=config(transport=httpx.MockTransport(handle), disable_metrics=True),
        **options,
    )
    if sync:
        sandbox = SandboxSync.create(**kwargs)
        sandbox.destroy()
    else:
        sandbox = await Sandbox.create(**kwargs)
        await sandbox.destroy()

    assert sandbox.id == "allocated-id"
    assert [(r.method, r.url.path) for r in calls if r.method != "GET"] == [
        ("POST", "/v1/sandboxes"),
        ("DELETE", "/v1/sandboxes/allocated-id"),
    ]
    assert json.loads(calls[0].content) == {
        "extensions": {"poolRef": pool_ref}, "timeout": 600, "secureAccess": False, **expected,
    }


@pytest.mark.parametrize(("create", "options", "missing"), [
    (SandboxSync.create, {"image": "python:3.11"}, "entrypoint"),
    (
        SandboxSync.create_from_template,
        {"template_id": "tpl", "extensions": {"poolRef": "pool"}, "timeout": timedelta(minutes=1)},
        "entrypoint",
    ),
    (SandboxSync.create, {"extensions": {"poolRef": "pool"}}, "id"),
], ids=["image", "template-with-pool", "pool-missing-id"])
def test_malformed_create_response(create, options, missing):
    payload = {**LEGACY_CREATED, "entrypoint": []}
    del payload[missing]

    def handle(request):
        if request.method != "POST":
            pytest.fail("Malformed create response reached endpoint lookup")
        return httpx.Response(202, json=payload)

    config = ConnectionConfigSync(transport=httpx.MockTransport(handle), disable_metrics=True)
    with pytest.raises(SandboxInternalException, match=missing):
        create(connection_config=config, **options)


@pytest.mark.asyncio
@pytest.mark.parametrize("options", [
    {},
    {"extensions": {"poolRef": " "}},
    {"snapshot_id": "snap", "extensions": {"poolRef": "pool"}},
    {"image": "python:3.11", "snapshot_id": "snap"},
], ids=["no-source", "blank-pool", "snapshot-with-pool", "image-and-snapshot"])
async def test_invalid_startup_sources(options):
    transport = httpx.MockTransport(lambda _: pytest.fail("Invalid arguments reached the transport"))
    with pytest.raises(InvalidArgumentException):
        await Sandbox.create(connection_config=ConnectionConfig(transport=transport, disable_metrics=True), **options)
    with pytest.raises(InvalidArgumentException):
        SandboxSync.create(connection_config=ConnectionConfigSync(transport=transport, disable_metrics=True), **options)
