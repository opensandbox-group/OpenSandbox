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

"""Create-time backend routing for the composite sandbox service."""

from __future__ import annotations

import asyncio

from opensandbox_server.api.schema import CreateSandboxRequest, ImageSpec, ResourceLimits
from opensandbox_server.services.composite_service import CompositeSandboxService


class _RecordingBackend:
    def __init__(self, name: str) -> None:
        self.name = name
        self.requests: list[CreateSandboxRequest] = []

    async def create_sandbox(self, request: CreateSandboxRequest) -> object:
        self.requests.append(request)
        return f"created-by-{self.name}"


def _create(*, snapshot_id: str | None = None, template_id: str | None = None) -> CreateSandboxRequest:
    if template_id is not None:
        # Template mode rejects every workload-shaping field by schema.
        return CreateSandboxRequest.model_construct(
            template_id=template_id,
            timeout=3600,
        )
    return CreateSandboxRequest.model_construct(
        image=None if snapshot_id else ImageSpec(uri="registry.example.com/app:1"),
        snapshot_id=snapshot_id,
        timeout=3600,
        entrypoint=None if snapshot_id else ["tail", "-f", "/dev/null"],
        resource_limits=ResourceLimits(root={"cpu": "500m", "memory": "512Mi"}),
    )


def _run(composite: CompositeSandboxService, request: CreateSandboxRequest) -> object:
    return asyncio.run(composite.create_sandbox(request))


def test_snapshot_restore_from_fsb_backend_routes_to_fsb() -> None:
    kubernetes = _RecordingBackend("kubernetes")
    fsb = _RecordingBackend("fsb")
    composite = CompositeSandboxService(kubernetes=kubernetes, fsb=fsb)  # type: ignore[arg-type]
    request = _create(snapshot_id="snap-1")
    request._resolved_snapshot_backend = "fsb"

    result = _run(composite, request)

    assert result == "created-by-fsb"
    assert fsb.requests and kubernetes.requests == []


def test_snapshot_restore_from_default_backend_stays_with_pod_backend() -> None:
    kubernetes = _RecordingBackend("kubernetes")
    fsb = _RecordingBackend("fsb")
    composite = CompositeSandboxService(kubernetes=kubernetes, fsb=fsb)  # type: ignore[arg-type]
    request = _create(snapshot_id="snap-2")
    request._resolved_snapshot_backend = None

    result = _run(composite, request)

    assert result == "created-by-kubernetes"
    assert kubernetes.requests and fsb.requests == []


def test_unresolved_snapshot_id_stays_with_pod_backend() -> None:
    kubernetes = _RecordingBackend("kubernetes")
    fsb = _RecordingBackend("fsb")
    composite = CompositeSandboxService(kubernetes=kubernetes, fsb=fsb)  # type: ignore[arg-type]
    request = _create(snapshot_id="snap-3")

    result = _run(composite, request)

    assert result == "created-by-kubernetes"
    assert kubernetes.requests and fsb.requests == []


def test_template_id_still_routes_to_fsb() -> None:
    kubernetes = _RecordingBackend("kubernetes")
    fsb = _RecordingBackend("fsb")
    composite = CompositeSandboxService(kubernetes=kubernetes, fsb=fsb)  # type: ignore[arg-type]

    result = _run(composite, _create(template_id="tpl-1"))

    assert result == "created-by-fsb"
    assert fsb.requests and kubernetes.requests == []


def test_list_sandboxes_passes_metadata_filter_to_kubernetes_backend() -> None:
    from unittest.mock import Mock
    from opensandbox_server.api.schema import (
        ListSandboxesRequest,
        PaginationRequest,
        SandboxFilter,
    )

    kubernetes = Mock()
    kubernetes.list_sandbox_objects.return_value = []
    fsb = Mock()
    fsb.list_sandbox_objects.return_value = []
    composite = CompositeSandboxService(kubernetes=kubernetes, fsb=fsb)

    request = ListSandboxesRequest(
        filter=SandboxFilter(metadata={"team": "infra"}),
        pagination=PaginationRequest(page=1, page_size=10),
    )
    composite.list_sandboxes(request)

    kubernetes.list_sandbox_objects.assert_called_once_with(metadata={"team": "infra"})
    fsb.list_sandbox_objects.assert_called_once_with()


def test_aclose_closes_fsb_async_channel_and_kubernetes() -> None:
    from unittest.mock import AsyncMock, Mock

    from opensandbox_server.config import AppConfig, KubernetesRuntimeConfig, RuntimeConfig
    from opensandbox_server.services.fast_sandbox.fastpath_client import FastPathClient
    from opensandbox_server.services.fast_sandbox.service import FastSandboxService

    async def run() -> None:
        fastpath = FastPathClient(endpoint="127.0.0.1:9090", auth_enabled=False)
        fake_channel = Mock()
        fake_channel.close = AsyncMock()
        state = fastpath._get_aio_state()
        assert state is not None
        state.channel = fake_channel
        state.stub = Mock()

        config = AppConfig(
            runtime=RuntimeConfig(type="kubernetes", execd_image="opensandbox/execd:test"),
            kubernetes=KubernetesRuntimeConfig(namespace="ns-1"),
        )
        fsb = FastSandboxService(config, fastpath_client=fastpath)
        kubernetes = Mock()
        composite = CompositeSandboxService(kubernetes=kubernetes, fsb=fsb)

        await composite.aclose()

        fake_channel.close.assert_awaited_once()
        assert state.channel is None
        kubernetes.close.assert_called_once_with()

    asyncio.run(run())


def test_composite_delegates_control_plane_network_policy_by_sandbox_id() -> None:
    from unittest.mock import Mock
    from opensandbox_server.api.schema import NetworkPolicy, NetworkRule

    kubernetes = Mock()
    kubernetes.uses_control_plane_egress_routing.return_value = True
    kubernetes.get_network_policy.return_value = {"status": "ok", "mode": "k8s"}
    fsb = Mock()
    fsb.uses_control_plane_egress_routing.return_value = True
    fsb.get_network_policy.return_value = {"status": "ok", "mode": "fsb"}
    composite = CompositeSandboxService(kubernetes=kubernetes, fsb=fsb)

    assert composite.uses_control_plane_egress_routing("sbx-1") is True
    assert composite.get_network_policy("sbx-1") == {"status": "ok", "mode": "k8s"}
    kubernetes.get_network_policy.assert_called_once_with("sbx-1")
    fsb.get_network_policy.assert_not_called()

    policy = NetworkPolicy(defaultAction="deny", egress=[])
    rules = [NetworkRule(action="allow", target="example.com")]
    composite.replace_network_policy("sbx-1", policy)
    composite.patch_network_policy("sbx-1", rules)
    composite.delete_network_policy_rules("sbx-1", ["example.com"])
    kubernetes.replace_network_policy.assert_called_once_with("sbx-1", policy)
    kubernetes.patch_network_policy.assert_called_once_with("sbx-1", rules)
    kubernetes.delete_network_policy_rules.assert_called_once_with("sbx-1", ["example.com"])

    assert composite.get_network_policy("fsb-1") == {"status": "ok", "mode": "fsb"}
    fsb.get_network_policy.assert_called_once_with("fsb-1")

