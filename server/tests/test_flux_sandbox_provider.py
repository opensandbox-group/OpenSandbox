# Copyright 2026 Alibaba Group Holding Ltd.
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

from unittest.mock import AsyncMock, MagicMock

import grpc
import pytest

from opensandbox_server.config import FluxSandboxRuntimeConfig
from opensandbox_server.services.flux.flux_sandbox_provider import FluxSandboxProvider


def _make_provider() -> FluxSandboxProvider:
    cfg = FluxSandboxRuntimeConfig(endpoint="localhost:9091", timeout_seconds=5.0)
    app_config = MagicMock()
    app_config.flux_sandbox = cfg
    app_config.ingress = None
    return FluxSandboxProvider(k8s_client=MagicMock(), app_config=app_config)


def _aio_rpc_error(code: grpc.StatusCode, details: str) -> grpc.aio.AioRpcError:
    return grpc.aio.AioRpcError(
        code=code,
        initial_metadata=grpc.aio.Metadata(),
        trailing_metadata=grpc.aio.Metadata(),
        details=details,
    )


@pytest.mark.asyncio
async def test_pause_sandbox_success() -> None:
    provider = _make_provider()
    mock_stub = MagicMock()
    mock_stub.PauseSandbox = AsyncMock(return_value=MagicMock())
    provider._stub = mock_stub

    await provider.pause_sandbox("sb-1", "default")

    mock_stub.PauseSandbox.assert_called_once()


@pytest.mark.asyncio
async def test_pause_sandbox_not_found() -> None:
    provider = _make_provider()
    mock_stub = MagicMock()
    mock_stub.PauseSandbox = AsyncMock(
        side_effect=_aio_rpc_error(grpc.StatusCode.NOT_FOUND, "not found")
    )
    provider._stub = mock_stub

    with pytest.raises(ValueError, match="not found"):
        await provider.pause_sandbox("sb-404", "default")


@pytest.mark.asyncio
async def test_pause_sandbox_internal_error() -> None:
    provider = _make_provider()
    mock_stub = MagicMock()
    mock_stub.PauseSandbox = AsyncMock(
        side_effect=_aio_rpc_error(grpc.StatusCode.INTERNAL, "internal error")
    )
    provider._stub = mock_stub

    with pytest.raises(RuntimeError, match="internal error"):
        await provider.pause_sandbox("sb-1", "default")


@pytest.mark.asyncio
async def test_resume_sandbox_success() -> None:
    provider = _make_provider()
    mock_stub = MagicMock()
    mock_stub.ResumeSandbox = AsyncMock(return_value=MagicMock())
    provider._stub = mock_stub

    await provider.resume_sandbox("sb-1", "default")

    mock_stub.ResumeSandbox.assert_called_once()


@pytest.mark.asyncio
async def test_resume_sandbox_not_found() -> None:
    provider = _make_provider()
    mock_stub = MagicMock()
    mock_stub.ResumeSandbox = AsyncMock(
        side_effect=_aio_rpc_error(grpc.StatusCode.NOT_FOUND, "not found")
    )
    provider._stub = mock_stub

    with pytest.raises(ValueError, match="not found"):
        await provider.resume_sandbox("sb-404", "default")


@pytest.mark.asyncio
async def test_resume_sandbox_internal_error() -> None:
    provider = _make_provider()
    mock_stub = MagicMock()
    mock_stub.ResumeSandbox = AsyncMock(
        side_effect=_aio_rpc_error(grpc.StatusCode.INTERNAL, "internal error")
    )
    provider._stub = mock_stub

    with pytest.raises(RuntimeError, match="internal error"):
        await provider.resume_sandbox("sb-1", "default")
