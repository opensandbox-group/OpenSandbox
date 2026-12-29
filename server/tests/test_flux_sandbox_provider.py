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


# ---------------------------------------------------------------------------
# Endpoint construction (Kata proxyRouted vs runc)
# ---------------------------------------------------------------------------
def test_get_endpoint_info_kata_proxy_routed() -> None:
    provider = _make_provider()
    workload = {
        "status": {
            "endpoints": [{"port": 44772, "endpoint": "sandbox-agent-pod-ssg-0"}],
            "service_fqdn": "",
            "extra": {"proxyRouted": True},
        }
    }

    ep = provider.get_endpoint_info(workload, 8080, "sb-kata-1")

    assert ep is not None
    assert ep.endpoint == "sandbox-agent-pod-ssg-0:44772/sandboxes/sb-kata-1/8080"


def test_get_endpoint_info_kata_strips_existing_port_and_falls_back_to_fqdn() -> None:
    provider = _make_provider()
    workload = {
        "status": {
            "endpoints": [],
            "service_fqdn": "pod-0.ns.svc:5758",
            "extra": {"proxyRouted": True},
        }
    }

    ep = provider.get_endpoint_info(workload, 3000, "sb-2")

    assert ep is not None
    assert ep.endpoint == "pod-0.ns.svc:44772/sandboxes/sb-2/3000"


def test_get_endpoint_info_runc_unchanged() -> None:
    provider = _make_provider()
    workload = {
        "status": {
            "endpoints": [{"port": 44772, "endpoint": "pod-0"}],
            "service_fqdn": "pod-0:5758",
            "extra": {},
        }
    }

    ep = provider.get_endpoint_info(workload, 8080, "sb-runc")

    assert ep is not None
    assert ep.endpoint == "pod-0"


def test_proto_sandbox_to_dict_carries_status_extra() -> None:
    from google.protobuf import struct_pb2

    from opensandbox_server.services.flux.flux_sandbox_provider import _proto_sandbox_to_dict
    from opensandbox_server.services.flux import fluxsandbox_pb2

    sb = fluxsandbox_pb2.Sandbox(
        metadata=fluxsandbox_pb2.SandboxMetadata(name="sb-3"),
        status=fluxsandbox_pb2.SandboxStatus(
            phase="Running",
            endpoints=[fluxsandbox_pb2.EndpointInfo(port=44772, endpoint="pod-0")],
        ),
    )
    extra = struct_pb2.Struct()
    extra.update({"proxyRouted": True, "networkInfo": {"internalIP": "10.0.1.2"}})
    sb.status.extra.CopyFrom(extra)

    workload = _proto_sandbox_to_dict(sb)

    assert workload["status"]["extra"]["proxyRouted"] is True
    assert workload["status"]["extra"]["networkInfo"]["internalIP"] == "10.0.1.2"


def test_get_endpoint_info_kata_ipv6_base_strips_port() -> None:
    provider = _make_provider()
    workload = {
        "status": {
            "endpoints": [{"endpoint": "[fd00::1]:5758"}],
            "service_fqdn": "",
            "extra": {"proxyRouted": True},
        }
    }

    ep = provider.get_endpoint_info(workload, 8080, "sb-kata-6")

    assert ep is not None
    assert ep.endpoint == "[fd00::1]:44772/sandboxes/sb-kata-6/8080"
