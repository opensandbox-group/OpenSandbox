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
from opensandbox_server.services.flux.flux_sandbox_provider import (
    FluxSandboxProvider,
    _join_host_port,
    _parse_portmap,
    _strip_port,
)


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


# ======================================================================
# _parse_portmap / _strip_port / _join_host_port helpers
# (E2B hostport network mode, requirement 4)
# ======================================================================
class TestParsePortmap:
    def test_json_style_string(self) -> None:
        assert _parse_portmap("8080:20123,9090:45678") == {
            "8080": 20123,
            "9090": 45678,
        }

    def test_spaces_tolerated(self) -> None:
        assert _parse_portmap(" 8080:20123 , 9090:45678 ") == {"8080": 20123, "9090": 45678}

    def test_malformed_entries_skipped(self) -> None:
        assert _parse_portmap("8080:20123,bad,9090:x,:123,abc:") == {"8080": 20123}

    def test_empty_and_none(self) -> None:
        assert _parse_portmap("") == {}
        assert _parse_portmap(None) == {}
        # Non-string input (e.g. a dict from a different status shape) is
        # ignored rather than raising.
        assert _parse_portmap({"8080": 20123}) == {}


class TestStripPort:
    def test_ipv4_with_port(self) -> None:
        assert _strip_port("10.0.0.1:8080") == "10.0.0.1"

    def test_ipv4_without_port(self) -> None:
        assert _strip_port("10.0.0.1") == "10.0.0.1"

    def test_bare_ipv6_kept(self) -> None:
        assert _strip_port("fd00::1") == "fd00::1"

    def test_bracketed_ipv6(self) -> None:
        assert _strip_port("[fd00::1]:8080") == "[fd00::1]"


class TestJoinHostPort:
    def test_ipv4(self) -> None:
        assert _join_host_port("10.0.0.1", 20123) == "10.0.0.1:20123"

    def test_ipv6_bracketed(self) -> None:
        assert _join_host_port("fd00::1", 20123) == "[fd00::1]:20123"


# ======================================================================
# get_endpoint_info — portmap (hostport) branch vs CNI branch
# ======================================================================
def _workload_with_status(status_fields: dict) -> dict:
    return {
        "metadata": {"name": "sb-ep", "creationTimestamp": None, "labels": {}, "annotations": {}},
        "spec": {
            "template": {
                "spec": {"containers": [{"name": "sandbox", "image": "", "command": []}], "nodeSelector": {}}
            },
            "expires_at": None,
        },
        "status": status_fields,
    }


class TestGetEndpointInfoPortmap:
    """E2B hostport mode: status.portmap present."""

    def _provider(self) -> FluxSandboxProvider:
        provider = _make_provider()
        # No gateway ingress configured: exercise the direct-endpoint path.
        provider.ingress_config = None
        return provider

    def test_mapped_port_returns_node_ip_host_port(self) -> None:
        wl = _workload_with_status({
            "phase": "Running",
            "endpoints": [{"port": 49983, "endpoint": "172.16.5.23", "protocol": "", "headers": {}}],
            "service_fqdn": "sb-ep.default.svc",
            "portmap": "8080:20123,9090:45678",
        })
        ep = self._provider().get_endpoint_info(wl, 8080, "sb-ep")
        assert ep is not None
        assert ep.endpoint == "172.16.5.23:20123"

    def test_mapped_port_accepts_legacy_address_port(self) -> None:
        # Older schedulers serialized endpoints as address:port; the address
        # must still be extracted cleanly.
        wl = _workload_with_status({
            "phase": "Running",
            "endpoints": [{"port": 49983, "endpoint": "172.16.5.23:49983", "protocol": "", "headers": {}}],
            "portmap": "8080:20123",
        })
        ep = self._provider().get_endpoint_info(wl, 8080, "sb-ep")
        assert ep is not None
        assert ep.endpoint == "172.16.5.23:20123"

    def test_unmapped_port_keeps_requested_port(self) -> None:
        # Requirement 4.6: a port without an expose-ports mapping is addressed
        # at its original (requested) port.
        wl = _workload_with_status({
            "phase": "Running",
            "endpoints": [{"port": 49983, "endpoint": "172.16.5.23", "protocol": "", "headers": {}}],
            "portmap": "8080:20123",
        })
        ep = self._provider().get_endpoint_info(wl, 3000, "sb-ep")
        assert ep is not None
        assert ep.endpoint == "172.16.5.23:3000"

    def test_no_service_fqdn_fallback_in_hostport_mode(self) -> None:
        # In hostport mode service_fqdn/agent-pod endpoints are not valid
        # access paths: without an address the port alone is returned.
        wl = _workload_with_status({
            "phase": "Running",
            "endpoints": [],
            "service_fqdn": "sb-ep.default.svc",
            "portmap": "8080:20123",
        })
        ep = self._provider().get_endpoint_info(wl, 8080, "sb-ep")
        assert ep is not None
        assert ep.endpoint == "20123"

    def test_empty_portmap_falls_through_to_cni(self) -> None:
        # An empty portmap means CNI mode even if the key exists.
        wl = _workload_with_status({
            "phase": "Running",
            "endpoints": [{"port": 8080, "endpoint": "10.244.0.5:8080", "protocol": "", "headers": {}}],
            "portmap": "",
        })
        ep = self._provider().get_endpoint_info(wl, 8080, "sb-ep")
        assert ep is not None
        assert ep.endpoint == "10.244.0.5:8080"


class TestGetEndpointInfoCNI:
    """CNI mode: no status.portmap."""

    def _provider(self) -> FluxSandboxProvider:
        provider = _make_provider()
        provider.ingress_config = None
        return provider

    def test_bare_address_joins_requested_port(self) -> None:
        # Endpoints carry bare addresses (no port); the requested port is
        # joined to the address.
        wl = _workload_with_status({
            "phase": "Running",
            "endpoints": [{"port": 44772, "endpoint": "agent-svc-0", "protocol": "", "headers": {}}],
        })
        ep = self._provider().get_endpoint_info(wl, 8080, "sb-ep")
        assert ep is not None
        assert ep.endpoint == "agent-svc-0:8080"

    def test_legacy_address_port_strips_endpoint_port(self) -> None:
        # Legacy address:port entries must not inherit the endpoint port.
        wl = _workload_with_status({
            "phase": "Running",
            "endpoints": [{"port": 8080, "endpoint": "10.244.0.5:8080", "protocol": "", "headers": {}}],
        })
        ep = self._provider().get_endpoint_info(wl, 3000, "sb-ep")
        assert ep is not None
        assert ep.endpoint == "10.244.0.5:3000"

    def test_fallback_rewrites_port_to_requested(self) -> None:
        # Multiple endpoints: the first available address is reused, but the
        # port must be the requested one (not inherited from the endpoint).
        wl = _workload_with_status({
            "phase": "Running",
            "endpoints": [
                {"port": 8080, "endpoint": "10.244.0.5:8080", "protocol": "", "headers": {}},
                {"port": 9000, "endpoint": "10.244.0.5:9000", "protocol": "", "headers": {}},
            ],
        })
        ep = self._provider().get_endpoint_info(wl, 3000, "sb-ep")
        assert ep is not None
        assert ep.endpoint == "10.244.0.5:3000"

    def test_service_fqdn_fallback(self) -> None:
        wl = _workload_with_status({
            "phase": "Running",
            "endpoints": [],
            "service_fqdn": "sb-ep.default.svc:31234",
        })
        ep = self._provider().get_endpoint_info(wl, 8080, "sb-ep")
        assert ep is not None
        assert ep.endpoint == "sb-ep.default.svc:8080"

    def test_no_endpoints_returns_none(self) -> None:
        wl = _workload_with_status({"phase": "Running", "endpoints": []})
        assert self._provider().get_endpoint_info(wl, 8080, "sb-ep") is None
