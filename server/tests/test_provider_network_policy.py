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

"""Tests for provider-managed egress network policy SPI and routing."""

from __future__ import annotations

import asyncio
from contextlib import contextmanager
from datetime import datetime, timezone
from typing import Any, Dict, List, Optional
from unittest.mock import patch

import pytest
from fastapi import HTTPException
from fastapi.testclient import TestClient

from opensandbox_server.api import lifecycle
from opensandbox_server.api.schema import (
    CreateSandboxRequest,
    CredentialProxyConfig,
    Endpoint,
    ImageSpec,
    NetworkPolicy,
    NetworkRule,
    ResourceLimits,
)
from opensandbox_server.config import (
    AppConfig,
    EGRESS_MODE_FORWARD,
    EgressConfig,
    EgressUpstreamProxyConfig,
    KubernetesRuntimeConfig,
    RuntimeConfig,
)
from opensandbox_server.services.constants import (
    SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY,
    SANDBOX_TENANT_LABEL,
    SandboxErrorCodes,
)
from opensandbox_server.services.k8s.kubernetes_service import KubernetesSandboxService
from opensandbox_server.services.k8s.workload_provider import WorkloadProvider
from opensandbox_server.tenants.context import get_current_tenant, set_current_tenant
from opensandbox_server.tenants.models import TenantEntry


@contextmanager
def _tenant_scope(name: str, namespace: str):
    prev = get_current_tenant()
    set_current_tenant(TenantEntry(name=name, namespace=namespace))
    try:
        yield
    finally:
        set_current_tenant(prev)


class _ProviderManagedEgressStub(WorkloadProvider):
    def __init__(self) -> None:
        self.created_calls: list[dict[str, Any]] = []
        self.workloads: dict[str, dict[str, Any]] = {}
        self.policy: dict[str, Any] = {
            "status": "ok",
            "mode": "deny",
            "policy": {"defaultAction": "deny", "egress": []},
        }
        self.calls: list[tuple[str, str, str, Any]] = []

    def manages_network_policy(self) -> bool:
        return True

    def create_workload(
        self,
        sandbox_id: str,
        namespace: str,
        image_spec: Optional[ImageSpec],
        entrypoint: Optional[List[str]],
        env: Dict[str, str],
        resource_limits: Dict[str, str],
        labels: Dict[str, str],
        expires_at: Optional[datetime],
        execd_image: str,
        extensions: Optional[Dict[str, str]] = None,
        egress_settings=None,
        volumes=None,
        platform=None,
        annotations: Optional[Dict[str, str]] = None,
        resource_requests: Optional[Dict[str, str]] = None,
        egress_signing_private_pem: Optional[str] = None,
        network_policy: Optional[NetworkPolicy] = None,
    ) -> Dict[str, Any]:
        self.created_calls.append(
            {
                "sandbox_id": sandbox_id,
                "namespace": namespace,
                "egress_settings": egress_settings,
                "annotations": annotations,
                "network_policy": network_policy,
            }
        )
        obj = {
            "metadata": {
                "name": sandbox_id,
                "uid": "uid-1",
                "namespace": namespace,
                "labels": dict(labels),
                "annotations": dict(annotations or {}),
            },
            "spec": {},
        }
        self.workloads[sandbox_id] = obj
        return {"name": sandbox_id, "uid": "uid-1"}

    def get_workload(
        self,
        sandbox_id: str,
        namespace: str,
        *,
        allow_informer_start: bool = True,
    ) -> Optional[Any]:
        return self.workloads.get(sandbox_id)

    def delete_workload(self, sandbox_id: str, namespace: str) -> None:
        self.workloads.pop(sandbox_id, None)

    def list_workloads(self, namespace: str, label_selector: str) -> List[Any]:
        return list(self.workloads.values())

    def update_expiration(self, sandbox_id: str, namespace: str, expires_at: datetime) -> None:
        return None

    def get_expiration(self, workload: Any) -> Optional[datetime]:
        return None

    def get_status(self, workload: Any) -> Dict[str, Any]:
        return {
            "state": "Running",
            "reason": "Running",
            "message": "ready",
            "last_transition_at": datetime.now(timezone.utc),
        }

    def get_endpoint_info(self, workload: Any, port: int, sandbox_id: str) -> Optional[Endpoint]:
        return Endpoint(endpoint=f"10.0.0.1:{port}")

    def get_network_policy(self, sandbox_id: str, namespace: str) -> Dict[str, Any]:
        self.calls.append(("get", sandbox_id, namespace, None))
        return self.policy

    def replace_network_policy(
        self, sandbox_id: str, namespace: str, policy: NetworkPolicy
    ) -> Dict[str, Any]:
        self.calls.append(("replace", sandbox_id, namespace, policy))
        self.policy = {
            "status": "ok",
            "policy": policy.model_dump(by_alias=True, exclude_none=True),
        }
        return self.policy

    def patch_network_policy(
        self, sandbox_id: str, namespace: str, rules: List[NetworkRule]
    ) -> Dict[str, Any]:
        self.calls.append(("patch", sandbox_id, namespace, rules))
        return self.policy

    def delete_network_policy_rules(
        self, sandbox_id: str, namespace: str, targets: List[str]
    ) -> Dict[str, Any]:
        self.calls.append(("delete", sandbox_id, namespace, targets))
        return self.policy


def _make_k8s_service(
    provider: WorkloadProvider,
    *,
    egress: Optional[EgressConfig] = None,
) -> KubernetesSandboxService:
    app_config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="opensandbox/execd:test"),
        kubernetes=KubernetesRuntimeConfig(namespace="ns-default"),
        egress=egress,
    )
    with (
        patch("opensandbox_server.services.k8s.kubernetes_service.K8sClient"),
        patch(
            "opensandbox_server.services.k8s.kubernetes_service.create_workload_provider",
            return_value=provider,
        ),
    ):
        return KubernetesSandboxService(app_config)


def test_create_sandbox_skips_egress_sidecar_when_provider_manages_policy() -> None:
    provider = _ProviderManagedEgressStub()
    service = _make_k8s_service(provider, egress=None)
    policy = NetworkPolicy(
        defaultAction="deny",
        egress=[NetworkRule(action="allow", target="api.example.com")],
    )
    request = CreateSandboxRequest(
        image=ImageSpec(uri="python:3.11"),
        entrypoint=["sleep", "60"],
        timeout=300,
        resourceLimits=ResourceLimits(root={"cpu": "500m", "memory": "512Mi"}),
        networkPolicy=policy,
    )

    response = asyncio.run(service.create_sandbox(request))

    assert response.id in provider.workloads
    call = provider.created_calls[0]
    assert call["egress_settings"] is None
    assert call["network_policy"] == policy
    assert SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY not in (call["annotations"] or {})


def test_create_sandbox_rejects_sidecar_only_options_for_provider_managed_policy() -> None:
    provider = _ProviderManagedEgressStub()
    service = _make_k8s_service(provider)
    policy = NetworkPolicy(defaultAction="deny", egress=[])

    cred_request = CreateSandboxRequest(
        image=ImageSpec(uri="python:3.11"),
        entrypoint=["sleep", "60"],
        timeout=300,
        resourceLimits=ResourceLimits(root={"cpu": "500m", "memory": "512Mi"}),
        networkPolicy=policy,
        credentialProxy=CredentialProxyConfig(enabled=True),
    )
    with pytest.raises(HTTPException) as exc_info:
        asyncio.run(service.create_sandbox(cred_request))
    assert exc_info.value.status_code == 400
    assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER

    forward_service = _make_k8s_service(
        provider,
        egress=EgressConfig(
            mode=EGRESS_MODE_FORWARD,
            image="opensandbox/egress:test",
            upstream_proxy=EgressUpstreamProxyConfig(
                url="https://gateway.example.com:3000",
                authorization="Bearer test-token",
            ),
        ),
    )
    forward_request = CreateSandboxRequest(
        image=ImageSpec(uri="python:3.11"),
        entrypoint=["sleep", "60"],
        timeout=300,
        resourceLimits=ResourceLimits(root={"cpu": "500m", "memory": "512Mi"}),
    )
    with pytest.raises(HTTPException) as fwd_exc:
        asyncio.run(forward_service.create_sandbox(forward_request))
    assert fwd_exc.value.status_code == 400
    assert fwd_exc.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER


def test_networkpolicy_routes_delegate_to_provider_and_enforce_tenant_ownership(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    provider = _ProviderManagedEgressStub()
    service = _make_k8s_service(provider)
    provider.workloads["sbx-1"] = {
        "metadata": {
            "name": "sbx-1",
            "namespace": "ns-default",
            "labels": {SANDBOX_TENANT_LABEL: "tenant-a"},
        }
    }
    monkeypatch.setattr(lifecycle, "sandbox_service", service)

    get_resp = client.get("/v1/sandboxes/sbx-1/networkpolicy", headers=auth_headers)
    assert get_resp.status_code == 200
    assert get_resp.json()["mode"] == "deny"

    put_resp = client.put(
        "/v1/sandboxes/sbx-1/networkpolicy",
        headers=auth_headers,
        json={"defaultAction": "deny", "egress": [{"action": "allow", "target": "pypi.org"}]},
    )
    assert put_resp.status_code == 200

    patch_resp = client.patch(
        "/v1/sandboxes/sbx-1/networkpolicy",
        headers=auth_headers,
        json=[{"action": "deny", "target": "evil.example"}],
    )
    assert patch_resp.status_code == 200

    del_resp = client.request(
        "DELETE",
        "/v1/sandboxes/sbx-1/networkpolicy",
        headers=auth_headers,
        json=["pypi.org"],
    )
    assert del_resp.status_code == 200

    assert [c[0] for c in provider.calls] == ["get", "replace", "patch", "delete"]

    with _tenant_scope("tenant-a", "ns-default"):
        assert service.get_network_policy("sbx-1")["policy"]["defaultAction"] == "deny"

    with _tenant_scope("tenant-b", "ns-default"):
        with pytest.raises(HTTPException) as forbidden_exc:
            service.get_network_policy("sbx-1")
        assert forbidden_exc.value.status_code == 404


def test_credential_vault_returns_501_for_provider_managed_egress_without_sidecar(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    provider = _ProviderManagedEgressStub()
    service = _make_k8s_service(provider)
    monkeypatch.setattr(lifecycle, "sandbox_service", service)

    resp = client.get("/v1/sandboxes/sbx-1/credential-vault", headers=auth_headers)
    assert resp.status_code == 501
    assert resp.json()["code"] == SandboxErrorCodes.API_NOT_SUPPORTED
