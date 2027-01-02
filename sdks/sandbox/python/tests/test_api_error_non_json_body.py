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
"""Error responses from a gateway or proxy keep their status code.

They can carry an HTML, plain-text or empty body, or a status code that
``http.HTTPStatus`` does not define.
"""

import runpy
from http import HTTPStatus
from pathlib import Path

import httpx
import pytest

from opensandbox.adapters.command_adapter import CommandsAdapter
from opensandbox.adapters.sandboxes_adapter import SandboxesAdapter
from opensandbox.api.execd import Client
from opensandbox.api.execd.api.health import ping
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.sandboxes import SandboxEndpoint
from opensandbox.sync.adapters.command_adapter import CommandsAdapterSync
from opensandbox.sync.adapters.sandboxes_adapter import SandboxesAdapterSync

NON_JSON_BODIES = [b"", b"<html><body>Not Found</body></html>", b'"not an object"']


def _transport(status: int, body: bytes) -> httpx.MockTransport:
    return httpx.MockTransport(lambda _: httpx.Response(status, content=body))


@pytest.mark.parametrize("body", NON_JSON_BODIES)
@pytest.mark.asyncio
async def test_async_execd_error_keeps_status(body: bytes) -> None:
    adapter = CommandsAdapter(
        ConnectionConfig(transport=_transport(404, body)),
        SandboxEndpoint(endpoint="localhost:44772"),
    )
    with pytest.raises(SandboxApiException) as exc_info:
        await adapter.get_command_status("cmd-1")
    assert exc_info.value.status_code == 404


@pytest.mark.parametrize("body", NON_JSON_BODIES)
def test_sync_execd_error_keeps_status(body: bytes) -> None:
    adapter = CommandsAdapterSync(
        ConnectionConfigSync(transport=_transport(404, body)),
        SandboxEndpoint(endpoint="localhost:44772"),
    )
    with pytest.raises(SandboxApiException) as exc_info:
        adapter.get_command_status("cmd-1")
    assert exc_info.value.status_code == 404


@pytest.mark.parametrize("body", NON_JSON_BODIES)
@pytest.mark.asyncio
async def test_async_lifecycle_error_keeps_status(body: bytes) -> None:
    adapter = SandboxesAdapter(ConnectionConfig(transport=_transport(500, body)))
    with pytest.raises(SandboxApiException) as exc_info:
        await adapter.get_sandbox_info("sbx-1")
    assert exc_info.value.status_code == 500


@pytest.mark.parametrize("body", NON_JSON_BODIES)
def test_sync_lifecycle_error_keeps_status(body: bytes) -> None:
    adapter = SandboxesAdapterSync(ConnectionConfigSync(transport=_transport(500, body)))
    with pytest.raises(SandboxApiException) as exc_info:
        adapter.get_sandbox_info("sbx-1")
    assert exc_info.value.status_code == 500


@pytest.mark.asyncio
async def test_async_nonstandard_status_is_an_api_error() -> None:
    config = ConnectionConfig(transport=_transport(524, b"origin timed out"))
    commands = CommandsAdapter(config, SandboxEndpoint(endpoint="localhost:44772"))
    sandboxes = SandboxesAdapter(config)
    for call in (
        commands.get_command_status("cmd-1"),
        sandboxes.get_sandbox_info("sbx-1"),
    ):
        with pytest.raises(SandboxApiException) as exc_info:
            await call
        assert exc_info.value.status_code == 524
        assert "origin timed out" in str(exc_info.value)


def test_sync_nonstandard_status_is_an_api_error() -> None:
    config = ConnectionConfigSync(transport=_transport(524, b"origin timed out"))
    commands = CommandsAdapterSync(config, SandboxEndpoint(endpoint="localhost:44772"))
    sandboxes = SandboxesAdapterSync(config)
    for call in (
        lambda: commands.get_command_status("cmd-1"),
        lambda: sandboxes.get_sandbox_info("sbx-1"),
    ):
        with pytest.raises(SandboxApiException) as exc_info:
            call()
        assert exc_info.value.status_code == 524
        assert "origin timed out" in str(exc_info.value)


@pytest.mark.asyncio
async def test_async_error_response_body_is_still_parsed() -> None:
    body = b'{"code": "SANDBOX_NOT_FOUND", "message": "sandbox sbx-1 not found"}'
    adapter = SandboxesAdapter(ConnectionConfig(transport=_transport(404, body)))
    with pytest.raises(SandboxApiException) as exc_info:
        await adapter.get_sandbox_info("sbx-1")
    assert exc_info.value.status_code == 404
    assert "sandbox sbx-1 not found" in str(exc_info.value)


def test_generation_leaves_unparsable_error_bodies_unparsed(tmp_path: Path) -> None:
    script = Path(__file__).resolve().parents[1] / "scripts/generate_api.py"
    post_process = runpy.run_path(str(script))["tolerate_unparsable_error_bodies"]
    operation = tmp_path / "api/sandboxes/get_sandbox.py"
    operation.parent.mkdir(parents=True)
    operation.write_text(
        "def _parse_response(*, client, response):\n"
        "    if response.status_code == 200:\n"
        "        response_200 = Sandbox.from_dict(response.json())\n"
        "\n"
        "        return response_200\n"
        "\n"
        "    if response.status_code == 404:\n"
        "        response_404 = ErrorResponse.from_dict(response.json())\n"
        "\n"
        "        return response_404\n",
        encoding="utf-8",
    )

    post_process(tmp_path)
    first_pass = operation.read_text(encoding="utf-8")
    assert "        response_200 = Sandbox.from_dict(response.json())\n" in first_pass
    assert (
        "        try:\n"
        "            response_404 = ErrorResponse.from_dict(response.json())\n"
        "        except (ValueError, TypeError, KeyError):\n"
        "            return None\n"
    ) in first_pass

    post_process(tmp_path)
    assert operation.read_text(encoding="utf-8") == first_pass


def test_generated_response_keeps_http_status_for_known_codes() -> None:
    client = Client(
        base_url="http://localhost",
        httpx_args={"transport": _transport(200, b"")},
    )
    response = ping.sync_detailed(client=client)
    assert response.status_code is HTTPStatus.OK


def test_generation_keeps_nonstandard_status_codes(tmp_path: Path) -> None:
    script = Path(__file__).resolve().parents[1] / "scripts/generate_api.py"
    post_process = runpy.run_path(str(script))["keep_nonstandard_status_codes"]
    operation = tmp_path / "get_sandbox.py"
    operation.write_text(
        "from http import HTTPStatus\n"
        "from typing import Any\n"
        "\n"
        "def _build_response(*, client, response):\n"
        "    return Response(\n"
        "        status_code=HTTPStatus(response.status_code),\n"
        "    )\n",
        encoding="utf-8",
    )
    types = tmp_path / "types.py"
    types.write_text(
        "from http import HTTPStatus\n"
        "\n"
        "from attrs import define\n"
        "\n"
        "\n"
        "@define\n"
        "class Response:\n"
        "    status_code: HTTPStatus\n",
        encoding="utf-8",
    )

    post_process(tmp_path)

    assert operation.read_text(encoding="utf-8") == (
        "from typing import Any\n"
        "\n"
        "def _build_response(*, client, response):\n"
        "    return Response(\n"
        "        status_code=response.status_code,\n"
        "    )\n"
    )
    first_pass = types.read_text(encoding="utf-8")
    response_type = runpy.run_path(str(types))["Response"]
    assert response_type(status_code=404).status_code is HTTPStatus.NOT_FOUND
    assert response_type(status_code=524).status_code == 524

    post_process(tmp_path)
    assert types.read_text(encoding="utf-8") == first_pass
