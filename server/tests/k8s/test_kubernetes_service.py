# Copyright 2025 The OpenSandbox Authors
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

import asyncio
import copy
import json
import logging
import threading
import time
import anyio
import pytest
from collections.abc import Iterator
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing, contextmanager
from contextvars import Context
from types import SimpleNamespace
from datetime import datetime, timedelta, timezone
from typing import Literal, cast
from unittest.mock import MagicMock, patch
from fastapi import HTTPException
from fastapi.testclient import TestClient
from kubernetes.client import ApiException
from pydantic import SecretStr

from opensandbox_server.services.k8s import kubernetes_service as kubernetes_service_module
from opensandbox_server.services.k8s.kubernetes_service import KubernetesSandboxService
from opensandbox_server.services.k8s.agent_sandbox_provider import AgentSandboxProvider
from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider
from opensandbox_server.services.k8s.informer import WorkloadInformer
from opensandbox_server.api import lifecycle
from opensandbox_server.services.constants import (
    EXECD_ACCESS_TOKEN_ENV,
    OPEN_SANDBOX_EGRESS_AUTH_HEADER,
    OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER,
    OPEN_SANDBOX_SECURE_ACCESS_HEADER,
    SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY,
    SANDBOX_SECURE_ACCESS_ANNOTATION_KEY,
    SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY,
    SANDBOX_ID_LABEL,
    SANDBOX_MANAGED_PVCS_ANNOTATION,
    SANDBOX_MANAGED_VOLUMES_LABEL,
    SANDBOX_MANUAL_CLEANUP_LABEL,
    SANDBOX_TENANT_LABEL,
    SandboxErrorCodes,
)
from opensandbox_server.services.k8s.pvc_inventory import ManagedPvc
from opensandbox_server.api.schema import (
    CredentialProxyConfig,
    IdlePolicy,
    ImageAuth,
    ListSandboxesRequest,
    NetworkPolicy,
    PaginationRequest,
    PlatformSpec,
    SandboxFilter,
    SandboxLifecycle,
)
from opensandbox_server.config import (
    AppConfig,
    EGRESS_MODE_DNS,
    EGRESS_MODE_DNS_NFT,
    EgressConfig,
    EgressUpstreamProxyConfig,
    GatewayConfig,
    GatewayRouteModeConfig,
    IngressConfig,
    RuntimeConfig,
    SecureAccessConfig,
    SecureAccessKey,
)
from opensandbox_server.api.schema import Endpoint

class TestKubernetesSandboxServiceInit:
    
    def test_init_with_valid_config_succeeds(self, k8s_app_config):
        with patch('opensandbox_server.services.k8s.kubernetes_service.K8sClient') as mock_k8s_client, \
             patch('opensandbox_server.services.k8s.kubernetes_service.create_workload_provider') as mock_create_provider:
            
            mock_provider = MagicMock()
            mock_create_provider.return_value = mock_provider
            
            service = KubernetesSandboxService(k8s_app_config)
            
            assert service.namespace == k8s_app_config.kubernetes.namespace
            assert service.execd_image == k8s_app_config.runtime.execd_image
            mock_k8s_client.assert_called_once_with(k8s_app_config.kubernetes)
            mock_create_provider.assert_called_once()
    
    def test_init_without_kubernetes_config_raises_error(self, app_config_no_k8s):
        # app_config_no_k8s still has kubernetes config, just without kubeconfig
        # This will cause K8sClient initialization to fail and raise HTTPException
        with pytest.raises(HTTPException) as exc_info:
            KubernetesSandboxService(app_config_no_k8s)
        
        assert exc_info.value.status_code == 503
        assert exc_info.value.detail["code"] == SandboxErrorCodes.K8S_INITIALIZATION_ERROR
    
    def test_init_with_wrong_runtime_type_raises_error(self, app_config_docker):
        with pytest.raises(ValueError, match="requires runtime.type = 'kubernetes'"):
            KubernetesSandboxService(app_config_docker)
    
    def test_init_with_k8s_client_failure_raises_http_exception(self, k8s_app_config):
        with patch('opensandbox_server.services.k8s.kubernetes_service.K8sClient') as mock_k8s_client:
            mock_k8s_client.side_effect = Exception("Failed to load kubeconfig")
            
            with pytest.raises(HTTPException) as exc_info:
                KubernetesSandboxService(k8s_app_config)
            
            assert exc_info.value.status_code == 503
            assert "code" in exc_info.value.detail
            assert exc_info.value.detail["code"] == SandboxErrorCodes.K8S_INITIALIZATION_ERROR

class TestKubernetesSandboxServiceCreate:

    def test_credential_proxy_requires_dns_nft_mode(
        self, k8s_service, create_sandbox_request
    ):
        create_sandbox_request.network_policy = NetworkPolicy(default_action="deny", egress=[])
        create_sandbox_request.credential_proxy = CredentialProxyConfig(enabled=True)
        k8s_service.app_config.egress = EgressConfig(
            image="opensandbox/egress:v1.1.7", mode=EGRESS_MODE_DNS
        )

        with pytest.raises(HTTPException) as exc_info:
            k8s_service._ensure_network_policy_support(create_sandbox_request)

        assert exc_info.value.status_code == 400
        assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
        assert "dns+nft" in exc_info.value.detail["message"]

    @pytest.mark.asyncio
    async def test_create_sandbox_with_valid_request_succeeds(
        self, k8s_service, create_sandbox_request, mock_workload
    ):
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-sandbox-123",
            "uid": "abc-123",
        }
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Pod is running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = "10.244.0.5:8080"
        k8s_service.workload_provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)
        
        response = await k8s_service.create_sandbox(create_sandbox_request)
        
        assert response.id is not None
        assert response.status.state == "Running"
        k8s_service.workload_provider.create_workload.assert_called_once()

    @pytest.mark.asyncio
    async def test_create_sandbox_rejects_isolation_conflict_before_creating_pvc(
        self, k8s_service, create_sandbox_request, tmp_path
    ):
        template = tmp_path / "template.yaml"
        template.write_text(
            """
spec:
  template:
    spec:
      containers:
        - name: sandbox
          securityContext:
            capabilities:
              drop: [SYS_ADMIN]
"""
        )
        config = k8s_service.app_config
        config.kubernetes.batchsandbox_template_file = str(template)
        client = k8s_service.k8s_client
        client.get_pvc.return_value = None
        provider = BatchSandboxProvider(client, config)
        mock_provider = k8s_service.workload_provider
        mock_provider.validate_create_request.side_effect = provider.validate_create_request
        mock_provider.create_workload.side_effect = provider.create_workload
        request = type(create_sandbox_request).model_validate({
            **create_sandbox_request.model_dump(by_alias=True),
            "extensions": {"bootstrap.execd.isolation": "enable"},
            "volumes": [{
                "name": "data",
                "mountPath": "/data",
                "pvc": {"claimName": "new-data", "createIfNotExists": True},
            }],
        })

        with pytest.raises(HTTPException) as error:
            await k8s_service.create_sandbox(request)

        assert error.value.status_code == 400
        assert error.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
        assert "execd isolation requires SYS_ADMIN" in error.value.detail["message"]
        client.create_pvc.assert_not_called()
        client.create_custom_object.assert_not_called()

    @pytest.mark.asyncio
    @pytest.mark.parametrize("mode", ["batch", "pool", "agent"])
    @pytest.mark.parametrize("configured_path", ["/etc/opensandbox/operator.toml", None], ids=["operator", "creator"])
    async def test_create_sandbox_applies_execd_isolation_config(
        self, k8s_service, create_sandbox_request, mock_workload, mode, configured_path
    ):
        config = k8s_service.app_config
        config.runtime = RuntimeConfig.model_validate(
            {**config.runtime.model_dump(), "execd_isolation_config": configured_path}
        )
        request_path = "/etc/opensandbox/creator.toml"
        env = {"EXECD_ISOLATION_CONFIG": request_path, "LOG_LEVEL": "info"}
        if mode == "pool":
            request = create_sandbox_request.model_copy(
                update={"env": env, "extensions": {"poolRef": "test-pool"}, "image": None}
            )
        else:
            request = create_sandbox_request.model_copy(update={"env": env})

        provider_type = AgentSandboxProvider if mode == "agent" else BatchSandboxProvider
        provider = provider_type(k8s_service.k8s_client, config)
        k8s_service.k8s_client.create_custom_object.return_value = mock_workload
        mock_provider = k8s_service.workload_provider
        mock_provider.validate_create_request.side_effect = provider.validate_create_request
        mock_provider.create_workload.side_effect = provider.create_workload
        mock_provider.get_workload.return_value = mock_workload
        mock_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Pod is running",
            "last_transition_at": datetime.now(timezone.utc),
        }

        await k8s_service.create_sandbox(request)

        spec = k8s_service.k8s_client.create_custom_object.call_args.kwargs["body"]["spec"]
        if mode == "pool":
            workload_env = spec["taskTemplate"]["spec"]["process"]["env"]
        else:
            template_key = "podTemplate" if mode == "agent" else "template"
            workload_env = spec[template_key]["spec"]["containers"][0]["env"]
        assert [item["value"] for item in workload_env if item["name"] == "EXECD_ISOLATION_CONFIG"] == [
            configured_path or request_path
        ]
        assert {"name": "LOG_LEVEL", "value": "info"} in workload_env
        assert request.env == {"EXECD_ISOLATION_CONFIG": request_path, "LOG_LEVEL": "info"}

    @pytest.mark.asyncio
    async def test_create_sandbox_response_restores_extensions_from_workload(
        self, k8s_service, create_sandbox_request, mock_workload
    ):
        create_sandbox_request.extensions = {
            "opensandbox.extensions.custom-label": "中文数据",
        }
        mock_workload["metadata"]["annotations"] = {
            "opensandbox.io/extensions.custom-label": "中文数据",
        }
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-sandbox-123",
            "uid": "abc-123",
        }
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Pod is running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)

        response = await k8s_service.create_sandbox(create_sandbox_request)

        assert response.extensions == {
            "opensandbox.extensions.custom-label": "中文数据",
        }

    @pytest.mark.asyncio
    async def test_create_sandbox_response_ignores_non_dict_workload_annotations(
        self, k8s_service, create_sandbox_request
    ):
        workload = SimpleNamespace(
            metadata=SimpleNamespace(annotations=["not", "a", "mapping"]),
            spec=SimpleNamespace(),
        )
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-sandbox-123",
            "uid": "abc-123",
        }
        k8s_service.workload_provider.get_workload.return_value = workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Pod is running",
            "last_transition_at": datetime.now(timezone.utc),
        }

        response = await k8s_service.create_sandbox(create_sandbox_request)

        assert response.extensions is None

    def test_list_sandboxes_restores_extensions_from_workloads(self, k8s_service, mock_workload):
        mock_workload["metadata"]["annotations"] = {
            "opensandbox.io/extensions.custom-label": "中文数据",
        }
        k8s_service.workload_provider.list_workloads.return_value = [mock_workload]
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)

        from opensandbox_server.api.schema import PaginationRequest
        request = ListSandboxesRequest(pagination=PaginationRequest(page=1, page_size=20))
        response = k8s_service.list_sandboxes(request)

        assert response.items[0].extensions == {
            "opensandbox.extensions.custom-label": "中文数据",
        }

    @pytest.mark.asyncio
    async def test_create_sandbox_normalizes_allocated_status_to_running(
        self, k8s_service, create_sandbox_request, mock_workload
    ):
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-sandbox-123",
            "uid": "abc-123",
        }
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Allocated",
            "reason": "IP_ASSIGNED",
            "message": "Pod has IP assigned but not ready",
            "last_transition_at": datetime.now(timezone.utc),
        }

        response = await k8s_service.create_sandbox(create_sandbox_request)

        assert response.status.state == "Running"
        assert response.status.reason == "IP_ASSIGNED"
        assert response.status.message == "Pod has IP assigned and sandbox is ready for requests"

    @pytest.mark.asyncio
    async def test_create_sandbox_uses_configured_timeout_and_poll_interval(
        self, k8s_service, create_sandbox_request, mock_workload
    ):

        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-sandbox-123",
            "uid": "abc-123",
        }
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Pod is running",
            "last_transition_at": datetime.now(timezone.utc),
        }

        k8s_service.app_config.kubernetes.sandbox_create_timeout_seconds = 120
        k8s_service.app_config.kubernetes.pool_acquisition_timeout_seconds = 15
        k8s_service.app_config.kubernetes.sandbox_create_poll_interval_seconds = 0.5

        with patch.object(k8s_service, "_wait_for_sandbox_ready", wraps=k8s_service._wait_for_sandbox_ready) as mock_wait:
            await k8s_service.create_sandbox(create_sandbox_request)

        mock_wait.assert_called_once()
        _, kwargs = mock_wait.call_args
        assert kwargs["timeout_seconds"] == 120
        assert kwargs["pool_acquisition_timeout_seconds"] == 15
        assert kwargs["poll_interval_seconds"] == 0.5

    @pytest.mark.asyncio
    async def test_create_sandbox_cleans_up_workload_after_pool_capacity_timeout(
        self, k8s_service, create_sandbox_request
    ):
        create_sandbox_request.extensions = {"poolRef": "*"}
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-sandbox-123",
            "uid": "abc-123",
        }
        capacity_error = HTTPException(
            status_code=429,
            detail={
                "code": SandboxErrorCodes.K8S_POOL_CAPACITY_EXHAUSTED,
                "message": "Pool capacity remained unavailable",
            },
            headers={"Retry-After": "5"},
        )

        with patch.object(
            k8s_service,
            "_wait_for_sandbox_ready",
            side_effect=capacity_error,
        ):
            with pytest.raises(HTTPException) as exc_info:
                await k8s_service.create_sandbox(create_sandbox_request)

        assert exc_info.value is capacity_error
        k8s_service.workload_provider.delete_workload.assert_called_once()

    @pytest.mark.asyncio
    async def test_create_sandbox_fails_fast_when_deleted_before_first_read(
        self, k8s_service, create_sandbox_request
    ):
        # DELETE or TTL removal lands between create_workload returning and
        # the wait loop's first GET: every read is a 404.
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-sandbox-123",
            "uid": "abc-123",
        }
        k8s_service.workload_provider.get_workload.return_value = None
        k8s_service.app_config.kubernetes.sandbox_create_timeout_seconds = 600
        k8s_service.app_config.kubernetes.sandbox_create_poll_interval_seconds = 1

        with _fake_wait_clock(k8s_service), pytest.raises(HTTPException) as exc_info:
            await k8s_service.create_sandbox(create_sandbox_request)

        assert exc_info.value.status_code == 409
        detail = cast(dict[str, str], exc_info.value.detail)
        assert "deleted before it was ready" in detail["message"]
        assert k8s_service.workload_provider.get_workload.call_count == 1

    @pytest.mark.asyncio
    async def test_create_sandbox_rejects_image_auth_when_provider_not_supported(
        self, k8s_service, create_sandbox_request
    ):
        k8s_service.workload_provider.supports_image_auth.return_value = False
        create_sandbox_request.image.auth = ImageAuth(
            username="registry-user",
            password="registry-pass",
        )

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service.create_sandbox(create_sandbox_request)

        assert exc_info.value.status_code == 400
        assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
        k8s_service.workload_provider.create_workload.assert_not_called()

    @pytest.mark.asyncio
    async def test_create_sandbox_allows_image_auth_when_provider_supported(
        self, k8s_service, create_sandbox_request
    ):
        k8s_service.workload_provider.supports_image_auth.return_value = True
        create_sandbox_request.image.auth = ImageAuth(
            username="registry-user",
            password="registry-pass",
        )
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-id", "uid": "uid-1"
        }
        k8s_service.workload_provider.get_workload.return_value = MagicMock()
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running", "reason": "", "message": "",
            "last_transition_at": datetime.now(timezone.utc),
        }

        await k8s_service.create_sandbox(create_sandbox_request)
        k8s_service.workload_provider.create_workload.assert_called_once()

    @pytest.mark.asyncio
    async def test_create_sandbox_with_no_timeout_calls_provider_with_expires_at_none_and_manual_cleanup_label(
        self, k8s_service, create_sandbox_request
    ):
        create_sandbox_request.timeout = None
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-id", "uid": "uid-1"
        }
        k8s_service.workload_provider.get_workload.return_value = MagicMock()
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running", "reason": "", "message": "",
            "last_transition_at": datetime.now(timezone.utc),
        }

        await k8s_service.create_sandbox(create_sandbox_request)

        k8s_service.workload_provider.create_workload.assert_called_once()
        _, kwargs = k8s_service.workload_provider.create_workload.call_args
        assert kwargs["expires_at"] is None
        assert kwargs["labels"].get(SANDBOX_MANUAL_CLEANUP_LABEL) == "true"

    @pytest.mark.asyncio
    async def test_create_sandbox_with_network_policy_passes_unified_egress_settings(
        self, k8s_service, create_sandbox_request
    ):
        create_sandbox_request.network_policy = NetworkPolicy(default_action="deny", egress=[])
        create_sandbox_request.env = {
            "OPENSANDBOX_EGRESS_LOG_LEVEL": "debug",
            "SANDBOX_ENV": "value",
        }
        k8s_service.app_config.egress = EgressConfig(
            image="opensandbox/egress:v1.1.7",
            disable_ipv6=False,
            requests={"cpu": "25m"},
            otlp_endpoint="http://otel-collector.observability:4318",
        )
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-id", "uid": "uid-1"
        }
        k8s_service.workload_provider.get_workload.return_value = MagicMock()
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running", "reason": "", "message": "",
            "last_transition_at": datetime.now(timezone.utc),
        }

        with patch(
            "opensandbox_server.services.k8s.kubernetes_service.generate_egress_token",
            return_value="egress-token",
        ):
            await k8s_service.create_sandbox(create_sandbox_request)

        _, kwargs = k8s_service.workload_provider.create_workload.call_args
        egress_settings = kwargs["egress_settings"]
        assert egress_settings.network_policy is create_sandbox_request.network_policy
        assert egress_settings.auth_token == "egress-token"
        assert egress_settings.image == "opensandbox/egress:v1.1.7"
        assert egress_settings.mode == EGRESS_MODE_DNS
        assert egress_settings.disable_ipv6 is False
        assert egress_settings.resource_requests == {"cpu": "25m"}
        assert egress_settings.resource_limits is None
        assert (
            egress_settings.otlp_endpoint == "http://otel-collector.observability:4318"
        )
        assert egress_settings.env == {"OPENSANDBOX_EGRESS_LOG_LEVEL": "debug"}
        assert kwargs["env"] == {"SANDBOX_ENV": "value"}
        assert "network_policy" not in kwargs
        assert kwargs["annotations"][SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY] == "egress-token"

    def _configure_upstream_proxy(self, k8s_service) -> EgressUpstreamProxyConfig:
        upstream_proxy = EgressUpstreamProxyConfig(
            url="http://proxy.local:3128",
            authorization=SecretStr("Basic dGVzdDp0ZXN0"),
        )
        k8s_service.app_config.egress = EgressConfig(
            image="opensandbox/egress:v1.1.7",
            mode=EGRESS_MODE_DNS_NFT,
            upstream_proxy=upstream_proxy,
        )
        return upstream_proxy

    async def _create_with_egress(self, k8s_service, create_sandbox_request):
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-id", "uid": "uid-1"
        }
        k8s_service.workload_provider.get_workload.return_value = MagicMock()
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running", "reason": "", "message": "",
            "last_transition_at": datetime.now(timezone.utc),
        }
        with patch(
            "opensandbox_server.services.k8s.kubernetes_service.generate_egress_token",
            return_value="egress-token",
        ):
            await k8s_service.create_sandbox(create_sandbox_request)

    @pytest.mark.asyncio
    async def test_create_sandbox_upstream_proxy_with_credential_proxy_succeeds(
        self, k8s_service, create_sandbox_request
    ):
        upstream_proxy = self._configure_upstream_proxy(k8s_service)
        create_sandbox_request.network_policy = NetworkPolicy(default_action="deny", egress=[])
        create_sandbox_request.credential_proxy = CredentialProxyConfig(enabled=True)

        await self._create_with_egress(k8s_service, create_sandbox_request)

        _, kwargs = k8s_service.workload_provider.create_workload.call_args
        assert kwargs["egress_settings"].upstream_proxy is upstream_proxy

    @pytest.mark.asyncio
    @pytest.mark.parametrize("transparent", ["true", "yes"])
    async def test_create_sandbox_upstream_proxy_with_transparent_env_succeeds(
        self, k8s_service, create_sandbox_request, transparent
    ):
        self._configure_upstream_proxy(k8s_service)
        create_sandbox_request.network_policy = NetworkPolicy(default_action="deny", egress=[])
        create_sandbox_request.env = {
            "OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT": transparent
        }

        await self._create_with_egress(k8s_service, create_sandbox_request)

        _, kwargs = k8s_service.workload_provider.create_workload.call_args
        assert kwargs["egress_settings"].upstream_proxy is not None

    @pytest.mark.asyncio
    @pytest.mark.parametrize("env", [{}, {"OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT": "false"}])
    async def test_create_sandbox_upstream_proxy_requires_transparent_mitm(
        self, k8s_service, create_sandbox_request, env
    ):
        self._configure_upstream_proxy(k8s_service)
        create_sandbox_request.network_policy = NetworkPolicy(default_action="deny", egress=[])
        create_sandbox_request.env = env

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service.create_sandbox(create_sandbox_request)

        assert exc_info.value.status_code == 400
        assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
        assert "credentialProxy.enabled" in exc_info.value.detail["message"]
        assert "OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT" in exc_info.value.detail["message"]
        k8s_service.workload_provider.create_workload.assert_not_called()

    @pytest.mark.asyncio
    async def test_create_sandbox_upstream_proxy_ignores_ssl_insecure_false(
        self, k8s_service, create_sandbox_request
    ):
        upstream_proxy = self._configure_upstream_proxy(k8s_service)
        create_sandbox_request.network_policy = NetworkPolicy(default_action="deny", egress=[])
        create_sandbox_request.env = {
            "OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT": "true",
            "OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE": "false",
        }

        await self._create_with_egress(k8s_service, create_sandbox_request)

        _, kwargs = k8s_service.workload_provider.create_workload.call_args
        assert kwargs["egress_settings"].upstream_proxy is upstream_proxy

    @pytest.mark.asyncio
    async def test_create_sandbox_upstream_proxy_without_network_policy_succeeds(
        self, k8s_service, create_sandbox_request
    ):
        self._configure_upstream_proxy(k8s_service)

        await self._create_with_egress(k8s_service, create_sandbox_request)

        _, kwargs = k8s_service.workload_provider.create_workload.call_args
        assert kwargs["egress_settings"] is None

    @pytest.mark.asyncio
    async def test_create_sandbox_upstream_proxy_rejects_ssl_insecure(
        self, k8s_service, create_sandbox_request
    ):
        self._configure_upstream_proxy(k8s_service)
        create_sandbox_request.network_policy = NetworkPolicy(default_action="deny", egress=[])
        create_sandbox_request.env = {
            "OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT": "true",
            "OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE": "true",
        }

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service.create_sandbox(create_sandbox_request)

        assert exc_info.value.status_code == 400
        assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
        assert "OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE" in exc_info.value.detail["message"]
        k8s_service.workload_provider.create_workload.assert_not_called()

    @pytest.mark.asyncio
    async def test_create_sandbox_with_secure_access_passes_annotations(
        self, k8s_service, create_sandbox_request
    ):
        create_sandbox_request.secure_access = True
        k8s_service.app_config.ingress = IngressConfig(
            mode="gateway",
            gateway=GatewayConfig(
                address="gateway.example.com",
                route=GatewayRouteModeConfig(mode="header"),
            ),
            secure_access=SecureAccessConfig(
                active_key="a",
                keys=[SecureAccessKey(key_id="a", key="Y3Jvc3MtbGFuZy1rOHMtc2VjcmV0")],
            ),
        )
        k8s_service.ingress_config = k8s_service.app_config.ingress
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-id", "uid": "uid-1"
        }
        k8s_service.workload_provider.get_workload.return_value = MagicMock()
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running", "reason": "", "message": "",
            "last_transition_at": datetime.now(timezone.utc),
        }

        with patch(
            "opensandbox_server.services.k8s.kubernetes_service.generate_execd_access_token",
            return_value="execd-fallback-token",
        ):
            await k8s_service.create_sandbox(create_sandbox_request)

        _, kwargs = k8s_service.workload_provider.create_workload.call_args
        assert kwargs["annotations"][SANDBOX_SECURE_ACCESS_ANNOTATION_KEY] == "v1:a"
        assert SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY not in kwargs["annotations"]
        # When [execd].auth_signing_key_file is unset, execd still receives a
        # per-sandbox fallback token so direct pod-IP access stays protected.
        assert kwargs["env"][EXECD_ACCESS_TOKEN_ENV] == "execd-fallback-token"

    @pytest.mark.asyncio
    async def test_create_sandbox_rejects_secure_access_without_signing_keys(
        self, k8s_service, create_sandbox_request
    ):
        create_sandbox_request.secure_access = True
        k8s_service.app_config.ingress = IngressConfig(
            mode="gateway",
            gateway=GatewayConfig(
                address="gateway.example.com",
                route=GatewayRouteModeConfig(mode="header"),
            ),
        )
        k8s_service.ingress_config = k8s_service.app_config.ingress

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service.create_sandbox(create_sandbox_request)

        assert exc_info.value.status_code == 400
        assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
        assert "ingress.secure_access" in exc_info.value.detail["message"]
        k8s_service.workload_provider.create_workload.assert_not_called()

    @pytest.mark.asyncio
    async def test_create_sandbox_without_secure_access_does_not_inject_execd_token(
        self, k8s_service, create_sandbox_request
    ):
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-id", "uid": "uid-1"
        }
        k8s_service.workload_provider.get_workload.return_value = MagicMock()
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running", "reason": "", "message": "",
            "last_transition_at": datetime.now(timezone.utc),
        }

        await k8s_service.create_sandbox(create_sandbox_request)

        _, kwargs = k8s_service.workload_provider.create_workload.call_args
        assert EXECD_ACCESS_TOKEN_ENV not in kwargs["env"]

    @pytest.mark.asyncio
    async def test_create_sandbox_rejects_secure_access_without_gateway_ingress(
        self, k8s_service, create_sandbox_request
    ):
        create_sandbox_request.secure_access = True
        k8s_service.app_config.ingress = IngressConfig(mode="direct")
        k8s_service.ingress_config = k8s_service.app_config.ingress

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service.create_sandbox(create_sandbox_request)

        assert exc_info.value.status_code == 400
        assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
        assert "ingress.mode='gateway'" in exc_info.value.detail["message"]
        k8s_service.workload_provider.create_workload.assert_not_called()

    @pytest.mark.asyncio
    async def test_create_sandbox_rejects_idle_policy_on_pod_backend(
        self, k8s_service, create_sandbox_request
    ):
        # OSEP-0024: auto-pause/wake is fsb-only; pods must refuse the opt-in
        # instead of silently ignoring it.
        create_sandbox_request.lifecycle = SandboxLifecycle(
            idlePolicy=IdlePolicy(idleTimeoutSeconds=300, onIdle="pause")
        )

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service.create_sandbox(create_sandbox_request)

        assert exc_info.value.status_code == 400
        assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
        assert "idlePolicy" in exc_info.value.detail["message"]
        assert "fast-sandbox" in exc_info.value.detail["message"]
        k8s_service.workload_provider.create_workload.assert_not_called()

    @pytest.mark.asyncio
    async def test_create_sandbox_with_network_policy_passes_egress_mode_dns_nft_from_config(
        self, k8s_service, create_sandbox_request
    ):
        create_sandbox_request.network_policy = NetworkPolicy(default_action="deny", egress=[])
        k8s_service.app_config.egress = EgressConfig(
            image="opensandbox/egress:v1.1.7",
            mode=EGRESS_MODE_DNS_NFT,
        )
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-id", "uid": "uid-1"
        }
        k8s_service.workload_provider.get_workload.return_value = MagicMock()
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running", "reason": "", "message": "",
            "last_transition_at": datetime.now(timezone.utc),
        }

        with patch(
            "opensandbox_server.services.k8s.kubernetes_service.generate_egress_token",
            return_value="egress-token",
        ):
            await k8s_service.create_sandbox(create_sandbox_request)

        _, kwargs = k8s_service.workload_provider.create_workload.call_args
        assert kwargs["egress_settings"].mode == EGRESS_MODE_DNS_NFT

    @pytest.mark.asyncio
    async def test_create_sandbox_passes_platform_to_workload_provider(
        self, k8s_service, create_sandbox_request
    ):
        create_sandbox_request.platform = PlatformSpec(os="linux", arch="arm64")
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-id", "uid": "uid-1"
        }
        k8s_service.workload_provider.get_workload.return_value = {
            "spec": {
                "template": {
                    "spec": {
                        "nodeSelector": {
                            "kubernetes.io/os": "linux",
                            "kubernetes.io/arch": "arm64",
                        }
                    }
                }
            }
        }
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running", "reason": "", "message": "",
            "last_transition_at": datetime.now(timezone.utc),
        }

        response = await k8s_service.create_sandbox(create_sandbox_request)

        _, kwargs = k8s_service.workload_provider.create_workload.call_args
        assert kwargs["platform"] == create_sandbox_request.platform
        assert response.platform is not None
        assert response.platform.os == "linux"
        assert response.platform.arch == "arm64"

    @pytest.mark.asyncio
    async def test_create_sandbox_rejects_unsupported_platform(self, k8s_service, create_sandbox_request):
        create_sandbox_request.platform = PlatformSpec(os="darwin", arch="arm64")

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service.create_sandbox(create_sandbox_request)

        assert exc_info.value.status_code == 400
        assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
        k8s_service.workload_provider.create_workload.assert_not_called()

    @pytest.mark.asyncio
    async def test_create_sandbox_derives_platform_from_node_affinity(
        self, k8s_service, create_sandbox_request
    ):
        create_sandbox_request.platform = None
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-id", "uid": "uid-1"
        }
        k8s_service.workload_provider.get_workload.return_value = {
            "spec": {
                "template": {
                    "spec": {
                        "affinity": {
                            "nodeAffinity": {
                                "requiredDuringSchedulingIgnoredDuringExecution": {
                                    "nodeSelectorTerms": [
                                        {
                                            "matchExpressions": [
                                                {
                                                    "key": "kubernetes.io/os",
                                                    "operator": "In",
                                                    "values": ["linux"],
                                                },
                                                {
                                                    "key": "kubernetes.io/arch",
                                                    "operator": "In",
                                                    "values": ["arm64"],
                                                },
                                            ]
                                        }
                                    ]
                                }
                            }
                        }
                    }
                }
            }
        }
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running", "reason": "", "message": "",
            "last_transition_at": datetime.now(timezone.utc),
        }

        response = await k8s_service.create_sandbox(create_sandbox_request)

        assert response.platform is not None
        assert response.platform.os == "linux"
        assert response.platform.arch == "arm64"

    @pytest.mark.asyncio
    async def test_create_sandbox_uses_template_platform_constraints(
        self, k8s_service, create_sandbox_request
    ):
        create_sandbox_request.platform = PlatformSpec(os="linux", arch="arm64")
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-id", "uid": "uid-1"
        }
        k8s_service.workload_provider.get_workload.return_value = {
            "spec": {
                "template": {
                    "spec": {
                        "nodeSelector": {
                            "kubernetes.io/os": "linux",
                            "kubernetes.io/arch": "arm64",
                        }
                    }
                }
            }
        }
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running", "reason": "", "message": "",
            "last_transition_at": datetime.now(timezone.utc),
        }
        response = await k8s_service.create_sandbox(create_sandbox_request)

        assert response.platform is not None
        assert response.platform.os == "linux"
        assert response.platform.arch == "arm64"

    def test_get_endpoint_resolve_internal_uses_pod_ip_even_in_gateway_mode(
        self, k8s_service
    ):
        workload = {"metadata": {"annotations": {}}}
        k8s_service.workload_provider.get_workload.return_value = workload
        k8s_service.workload_provider.get_internal_endpoint.return_value = Endpoint(
            endpoint="10.0.0.1:44772"
        )
        k8s_service.workload_provider.get_endpoint_info.return_value = Endpoint(
            endpoint="gateway.example.com",
            headers={"OpenSandbox-Ingress-To": "sbx-123-44772"},
        )

        endpoint = k8s_service.get_endpoint("sbx-123", 44772, resolve_internal=True)

        assert endpoint.endpoint == "10.0.0.1:44772"
        assert endpoint.headers is None
        k8s_service.workload_provider.get_internal_endpoint.assert_called_once_with(
            workload, 44772, "sbx-123"
        )
        k8s_service.workload_provider.get_endpoint_info.assert_not_called()

    def test_get_endpoint_keeps_instance_egress_auth_header_private_for_workload_ports(
        self, k8s_service
    ):
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {
                "annotations": {
                    SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY: "egress-token",
                }
            }
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = Endpoint(
            endpoint="gateway.example.com",
            headers={"OpenSandbox-Ingress-To": "sbx-123-44772"},
        )

        endpoint = k8s_service.get_endpoint("sbx-123", 44772)

        assert endpoint.endpoint == "gateway.example.com"
        assert endpoint.headers == {
            "OpenSandbox-Ingress-To": "sbx-123-44772",
        }

    def test_get_endpoint_merges_egress_auth_header_for_egress_api_port(
        self, k8s_service
    ):
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {
                "annotations": {
                    SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY: "egress-token",
                }
            }
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = Endpoint(
            endpoint="gateway.example.com",
            headers={"OpenSandbox-Ingress-To": "sbx-123-18080"},
        )

        endpoint = k8s_service.get_endpoint("sbx-123", 18080)

        assert endpoint.endpoint == "gateway.example.com"
        assert endpoint.headers == {
            "OpenSandbox-Ingress-To": "sbx-123-18080",
            OPEN_SANDBOX_EGRESS_AUTH_HEADER: "egress-token",
        }

    def test_get_execd_endpoint_merges_secure_access_header_from_instance_metadata(
        self, k8s_service
    ):
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {
                "annotations": {
                    SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY: "secure-token",
                }
            }
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = Endpoint(
            endpoint="gateway.example.com",
            headers={"OpenSandbox-Ingress-To": "sbx-123-44772"},
        )

        endpoint = k8s_service.get_endpoint("sbx-123", 44772)

        assert endpoint.endpoint == "gateway.example.com"
        assert endpoint.headers == {
            "OpenSandbox-Ingress-To": "sbx-123-44772",
            OPEN_SANDBOX_SECURE_ACCESS_HEADER: "secure-token",
        }
        # The execd header is derived from EXECD_ACCESS_TOKEN in the workload env,
        # not from the secureAccess annotation.
        assert OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER not in endpoint.headers

    def test_get_user_endpoint_also_merges_secure_access_header(
        self, k8s_service
    ):
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {
                "annotations": {
                    SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY: "secure-token",
                }
            }
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = Endpoint(
            endpoint="gateway.example.com",
            headers={"OpenSandbox-Ingress-To": "sbx-123-8080"},
        )

        endpoint = k8s_service.get_endpoint("sbx-123", 8080)

        assert endpoint.headers == {
            "OpenSandbox-Ingress-To": "sbx-123-8080",
            OPEN_SANDBOX_SECURE_ACCESS_HEADER: "secure-token",
        }
        assert OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER not in endpoint.headers

    def test_get_endpoint_derives_stateless_secure_access_token_cross_lang_vector(
        self, k8s_service
    ):
        # Cross-language vector shared with components/ingress/pkg/signature/signature_test.go.
        k8s_service.ingress_config = IngressConfig(
            mode="gateway",
            gateway=GatewayConfig(
                address="gateway.example.com",
                route=GatewayRouteModeConfig(mode="header"),
            ),
            secure_access=SecureAccessConfig(
                active_key="a",
                keys=[
                    SecureAccessKey(key_id="a", key="Y3Jvc3MtbGFuZy1rOHMtc2VjcmV0"),
                ],
            ),
        )
        # Also covers AgentSandbox normalized CR metadata.name != sandbox_id and
        # verifies opensandbox.io/secure-access takes precedence over legacy token.
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {
                "namespace": "tenant-a",
                "name": "sandbox-12345",
                "uid": "550e8400-e29b-41d4-a716-446655440000",
                "annotations": {
                    SANDBOX_SECURE_ACCESS_ANNOTATION_KEY: "v1:a",
                    SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY: "stale-legacy-token",
                },
            }
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = Endpoint(
            endpoint="gateway.example.com",
            headers={"OpenSandbox-Ingress-To": "12345-8080"},
        )

        endpoint = k8s_service.get_endpoint("12345", 8080)

        assert endpoint.headers == {
            "OpenSandbox-Ingress-To": "12345-8080",
            OPEN_SANDBOX_SECURE_ACCESS_HEADER: "6I-872xcL0eg4MB5lcXuHRwyOWrBt_-W",
        }

    @pytest.mark.parametrize(
        "annotation_value,metadata_override,with_keys",
        [
            ("bad-format", {}, True),
            ("v2:a", {}, True),
            ("v1:z", {}, True),
            ("v1:a", {"uid": ""}, True),
            ("v1:a", {"namespace": ""}, True),
            ("v1:a", {"name": ""}, True),
            ("v1:a", {}, False),
        ],
    )
    def test_get_endpoint_stateless_secure_access_fails_closed_with_503(
        self, k8s_service, annotation_value, metadata_override, with_keys
    ):
        k8s_service.ingress_config = IngressConfig(
            mode="gateway",
            gateway=GatewayConfig(
                address="gateway.example.com",
                route=GatewayRouteModeConfig(mode="header"),
            ),
            secure_access=(
                SecureAccessConfig(
                    active_key="a",
                    keys=[
                        SecureAccessKey(key_id="a", key="Y3Jvc3MtbGFuZy1rOHMtc2VjcmV0"),
                    ],
                )
                if with_keys
                else None
            ),
        )
        metadata = {
            "namespace": "tenant-a",
            "name": "sandbox-12345",
            "uid": "550e8400-e29b-41d4-a716-446655440000",
            "annotations": {
                SANDBOX_SECURE_ACCESS_ANNOTATION_KEY: annotation_value,
                # Legacy token must never weaken or bypass a malformed/unresolvable v1 annotation.
                SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY: "legacy-should-not-win",
            },
        }
        metadata.update(metadata_override)
        k8s_service.workload_provider.get_workload.return_value = {"metadata": metadata}
        k8s_service.workload_provider.get_endpoint_info.return_value = Endpoint(
            endpoint="gateway.example.com",
            headers={"OpenSandbox-Ingress-To": "sandbox-12345-8080"},
        )

        with pytest.raises(HTTPException) as exc_info:
            k8s_service.get_endpoint("sandbox-12345", 8080)

        assert exc_info.value.status_code == 503

    def test_get_endpoint_signed_url_succeeds_when_static_key_retired(
        self, k8s_service
    ):
        # Rotating active_key to "b" and retiring "a" breaks static header derivation
        # (503) for older sandboxes pinned to v1:a, while newly minted signed URLs
        # under active_key "b" continue to succeed.
        k8s_service.ingress_config = IngressConfig(
            mode="gateway",
            gateway=GatewayConfig(
                address="*.sandbox.example.com",
                route=GatewayRouteModeConfig(mode="wildcard"),
            ),
            secure_access=SecureAccessConfig(
                active_key="b",
                keys=[
                    SecureAccessKey(key_id="b", key="Y3Jvc3MtbGFuZy1rOHMtc2VjcmV0"),
                ],
            ),
        )
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {
                "namespace": "tenant-a",
                "name": "sandbox-12345",
                "uid": "550e8400-e29b-41d4-a716-446655440000",
                "annotations": {
                    SANDBOX_SECURE_ACCESS_ANNOTATION_KEY: "v1:a",
                },
            }
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = Endpoint(
            endpoint="sandbox-12345-8080.sandbox.example.com",
        )

        signed = k8s_service.get_endpoint("sandbox-12345", 8080, expires=2000000000)
        assert signed.endpoint.endswith(".sandbox.example.com")
        assert not signed.headers or OPEN_SANDBOX_SECURE_ACCESS_HEADER not in signed.headers

        with pytest.raises(HTTPException) as exc_info:
            k8s_service.get_endpoint("sandbox-12345", 8080)
        assert exc_info.value.status_code == 503

    def test_get_execd_endpoint_publishes_plaintext_env_token(self, k8s_service):
        # Plaintext EXECD_ACCESS_TOKEN in the workload env (what create_helpers injects
        # for secureAccess sandboxes) is published as the execd endpoint header.
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {
                "annotations": {
                    SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY: "secure-token",
                }
            },
            "spec": {
                "template": {
                    "spec": {
                        "containers": [
                            {
                                "name": "sandbox",
                                "env": [
                                    {"name": EXECD_ACCESS_TOKEN_ENV, "value": "secure-token"},
                                ],
                            }
                        ]
                    }
                }
            },
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = Endpoint(
            endpoint="gateway.example.com",
            headers={"OpenSandbox-Ingress-To": "sbx-123-44772"},
        )

        endpoint = k8s_service.get_endpoint("sbx-123", 44772)

        assert endpoint.headers == {
            "OpenSandbox-Ingress-To": "sbx-123-44772",
            OPEN_SANDBOX_SECURE_ACCESS_HEADER: "secure-token",
            OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER: "secure-token",
        }

    @pytest.mark.asyncio
    async def test_create_sandbox_rejects_timeout_above_configured_maximum(
        self, k8s_service, create_sandbox_request
    ):
        k8s_service.app_config.server.max_sandbox_timeout_seconds = 3600
        create_sandbox_request.timeout = 7200

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service.create_sandbox(create_sandbox_request)

        assert exc_info.value.status_code == 400
        assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
        assert "configured maximum of 3600s" in exc_info.value.detail["message"]
        k8s_service.workload_provider.create_workload.assert_not_called()

    @pytest.mark.asyncio
    async def test_create_sandbox_pool_mode_rejects_network_policy_with_400(
        self, k8s_service
    ):
        from opensandbox_server.api.schema import CreateSandboxRequest
        from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider

        provider = BatchSandboxProvider(k8s_service.k8s_client, k8s_service.app_config)
        provider.create_workload = MagicMock()
        k8s_service.workload_provider = provider

        pool_request = CreateSandboxRequest(
            extensions={"poolRef": "my-pool"},
            networkPolicy=NetworkPolicy(default_action="deny", egress=[]),
        )

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service.create_sandbox(pool_request)

        assert exc_info.value.status_code == 400
        assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
        assert "networkPolicy cannot be used together with extensions.poolRef" in (
            exc_info.value.detail["message"]
        )
        k8s_service.k8s_client.get_custom_object.assert_not_called()
        provider.create_workload.assert_not_called()

    @pytest.mark.asyncio
    async def test_create_sandbox_pool_mode_rejects_credential_proxy_with_400(
        self, k8s_service
    ):
        from opensandbox_server.api.schema import CreateSandboxRequest
        from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider

        provider = BatchSandboxProvider(k8s_service.k8s_client, k8s_service.app_config)
        provider.create_workload = MagicMock()
        k8s_service.workload_provider = provider

        pool_request = CreateSandboxRequest(
            extensions={"poolRef": "my-pool"},
            credentialProxy=CredentialProxyConfig(enabled=True),
        )

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service.create_sandbox(pool_request)

        assert exc_info.value.status_code == 400
        assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
        assert "credentialProxy.enabled cannot be used together with extensions.poolRef" in (
            exc_info.value.detail["message"]
        )
        k8s_service.k8s_client.get_custom_object.assert_not_called()
        provider.create_workload.assert_not_called()

    @pytest.mark.asyncio
    async def test_create_sandbox_pool_mode_missing_pool_fails_fast(
        self, k8s_service
    ):
        from opensandbox_server.api.schema import CreateSandboxRequest
        from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider

        provider = BatchSandboxProvider(k8s_service.k8s_client, k8s_service.app_config)
        provider.create_workload = MagicMock()
        provider.delete_workload = MagicMock()
        k8s_service.workload_provider = provider

        pool_request = CreateSandboxRequest(
            extensions={"poolRef": "does-not-exist-pool"},
        )
        k8s_service.k8s_client.get_custom_object.return_value = None

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service.create_sandbox(pool_request)

        assert exc_info.value.status_code == 404
        assert exc_info.value.detail == {
            "code": SandboxErrorCodes.K8S_POOL_NOT_FOUND,
            "message": "Pool 'does-not-exist-pool' not found.",
        }
        k8s_service.k8s_client.get_custom_object.assert_called_once_with(
            group="sandbox.opensandbox.io",
            version="v1alpha1",
            namespace=k8s_service.namespace,
            plural="pools",
            name="does-not-exist-pool",
        )
        provider.create_workload.assert_not_called()
        provider.delete_workload.assert_not_called()

    def test_create_sandbox_custom_provider_pool_ref_skips_opensandbox_pool_crd(
        self, k8s_service, mock_workload, client, auth_headers, monkeypatch
    ):
        """A custom WorkloadProvider (e.g. SandboxSet-backed) validates its own pool CRD without querying OpenSandbox Pool."""
        from opensandbox_server.services.k8s.workload_provider import WorkloadProvider

        class _SandboxSetProvider(WorkloadProvider):
            def __init__(self, k8s_client):
                self.k8s_client = k8s_client
                self.validated_pools = []

            def validate_create_request(self, request, namespace):
                pool_ref = (request.extensions or {}).get("poolRef", "").strip()
                if pool_ref:
                    self.validated_pools.append((namespace, pool_ref))
                    obj = self.k8s_client.get_custom_object(
                        group="agents.kruise.io",
                        version="v1alpha1",
                        namespace=namespace,
                        plural="sandboxsets",
                        name=pool_ref,
                    )
                    if obj is None:
                        raise HTTPException(
                            status_code=404,
                            detail={
                                "code": SandboxErrorCodes.K8S_POOL_NOT_FOUND,
                                "message": f"SandboxSet '{pool_ref}' not found.",
                            },
                        )

            def create_workload(self, **kwargs):
                return {"name": kwargs["sandbox_id"], "uid": "uid-sandboxset"}

            def get_workload(self, sandbox_id, namespace):
                return mock_workload

            def delete_workload(self, sandbox_id, namespace):
                return None

            def list_workloads(self, namespace, label_selector):
                return []

            def update_expiration(self, sandbox_id, namespace, expires_at):
                return None

            def get_expiration(self, workload):
                return datetime.now(timezone.utc) + timedelta(hours=1)

            def get_status(self, workload):
                return {
                    "state": "Running",
                    "reason": "",
                    "message": "Pod is running",
                    "last_transition_at": datetime.now(timezone.utc),
                }

            def get_endpoint_info(self, workload, port, sandbox_id):
                return Endpoint(endpoint=f"10.244.0.9:{port}")

        provider = _SandboxSetProvider(k8s_service.k8s_client)
        k8s_service.workload_provider = provider
        k8s_service.k8s_client.get_custom_object.return_value = {
            "metadata": {"name": "kruise-set-1"}
        }

        monkeypatch.setattr(lifecycle, "sandbox_service", k8s_service)
        response = client.post(
            "/v1/sandboxes", json={"extensions": {"poolRef": "kruise-set-1"}}, headers=auth_headers
        )

        assert response.status_code == 202, response.text
        body = response.json()
        assert body["id"]
        assert body["status"]["state"] == "Running"
        assert body["entrypoint"] == []
        assert provider.validated_pools == [(k8s_service.namespace, "kruise-set-1")]
        k8s_service.k8s_client.get_custom_object.assert_called_once_with(
            group="agents.kruise.io",
            version="v1alpha1",
            namespace=k8s_service.namespace,
            plural="sandboxsets",
            name="kruise-set-1",
        )

    @pytest.mark.asyncio
    async def test_create_sandbox_agent_sandbox_provider_rejects_pool_ref_with_400(
        self, k8s_service
    ):
        from opensandbox_server.api.schema import CreateSandboxRequest
        from opensandbox_server.services.k8s.agent_sandbox_provider import AgentSandboxProvider

        provider = AgentSandboxProvider(k8s_service.k8s_client, k8s_service.app_config)
        provider.create_workload = MagicMock()
        k8s_service.workload_provider = provider

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service.create_sandbox(
                CreateSandboxRequest(extensions={"poolRef": "any-pool"})
            )

        assert exc_info.value.status_code == 400
        assert exc_info.value.detail["code"] == SandboxErrorCodes.UNSUPPORTED_POOL_REF
        k8s_service.k8s_client.get_custom_object.assert_not_called()
        provider.create_workload.assert_not_called()

    @pytest.mark.asyncio
    async def test_create_sandbox_pool_mode_auto_assign_skips_pool_lookup(
        self, k8s_service, mock_workload
    ):
        """Pool auto-assignment uses '*' and must be handled by the controller."""
        from opensandbox_server.api.schema import CreateSandboxRequest

        pool_request = CreateSandboxRequest(
            extensions={"poolRef": "*"},
        )

        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-sandbox-pool-auto",
            "uid": "pool-auto-123",
        }
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Pod is running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = "10.244.0.5:8080"
        k8s_service.workload_provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)

        response = await k8s_service.create_sandbox(pool_request)

        assert response.id is not None
        k8s_service.k8s_client.get_custom_object.assert_not_called()
        k8s_service.workload_provider.create_workload.assert_called_once()
        assert k8s_service.workload_provider.create_workload.call_args.kwargs["extensions"] == {"poolRef": "*"}

    @pytest.mark.asyncio
    async def test_create_sandbox_pool_mode_skips_image_and_entrypoint_validation(
        self, k8s_service, mock_workload
    ):
        from opensandbox_server.api.schema import CreateSandboxRequest

        pool_request = CreateSandboxRequest(
            extensions={"poolRef": "my-pool"},
        )

        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-sandbox-pool",
            "uid": "pool-123",
        }
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Pod is running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = "10.244.0.5:8080"
        k8s_service.workload_provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)

        response = await k8s_service.create_sandbox(pool_request)

        assert response.id is not None
        assert response.status.state == "Running"
        k8s_service.workload_provider.create_workload.assert_called_once()

    @pytest.mark.asyncio
    async def test_create_sandbox_pool_mode_image_auth_guard_no_error(
        self, k8s_service, mock_workload
    ):
        """Pool mode with image=None should not raise AttributeError in _ensure_image_auth_support."""
        from opensandbox_server.api.schema import CreateSandboxRequest

        pool_request = CreateSandboxRequest(
            extensions={"poolRef": "my-pool"},
        )
        assert pool_request.image is None

        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-sandbox-pool2",
            "uid": "pool-456",
        }
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Pod is running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = "10.244.0.6:8080"
        k8s_service.workload_provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)

        response = await k8s_service.create_sandbox(pool_request)
        assert response.id is not None

class TestWaitForSandboxReady:
    def test_pool_capacity_retry_after_matches_acquisition_window(self, k8s_service):
        error = k8s_service._pool_capacity_exhausted_error(30)

        assert error.headers == {"Retry-After": "30"}
    
    @pytest.mark.asyncio
    async def test_wait_for_running_pod_succeeds(self, k8s_service, mock_workload):
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Pod is running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        
        result = await k8s_service._wait_for_sandbox_ready("test-sandbox-id", timeout_seconds=10)
        
        assert result == mock_workload
    
    @pytest.mark.asyncio
    async def test_wait_fails_fast_when_pending_sandbox_is_unschedulable(
        self, k8s_service, mock_workload, monkeypatch
    ):
        """The status read and the probe may list pods, a blocking Kubernetes
        API call that must not run on the event loop."""
        monkeypatch.setattr(kubernetes_service_module, "_UNSCHEDULABLE_PROBE_INTERVAL_SECONDS", 0)
        loop_thread = threading.get_ident()
        status_threads: list[int] = []
        probe_threads: list[int] = []

        def get_status(_workload):
            status_threads.append(threading.get_ident())
            return {
                "state": "Pending",
                "reason": "BATCHSANDBOX_PENDING",
                "message": "BatchSandbox is pending allocation",
                "last_transition_at": datetime.now(timezone.utc),
            }

        def get_unschedulable_status(_workload):
            probe_threads.append(threading.get_ident())
            return {
                "state": "Failed",
                "reason": "POD_PLATFORM_UNSCHEDULABLE",
                "message": "0/1 nodes are available: 1 node(s) didn't match Pod's node affinity.",
                "last_transition_at": datetime.now(timezone.utc),
            }

        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.side_effect = get_status
        k8s_service.workload_provider.get_unschedulable_status.side_effect = (
            get_unschedulable_status
        )

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service._wait_for_sandbox_ready("test-sandbox-id", timeout_seconds=10)

        assert exc_info.value.status_code == 400
        assert "didn't match Pod's node affinity" in exc_info.value.detail["message"]
        assert status_threads and probe_threads
        assert loop_thread not in status_threads + probe_threads

    @pytest.mark.asyncio
    async def test_wait_probes_unschedulable_at_a_limited_rate(
        self, k8s_service, mock_workload, monkeypatch
    ):
        """The first probe also waits one probe interval, so 0.5s of polling with a
        probe interval of 0.3s probes once."""
        monkeypatch.setattr(kubernetes_service_module, "_UNSCHEDULABLE_PROBE_INTERVAL_SECONDS", 0.3)
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Pending",
            "reason": "BATCHSANDBOX_PENDING",
            "message": "BatchSandbox is pending allocation",
            "last_transition_at": datetime.now(timezone.utc),
        }

        with _fake_wait_clock(k8s_service), pytest.raises(HTTPException) as exc_info:
            await k8s_service._wait_for_sandbox_ready(
                "test-sandbox-id", timeout_seconds=0.5, poll_interval_seconds=0.01
            )

        assert exc_info.value.status_code == 504
        assert k8s_service.workload_provider.get_status.call_count > 10
        k8s_service.workload_provider.get_unschedulable_status.assert_called_once_with(
            mock_workload
        )

    @pytest.mark.asyncio
    async def test_wait_for_pending_then_running_succeeds(self, k8s_service, mock_workload):
        status_sequence = [
            {"state": "Pending", "reason": "", "message": "Pending", "last_transition_at": datetime.now(timezone.utc)},
            {"state": "Allocated", "reason": "IP_ASSIGNED", "message": "IP assigned", "last_transition_at": datetime.now(timezone.utc)},
            {"state": "Running", "reason": "", "message": "Running", "last_transition_at": datetime.now(timezone.utc)},
        ]
        
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.side_effect = status_sequence
        
        result = await k8s_service._wait_for_sandbox_ready("test-sandbox-id", timeout_seconds=10, poll_interval_seconds=0.1)
        
        assert result == mock_workload
        assert k8s_service.workload_provider.get_status.call_count == 2
    
    @pytest.mark.asyncio
    async def test_wait_for_allocated_pod_returns_immediately(self, k8s_service, mock_workload):
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Allocated",
            "reason": "IP_ASSIGNED",
            "message": "Pod has IP assigned",
            "last_transition_at": datetime.now(timezone.utc),
        }
        
        result = await k8s_service._wait_for_sandbox_ready("test-sandbox-id", timeout_seconds=10)
        
        assert result == mock_workload

    @pytest.mark.asyncio
    async def test_wait_fails_immediately_for_terminal_pod(self, k8s_service, mock_workload):
        k8s_service.workload_provider.subscribe_workload.return_value = None
        clock = SimpleNamespace(now=0.0)

        async def advance_clock(seconds: float) -> None:
            clock.now += seconds

        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Failed",
            "reason": "FAILED",
            "message": (
                "1/1 observed pods failed; primary reason=InitContainerFailed; "
                "sample pod=sandbox-0"
            ),
            "last_transition_at": datetime.now(timezone.utc),
        }

        with (
            patch(
                "opensandbox_server.services.k8s.kubernetes_service.time.monotonic",
                side_effect=lambda: clock.now,
            ),
            patch(
                "opensandbox_server.services.k8s.kubernetes_service.asyncio.sleep",
                new=advance_clock,
            ),
            pytest.raises(HTTPException) as exc_info,
        ):
            await k8s_service._wait_for_sandbox_ready(
                "test-sandbox-id",
                timeout_seconds=600,
                poll_interval_seconds=1,
            )

        assert exc_info.value.status_code == 500
        detail = cast(dict[str, str], exc_info.value.detail)
        assert detail["code"] == SandboxErrorCodes.K8S_POD_FAILED
        assert "InitContainerFailed" in detail["message"]
        assert k8s_service.workload_provider.get_status.call_count == 1

    @pytest.mark.asyncio
    async def test_wait_stops_when_sandbox_is_already_expired(self, k8s_service, mock_workload):
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Terminated",
            "reason": "SANDBOX_EXPIRED",
            "message": "Sandbox expired",
            "last_transition_at": datetime.now(timezone.utc),
        }

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service._wait_for_sandbox_ready(
                "test-sandbox-id",
                timeout_seconds=600,
                poll_interval_seconds=1,
            )

        assert exc_info.value.status_code == 409
        detail = cast(dict[str, str], exc_info.value.detail)
        assert "SANDBOX_EXPIRED" in detail["message"]
        assert k8s_service.workload_provider.get_status.call_count == 1
    
    @pytest.mark.asyncio
    async def test_wait_stops_when_sandbox_is_being_deleted(self, k8s_service, mock_workload):
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Stopping",
            "reason": "DELETING",
            "message": "Sandbox is being deleted",
            "last_transition_at": datetime.now(timezone.utc),
        }

        with _fake_wait_clock(k8s_service), pytest.raises(HTTPException) as exc_info:
            await k8s_service._wait_for_sandbox_ready(
                "test-sandbox-id",
                timeout_seconds=600,
                poll_interval_seconds=1,
            )

        assert exc_info.value.status_code == 409
        detail = cast(dict[str, str], exc_info.value.detail)
        assert "deleted before it was ready" in detail["message"]
        assert k8s_service.workload_provider.get_status.call_count == 1

    @pytest.mark.asyncio
    async def test_wait_stops_when_seen_workload_disappears(self, k8s_service, mock_workload):
        reads = [mock_workload]
        k8s_service.workload_provider.get_workload.side_effect = (
            lambda **_: reads.pop(0) if reads else None
        )
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Pending",
            "reason": "",
            "message": "Still pending",
            "last_transition_at": datetime.now(timezone.utc),
        }

        with _fake_wait_clock(k8s_service), pytest.raises(HTTPException) as exc_info:
            await k8s_service._wait_for_sandbox_ready(
                "test-sandbox-id",
                timeout_seconds=600,
                poll_interval_seconds=1,
            )

        assert exc_info.value.status_code == 409
        detail = cast(dict[str, str], exc_info.value.detail)
        assert "deleted before it was ready" in detail["message"]
        assert k8s_service.workload_provider.get_workload.call_count == 2

    @pytest.mark.asyncio
    async def test_wait_stops_when_created_workload_is_never_found(self, k8s_service):
        k8s_service.workload_provider.get_workload.return_value = None

        with _fake_wait_clock(k8s_service), pytest.raises(HTTPException) as exc_info:
            await k8s_service._wait_for_sandbox_ready(
                "test-sandbox-id",
                timeout_seconds=600,
                poll_interval_seconds=1,
                workload_created=True,
            )

        assert exc_info.value.status_code == 409
        detail = cast(dict[str, str], exc_info.value.detail)
        assert "deleted before it was ready" in detail["message"]
        assert k8s_service.workload_provider.get_workload.call_count == 1

    @pytest.mark.asyncio
    async def test_wait_keeps_polling_until_workload_first_appears(self, k8s_service, mock_workload):
        k8s_service.workload_provider.get_workload.side_effect = [None, None, mock_workload]
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "",
            "last_transition_at": datetime.now(timezone.utc),
        }

        with _fake_wait_clock(k8s_service):
            workload = await k8s_service._wait_for_sandbox_ready(
                "test-sandbox-id",
                timeout_seconds=600,
                poll_interval_seconds=1,
            )

        assert workload is mock_workload

    @pytest.mark.asyncio
    async def test_wait_timeout_raises_exception(self, k8s_service, mock_workload):
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Pending",
            "reason": "",
            "message": "Still pending",
            "last_transition_at": datetime.now(timezone.utc),
        }
        
        with _fake_wait_clock(k8s_service), pytest.raises(HTTPException) as exc_info:
            await k8s_service._wait_for_sandbox_ready("test-sandbox-id", timeout_seconds=1, poll_interval_seconds=0.5)

        assert exc_info.value.status_code == 504
        assert "timeout" in exc_info.value.detail["message"].lower()

    @pytest.mark.asyncio
    async def test_wait_returns_retryable_error_when_pool_capacity_stays_exhausted(
        self, k8s_service, mock_workload
    ):
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Pending",
            "reason": "POOL_CAPACITY_EXHAUSTED",
            "message": "Pool capacity is exhausted",
            "last_transition_at": datetime.now(timezone.utc),
        }

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service._wait_for_sandbox_ready(
                "test-sandbox-id",
                timeout_seconds=1,
                poll_interval_seconds=0.01,
                pool_acquisition_timeout_seconds=0.02,
            )

        assert exc_info.value.status_code == 429
        assert (
            exc_info.value.detail["code"]
            == SandboxErrorCodes.K8S_POOL_CAPACITY_EXHAUSTED
        )
        assert exc_info.value.headers == {"Retry-After": "1"}

    @pytest.mark.asyncio
    async def test_wait_succeeds_when_pool_capacity_is_released(
        self, k8s_service, mock_workload
    ):
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.side_effect = [
            {
                "state": "Pending",
                "reason": "POOL_CAPACITY_EXHAUSTED",
                "message": "Pool capacity is exhausted",
                "last_transition_at": datetime.now(timezone.utc),
            },
            {
                "state": "Running",
                "reason": "RUNNING",
                "message": "Sandbox is running",
                "last_transition_at": datetime.now(timezone.utc),
            },
        ]

        result = await k8s_service._wait_for_sandbox_ready(
            "test-sandbox-id",
            timeout_seconds=1,
            poll_interval_seconds=0.01,
            pool_acquisition_timeout_seconds=0.2,
        )

        assert result == mock_workload

    @pytest.mark.asyncio
    async def test_overall_timeout_preserves_pool_capacity_error_classification(
        self, k8s_service, mock_workload
    ):
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Pending",
            "reason": "POOL_CAPACITY_EXHAUSTED",
            "message": "Pool capacity is exhausted",
            "last_transition_at": datetime.now(timezone.utc),
        }

        with _fake_wait_clock(k8s_service), pytest.raises(HTTPException) as exc_info:
            await k8s_service._wait_for_sandbox_ready(
                "test-sandbox-id",
                timeout_seconds=2.0,
                poll_interval_seconds=0.05,
                pool_acquisition_timeout_seconds=0.2,
            )
        assert exc_info.value.status_code == 429
        assert (
            exc_info.value.detail["code"]
            == SandboxErrorCodes.K8S_POOL_CAPACITY_EXHAUSTED
        )

    @pytest.mark.asyncio
    async def test_wait_accumulates_pool_capacity_across_transient_recovery(
        self, k8s_service, mock_workload
    ):
        k8s_service.workload_provider.subscribe_workload.return_value = None
        clock = SimpleNamespace(now=0.0)

        async def advance_clock(seconds: float) -> None:
            clock.now += seconds

        capacity_status = {
            "state": "Pending",
            "reason": "POOL_CAPACITY_EXHAUSTED",
            "message": "Pool capacity is exhausted",
            "last_transition_at": datetime.now(timezone.utc),
        }
        generic_pending_status = {
            "state": "Pending",
            "reason": "BATCHSANDBOX_PENDING",
            "message": "Sandbox is pending",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.side_effect = [
            capacity_status,
            generic_pending_status,
            capacity_status,
            generic_pending_status,
        ]

        with (
            patch(
                "opensandbox_server.services.k8s.kubernetes_service.time.monotonic",
                side_effect=lambda: clock.now,
            ),
            patch(
                "opensandbox_server.services.k8s.kubernetes_service.asyncio.sleep",
                new=advance_clock,
            ),
            pytest.raises(HTTPException) as exc_info,
        ):
            await k8s_service._wait_for_sandbox_ready(
                "test-sandbox-id",
                timeout_seconds=4,
                poll_interval_seconds=1,
                pool_acquisition_timeout_seconds=2,
            )

        assert exc_info.value.status_code == 429
        assert (
            exc_info.value.detail["code"]
            == SandboxErrorCodes.K8S_POOL_CAPACITY_EXHAUSTED
        )

    @pytest.mark.asyncio
    async def test_wait_returns_400_when_scheduler_marks_platform_unschedulable(self, k8s_service, mock_workload):
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Failed",
            "reason": "POD_PLATFORM_UNSCHEDULABLE",
            "message": "0/1 nodes are available: 1 node(s) didn't match Pod's node affinity.",
            "last_transition_at": datetime.now(timezone.utc),
        }

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service._wait_for_sandbox_ready(
                "test-sandbox-id",
                timeout_seconds=10,
                poll_interval_seconds=0.1,
            )

        assert exc_info.value.status_code == 400
        assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
        assert "unschedulable" in exc_info.value.detail["message"].lower()

    @pytest.mark.asyncio
    async def test_wait_keeps_polling_for_generic_failed_scheduling(self, k8s_service, mock_workload):
        status_sequence = [
            {
                "state": "Pending",
                "reason": "FailedScheduling",
                "message": "0/1 nodes are available: 1 Insufficient cpu.",
                "last_transition_at": datetime.now(timezone.utc),
            },
            {
                "state": "Running",
                "reason": "",
                "message": "Running",
                "last_transition_at": datetime.now(timezone.utc),
            },
        ]
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.side_effect = status_sequence

        result = await k8s_service._wait_for_sandbox_ready(
            "test-sandbox-id",
            timeout_seconds=10,
            poll_interval_seconds=0.1,
        )

        assert result == mock_workload

    @pytest.mark.asyncio
    async def test_create_invalid_configuration_rolls_back_without_waiting(
        self, k8s_service, create_sandbox_request, mock_workload
    ):
        provider = AgentSandboxProvider(k8s_service.k8s_client)
        k8s_service.workload_provider = provider
        mock_workload["metadata"]["generation"] = 1
        mock_workload["status"] = {
            "conditions": [{
                "type": "Ready",
                "status": "False",
                "observedGeneration": 1,
                "reason": "InvalidConfiguration",
                "message": "spec.activeDeadlineSeconds: Invalid value: 0",
            }],
        }
        with (
            patch.object(provider, "create_workload", return_value=mock_workload["metadata"]),
            patch.object(provider, "get_workload", return_value=mock_workload),
            patch.object(provider, "subscribe_workload"),
            patch.object(provider, "delete_workload") as delete_workload,
            _fake_wait_clock(k8s_service) as clock,
            pytest.raises(HTTPException) as exc_info,
        ):
            await k8s_service.create_sandbox(create_sandbox_request)

        assert exc_info.value.status_code == 500
        detail = cast(dict[str, str], exc_info.value.detail)
        assert detail["code"] == "KUBERNETES::INVALID_CONFIGURATION"
        assert "template" in detail["message"]
        assert "activeDeadlineSeconds" not in detail["message"]
        assert clock.now == 0
        delete_workload.assert_called_once()

    @pytest.mark.asyncio
    @pytest.mark.parametrize("same_uid", [True, False])
    async def test_create_does_not_roll_back_a_newer_agent_sandbox_generation(
        self, k8s_service, mock_workload, same_uid
    ):
        provider = AgentSandboxProvider(k8s_service.k8s_client)
        k8s_service.workload_provider = provider
        current = {**mock_workload["metadata"], "generation": 2}
        older = {**current, "generation": 1}
        if not same_uid:
            older["uid"] = "replacement"

        def snapshot(metadata, status, reason):
            condition = {
                "type": "Ready",
                "status": status,
                "reason": reason,
                "observedGeneration": metadata["generation"],
            }
            return {"metadata": metadata, "status": {"conditions": [condition]}}

        # A delayed informer LIST can publish an older, internally consistent
        # snapshot after a direct GET has already seen the corrected spec.
        pending = snapshot(current, "False", "DependenciesNotReady")
        rejected = snapshot(older, "False", "InvalidConfiguration")
        ready = snapshot(current, "True", "SandboxReady")
        with (
            patch.object(provider, "get_workload", side_effect=[pending, rejected, ready]),
            patch.object(provider, "subscribe_workload"),
            _fake_wait_clock(k8s_service),
        ):
            if same_uid:
                assert await k8s_service._wait_for_sandbox_ready("example") is ready
            else:
                with pytest.raises(HTTPException) as exc_info:
                    await k8s_service._wait_for_sandbox_ready("example")
                detail = cast(dict[str, str], exc_info.value.detail)
                assert detail["code"] == SandboxErrorCodes.K8S_INVALID_CONFIGURATION

    @pytest.mark.asyncio
    async def test_batchsandbox_invalid_configuration_reason_keeps_pod_error(
        self, k8s_service, mock_workload
    ):
        provider = BatchSandboxProvider(k8s_service.k8s_client, k8s_service.app_config)
        k8s_service.workload_provider = provider
        mock_workload["status"] = {
            "phase": "Failed",
            "conditions": [{"type": "PodFailed", "status": "True", "reason": "InvalidConfiguration"}],
        }
        with (
            patch.object(provider, "get_workload", return_value=mock_workload),
            patch.object(provider, "subscribe_workload", return_value=None),
            pytest.raises(HTTPException) as exc_info,
        ):
            await k8s_service._wait_for_sandbox_ready("test-sandbox-id", timeout_seconds=1)

        assert exc_info.value.status_code == 500
        detail = cast(dict[str, str], exc_info.value.detail)
        assert detail["code"] == SandboxErrorCodes.K8S_POD_FAILED

    @pytest.mark.asyncio
    async def test_wait_fails_fast_when_quota_admission_rejects_pod(self, k8s_service, mock_workload):
        """ResourceQuota admission rejection surfaces as 403 QUOTA_EXCEEDED instead of blind-waiting to timeout."""
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Pending",
            "reason": "ReconcilerError",
            "message": (
                'Error seen: pods "test-sandbox-id" is forbidden: exceeded quota: '
                "sandbox-quota, requested: requests.cpu=1, used: requests.cpu=0, "
                "limited: requests.cpu=10m"
            ),
            "last_transition_at": datetime.now(timezone.utc),
        }

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service._wait_for_sandbox_ready(
                "test-sandbox-id",
                timeout_seconds=10,
                poll_interval_seconds=0.1,
            )

        assert exc_info.value.status_code == 403
        assert exc_info.value.detail["code"] == SandboxErrorCodes.K8S_QUOTA_EXCEEDED
        assert "exceeded quota" in exc_info.value.detail["message"]

    @pytest.mark.asyncio
    async def test_wait_keeps_polling_for_non_quota_reconciler_error(self, k8s_service, mock_workload):
        """ReconcilerError without quota text (transient controller error) must keep polling."""
        status_sequence = [
            {
                "state": "Pending",
                "reason": "ReconcilerError",
                "message": "Error seen: unable to create pod: transient API server hiccup",
                "last_transition_at": datetime.now(timezone.utc),
            },
            {
                "state": "Running",
                "reason": "",
                "message": "Running",
                "last_transition_at": datetime.now(timezone.utc),
            },
        ]
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.side_effect = status_sequence

        result = await k8s_service._wait_for_sandbox_ready(
            "test-sandbox-id",
            timeout_seconds=10,
            poll_interval_seconds=0.1,
        )

        assert result == mock_workload

    @pytest.mark.asyncio
    async def test_create_sandbox_quota_403_fails_fast_with_quota_error(
        self, k8s_service, create_sandbox_request
    ):
        """Sync count-quota 403 on CR create maps to 403 QUOTA_EXCEEDED (not 500), rollback preserved."""
        from kubernetes.client import ApiException

        api_exc = ApiException(status=403, reason="Forbidden")
        api_exc.body = (
            '{"kind":"Status","status":"Failure","message":'
            '"sandboxes.agents.x-k8s.io \\"test-sandbox\\" is forbidden: '
            'exceeded quota: sandbox-quota, requested: count/sandboxes.agents.x-k8s.io=1, '
            'used: 10, limited: 10"}'
        )
        k8s_service.workload_provider.create_workload.side_effect = api_exc

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service.create_sandbox(create_sandbox_request)

        assert exc_info.value.status_code == 403
        assert exc_info.value.detail["code"] == SandboxErrorCodes.K8S_QUOTA_EXCEEDED
        assert "exceeded quota" in exc_info.value.detail["message"]
        k8s_service.workload_provider.delete_workload.assert_called_once()

@contextmanager
def _fake_wait_clock(k8s_service):
    """Drive _wait_for_sandbox_ready with a virtual clock instead of real sleeps.

    Switches the provider to the polling path (no watch subscription) so the
    loop's delays go through asyncio.sleep, then makes that sleep advance a
    virtual monotonic clock. Timeout and deadline logic is exercised
    instantly and deterministically.

    The mocked monotonic clock is anchored to the real timeline: the event
    loop's scheduler derives its timer deadlines from time.monotonic too, so
    a constant mock would freeze loop timers (asyncio.wait_for would never
    fire). Anchoring keeps both clocks consistent on one advancing timeline.
    """
    k8s_service.workload_provider.subscribe_workload.return_value = None
    clock = SimpleNamespace(now=0.0)
    anchor = time.monotonic()

    async def advance_clock(seconds: float) -> None:
        clock.now += seconds

    with (
        patch(
            "opensandbox_server.services.k8s.kubernetes_service.time.monotonic",
            side_effect=lambda: anchor + clock.now,
        ),
        patch(
            "opensandbox_server.services.k8s.kubernetes_service.asyncio.sleep",
            new=advance_clock,
        ),
    ):
        yield clock


def _pending_status():
    return {
        "state": "Pending",
        "reason": "",
        "message": "Still pending",
        "last_transition_at": datetime.now(timezone.utc),
    }


def _waiting_pod(name="sbx-pod-0", namespace="test-namespace"):
    return SimpleNamespace(
        metadata=SimpleNamespace(name=name, namespace=namespace),
        status=SimpleNamespace(
            conditions=[
                SimpleNamespace(
                    type="PodScheduled",
                    status="False",
                    reason="Unschedulable",
                    message="0/3 nodes are available: 3 Insufficient cpu.",
                )
            ],
            init_container_statuses=[
                SimpleNamespace(
                    name="execd-installer",
                    state=SimpleNamespace(
                        waiting=None,
                        terminated=SimpleNamespace(exit_code=0, reason="Completed", message=None),
                    ),
                )
            ],
            container_statuses=[
                SimpleNamespace(
                    name="sandbox",
                    state=SimpleNamespace(
                        waiting=SimpleNamespace(
                            reason="ImagePullBackOff",
                            message='Back-off pulling image "registry.invalid/app:v1"',
                        ),
                        terminated=None,
                    ),
                )
            ],
        ),
    )


def _warning_event(reason, message, ts):
    return SimpleNamespace(
        reason=reason,
        message=message,
        last_timestamp=ts,
        event_time=None,
        first_timestamp=None,
    )


class TestCreateTimeoutStartupDetails:
    """Pod failure reasons are captured before the timed-out workload is deleted (#2417)."""

    async def _wait_timeout(self, k8s_service, mock_workload) -> HTTPException:
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = _pending_status()
        # A tiny real timeout: these tests assert on the timeout error's
        # detail-collection behavior, which runs on real asyncio.wait_for
        # timers that a fake monotonic clock would freeze.
        with pytest.raises(HTTPException) as exc_info:
            await k8s_service._wait_for_sandbox_ready(
                "test-sandbox-123", timeout_seconds=0.05, poll_interval_seconds=0.01
            )
        return exc_info.value

    @pytest.mark.asyncio
    async def test_timeout_reports_pod_failure_reasons(self, k8s_service, mock_workload):
        k8s_service.k8s_client.list_pods.return_value = [_waiting_pod()]
        core_v1 = k8s_service.k8s_client.get_core_v1_api.return_value
        core_v1.list_namespaced_event.return_value = SimpleNamespace(
            items=[
                _warning_event("Failed", "Failed to pull image: not found", "2026-10-27T01:00:00Z"),
                _warning_event("FailedScheduling", "0/3 nodes are available", "2026-10-27T01:00:05Z"),
                _warning_event("Failed", "Failed to pull image: not found", "2026-10-27T00:59:00Z"),
            ]
        )

        exc = await self._wait_timeout(k8s_service, mock_workload)

        assert exc.status_code == 504
        detail = cast(dict[str, str], exc.detail)
        assert detail["code"] == SandboxErrorCodes.K8S_POD_READY_TIMEOUT
        message = detail["message"]
        assert message.startswith("Timeout waiting for sandbox test-sandbox-123 to be Running with IP.")
        assert "Pod startup details: pod sbx-pod-0:" in message
        assert "not scheduled: Unschedulable (0/3 nodes are available: 3 Insufficient cpu.)" in message
        assert 'container sandbox waiting: ImagePullBackOff (Back-off pulling image "registry.invalid/app:v1")' in message
        # A completed init container is not a failure reason.
        assert "execd-installer" not in message
        # Newest event first; duplicates folded.
        assert message.index("event FailedScheduling") < message.index("event Failed (")
        assert message.count("Failed to pull image") == 1
        k8s_service.k8s_client.list_pods.assert_called_once_with(
            namespace="test-namespace",
            label_selector="opensandbox.io/id=test-sandbox-123",
        )
        _, kwargs = core_v1.list_namespaced_event.call_args
        assert kwargs["field_selector"] == "involvedObject.name=sbx-pod-0,type=Warning"

    @pytest.mark.asyncio
    async def test_timeout_reports_missing_pod_with_workload_events(
        self, k8s_service, mock_workload
    ):
        k8s_service.k8s_client.list_pods.return_value = []
        core_v1 = k8s_service.k8s_client.get_core_v1_api.return_value
        core_v1.list_namespaced_event.return_value = SimpleNamespace(
            items=[
                _warning_event(
                    "FailedCreate",
                    'pods "sbx-pod-0" is forbidden: exceeded quota',
                    "2026-10-27T01:00:00Z",
                )
            ]
        )

        exc = await self._wait_timeout(k8s_service, mock_workload)

        assert exc.status_code == 504
        message = cast(dict[str, str], exc.detail)["message"]
        assert "Pod startup details: no pod found for sandbox" in message
        assert (
            'workload test-sandbox-123: event FailedCreate (pods "sbx-pod-0" is forbidden: exceeded quota)'
            in message
        )
        k8s_service.k8s_client.read_pod.assert_not_called()
        _, kwargs = core_v1.list_namespaced_event.call_args
        assert kwargs["field_selector"] == "involvedObject.name=test-sandbox-123,type=Warning"

    @pytest.mark.asyncio
    async def test_timeout_message_unchanged_when_detail_lookup_fails(
        self, k8s_service, mock_workload
    ):
        k8s_service.k8s_client.list_pods.side_effect = ApiException(status=403, reason="Forbidden")

        exc = await self._wait_timeout(k8s_service, mock_workload)

        assert exc.status_code == 504
        detail = cast(dict[str, str], exc.detail)
        assert detail["code"] == SandboxErrorCodes.K8S_POD_READY_TIMEOUT
        assert "Pod startup details" not in detail["message"]
        assert detail["message"].startswith("Timeout waiting for sandbox test-sandbox-123")

    @pytest.mark.asyncio
    async def test_slow_detail_lookup_is_bounded(self, k8s_service, mock_workload):
        release = threading.Event()

        def _slow_list_pods(**kwargs):
            release.wait(1.0)
            return [_waiting_pod()]

        k8s_service.k8s_client.list_pods.side_effect = _slow_list_pods

        try:
            with patch(
                "opensandbox_server.services.k8s.kubernetes_service._STARTUP_DETAILS_TIMEOUT_SECONDS",
                0.05,
            ):
                started = time.monotonic()
                exc = await self._wait_timeout(k8s_service, mock_workload)
                elapsed = time.monotonic() - started
        finally:
            # Release the abandoned to_thread worker promptly so it does not
            # stall executor shutdown at session teardown.
            release.set()

        assert exc.status_code == 504
        assert "Pod startup details" not in cast(dict[str, str], exc.detail)["message"]
        assert elapsed < 0.9

    @pytest.mark.asyncio
    async def test_create_collects_details_before_deleting_workload(
        self, k8s_service, create_sandbox_request, mock_workload
    ):
        calls: list[str] = []
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-sandbox-123",
            "uid": "abc-123",
        }
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = _pending_status()
        k8s_service.app_config.kubernetes.sandbox_create_timeout_seconds = 1
        k8s_service.app_config.kubernetes.sandbox_create_poll_interval_seconds = 0.1

        def _list_pods(**kwargs):
            calls.append("list_pods")
            return [_waiting_pod()]

        k8s_service.k8s_client.list_pods.side_effect = _list_pods
        k8s_service.workload_provider.delete_workload.side_effect = (
            lambda *args, **kwargs: calls.append("delete_workload")
        )

        with _fake_wait_clock(k8s_service), pytest.raises(HTTPException) as exc_info:
            await k8s_service.create_sandbox(create_sandbox_request)

        assert exc_info.value.status_code == 504
        assert "ImagePullBackOff" in cast(dict[str, str], exc_info.value.detail)["message"]
        assert calls == ["list_pods", "delete_workload"]


class TestKubernetesSandboxServiceRenew:
    def test_renew_expiration_rejects_manual_cleanup_sandbox(self, k8s_service):
        k8s_service.workload_provider.get_workload.return_value = MagicMock()
        k8s_service.workload_provider.get_expiration.return_value = None
        request = MagicMock(expires_at=datetime.now(timezone.utc) + timedelta(hours=1))

        with pytest.raises(HTTPException) as exc_info:
            k8s_service.renew_expiration("test-sandbox-id", request)

        assert exc_info.value.status_code == 409
        assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_EXPIRATION
        assert (
            exc_info.value.detail["message"]
            == "Sandbox test-sandbox-id does not have automatic expiration enabled."
        )

class TestGetSandbox:

    @pytest.mark.parametrize(
        ("pod_condition_status", "pod_reason", "expected_reason"),
        [
            ("True", "PodDisrupted", "PodDisrupted"),
            ("True", "ContainerFailed", "ContainerFailed"),
            ("True", None, "FAILED"),
            ("False", "PodDisrupted", "FAILED"),
        ],
    )
    def test_lifecycle_reports_pod_failure_reason(
        self, client, auth_headers, monkeypatch, k8s_service, mock_workload,
        pod_condition_status, pod_reason, expected_reason,
    ):
        pod_message = "Pod sandbox-0 container main exited with code 137 (Error); pod reason=Evicted"
        if pod_reason == "PodDisrupted":
            pod_message += "; disruption=TerminationByKubelet"
        pod_condition = {"type": "PodFailed", "status": pod_condition_status, "message": pod_message}
        if pod_reason is not None:
            pod_condition["reason"] = pod_reason
        mock_workload["status"] = {
            "phase": "Failed",
            "conditions": [
                {"type": "ResumeFailed", "status": "True", "reason": "PodStartFailed", "message": "Resume failed"},
                pod_condition,
            ],
        }
        k8s_service.workload_provider = BatchSandboxProvider(k8s_service.k8s_client)
        k8s_service.k8s_client.get_custom_object.return_value = mock_workload
        k8s_service.k8s_client.list_custom_objects.return_value = [mock_workload]
        monkeypatch.setattr(lifecycle, "sandbox_service", k8s_service)

        response = client.get("/v1/sandboxes/test-sandbox-123", headers=auth_headers)
        assert response.status_code == 200
        sandbox_status = response.json()["status"]
        assert sandbox_status["state"] == "Failed"
        assert sandbox_status["reason"] == expected_reason
        assert sandbox_status["message"] == (pod_message if pod_condition_status == "True" else "Resume failed")

        response = client.get("/v1/sandboxes", headers=auth_headers)
        assert response.status_code == 200
        assert response.json()["items"][0]["status"] == sandbox_status
    
    def test_get_existing_sandbox_succeeds(self, k8s_service, mock_workload):
        mock_workload["spec"] = {
            "template": {
                "spec": {
                    "nodeSelector": {
                        "kubernetes.io/os": "linux",
                        "kubernetes.io/arch": "amd64",
                    }
                }
            }
        }
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = "10.0.0.1:8080"
        k8s_service.workload_provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)
        
        sandbox = k8s_service.get_sandbox("test-sandbox-123")
        
        assert sandbox.id == "test-sandbox-123"
        assert sandbox.status.state == "Running"
        assert sandbox.platform is not None
        assert sandbox.platform.os == "linux"
        assert sandbox.platform.arch == "amd64"
    
    def test_get_nonexistent_sandbox_raises_404(self, k8s_service):
        k8s_service.workload_provider.get_workload.return_value = None
        
        with pytest.raises(HTTPException) as exc_info:
            k8s_service.get_sandbox("nonexistent-id")
        
        assert exc_info.value.status_code == 404
        assert "not found" in exc_info.value.detail["message"].lower()

    def test_get_sandbox_extracts_platform_from_affinity(self, k8s_service, mock_workload):
        mock_workload["spec"] = {
            "template": {
                "spec": {
                    "affinity": {
                        "nodeAffinity": {
                            "requiredDuringSchedulingIgnoredDuringExecution": {
                                "nodeSelectorTerms": [
                                    {
                                        "matchExpressions": [
                                            {
                                                "key": "kubernetes.io/os",
                                                "operator": "In",
                                                "values": ["linux"],
                                            },
                                            {
                                                "key": "kubernetes.io/arch",
                                                "operator": "In",
                                                "values": ["amd64"],
                                            },
                                        ]
                                    }
                                ]
                            }
                        }
                    }
                }
            }
        }
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)

        sandbox = k8s_service.get_sandbox("test-sandbox-123")

        assert sandbox.platform is not None
        assert sandbox.platform.os == "linux"
        assert sandbox.platform.arch == "amd64"

    def test_get_sandbox_uses_template_platform_constraints(self, k8s_service, mock_workload):
        mock_workload["spec"] = {
            "template": {
                "spec": {
                    "nodeSelector": {
                        "kubernetes.io/os": "linux",
                        "kubernetes.io/arch": "arm64",
                    }
                }
            }
        }
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)
        sandbox = k8s_service.get_sandbox("test-sandbox-123")

        assert sandbox.platform is not None
        assert sandbox.platform.os == "linux"
        assert sandbox.platform.arch == "arm64"

    def test_get_sandbox_merges_selector_and_affinity_platform_constraints(self, k8s_service, mock_workload):
        mock_workload["spec"] = {
            "template": {
                "spec": {
                    "nodeSelector": {
                        "kubernetes.io/os": "linux",
                    },
                    "affinity": {
                        "nodeAffinity": {
                            "requiredDuringSchedulingIgnoredDuringExecution": {
                                "nodeSelectorTerms": [
                                    {
                                        "matchExpressions": [
                                            {
                                                "key": "kubernetes.io/arch",
                                                "operator": "In",
                                                "values": ["arm64"],
                                            }
                                        ]
                                    }
                                ]
                            }
                        }
                    },
                }
            }
        }
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)
        sandbox = k8s_service.get_sandbox("test-sandbox-123")

        assert sandbox.platform is not None
        assert sandbox.platform.os == "linux"
        assert sandbox.platform.arch == "arm64"

    def test_get_sandbox_returns_null_platform_for_default_scheduling(self, k8s_service, mock_workload):
        mock_workload["spec"] = {
            "template": {
                "spec": {
                    # no nodeSelector/nodeAffinity constraints
                }
            }
        }
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)
        sandbox = k8s_service.get_sandbox("test-sandbox-123")

        assert sandbox.platform is None

class TestDeleteSandbox:
    
    def test_delete_existing_sandbox_succeeds(self, k8s_service, mock_workload):
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.delete_workload.return_value = None

        k8s_service.delete_sandbox("test-sandbox-id")
        
        k8s_service.workload_provider.delete_workload.assert_called_once_with(
            sandbox_id="test-sandbox-id",
            namespace=k8s_service.namespace
        )
    
    def test_delete_nonexistent_sandbox_raises_404(self, k8s_service):
        k8s_service.workload_provider.delete_workload.side_effect = Exception("Sandbox not found")

        with pytest.raises(HTTPException) as exc_info:
            k8s_service.delete_sandbox("nonexistent-id")

        assert exc_info.value.status_code == 404

    def test_delete_sandbox_removes_managed_pvcs(self, k8s_service, mock_workload):
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.delete_workload.return_value = None

        pvc = MagicMock()
        pvc.metadata = MagicMock(name="metadata")
        pvc.metadata.name = "auto-data"
        k8s_service.k8s_client.list_pvcs.return_value = [pvc]

        k8s_service.delete_sandbox("test-sandbox-id")

        selector = (
            f"{SANDBOX_MANAGED_VOLUMES_LABEL}=server,"
            f"{SANDBOX_ID_LABEL}=test-sandbox-id"
        )
        k8s_service.k8s_client.list_pvcs.assert_called_once_with(
            k8s_service.namespace,
            label_selector=selector,
        )
        k8s_service.k8s_client.delete_pvc.assert_called_once_with(
            k8s_service.namespace,
            "auto-data",
            uid=None,
        )

    def test_delete_sandbox_skips_pvc_cleanup_on_transient_error(self, k8s_service):
        # A non-404 delete failure must NOT trigger PVC deletion: the workload
        # is still using them.
        k8s_service.workload_provider.delete_workload.side_effect = Exception(
            "kubernetes api server unavailable"
        )

        with pytest.raises(HTTPException):
            k8s_service.delete_sandbox("flaky-id")

        k8s_service.k8s_client.list_pvcs.assert_not_called()
        k8s_service.k8s_client.delete_pvc.assert_not_called()

    def test_delete_sandbox_sweeps_orphaned_pvcs_on_404(self, k8s_service):
        # If the workload is already gone, we still sweep orphaned managed PVCs
        # so a retry after a partial cleanup heals state.
        k8s_service.workload_provider.delete_workload.side_effect = Exception(
            "Sandbox not found"
        )

        pvc = MagicMock()
        pvc.metadata = MagicMock(name="metadata")
        pvc.metadata.name = "orphan-pvc"
        k8s_service.k8s_client.list_pvcs.return_value = [pvc]

        with pytest.raises(HTTPException) as exc_info:
            k8s_service.delete_sandbox("ghost-id")
        assert exc_info.value.status_code == 404

        k8s_service.k8s_client.delete_pvc.assert_called_once_with(
            k8s_service.namespace,
            "orphan-pvc",
            uid=None,
        )

    def test_delete_sandbox_retries_transient_pvc_list_error(self, k8s_service, monkeypatch):
        monkeypatch.setattr(kubernetes_service_module, "_PVC_CLEANUP_RETRY_DELAYS_SECONDS", (0, 0))
        k8s_service.workload_provider.delete_workload.side_effect = Exception("Sandbox not found")
        k8s_service.k8s_client.list_pvcs.side_effect = [
            ApiException(status=503),
            [_managed_pvc("orphan-pvc", "uid-orphan")],
        ]

        with pytest.raises(HTTPException):
            k8s_service.delete_sandbox("ghost-id")

        k8s_service.k8s_client.delete_pvc.assert_called_once_with(
            k8s_service.namespace, "orphan-pvc", uid="uid-orphan"
        )

    def test_delete_sandbox_pvc_cleanup_is_best_effort(self, k8s_service, mock_workload):
        # list_pvcs failure (e.g. 403) must not break sandbox deletion.
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.delete_workload.return_value = None
        k8s_service.k8s_client.list_pvcs.side_effect = Exception("forbidden")

        k8s_service.delete_sandbox("test-sandbox-id")
        k8s_service.k8s_client.delete_pvc.assert_not_called()


def _workload_with_pvc_inventory(value):
    return {"metadata": {"name": "sbx", "annotations": {SANDBOX_MANAGED_PVCS_ANNOTATION: value}}}


def _managed_pvc(name, uid, sandbox_id="sbx", *, managed_by="server", deleting=False):
    return SimpleNamespace(
        metadata=SimpleNamespace(
            name=name,
            uid=uid,
            labels={SANDBOX_MANAGED_VOLUMES_LABEL: managed_by, SANDBOX_ID_LABEL: sandbox_id},
            deletion_timestamp="2026-01-01T00:00:00Z" if deleting else None,
        )
    )


class TestDeleteSandboxPvcInventory:
    """delete_sandbox uses the inventory recorded on the workload instead of a PVC LIST."""

    def _delete(self, k8s_service, inventory, sandbox_id="sbx"):
        k8s_service.workload_provider.delete_workload.return_value = _workload_with_pvc_inventory(
            inventory
        )
        k8s_service.delete_sandbox(sandbox_id)

    def test_empty_inventory_sends_no_pvc_requests(self, k8s_service):
        self._delete(k8s_service, "[]")

        k8s_service.k8s_client.list_pvcs.assert_not_called()
        k8s_service.k8s_client.get_pvc.assert_not_called()
        k8s_service.k8s_client.delete_pvc.assert_not_called()

    def test_known_claims_are_read_by_name_and_deleted_with_uid(self, k8s_service):
        k8s_service.k8s_client.get_pvc.side_effect = lambda ns, name: _managed_pvc(name, f"uid-{name}")

        self._delete(k8s_service, '[{"name":"a","uid":"uid-a"},{"name":"b","uid":"uid-b"}]')

        k8s_service.k8s_client.list_pvcs.assert_not_called()
        assert [c.args for c in k8s_service.k8s_client.get_pvc.call_args_list] == [
            (k8s_service.namespace, "a"),
            (k8s_service.namespace, "b"),
        ]
        assert [c for c in k8s_service.k8s_client.delete_pvc.call_args_list] == [
            ((k8s_service.namespace, "a"), {"uid": "uid-a"}),
            ((k8s_service.namespace, "b"), {"uid": "uid-b"}),
        ]

    @pytest.mark.parametrize(
        "pvc",
        [
            None,
            _managed_pvc("a", "uid-replaced"),
            _managed_pvc("a", "uid-a", sandbox_id="other"),
            _managed_pvc("a", "uid-a", managed_by="user"),
            _managed_pvc("a", "uid-a", deleting=True),
        ],
        ids=["gone", "uid-mismatch", "other-sandbox", "unlabeled", "terminating"],
    )
    def test_claim_that_is_gone_or_not_ours_is_not_deleted(self, k8s_service, pvc):
        k8s_service.k8s_client.get_pvc.return_value = pvc

        self._delete(k8s_service, '[{"name":"a","uid":"uid-a"}]')

        k8s_service.k8s_client.list_pvcs.assert_not_called()
        k8s_service.k8s_client.delete_pvc.assert_not_called()

    def test_claim_gone_before_delete_is_not_logged_as_deleted(self, k8s_service):
        # The app logger does not propagate, so attach a handler directly.
        k8s_service.k8s_client.get_pvc.return_value = _managed_pvc("a", "uid-a")
        k8s_service.k8s_client.delete_pvc.return_value = False
        records: list = []
        handler = logging.Handler(level=logging.INFO)
        handler.emit = records.append
        kubernetes_service_module.logger.addHandler(handler)
        try:
            self._delete(k8s_service, '[{"name":"a","uid":"uid-a"}]')
        finally:
            kubernetes_service_module.logger.removeHandler(handler)

        messages = [r.getMessage() for r in records]
        assert not any("deleted managed PVC" in m for m in messages)
        assert any("already gone" in m for m in messages)

    def test_precondition_conflict_continues_with_next_claim(self, k8s_service):
        k8s_service.k8s_client.get_pvc.side_effect = lambda ns, name: _managed_pvc(name, f"uid-{name}")
        k8s_service.k8s_client.delete_pvc.side_effect = [ApiException(status=409), None]

        self._delete(k8s_service, '[{"name":"a","uid":"uid-a"},{"name":"b","uid":"uid-b"}]')

        assert k8s_service.k8s_client.delete_pvc.call_count == 2

    @pytest.mark.parametrize(
        ("status", "waits"),
        [(408, [0.5, 1.0]), (429, [0.5, 1.0]), (500, [0.5, 1.0]), (400, [])],
    )
    def test_only_transient_errors_are_retried(self, k8s_service, monkeypatch, status, waits):
        slept = []
        monkeypatch.setattr(kubernetes_service_module.time, "sleep", slept.append)
        k8s_service.k8s_client.get_pvc.side_effect = ApiException(status=status)

        with patch.object(kubernetes_service_module.logger, "info") as log_info:
            self._delete(k8s_service, '[{"name":"a","uid":"uid-a"}]')

        assert slept == waits
        messages = [call.args[0] for call in log_info.call_args_list]
        assert [message for message in messages if "retrying" in message] == [
            f"Failed to read managed PVC 'a' (HTTP {status}), retrying in {wait}s" for wait in waits
        ]

    def test_persistent_read_errors_stop_after_bounded_retries(self, k8s_service, monkeypatch):
        monkeypatch.setattr(kubernetes_service_module, "_PVC_CLEANUP_RETRY_DELAYS_SECONDS", (0, 0))
        k8s_service.k8s_client.get_pvc.side_effect = ApiException(status=503)

        self._delete(k8s_service, '[{"name":"a","uid":"uid-a"}]')

        assert k8s_service.k8s_client.get_pvc.call_count == 3
        k8s_service.k8s_client.delete_pvc.assert_not_called()

    def test_read_forbidden_stops_cleanup_without_list(self, k8s_service):
        k8s_service.k8s_client.get_pvc.side_effect = ApiException(status=403)

        self._delete(k8s_service, '[{"name":"a","uid":"uid-a"},{"name":"b","uid":"uid-b"}]')

        assert k8s_service.k8s_client.get_pvc.call_count == 1
        k8s_service.k8s_client.list_pvcs.assert_not_called()
        k8s_service.k8s_client.delete_pvc.assert_not_called()

    @pytest.mark.parametrize(
        "workload",
        [
            None,
            {"metadata": {"name": "sbx"}},
            {"metadata": {"name": "sbx", "annotations": {"opensandbox.io/extensions.foo": "bar"}}},
            _workload_with_pvc_inventory("garbage"),
        ],
        ids=["provider-returned-nothing", "pre-upgrade-no-annotations", "pre-upgrade-other-annotations", "malformed"],
    )
    def test_unknown_inventory_falls_back_to_label_discovery(self, k8s_service, workload):
        k8s_service.workload_provider.delete_workload.return_value = workload
        k8s_service.k8s_client.list_pvcs.return_value = [_managed_pvc("orphan", "uid-o")]

        k8s_service.delete_sandbox("sbx")

        k8s_service.k8s_client.list_pvcs.assert_called_once()
        k8s_service.k8s_client.delete_pvc.assert_called_once_with(
            k8s_service.namespace, "orphan", uid="uid-o"
        )

    def test_retry_after_workload_gone_falls_back_to_label_discovery(self, k8s_service):
        # The inventory left with the workload; an empty-inventory sandbox
        # still needs discovery here because the record no longer exists.
        k8s_service.workload_provider.delete_workload.side_effect = Exception("Sandbox not found")
        k8s_service.k8s_client.list_pvcs.return_value = []

        with pytest.raises(HTTPException) as exc_info:
            k8s_service.delete_sandbox("sbx")

        assert exc_info.value.status_code == 404
        k8s_service.k8s_client.list_pvcs.assert_called_once()


class TestEnsurePvcVolumes:
    """_ensure_pvc_volumes labels auto-created PVCs for later cleanup."""

    def _make_volume(
        self,
        claim_name: str,
        *,
        create_if_not_exists: bool = True,
        delete_on_sandbox_termination: bool = True,
    ):
        vol = MagicMock()
        vol.pvc = MagicMock()
        vol.pvc.claim_name = claim_name
        vol.pvc.create_if_not_exists = create_if_not_exists
        vol.pvc.delete_on_sandbox_termination = delete_on_sandbox_termination
        vol.pvc.storage = None
        vol.pvc.access_modes = None
        vol.pvc.storage_class = None
        return vol

    def test_opt_in_pvc_carries_managed_and_id_labels(self, k8s_service):
        # deleteOnSandboxTermination=true: PVC is labeled so cleanup will sweep it.
        k8s_service.k8s_client.get_pvc.return_value = None  # doesn't exist
        k8s_service.k8s_client.create_pvc.return_value = None

        k8s_service._ensure_pvc_volumes(
            [self._make_volume("data-claim", delete_on_sandbox_termination=True)],
            sandbox_id="sandbox-xyz",
        )

        k8s_service.k8s_client.create_pvc.assert_called_once()
        _ns, body = k8s_service.k8s_client.create_pvc.call_args.args
        labels = body.metadata.labels or {}
        assert labels.get(SANDBOX_MANAGED_VOLUMES_LABEL) == "server"
        assert labels.get(SANDBOX_ID_LABEL) == "sandbox-xyz"

    def test_opt_out_pvc_is_not_labeled_for_cleanup(self, k8s_service):
        # deleteOnSandboxTermination=false (default): PVC is created but not
        # labeled, so _cleanup_managed_pvcs will leave it alone.
        k8s_service.k8s_client.get_pvc.return_value = None
        k8s_service.k8s_client.create_pvc.return_value = None

        k8s_service._ensure_pvc_volumes(
            [self._make_volume("durable-claim", delete_on_sandbox_termination=False)],
            sandbox_id="sandbox-xyz",
        )

        k8s_service.k8s_client.create_pvc.assert_called_once()
        _ns, body = k8s_service.k8s_client.create_pvc.call_args.args
        labels = body.metadata.labels or {}
        assert SANDBOX_MANAGED_VOLUMES_LABEL not in labels
        assert SANDBOX_ID_LABEL not in labels

    def test_existing_pvc_is_not_labeled_or_modified(self, k8s_service):
        # Pre-existing PVC: get returns non-None, create must not be called.
        existing = MagicMock()
        existing.metadata.labels = {}  # unlabeled = user-managed, allow reuse
        k8s_service.k8s_client.get_pvc.return_value = existing

        k8s_service._ensure_pvc_volumes(
            [self._make_volume("existing-claim")],
            sandbox_id="sandbox-xyz",
        )

        k8s_service.k8s_client.create_pvc.assert_not_called()

    def test_existing_pvc_managed_by_other_sandbox_is_rejected_409(self, k8s_service):
        # If a PVC is already labeled as managed by another sandbox, allowing
        # this sandbox to mount it would let the owner's cleanup (label sweep
        # or ownerReference GC on CR delete/TTL) delete the volume out from
        # under us. Reject 409 instead.
        from opensandbox_server.services.constants import (
            SANDBOX_ID_LABEL,
            SANDBOX_MANAGED_VOLUMES_LABEL,
        )

        existing = MagicMock()
        existing.metadata.labels = {
            SANDBOX_MANAGED_VOLUMES_LABEL: "server",
            SANDBOX_ID_LABEL: "other-sandbox",
        }
        k8s_service.k8s_client.get_pvc.return_value = existing

        with pytest.raises(HTTPException) as exc_info:
            k8s_service._ensure_pvc_volumes(
                [self._make_volume("shared-claim", delete_on_sandbox_termination=True)],
                sandbox_id="sandbox-xyz",
            )

        assert exc_info.value.status_code == 409
        k8s_service.k8s_client.create_pvc.assert_not_called()

    def test_existing_pvc_owned_by_other_is_rejected_even_without_create_if_not_exists(
        self, k8s_service
    ):
        # ``createIfNotExists=false`` mounts a user-named PVC. If that PVC
        # happens to be labeled as managed by another sandbox, the new
        # sandbox would still be exposed to the owner's cleanup. The pre-pass
        # must catch this for ALL PVC mounts, not just create-if-not-exists.
        from opensandbox_server.services.constants import (
            SANDBOX_ID_LABEL,
            SANDBOX_MANAGED_VOLUMES_LABEL,
        )

        existing = MagicMock()
        existing.metadata.labels = {
            SANDBOX_MANAGED_VOLUMES_LABEL: "server",
            SANDBOX_ID_LABEL: "other-sandbox",
        }
        k8s_service.k8s_client.get_pvc.return_value = existing

        with pytest.raises(HTTPException) as exc_info:
            k8s_service._ensure_pvc_volumes(
                [self._make_volume("borrowed-claim", create_if_not_exists=False)],
                sandbox_id="sandbox-xyz",
            )

        assert exc_info.value.status_code == 409
        k8s_service.k8s_client.create_pvc.assert_not_called()

    def test_pre_pass_get_pvc_403_fails_closed(self, k8s_service):
        # Without 'get' on PVCs the ownership pre-pass cannot verify whether
        # the claim is already labeled by another sandbox. Silently skipping
        # would let a request with createIfNotExists=false mount someone
        # else's managed PVC, exposing it to the owner's cleanup. Refuse
        # with 500 — RBAC misconfig is a persistent server-side error, not
        # something retrying will fix.
        from kubernetes.client import ApiException

        k8s_service.k8s_client.get_pvc.side_effect = ApiException(
            status=403, reason="Forbidden"
        )

        with pytest.raises(HTTPException) as exc_info:
            k8s_service._ensure_pvc_volumes(
                [self._make_volume("unknown-owner", create_if_not_exists=False)],
                sandbox_id="sandbox-xyz",
            )

        assert exc_info.value.status_code == 500
        k8s_service.k8s_client.create_pvc.assert_not_called()

    def test_pvc_create_server_error_returns_internal_error(self, k8s_service):
        from kubernetes.client import ApiException

        k8s_service.k8s_client.get_pvc.return_value = None
        k8s_service.k8s_client.create_pvc.side_effect = ApiException(
            status=500, reason="Internal Server Error"
        )

        with pytest.raises(HTTPException) as exc_info:
            k8s_service._ensure_pvc_volumes(
                [self._make_volume("data-claim")], sandbox_id="sandbox-xyz"
            )

        assert exc_info.value.status_code == 500
        assert exc_info.value.detail == {
            "code": SandboxErrorCodes.INTERNAL_ERROR,
            "message": "Failed to auto-create PVC 'data-claim': Internal Server Error",
        }

    def test_create_race_409_fails_closed_when_winner_pvc_already_gone(
        self, k8s_service
    ):
        # Winner created the PVC, our create raced and 409'd, then the
        # winner's own failure cleanup deleted the PVC before our re-fetch
        # could observe it. Proceeding would let the workload reference a
        # missing claim and fail at pod scheduling; raise 503 so the caller
        # retries and their fresh pre-pass sees the absent PVC.
        from kubernetes.client import ApiException

        # Pre-pass sees absent; create_pvc loses race with 409; re-fetch returns None.
        k8s_service.k8s_client.get_pvc.side_effect = [None, None]
        k8s_service.k8s_client.create_pvc.side_effect = ApiException(status=409, reason="AlreadyExists")

        with pytest.raises(HTTPException) as exc_info:
            k8s_service._ensure_pvc_volumes(
                [self._make_volume("contested-claim", delete_on_sandbox_termination=True)],
                sandbox_id="sandbox-b",
            )

        assert exc_info.value.status_code == 503

    def test_create_race_409_fails_closed_when_re_fetch_fails(self, k8s_service):
        # If the post-409 ownership re-check itself fails (transient/403),
        # we cannot confirm the winner didn't label the PVC for another
        # sandbox. Silently proceeding could mount hostile storage; raise
        # 503 instead so the caller can retry.
        from kubernetes.client import ApiException

        # Pre-pass sees absent; create_pvc loses race with 409; re-fetch fails.
        k8s_service.k8s_client.get_pvc.side_effect = [None, Exception("network blip")]
        k8s_service.k8s_client.create_pvc.side_effect = ApiException(status=409, reason="AlreadyExists")

        with pytest.raises(HTTPException) as exc_info:
            k8s_service._ensure_pvc_volumes(
                [self._make_volume("contested-claim", delete_on_sandbox_termination=True)],
                sandbox_id="sandbox-b",
            )

        assert exc_info.value.status_code == 503

    def test_create_race_409_re_checks_ownership_and_rejects_other_winner(
        self, k8s_service
    ):
        # Two concurrent creates: both see the PVC absent, A wins the create
        # and labels it for sandbox A, B's create raises 409. B must re-fetch
        # and apply the same managed-by-other guard, otherwise B silently
        # mounts A's labeled PVC and A's cleanup will reap it under B.
        from kubernetes.client import ApiException
        from opensandbox_server.services.constants import (
            SANDBOX_ID_LABEL,
            SANDBOX_MANAGED_VOLUMES_LABEL,
        )

        racer = MagicMock()
        racer.metadata.labels = {
            SANDBOX_MANAGED_VOLUMES_LABEL: "server",
            SANDBOX_ID_LABEL: "sandbox-a",
        }
        # First get_pvc (pre-pass) sees nothing; second (post-409) sees A's labeled PVC.
        k8s_service.k8s_client.get_pvc.side_effect = [None, racer]
        k8s_service.k8s_client.create_pvc.side_effect = ApiException(status=409, reason="AlreadyExists")

        with pytest.raises(HTTPException) as exc_info:
            k8s_service._ensure_pvc_volumes(
                [self._make_volume("contested-claim", delete_on_sandbox_termination=True)],
                sandbox_id="sandbox-b",
            )

        assert exc_info.value.status_code == 409

    def test_existing_pvc_labeled_by_same_sandbox_is_allowed(self, k8s_service):
        # Idempotent retry: same sandbox_id label on the existing PVC means
        # the previous create_sandbox attempt got partway and the user is
        # retrying. Don't 409 ourselves.
        from opensandbox_server.services.constants import (
            SANDBOX_ID_LABEL,
            SANDBOX_MANAGED_VOLUMES_LABEL,
        )

        existing = MagicMock()
        existing.metadata.labels = {
            SANDBOX_MANAGED_VOLUMES_LABEL: "server",
            SANDBOX_ID_LABEL: "sandbox-xyz",
        }
        k8s_service.k8s_client.get_pvc.return_value = existing

        k8s_service._ensure_pvc_volumes(
            [self._make_volume("retried-claim", delete_on_sandbox_termination=True)],
            sandbox_id="sandbox-xyz",
        )

        k8s_service.k8s_client.create_pvc.assert_not_called()

    def test_conflicting_delete_flag_is_rejected_400(self, k8s_service):
        # Same claim mounted twice with different delete flags must fail
        # 400 before any side effects: otherwise the first occurrence wins
        # and either leaks (opt-in then opt-out) or unexpectedly deletes
        # (opt-out then opt-in).
        with pytest.raises(HTTPException) as exc_info:
            k8s_service._ensure_pvc_volumes(
                [
                    self._make_volume("shared", delete_on_sandbox_termination=True),
                    self._make_volume("shared", delete_on_sandbox_termination=False),
                ],
                sandbox_id="sandbox-xyz",
            )

        assert exc_info.value.status_code == 400
        k8s_service.k8s_client.create_pvc.assert_not_called()

    def test_conflicting_create_flag_is_rejected_400(self, k8s_service):
        with pytest.raises(HTTPException) as exc_info:
            k8s_service._ensure_pvc_volumes(
                [
                    self._make_volume("shared", create_if_not_exists=True),
                    self._make_volume("shared", create_if_not_exists=False),
                ],
                sandbox_id="sandbox-xyz",
            )

        assert exc_info.value.status_code == 400
        k8s_service.k8s_client.create_pvc.assert_not_called()

    def test_duplicate_claim_with_matching_flags_is_allowed(self, k8s_service):
        # Mounting the same claim at multiple paths is legitimate as long as
        # the provisioning flags agree.
        k8s_service.k8s_client.get_pvc.return_value = None
        k8s_service.k8s_client.create_pvc.return_value = None

        k8s_service._ensure_pvc_volumes(
            [
                self._make_volume("shared", delete_on_sandbox_termination=True),
                self._make_volume("shared", delete_on_sandbox_termination=True),
            ],
            sandbox_id="sandbox-xyz",
        )

        # Only one PVC is created despite two mounts (dedup by claim).
        k8s_service.k8s_client.create_pvc.assert_called_once()


class TestCreateSandboxPvcFailureCleanup:
    """Auto-created PVCs are swept when sandbox creation fails before returning."""

    @pytest.mark.asyncio
    @pytest.mark.parametrize("cancellation_mode", ["asyncio", "anyio"])
    @pytest.mark.parametrize(
        ("blocked_write", "delete_status"),
        [
            ("pvc", None),
            ("workload", None),
            ("workload", 404),
            ("workload", 503),
            ("owner_reference", None),
            ("owner_reference", 404),
        ],
    )
    async def test_cancellation_settles_in_flight_write_before_rollback(
        self, k8s_service, blocked_write, delete_status, cancellation_mode
    ):
        request = self._request_with_pvc().model_copy(update={"timeout": None})
        loop = asyncio.get_running_loop()
        entered = asyncio.Event()
        release = threading.Event()
        writes = []

        def record_write(stage):
            if stage == blocked_write:
                loop.call_soon_threadsafe(entered.set)
                if not release.wait(timeout=5):
                    raise TimeoutError(f"test did not release {stage}")
            writes.append(stage)

        def create_pvc(*args):
            record_write("pvc")
            return [ManagedPvc("auto-data", "uid-auto")]

        def create_workload(**kwargs):
            record_write("workload")
            return {"name": kwargs["sandbox_id"], "uid": "test-uid"}

        def delete_workload(sandbox_id, namespace):
            writes.append("delete")
            if delete_status is not None:
                raise ApiException(status=delete_status)

        k8s_service.workload_provider.create_workload.side_effect = create_workload
        k8s_service.workload_provider.delete_workload.side_effect = delete_workload
        with (
            patch.object(k8s_service, "_ensure_pvc_volumes", side_effect=create_pvc),
            patch.object(k8s_service, "_attach_pvc_owner_references", side_effect=lambda *_: record_write("owner_reference")),
            patch.object(k8s_service, "_cleanup_managed_pvcs", side_effect=lambda *_: writes.append("sweep")),
        ):
            if cancellation_mode == "anyio":
                try:
                    async with anyio.create_task_group() as group:
                        group.start_soon(k8s_service.create_sandbox, request)
                        await asyncio.wait_for(entered.wait(), timeout=5)
                        group.cancel_scope.cancel()
                        with anyio.CancelScope(shield=True):
                            await asyncio.sleep(0)
                            release.set()
                finally:
                    release.set()
            else:
                test_tasks = asyncio.all_tasks()
                creation = asyncio.create_task(k8s_service.create_sandbox(request))
                try:
                    await asyncio.wait_for(entered.wait(), timeout=5)
                    creation.cancel()
                    await asyncio.sleep(0)
                    # Event-loop shutdown cancels the request and any tasks it spawned.
                    for task in asyncio.all_tasks() - test_tasks:
                        task.cancel()
                    await asyncio.sleep(0)
                    release.set()
                    with pytest.raises(asyncio.CancelledError):
                        await asyncio.wait_for(creation, timeout=5)
                finally:
                    release.set()
                    if not creation.done():
                        creation.cancel()
                        await asyncio.gather(creation, return_exceptions=True)

        stages = ["pvc", "workload", "owner_reference"]
        expected = stages[: stages.index(blocked_write) + 1]
        if blocked_write != "pvc":
            expected.append("delete")
        if delete_status != 503:
            expected.append("sweep")
        assert writes == expected

    @pytest.mark.asyncio
    @pytest.mark.parametrize("cancellation_mode", ["asyncio", "anyio"])
    @pytest.mark.parametrize("delete_status", [None, 404, 503])
    async def test_cancellation_during_wait_for_ready_rolls_back_and_sweeps_pvcs(
        self, k8s_service, cancellation_mode, delete_status
    ):
        request = self._request_with_pvc().model_copy(update={"timeout": None})
        waiting = asyncio.Event()
        writes: list[str] = []

        def delete_workload(sandbox_id, namespace):
            writes.append("delete")
            if delete_status is not None:
                raise ApiException(status=delete_status)

        async def blocked_wait(**kwargs):
            writes.append("wait_ready")
            waiting.set()
            await asyncio.Future()

        k8s_service.workload_provider.create_workload.side_effect = (
            lambda **kw: (writes.append("workload"), {"name": kw["sandbox_id"], "uid": "u"})[1]
        )
        k8s_service.workload_provider.delete_workload.side_effect = delete_workload
        with (
            patch.object(k8s_service, "_ensure_pvc_volumes", side_effect=lambda *_: (writes.append("pvc"), [ManagedPvc("p", "uid-p")])[1]),
            patch.object(k8s_service, "_attach_pvc_owner_references", side_effect=lambda *_: writes.append("owner_ref")),
            patch.object(k8s_service, "_wait_for_sandbox_ready", side_effect=blocked_wait),
            patch.object(k8s_service, "_cleanup_managed_pvcs", side_effect=lambda *_: writes.append("sweep")),
        ):
            if cancellation_mode == "anyio":
                async with anyio.create_task_group() as group:
                    group.start_soon(k8s_service.create_sandbox, request)
                    await asyncio.wait_for(waiting.wait(), timeout=5)
                    group.cancel_scope.cancel()
            else:
                creation = asyncio.create_task(k8s_service.create_sandbox(request))
                await asyncio.wait_for(waiting.wait(), timeout=5)
                creation.cancel()
                with pytest.raises(asyncio.CancelledError):
                    await asyncio.wait_for(creation, timeout=5)

        expected = ["pvc", "workload", "owner_ref", "wait_ready", "delete"]
        if delete_status != 503:
            expected.append("sweep")
        assert writes == expected

    def _request_with_pvc(self):
        from opensandbox_server.api.schema import (
            CreateSandboxRequest,
            ImageSpec,
            PVC,
            ResourceLimits,
            Volume,
        )

        return CreateSandboxRequest(
            image=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash", "-c", "sleep 3600"],
            timeout=3600,
            resourceLimits=ResourceLimits(root={"cpu": "1", "memory": "1Gi"}),
            volumes=[
                Volume(
                    name="data",
                    mountPath="/data",
                    pvc=PVC(
                        claimName="auto-data",
                        createIfNotExists=True,
                        deleteOnSandboxTermination=True,
                    ),
                ),
            ],
        )

    @pytest.mark.asyncio
    async def test_shared_pvc_mixed_read_only_mounts_are_allowed(
        self, k8s_service, mock_workload
    ):
        from opensandbox_server.api.schema import (
            CreateSandboxRequest,
            ImageSpec,
            PVC,
            ResourceLimits,
            Volume,
        )

        request = CreateSandboxRequest(
            image=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash", "-c", "sleep 3600"],
            timeout=3600,
            resourceLimits=ResourceLimits(root={"cpu": "1", "memory": "1Gi"}),
            volumes=[
                Volume(
                    name="shared-skills",
                    mountPath="/data/skills",
                    subPath="common/skills",
                    readOnly=True,
                    pvc=PVC(
                        claimName="auto-data",
                        createIfNotExists=True,
                        deleteOnSandboxTermination=True,
                    ),
                ),
                Volume(
                    name="shared-user",
                    mountPath="/data/user",
                    subPath="user1",
                    readOnly=False,
                    pvc=PVC(
                        claimName="auto-data",
                        createIfNotExists=True,
                        deleteOnSandboxTermination=True,
                    ),
                ),
            ],
        )
        k8s_service.k8s_client.get_pvc.return_value = None
        k8s_service.k8s_client.create_pvc.return_value = None
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-id",
            "uid": "abc",
        }
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Pod is running",
            "last_transition_at": datetime.now(timezone.utc),
        }

        with patch.object(k8s_service, "_wait_for_sandbox_ready", return_value=mock_workload):
            response = await k8s_service.create_sandbox(request)

        assert response.id is not None
        k8s_service.k8s_client.create_pvc.assert_called_once()
        k8s_service.workload_provider.create_workload.assert_called_once()

    @pytest.mark.asyncio
    async def test_pool_ref_with_volumes_rejected_before_pvc_creation(
        self, k8s_service
    ):
        # BatchSandbox poolRef + volumes is invalid. validate_create_request
        # must run before _ensure_pvc_volumes so no auto-created PVCs leak.
        from opensandbox_server.api.schema import (
            CreateSandboxRequest,
            ImageSpec,
            PVC,
            ResourceLimits,
            Volume,
        )
        from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider

        provider = BatchSandboxProvider(k8s_service.k8s_client, k8s_service.app_config)
        provider.create_workload = MagicMock()
        k8s_service.workload_provider = provider

        request = CreateSandboxRequest(
            image=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash", "-c", "sleep 3600"],
            timeout=3600,
            resourceLimits=ResourceLimits(root={"cpu": "1", "memory": "1Gi"}),
            extensions={"poolRef": "my-pool"},
            volumes=[
                Volume(
                    name="data",
                    mountPath="/data",
                    pvc=PVC(
                        claimName="auto-data",
                        createIfNotExists=True,
                        deleteOnSandboxTermination=True,
                    ),
                ),
            ],
        )

        with pytest.raises(HTTPException) as exc_info:
            await k8s_service.create_sandbox(request)

        assert exc_info.value.status_code == 400
        k8s_service.k8s_client.get_custom_object.assert_not_called()
        k8s_service.k8s_client.create_pvc.assert_not_called()
        provider.create_workload.assert_not_called()

    @pytest.mark.asyncio
    async def test_pvc_cleanup_runs_when_wait_for_ready_rollback_reports_not_found(
        self, k8s_service, mock_workload
    ):
        # The CR can disappear between create_workload returning and the
        # readiness rollback (e.g. controller deletes it on a short sandbox
        # ``timeout`` before ``sandbox_create_timeout_seconds``). The rollback
        # then gets "not found" — same safe state as a successful delete,
        # so PVCs must still be swept.
        k8s_service.k8s_client.get_pvc.return_value = None
        k8s_service.k8s_client.create_pvc.return_value = None
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-id",
            "uid": "abc",
        }
        k8s_service.workload_provider.delete_workload.side_effect = Exception(
            "BatchSandbox 'test-id' not found"
        )

        async def _raise_ready(*args, **kwargs):
            raise HTTPException(
                status_code=500,
                detail={"code": "X", "message": "pod never ready"},
            )

        with patch.object(k8s_service, "_wait_for_sandbox_ready", _raise_ready):
            with patch.object(k8s_service, "_cleanup_managed_pvcs") as mock_cleanup:
                with pytest.raises(HTTPException):
                    await k8s_service.create_sandbox(self._request_with_pvc())

        mock_cleanup.assert_called_once()

    @pytest.mark.asyncio
    async def test_pvc_cleanup_runs_when_wait_for_ready_fails(
        self, k8s_service, mock_workload
    ):
        # PVC creation succeeds, workload is created, but the pod never
        # becomes ready and _wait_for_sandbox_ready raises. The create API
        # returns no id, so the caller cannot trigger delete_sandbox — the
        # server must sweep the labeled PVC itself.
        k8s_service.k8s_client.get_pvc.return_value = None
        k8s_service.k8s_client.create_pvc.return_value = None
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-id",
            "uid": "abc",
        }

        async def _raise_ready(*args, **kwargs):
            raise HTTPException(
                status_code=500,
                detail={"code": "X", "message": "pod never ready"},
            )

        with patch.object(k8s_service, "_wait_for_sandbox_ready", _raise_ready):
            with patch.object(k8s_service, "_cleanup_managed_pvcs") as mock_cleanup:
                with pytest.raises(HTTPException):
                    await k8s_service.create_sandbox(self._request_with_pvc())

        mock_cleanup.assert_called_once()

    @pytest.mark.asyncio
    async def test_pvc_cleanup_skipped_when_rollback_delete_workload_fails(
        self, k8s_service, mock_workload
    ):
        # _wait_for_sandbox_ready raises after create_workload succeeded, then
        # the rollback delete_workload also raises (e.g. transient API error).
        # The CR is still alive in the cluster — sweeping its PVCs would leave
        # a live workload referencing missing storage. ownerReference GC will
        # reclaim them once the CR is eventually deleted.
        k8s_service.k8s_client.get_pvc.return_value = None
        k8s_service.k8s_client.create_pvc.return_value = None
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-id",
            "uid": "abc",
            "apiVersion": "sandbox.opensandbox.io/v1alpha1",
            "kind": "BatchSandbox",
        }
        k8s_service.workload_provider.delete_workload.side_effect = Exception(
            "transient api error"
        )

        async def _raise_ready(*args, **kwargs):
            raise HTTPException(
                status_code=500,
                detail={"code": "X", "message": "pod never ready"},
            )

        with patch.object(k8s_service, "_wait_for_sandbox_ready", _raise_ready):
            with patch.object(k8s_service, "_cleanup_managed_pvcs") as mock_cleanup:
                with pytest.raises(HTTPException):
                    await k8s_service.create_sandbox(self._request_with_pvc())

        mock_cleanup.assert_not_called()

    @pytest.mark.asyncio
    async def test_pvc_cleanup_runs_when_create_workload_raises_and_rollback_succeeds(
        self, k8s_service
    ):
        # ``create_workload`` may have created the CR before raising; on any
        # non-ValueError we attempt rollback delete_workload. When that
        # rollback succeeds (or the CR never existed), the CR is gone and
        # the labeled PVCs can be safely swept.
        k8s_service.k8s_client.get_pvc.return_value = None
        k8s_service.k8s_client.create_pvc.return_value = None
        k8s_service.workload_provider.create_workload.side_effect = Exception(
            "workload api 500"
        )
        k8s_service.workload_provider.delete_workload.return_value = None

        with patch.object(k8s_service, "_cleanup_managed_pvcs") as mock_cleanup:
            with pytest.raises(HTTPException):
                await k8s_service.create_sandbox(self._request_with_pvc())

        k8s_service.workload_provider.delete_workload.assert_called_once()
        mock_cleanup.assert_called_once()

    @pytest.mark.asyncio
    async def test_pvc_cleanup_runs_when_rollback_reports_not_found(
        self, k8s_service
    ):
        # ``create_workload`` raised after the provider's internal rollback
        # already deleted the CR (e.g. BatchSandboxProvider deletes the CR
        # itself after imagePullSecret fails, then re-raises). Our outer
        # rollback then gets "not found" — that's the same safe state as a
        # successful delete, so PVCs must still be swept.
        k8s_service.k8s_client.get_pvc.return_value = None
        k8s_service.k8s_client.create_pvc.return_value = None
        k8s_service.workload_provider.create_workload.side_effect = Exception(
            "workload api 500"
        )
        k8s_service.workload_provider.delete_workload.side_effect = Exception(
            "BatchSandbox 'sandbox-x' not found"
        )

        with patch.object(k8s_service, "_cleanup_managed_pvcs") as mock_cleanup:
            with pytest.raises(HTTPException):
                await k8s_service.create_sandbox(self._request_with_pvc())

        mock_cleanup.assert_called_once()

    @pytest.mark.asyncio
    async def test_pvc_cleanup_skipped_when_create_workload_raises_and_rollback_fails(
        self, k8s_service
    ):
        # ``create_workload`` raised and the rollback delete_workload also
        # raised — CR may still be alive. Skip the PVC sweep so we don't
        # yank storage from a live workload; the user's delete_sandbox
        # retry path will reclaim PVCs once the CR is confirmed gone.
        k8s_service.k8s_client.get_pvc.return_value = None
        k8s_service.k8s_client.create_pvc.return_value = None
        k8s_service.workload_provider.create_workload.side_effect = Exception(
            "workload api 500"
        )
        k8s_service.workload_provider.delete_workload.side_effect = Exception(
            "rollback also failed"
        )

        with patch.object(k8s_service, "_cleanup_managed_pvcs") as mock_cleanup:
            with pytest.raises(HTTPException):
                await k8s_service.create_sandbox(self._request_with_pvc())

        mock_cleanup.assert_not_called()

    @pytest.mark.asyncio
    async def test_pvc_cleanup_runs_when_create_workload_raises_value_error(
        self, k8s_service
    ):
        # Provider convention: ValueError == preflight failure with no CR
        # touched (e.g. AgentSandboxProvider rejecting windows platform).
        # PVCs we just labeled are orphans we must sweep, without needing
        # rollback delete_workload.
        k8s_service.k8s_client.get_pvc.return_value = None
        k8s_service.k8s_client.create_pvc.return_value = None
        k8s_service.workload_provider.create_workload.side_effect = ValueError(
            "platform.os=windows not supported by this provider"
        )

        with patch.object(k8s_service, "_cleanup_managed_pvcs") as mock_cleanup:
            with pytest.raises(HTTPException) as exc_info:
                await k8s_service.create_sandbox(self._request_with_pvc())

        assert exc_info.value.status_code == 400
        # No rollback needed (no CR), but PVC cleanup still runs.
        k8s_service.workload_provider.delete_workload.assert_not_called()
        mock_cleanup.assert_called_once()

    @pytest.mark.asyncio
    async def test_pvc_cleanup_does_not_run_on_success(
        self, k8s_service, mock_workload
    ):
        # On the success path the caller owns the sandbox and any auto-created
        # PVCs; the server must not double-sweep them.
        k8s_service.k8s_client.get_pvc.return_value = None
        k8s_service.k8s_client.create_pvc.return_value = None
        k8s_service.workload_provider.create_workload.return_value = {
            "name": "test-id",
            "uid": "abc",
        }
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = "10.0.0.1:8080"
        k8s_service.workload_provider.get_expiration.return_value = (
            datetime.now(timezone.utc) + timedelta(hours=1)
        )

        with patch.object(k8s_service, "_cleanup_managed_pvcs") as mock_cleanup:
            await k8s_service.create_sandbox(self._request_with_pvc())

        mock_cleanup.assert_not_called()


class TestCreateSandboxPvcInventory:
    """create_sandbox records the managed-PVC inventory on the workload."""

    def _stub_success(self, k8s_service):
        k8s_service.workload_provider.create_workload.return_value = {"name": "test-id", "uid": "abc"}
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Running",
            "last_transition_at": datetime.now(timezone.utc),
        }

    def _recorded_annotations(self, k8s_service):
        return k8s_service.workload_provider.create_workload.call_args.kwargs["annotations"] or {}

    @pytest.mark.asyncio
    async def test_sandbox_without_volumes_records_empty_inventory(
        self, k8s_service, create_sandbox_request, mock_workload
    ):
        self._stub_success(k8s_service)
        with patch.object(k8s_service, "_wait_for_sandbox_ready", return_value=mock_workload):
            await k8s_service.create_sandbox(create_sandbox_request)

        assert self._recorded_annotations(k8s_service)[SANDBOX_MANAGED_PVCS_ANNOTATION] == "[]"
        k8s_service.k8s_client.get_pvc.assert_not_called()

    @pytest.mark.asyncio
    async def test_created_managed_pvc_is_recorded_with_uid(self, k8s_service, mock_workload):
        self._stub_success(k8s_service)
        k8s_service.k8s_client.get_pvc.return_value = None
        k8s_service.k8s_client.create_pvc.return_value = SimpleNamespace(
            metadata=SimpleNamespace(uid="uid-auto")
        )
        with patch.object(k8s_service, "_wait_for_sandbox_ready", return_value=mock_workload):
            await k8s_service.create_sandbox(TestCreateSandboxPvcFailureCleanup()._request_with_pvc())

        assert json.loads(self._recorded_annotations(k8s_service)[SANDBOX_MANAGED_PVCS_ANNOTATION]) == [
            {"name": "auto-data", "uid": "uid-auto"}
        ]

    @pytest.mark.asyncio
    async def test_created_pvc_without_uid_leaves_inventory_unknown(self, k8s_service, mock_workload):
        self._stub_success(k8s_service)
        k8s_service.k8s_client.get_pvc.return_value = None
        k8s_service.k8s_client.create_pvc.return_value = None
        with patch.object(k8s_service, "_wait_for_sandbox_ready", return_value=mock_workload):
            await k8s_service.create_sandbox(TestCreateSandboxPvcFailureCleanup()._request_with_pvc())

        assert SANDBOX_MANAGED_PVCS_ANNOTATION not in self._recorded_annotations(k8s_service)

    @pytest.mark.asyncio
    async def test_rollback_after_provisioning_uses_known_inventory(self, k8s_service):
        k8s_service.k8s_client.get_pvc.return_value = None
        k8s_service.k8s_client.create_pvc.return_value = SimpleNamespace(
            metadata=SimpleNamespace(uid="uid-auto")
        )
        k8s_service.workload_provider.create_workload.side_effect = ValueError("preflight")

        with patch.object(k8s_service, "_cleanup_managed_pvcs") as mock_cleanup:
            with pytest.raises(HTTPException):
                await k8s_service.create_sandbox(TestCreateSandboxPvcFailureCleanup()._request_with_pvc())

        assert mock_cleanup.call_args.args[1] == [ManagedPvc("auto-data", "uid-auto")]

    @pytest.mark.asyncio
    async def test_rollback_retries_transient_pvc_errors(self, k8s_service, monkeypatch):
        monkeypatch.setattr(kubernetes_service_module, "_PVC_CLEANUP_RETRY_DELAYS_SECONDS", (0, 0))
        client = k8s_service.k8s_client

        def create_pvc(_namespace, body):
            pvc = _managed_pvc("auto-data", "uid-auto", body.metadata.labels[SANDBOX_ID_LABEL])
            client.get_pvc.side_effect = [ApiException(status=503), ApiException(status=429), pvc]
            return pvc

        client.create_pvc.side_effect = create_pvc
        client.get_pvc.side_effect = [None]
        client.delete_pvc.side_effect = [ApiException(status=503), True]
        k8s_service.workload_provider.create_workload.side_effect = ValueError("preflight")

        with pytest.raises(HTTPException):
            await k8s_service.create_sandbox(TestCreateSandboxPvcFailureCleanup()._request_with_pvc())

        assert client.delete_pvc.call_count == 2
        client.delete_pvc.assert_called_with(k8s_service.namespace, "auto-data", uid="uid-auto")

    @pytest.mark.asyncio
    async def test_partial_provisioning_failure_uses_label_discovery(self, k8s_service):
        k8s_service.k8s_client.get_pvc.return_value = None
        k8s_service.k8s_client.create_pvc.side_effect = ApiException(status=500, reason="boom")

        with patch.object(k8s_service, "_cleanup_managed_pvcs") as mock_cleanup:
            with pytest.raises(HTTPException):
                await k8s_service.create_sandbox(TestCreateSandboxPvcFailureCleanup()._request_with_pvc())

        assert mock_cleanup.call_args.args[1] is None
        k8s_service.workload_provider.create_workload.assert_not_called()


class TestAttachPvcOwnerReferences:
    """OwnerReferences let K8s GC sweep PVCs on controller-driven CR deletion (TTL)."""

    def test_patches_each_managed_pvc_with_owner_ref(self, k8s_service):
        k8s_service._attach_pvc_owner_references(
            [ManagedPvc("pvc-a", "uid-a"), ManagedPvc("pvc-b", "uid-b")],
            {
                "name": "sandbox-1",
                "uid": "owner-uid",
                "apiVersion": "sandbox.opensandbox.io/v1alpha1",
                "kind": "BatchSandbox",
            },
        )

        assert k8s_service.k8s_client.patch_pvc.call_count == 2
        for call in k8s_service.k8s_client.patch_pvc.call_args_list:
            ns, name, body = call.args
            assert ns == k8s_service.namespace
            owner_ref = body["metadata"]["ownerReferences"][0]
            assert owner_ref["uid"] == "owner-uid"
            assert owner_ref["name"] == "sandbox-1"
            assert owner_ref["kind"] == "BatchSandbox"
            assert owner_ref["apiVersion"] == "sandbox.opensandbox.io/v1alpha1"
            # blockOwnerDeletion=False so PVC delete failures don't stall CR delete.
            assert owner_ref["blockOwnerDeletion"] is False
            # The immutable UID rejects the patch if the claim was replaced.
            assert body["metadata"]["uid"] == f"uid-{name[-1]}"

    def test_patch_without_known_uid_omits_uid_guard(self, k8s_service):
        k8s_service._attach_pvc_owner_references(
            [ManagedPvc("pvc-a", None)],
            {"name": "s", "uid": "u", "apiVersion": "g/v", "kind": "K"},
        )

        _ns, _name, body = k8s_service.k8s_client.patch_pvc.call_args.args
        assert "uid" not in body["metadata"]

    def test_no_patch_when_no_managed_pvcs(self, k8s_service):
        k8s_service._attach_pvc_owner_references([], {"name": "s", "uid": "u", "apiVersion": "g/v", "kind": "K"})
        k8s_service.k8s_client.patch_pvc.assert_not_called()

    def test_patch_failure_is_best_effort(self, k8s_service):
        # Patch failure must not propagate — the sandbox is already created.
        k8s_service.k8s_client.patch_pvc.side_effect = Exception("forbidden")

        k8s_service._attach_pvc_owner_references(
            [ManagedPvc("pvc-a", "uid-a")],
            {"name": "s", "uid": "u", "apiVersion": "g/v", "kind": "K"},
        )

    def test_skips_when_owner_info_incomplete(self, k8s_service):
        # If the workload provider didn't return full owner info, we must not
        # produce a malformed ownerReference. Label-based cleanup remains.
        k8s_service._attach_pvc_owner_references(
            [ManagedPvc("pvc-a", "uid-a")],
            {"name": "s", "uid": "u"},  # missing apiVersion/kind
        )
        k8s_service.k8s_client.patch_pvc.assert_not_called()


class TestListSandboxes:
    def test_deleting_batchsandbox_status_in_list_and_get(self, k8s_service, mock_workload):
        from opensandbox_server.api.schema import PaginationRequest, SandboxFilter
        from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider

        deletion_timestamp = datetime(2026, 10, 8, 10, tzinfo=timezone.utc)
        mock_workload["metadata"]["deletionTimestamp"] = deletion_timestamp.isoformat()
        mock_workload["status"] = {"phase": "Pending", "ready": 0}
        provider = k8s_service.workload_provider
        provider.list_workloads.return_value = [mock_workload]
        provider.get_workload.return_value = mock_workload
        provider.get_status.side_effect = BatchSandboxProvider(MagicMock()).get_status
        provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)

        request = ListSandboxesRequest(
            filter=SandboxFilter(state=["Stopping"]), pagination=PaginationRequest(page=1, page_size=20)
        )
        response = k8s_service.list_sandboxes(request)
        assert response.pagination.total_items == 1
        assert len(response.items) == 1
        sandbox = k8s_service.get_sandbox("test-sandbox-123")
        for result in (response.items[0], sandbox):
            assert result.status.state == "Stopping"
            assert result.status.reason == "DELETING"
            assert result.status.last_transition_at == deletion_timestamp

        request.filter.state = ["Pending"]
        assert not k8s_service.list_sandboxes(request).items

    
    def test_list_all_sandboxes_succeeds(self, k8s_service, mock_workload):
        k8s_service.workload_provider.list_workloads.return_value = [mock_workload]
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = "10.0.0.1:8080"
        k8s_service.workload_provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)
        
        from opensandbox_server.api.schema import PaginationRequest
        request = ListSandboxesRequest(pagination=PaginationRequest(page=1, page_size=20))
        response = k8s_service.list_sandboxes(request)
        
        assert len(response.items) == 1
        assert response.items[0].id == "test-sandbox-123"
        assert response.pagination.total_items == 1

    def test_list_sandboxes_appends_metadata_filters_to_label_selector(
        self, k8s_service, mock_workload
    ):
        mock_workload["metadata"]["labels"] = {
            "opensandbox.io/id": "test-sandbox-123",
            "team": "infra",
            "env": "prod",
        }
        k8s_service.workload_provider.list_workloads.return_value = [mock_workload]
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = "10.0.0.1:8080"
        k8s_service.workload_provider.get_expiration.return_value = (
            datetime.now(timezone.utc) + timedelta(hours=1)
        )

        request = ListSandboxesRequest(
            filter=SandboxFilter(metadata={"team": "infra", "env": "prod"}),
            pagination=PaginationRequest(page=1, page_size=20),
        )
        response = k8s_service.list_sandboxes(request)

        assert len(response.items) == 1
        k8s_service.workload_provider.list_workloads.assert_called_with(
            namespace="test-namespace",
            label_selector="opensandbox.io/id,env=prod,team=infra",
        )

    def test_list_sandboxes_omits_unexpressible_metadata_filters_from_selector_but_filters_in_python(
        self, k8s_service, mock_workload
    ):
        import copy

        matching_workload = copy.deepcopy(mock_workload)
        matching_workload["metadata"]["name"] = "sbx-match"
        matching_workload["metadata"]["labels"] = {
            "opensandbox.io/id": "sbx-match",
            "team": "infra",
            "desc": "has spaces in value",
        }

        non_matching_workload = copy.deepcopy(mock_workload)
        non_matching_workload["metadata"]["name"] = "sbx-nomatch"
        non_matching_workload["metadata"]["labels"] = {
            "opensandbox.io/id": "sbx-nomatch",
            "team": "infra",
            "desc": "different desc",
        }

        k8s_service.workload_provider.list_workloads.return_value = [
            matching_workload,
            non_matching_workload,
        ]
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = "10.0.0.1:8080"
        k8s_service.workload_provider.get_expiration.return_value = (
            datetime.now(timezone.utc) + timedelta(hours=1)
        )

        request = ListSandboxesRequest(
            filter=SandboxFilter(metadata={"team": "infra", "desc": "has spaces in value"}),
            pagination=PaginationRequest(page=1, page_size=20),
        )
        response = k8s_service.list_sandboxes(request)

        k8s_service.workload_provider.list_workloads.assert_called_with(
            namespace="test-namespace",
            label_selector="opensandbox.io/id,team=infra",
        )
        assert len(response.items) == 1
        assert response.items[0].id == "sbx-match"
    
    def test_list_sandboxes_with_pagination(self, k8s_service, mock_workload):
        workloads = []
        for i in range(10):
            workload = {
                "metadata": {
                    "name": f"sandbox-{i}",
                    "uid": f"uid-{i}",
                    "labels": {
                        "opensandbox.io/id": f"sandbox-{i}",
                    },
                    "annotations": mock_workload["metadata"]["annotations"].copy(),
                    "creationTimestamp": datetime.now(timezone.utc).isoformat(),
                },
                "spec": {},
                "status": {},
            }
            workloads.append(workload)
        
        k8s_service.workload_provider.list_workloads.return_value = workloads
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = "10.0.0.1:8080"
        k8s_service.workload_provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)
        
        from opensandbox_server.api.schema import PaginationRequest
        request = ListSandboxesRequest(pagination=PaginationRequest(page=1, page_size=5))
        response = k8s_service.list_sandboxes(request)
        
        assert len(response.items) == 5
        assert response.pagination.page == 1
        assert response.pagination.page_size == 5
        assert response.pagination.total_items == 10
        assert response.pagination.total_pages == 2
    
    def test_list_sandboxes_sorted_by_creation_time(self, k8s_service, mock_workload):
        base_time = datetime.now(timezone.utc)
        workloads = []
        
        creation_times = [
            base_time - timedelta(hours=5),  # Oldest
            base_time - timedelta(hours=2),
            base_time - timedelta(hours=1),
            base_time - timedelta(minutes=30),
            base_time,  # Newest
        ]
        
        for i, created_at in enumerate(creation_times):
            workload = {
                "metadata": {
                    "name": f"sandbox-{i}",
                    "uid": f"uid-{i}",
                    "labels": {
                        "opensandbox.io/id": f"sandbox-{i}",
                    },
                    "annotations": mock_workload["metadata"]["annotations"].copy(),
                    "creationTimestamp": created_at.isoformat(),
                },
                "spec": {},
                "status": {},
            }
            workloads.append(workload)
        
        k8s_service.workload_provider.list_workloads.return_value = workloads
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = "10.0.0.1:8080"
        k8s_service.workload_provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)
        
        from opensandbox_server.api.schema import PaginationRequest
        request = ListSandboxesRequest(pagination=PaginationRequest(page=1, page_size=10))
        response = k8s_service.list_sandboxes(request)
        
        assert len(response.items) == 5
        
        assert response.items[0].id == "sandbox-4"  # Newest
        assert response.items[1].id == "sandbox-3"
        assert response.items[2].id == "sandbox-2"
        assert response.items[3].id == "sandbox-1"
        assert response.items[4].id == "sandbox-0"  # Oldest
        
        for i in range(len(response.items) - 1):
            assert response.items[i].created_at >= response.items[i + 1].created_at

    def test_list_sandboxes_returns_null_platform_for_default_scheduling(self, k8s_service):
        workloads = [
            {
                "metadata": {
                    "name": "sandbox-1",
                    "uid": "uid-1",
                    "labels": {"opensandbox.io/id": "sandbox-1"},
                    "annotations": {},
                    "creationTimestamp": datetime.now(timezone.utc).isoformat(),
                },
                "spec": {
                    "template": {
                        "spec": {
                            # Default scheduling: no nodeSelector/nodeAffinity constraints.
                        }
                    }
                },
                "status": {},
            }
        ]
        k8s_service.workload_provider.list_workloads.return_value = workloads
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)
        from opensandbox_server.api.schema import PaginationRequest
        request = ListSandboxesRequest(pagination=PaginationRequest(page=1, page_size=10))
        response = k8s_service.list_sandboxes(request)

        assert len(response.items) == 1
        assert response.items[0].platform is None

class TestRenewExpiration:

    @pytest.mark.parametrize(
        "provider,field",
        [(BatchSandboxProvider, "expireTime"), (AgentSandboxProvider, "shutdownTime")],
    )
    @pytest.mark.parametrize(
        "cached_minutes,manual_minutes,patch_versions",
        [(1, 2, ["1", "2"]), (1, 60, ["1"]), (60, 2, ["2"]), (60, 45, [])],
    )
    def test_access_renewal_rechecks_expiration_before_skipping_or_retrying(
        self, k8s_service, provider, field, cached_minutes, manual_minutes, patch_versions
    ):
        from opensandbox_server.api.schema import RenewSandboxExpirationRequest

        client = k8s_service.k8s_client
        k8s_service.workload_provider = provider(client)
        now = datetime.now(timezone.utc)
        cached = now + timedelta(minutes=cached_minutes)
        candidate = now + timedelta(minutes=5)
        manual = now + timedelta(minutes=manual_minutes)

        def get_workload(*, use_cache=True, **kwargs):
            version, deadline = ("1", cached) if use_cache else ("2", manual)
            return {
                "metadata": {"name": "sandbox-1", "resourceVersion": version},
                "spec": {field: deadline.isoformat()},
            }

        client.get_custom_object.side_effect = get_workload
        if cached < candidate:
            client.patch_custom_object.side_effect = [ApiException(status=409), {}]

        response = k8s_service.renew_expiration(
            "sandbox-1", RenewSandboxExpirationRequest(expires_at=candidate), extend_only=True
        )

        assert response.expires_at == max(candidate, manual)
        assert client.get_custom_object.call_args.kwargs["use_cache"] is False
        patches = [call.kwargs["body"] for call in client.patch_custom_object.call_args_list]
        assert patches == [
            {"metadata": {"resourceVersion": version}, "spec": {field: candidate.isoformat()}}
            for version in patch_versions
        ]

    def test_access_renewal_rejects_custom_provider_without_atomic_extension(self, k8s_service):
        from opensandbox_server.api.schema import RenewSandboxExpirationRequest
        from opensandbox_server.services.k8s.workload_provider import WorkloadProvider

        now = datetime.now(timezone.utc)
        manual = now + timedelta(minutes=60)
        candidate = now + timedelta(minutes=5)
        update = MagicMock()

        class CustomProvider(WorkloadProvider):
            create_workload = delete_workload = list_workloads = MagicMock()
            get_status = get_endpoint_info = MagicMock()
            get_workload = MagicMock(return_value=SimpleNamespace())
            get_expiration = MagicMock(return_value=now + timedelta(minutes=2))
            update_expiration = update

        k8s_service.workload_provider = CustomProvider()
        k8s_service.renew_expiration("sandbox-1", RenewSandboxExpirationRequest(expires_at=manual))

        # The cached snapshot still shows two minutes after the manual renewal.
        with pytest.raises(HTTPException) as exc_info:
            k8s_service.renew_expiration(
                "sandbox-1", RenewSandboxExpirationRequest(expires_at=candidate), extend_only=True
            )

        assert exc_info.value.status_code == 501
        update.assert_called_once_with(
            sandbox_id="sandbox-1", namespace=k8s_service.namespace, expires_at=manual
        )

    @pytest.mark.parametrize(
        "delta_seconds",
        [-600, 0, 600, 7200],
        ids=["shorten", "unchanged", "extend", "above-create-limit"],
    )
    def test_renew_sets_future_timestamp_without_create_limit(
        self, k8s_service, mock_workload, delta_seconds
    ):
        from opensandbox_server.api.schema import RenewSandboxExpirationRequest

        k8s_service.app_config.server.max_sandbox_timeout_seconds = 3600
        current_expiration = datetime.now(timezone.utc) + timedelta(minutes=30)
        new_expiration = current_expiration + timedelta(seconds=delta_seconds)
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        k8s_service.workload_provider.get_expiration.return_value = current_expiration

        response = k8s_service.renew_expiration(
            "test-sandbox-id", RenewSandboxExpirationRequest(expiresAt=new_expiration)
        )

        assert response.expires_at == new_expiration
        k8s_service.workload_provider.update_expiration.assert_called_once_with(
            sandbox_id="test-sandbox-id",
            namespace=k8s_service.namespace,
            expires_at=new_expiration,
        )
    
    def test_renew_with_past_time_raises_error(self, k8s_service, mock_workload):
        past_time = datetime.now(timezone.utc) - timedelta(hours=1)
        
        k8s_service.workload_provider.get_workload.return_value = mock_workload
        
        from opensandbox_server.api.schema import RenewSandboxExpirationRequest
        request = RenewSandboxExpirationRequest(expires_at=past_time)
        
        with pytest.raises(HTTPException) as exc_info:
            k8s_service.renew_expiration("test-sandbox-id", request)
        
        assert exc_info.value.status_code == 400

    def test_renew_returns_409_when_sandbox_has_no_expiration(self, k8s_service):
        k8s_service.workload_provider.get_workload.return_value = MagicMock()
        k8s_service.workload_provider.get_expiration.return_value = None
        from opensandbox_server.api.schema import RenewSandboxExpirationRequest
        request = RenewSandboxExpirationRequest(
            expires_at=datetime.now(timezone.utc) + timedelta(hours=1)
        )

        with pytest.raises(HTTPException) as exc_info:
            k8s_service.renew_expiration("no-ttl-sandbox", request)

        assert exc_info.value.status_code == 409
        assert "does not have automatic expiration" in exc_info.value.detail["message"]
        k8s_service.workload_provider.update_expiration.assert_not_called()


    def test_renew_returns_409_when_sandbox_is_being_deleted(self, k8s_service):
        # GET reports Stopping; extending the expiry of an object on its way out
        # would tell the caller the sandbox lives on.
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {"name": "sbx", "deletionTimestamp": "2026-12-10T10:33:47Z"},
            "spec": {"expireTime": "2026-12-10T11:00:00Z"},
        }
        from opensandbox_server.api.schema import RenewSandboxExpirationRequest
        request = RenewSandboxExpirationRequest(
            expires_at=datetime.now(timezone.utc) + timedelta(hours=1)
        )

        with pytest.raises(HTTPException) as exc_info:
            k8s_service.renew_expiration("sbx", request)

        assert exc_info.value.status_code == 409
        assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_STATE
        k8s_service.workload_provider.update_expiration.assert_not_called()


def _signed_gateway(
    route_mode: Literal["wildcard", "header", "uri"] = "wildcard",
) -> IngressConfig:
    address = "*.sandbox.example.com" if route_mode == "wildcard" else "gateway.sandbox.example.com"
    return IngressConfig(
        mode="gateway",
        gateway=GatewayConfig(address=address, route=GatewayRouteModeConfig(mode=route_mode)),
        secure_access=SecureAccessConfig(
            active_key="a",
            keys=[SecureAccessKey(key_id="a", key="bXktdGVzdC1zZWNyZXQ=")],
        ),
    )


class TestSignedEndpoint:

    def test_signed_endpoint_embeds_token_in_url(self, k8s_service):
        k8s_service.ingress_config = _signed_gateway()
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {"annotations": {}},
        }

        endpoint = k8s_service.get_endpoint("sbx-001", 8080, expires=2000000000)

        assert endpoint.endpoint.startswith("sbx-001-8080-")
        assert endpoint.endpoint.endswith(".sandbox.example.com")
        # The signature should be embedded in the endpoint URL (right-split for hyphenated sandbox_id)
        parts = endpoint.endpoint.split(".")[0].rsplit("-", 3)
        assert len(parts) == 4  # sandbox_id-port-b36-signature

    def test_signed_endpoint_omits_secure_access_header(self, k8s_service):
        k8s_service.ingress_config = _signed_gateway()
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {
                "annotations": {
                    SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY: "static-token",
                }
            },
        }

        endpoint = k8s_service.get_endpoint("sbx-001", 8080, expires=2000000000)

        if endpoint.headers:
            assert OPEN_SANDBOX_SECURE_ACCESS_HEADER not in endpoint.headers, (
                "Signed endpoint should not carry the static SecureAccessToken header"
            )

    def test_unsigned_endpoint_attaches_secure_access_header(self, k8s_service):
        k8s_service.ingress_config = _signed_gateway()
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {
                "annotations": {
                    SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY: "static-token",
                }
            },
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = Endpoint(
            endpoint="sbx-001-8080.sandbox.example.com",
        )

        endpoint = k8s_service.get_endpoint("sbx-001", 8080)

        assert endpoint.headers is not None
        assert endpoint.headers[OPEN_SANDBOX_SECURE_ACCESS_HEADER] == "static-token"

    def test_signed_endpoint_header_mode(self, k8s_service):
        k8s_service.ingress_config = _signed_gateway("header")
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {"annotations": {}},
        }

        endpoint = k8s_service.get_endpoint("sbx-001", 8080, expires=2000000000)

        assert endpoint.endpoint == "gateway.sandbox.example.com"
        assert endpoint.headers is not None
        ingress_val = endpoint.headers.get("OpenSandbox-Ingress-To", "")
        # Header value should contain the signed route: {sid}-{port}-{b36}-{sig}
        parts = ingress_val.rsplit("-", 3)
        assert len(parts) == 4

    def test_signed_endpoint_uri_mode(self, k8s_service):
        k8s_service.ingress_config = _signed_gateway("uri")
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {"annotations": {}},
        }

        endpoint = k8s_service.get_endpoint("sbx-001", 8080, expires=2000000000)

        # URI mode: endpoint is {addr}/{sid}/{port}/{b36}/{sig}
        assert "x2qxvk" in endpoint.endpoint
        assert "0ff8cd39a" in endpoint.endpoint

    def test_expires_negative_rejected(self, k8s_service):
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {"annotations": {}},
        }

        with pytest.raises(HTTPException) as exc:
            k8s_service.get_endpoint("sbx-001", 8080, expires=-1)

        assert exc.value.status_code == 400

    def test_expires_in_past_rejected(self, k8s_service):
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {"annotations": {}},
        }

        with pytest.raises(HTTPException) as exc:
            k8s_service.get_endpoint("sbx-001", 8080, expires=1000000)

        assert exc.value.status_code == 400
        assert "must be greater than current time" in exc.value.detail["message"]

    def test_expires_without_gateway_rejected(self, k8s_service):
        """No ingress config at all."""
        k8s_service.ingress_config = None
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {"annotations": {}},
        }

        with pytest.raises(HTTPException) as exc:
            k8s_service.get_endpoint("sbx-001", 8080, expires=2000000000)

        assert exc.value.status_code == 400
        assert "gateway" in exc.value.detail["message"].lower()

    def test_expires_without_secure_access_keys_rejected(self, k8s_service):
        """Gateway configured but no secure_access keys block."""
        k8s_service.ingress_config = IngressConfig(
            mode="gateway",
            gateway=GatewayConfig(
                address="*.example.com",
                route=GatewayRouteModeConfig(mode="wildcard"),
            ),
        )
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {"annotations": {}},
        }

        with pytest.raises(HTTPException) as exc:
            k8s_service.get_endpoint("sbx-001", 8080, expires=2000000000)

        assert exc.value.status_code == 400
        assert "secure_access" in exc.value.detail["message"].lower()

    def test_unsigned_endpoint_no_expires(self, k8s_service):
        k8s_service.ingress_config = _signed_gateway()
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {"annotations": {}},
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = Endpoint(
            endpoint="sbx-001-8080.sandbox.example.com",
        )

        endpoint = k8s_service.get_endpoint("sbx-001", 8080)

        assert endpoint.endpoint == "sbx-001-8080.sandbox.example.com"

    def test_signed_endpoint_different_expires_produces_different_endpoints(self, k8s_service):
        k8s_service.ingress_config = _signed_gateway()
        k8s_service.workload_provider.get_workload.return_value = {
            "metadata": {"annotations": {}},
        }

        ep1 = k8s_service.get_endpoint("sbx-001", 8080, expires=2000000000)
        ep2 = k8s_service.get_endpoint("sbx-001", 8080, expires=2000000500)

        assert ep1.endpoint != ep2.endpoint


class TestPatchSandboxMetadata:
    """Verify patch_sandbox_metadata builds the JSON merge-patch body correctly
    and uses the API server's PATCH response (not a cache-prone re-fetch)."""

    @staticmethod
    def _workload(labels: dict) -> dict:
        return {
            "metadata": {
                "name": "sandbox-sbx-001",
                "resourceVersion": "7",
                "labels": dict(labels),
                "creationTimestamp": datetime(2026, 1, 1, tzinfo=timezone.utc),
            },
            "spec": {},
            "status": {"conditions": []},
        }

    @staticmethod
    def _stub_provider_status(k8s_service) -> None:
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": None,
            "message": None,
            "last_transition_at": None,
        }
        k8s_service.workload_provider.get_expiration.return_value = None

    def test_patch_body_sends_null_for_deleted_keys(self, k8s_service):
        initial = {"opensandbox.io/id": "sbx-001", "team": "infra", "env": "dev"}
        patched = {"opensandbox.io/id": "sbx-001", "env": "stage"}

        k8s_service.workload_provider.get_workload.return_value = self._workload(initial)
        k8s_service.workload_provider.patch_labels.return_value = self._workload(patched)
        self._stub_provider_status(k8s_service)

        k8s_service.patch_sandbox_metadata("sbx-001", {"env": "stage", "team": None})

        k8s_service.workload_provider.patch_labels.assert_called_once()
        body_labels = k8s_service.workload_provider.patch_labels.call_args.kwargs["labels"]
        assert body_labels["env"] == "stage"
        assert body_labels["team"] is None
        assert body_labels["opensandbox.io/id"] == "sbx-001"

    def test_returns_sandbox_from_patch_response(self, k8s_service):
        """The PATCH response is authoritative; re-reading via get_workload
        could hit a stale informer cache."""
        initial = {"opensandbox.io/id": "sbx-001", "env": "dev"}
        patched = {"opensandbox.io/id": "sbx-001", "env": "stage"}

        k8s_service.workload_provider.get_workload.return_value = self._workload(initial)
        k8s_service.workload_provider.patch_labels.return_value = self._workload(patched)
        self._stub_provider_status(k8s_service)

        sandbox = k8s_service.patch_sandbox_metadata("sbx-001", {"env": "stage"})

        assert sandbox.metadata == {"env": "stage"}
        # Pre-patch read only; no second get_workload after patch_labels.
        assert k8s_service.workload_provider.get_workload.call_count == 1


class TestMetadataPodLabelSync:
    @pytest.fixture
    def metadata_runtime(self, k8s_service):
        from kubernetes.client import ApiClient, CoreV1Api
        from opensandbox_server.config import AppConfig
        from opensandbox_server.services.k8s.client import K8sClient
        from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider

        # Exercise config parsing and real provider/client adapters up to the API boundary.
        config = AppConfig.model_validate(
            {
                "runtime": {"type": "kubernetes", "execd_image": "execd:test"},
                "kubernetes": {
                    "namespace": "test-namespace",
                    "metadata_sync_pods": True,
                },
            }
        )
        with patch("kubernetes.config.load_incluster_config"):
            client = K8sClient(config.kubernetes)
        api_client = ApiClient()
        client._core_v1_api = CoreV1Api(api_client)
        client._custom_objects_api = MagicMock()
        workload = TestPatchSandboxMetadata._workload(
            {
                "opensandbox.io/id": "sbx-001",
                "example.com/phase": "setup",
                "network.example.com/old": "yes",
                "unrelated": "keep",
            }
        )
        workload["spec"]["template"] = {"metadata": {"labels": {"example.com/phase": "setup"}}}
        workload["metadata"]["uid"] = "sandbox-uid"
        owner = SimpleNamespace(controller=True, uid=workload["metadata"]["uid"])
        pod = SimpleNamespace(metadata=SimpleNamespace(name="sandbox-sbx-001-0", owner_references=[owner]))
        client._custom_objects_api.get_namespaced_custom_object.return_value = workload
        client._custom_objects_api.patch_namespaced_custom_object.return_value = workload
        k8s_service.workload_provider = BatchSandboxProvider(client, config)
        k8s_service.k8s_client = client
        with (
            patch.object(client._core_v1_api, "list_namespaced_pod", return_value=SimpleNamespace(items=[pod])),
            patch.object(api_client, "call_api") as pod_request,
        ):
            yield k8s_service, client._custom_objects_api, pod_request, workload
        api_client.close()

    def test_metadata_patch_syncs_all_pod_labels(
        self, metadata_runtime, client, auth_headers, monkeypatch
    ):
        from opensandbox_server.api import lifecycle
        from opensandbox_server.services.k8s.batchsandbox_provider import POD_LABEL_OVERRIDES_ANNOTATION

        service, custom_api, pod_request, _ = metadata_runtime
        monkeypatch.setattr(lifecycle, "sandbox_service", service)
        response = client.patch(
            "/v1/sandboxes/sbx-001/metadata",
            json={
                "example.com/phase": "run",
                "network.example.com/new": "yes",
                "network.example.com/old": None,
                "unrelated": "changed",
            },
            headers=auth_headers,
        )
        assert response.status_code == 200
        pod_request.assert_called_once()
        args, kwargs = pod_request.call_args
        assert args == ("/api/v1/namespaces/{namespace}/pods/{name}", "PATCH")
        assert kwargs["path_params"] == {
            "namespace": "test-namespace",
            "name": "sandbox-sbx-001-0",
        }
        assert kwargs["header_params"]["Content-Type"] == "application/merge-patch+json"
        selected = {
            "example.com/phase": "run",
            "network.example.com/new": "yes",
            "network.example.com/old": None,
            "unrelated": "changed",
        }
        assert kwargs["body"] == {"metadata": {"labels": selected}}
        # Recreated Pods inherit this metadata-only overlay (without a spec
        # generation bump that could restart a failed pause).
        assert custom_api.patch_namespaced_custom_object.call_count == 2
        assert custom_api.patch_namespaced_custom_object.call_args.kwargs["body"] == {
            "metadata": {
                "resourceVersion": "7",
                "annotations": {
                    POD_LABEL_OVERRIDES_ANNOTATION: json.dumps(selected, sort_keys=True),
                },
            },
        }

    def test_metadata_patch_after_failed_pause_never_mutates_spec(self, metadata_runtime):
        service, custom_api, pod_request, workload = metadata_runtime
        workload["metadata"]["generation"] = 9
        workload["spec"]["pause"] = True
        workload["status"] = {"phase": "Succeed", "pauseObservedGeneration": 9}

        service.patch_sandbox_metadata("sbx-001", {"example.com/phase": "run"})

        assert custom_api.patch_namespaced_custom_object.call_count == 2
        for call in custom_api.patch_namespaced_custom_object.call_args_list:
            assert "spec" not in call.kwargs["body"]
        assert workload["metadata"]["generation"] == 9
        pod_request.assert_called_once()

    def test_metadata_patch_merges_existing_recreation_overrides(self, metadata_runtime):
        from opensandbox_server.services.k8s.batchsandbox_provider import POD_LABEL_OVERRIDES_ANNOTATION

        service, custom_api, _, workload = metadata_runtime
        workload["metadata"]["annotations"] = {
            POD_LABEL_OVERRIDES_ANNOTATION: json.dumps({
                "example.com/phase": "setup",
                "network.example.com/old": "yes",
            }),
        }

        service.patch_sandbox_metadata("sbx-001", {
            "example.com/phase": "run", "network.example.com/old": None,
        })

        body = custom_api.patch_namespaced_custom_object.call_args.kwargs["body"]
        assert json.loads(body["metadata"]["annotations"][POD_LABEL_OVERRIDES_ANNOTATION]) == {
            "example.com/phase": "run",
            "network.example.com/old": None,
        }

    def test_metadata_patch_rereads_recreation_overrides_on_conflict(self, metadata_runtime):
        from opensandbox_server.services.k8s.batchsandbox_provider import POD_LABEL_OVERRIDES_ANNOTATION

        service, custom_api, pod_request, workload = metadata_runtime
        # Another PATCH stored its override after this one read the annotation.
        current = copy.deepcopy(workload)
        current["metadata"]["resourceVersion"] = "8"
        current["metadata"]["annotations"] = {
            POD_LABEL_OVERRIDES_ANNOTATION: json.dumps({"unrelated": "changed"}),
        }
        custom_api.patch_namespaced_custom_object.side_effect = [
            workload,
            ApiException(status=409, reason="Conflict"),
            current,
        ]
        custom_api.get_namespaced_custom_object.side_effect = [workload, current]

        with patch.object(
            service.k8s_client, "get_custom_object", wraps=service.k8s_client.get_custom_object
        ) as get_object:
            service.patch_sandbox_metadata("sbx-001", {"example.com/phase": "run"})

        stale, fresh = custom_api.patch_namespaced_custom_object.call_args_list[1:]
        assert stale.kwargs["body"]["metadata"]["resourceVersion"] == "7"
        body = fresh.kwargs["body"]
        assert body["metadata"]["resourceVersion"] == "8"
        assert json.loads(body["metadata"]["annotations"][POD_LABEL_OVERRIDES_ANNOTATION]) == {
            "example.com/phase": "run", "unrelated": "changed",
        }
        # The informer may not have seen the write that caused the conflict.
        assert get_object.call_args.kwargs["use_cache"] is False
        pod_request.assert_called_once()

    def test_metadata_patch_stops_after_repeated_override_conflicts(self, metadata_runtime):
        from opensandbox_server.services.k8s.batchsandbox_provider import (
            POD_LABEL_OVERRIDES_WRITE_ATTEMPTS,
        )

        service, custom_api, pod_request, workload = metadata_runtime
        custom_api.patch_namespaced_custom_object.side_effect = [workload] + [
            ApiException(status=409, reason="Conflict")
        ] * POD_LABEL_OVERRIDES_WRITE_ATTEMPTS

        with pytest.raises(HTTPException) as exc:
            service.patch_sandbox_metadata("sbx-001", {"example.com/phase": "run"})

        assert exc.value.status_code == 500
        assert custom_api.patch_namespaced_custom_object.call_count == (
            1 + POD_LABEL_OVERRIDES_WRITE_ATTEMPTS
        )
        pod_request.assert_not_called()

    def test_metadata_patch_stops_when_sandbox_disappears_during_conflict(self, metadata_runtime):
        service, custom_api, pod_request, workload = metadata_runtime
        custom_api.patch_namespaced_custom_object.side_effect = [
            workload,
            ApiException(status=409, reason="Conflict"),
        ]
        custom_api.get_namespaced_custom_object.side_effect = [
            workload,
            ApiException(status=404, reason="Not Found"),
        ]

        with pytest.raises(HTTPException) as exc:
            service.patch_sandbox_metadata("sbx-001", {"example.com/phase": "run"})

        assert exc.value.status_code == 500
        assert custom_api.patch_namespaced_custom_object.call_count == 2
        pod_request.assert_not_called()

    @pytest.mark.parametrize("mode", ["disabled", "empty", "pool"])
    def test_metadata_patch_skips_pod_sync(self, metadata_runtime, mode):
        service, custom_api, pod_request, workload = metadata_runtime
        if mode == "disabled":
            from opensandbox_server.config import AppConfig, KubernetesRuntimeConfig
            from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider

            config = AppConfig(
                runtime=service.app_config.runtime, kubernetes=KubernetesRuntimeConfig()
            )
            service.workload_provider = BatchSandboxProvider(service.k8s_client, config)
        if mode == "pool":
            workload["spec"]["poolRef"] = "shared-pool"
        patch_body = {} if mode == "empty" else {"example.com/phase": "run"}
        service.patch_sandbox_metadata("sbx-001", patch_body)
        pod_request.assert_not_called()
        assert custom_api.patch_namespaced_custom_object.call_count == 1

    def test_metadata_patch_surfaces_pod_write_failure(self, metadata_runtime):
        service, _, pod_request, _ = metadata_runtime
        pod_request.side_effect = ApiException(status=403, reason="Forbidden")
        with pytest.raises(HTTPException) as exc:
            service.patch_sandbox_metadata("sbx-001", {"example.com/phase": "run"})
        assert exc.value.status_code == 500
        assert exc.value.detail["code"] == SandboxErrorCodes.K8S_API_ERROR

    def test_metadata_patch_tolerates_pod_not_found(self, metadata_runtime):
        from opensandbox_server.services.k8s.batchsandbox_provider import POD_LABEL_OVERRIDES_ANNOTATION

        service, custom_api, pod_request, _ = metadata_runtime
        pod_request.side_effect = ApiException(status=404, reason="Not Found")

        result = service.patch_sandbox_metadata(
            "sbx-001", {"example.com/phase": "run", "unrelated": "changed"}
        )

        assert result.id == "sbx-001"
        assert custom_api.patch_namespaced_custom_object.call_count == 2
        body = custom_api.patch_namespaced_custom_object.call_args.kwargs["body"]
        assert json.loads(body["metadata"]["annotations"][POD_LABEL_OVERRIDES_ANNOTATION]) == {
            "example.com/phase": "run", "unrelated": "changed",
        }
        pod_request.assert_called_once()

    def test_metadata_patch_stops_on_override_annotation_write_failure(self, metadata_runtime):
        service, custom_api, pod_request, workload = metadata_runtime
        custom_api.patch_namespaced_custom_object.side_effect = [
            workload,
            ApiException(status=403, reason="Forbidden"),
        ]
        with pytest.raises(HTTPException):
            service.patch_sandbox_metadata("sbx-001", {"example.com/phase": "run"})
        pod_request.assert_not_called()

    @pytest.mark.parametrize(
        "reserved_key", ["opensandbox.io/id", "batch-sandbox.sandbox.opensandbox.io/name"]
    )
    @pytest.mark.parametrize("value", ["other", None])
    def test_metadata_patch_rejects_reserved_labels_before_any_write(
        self, metadata_runtime, reserved_key, value
    ):
        service, custom_api, pod_request, _ = metadata_runtime
        with pytest.raises(HTTPException) as exc:
            service.patch_sandbox_metadata("sbx-001", {reserved_key: value})
        assert exc.value.status_code == 400
        custom_api.patch_namespaced_custom_object.assert_not_called()
        pod_request.assert_not_called()


EndpointRuntime = tuple[KubernetesSandboxService, WorkloadInformer, dict, MagicMock]
_endpoint_routes = pytest.mark.parametrize(
    "internal, port", [(False, 22), (True, 44772)], ids=["external", "internal"]
)


def _install_endpoint_informer(
    service: KubernetesSandboxService, workload: dict
) -> WorkloadInformer:
    metadata = workload["metadata"]
    informer = WorkloadInformer(
        list_fn=lambda: {
            "items": [workload],
            "metadata": {"resourceVersion": metadata["resourceVersion"]},
        },
        enable_watch=False,
    )
    provider = service.workload_provider
    key = (provider.group, provider.version, provider.plural, metadata["namespace"])
    service.k8s_client._informers[key] = informer
    return informer


def _assert_pending_snapshot(informer: WorkloadInformer, pending: dict) -> None:
    cached = informer.get_if_synced("test-id")
    assert cached is pending
    assert cached["metadata"]["resourceVersion"] == "101"
    annotations = cached["metadata"]["annotations"]
    assert annotations[SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY] == "old"
    assert "sandbox.opensandbox.io/endpoints" not in annotations
    status = cached.get("status") or {}
    assert not status.get("podIPs")
    assert not status.get("serviceFQDN")


class TestWorkloadEndpointCache:
    @pytest.fixture(params=["batchsandbox", "agent-sandbox"])
    def endpoint_runtime(
        self,
        request: pytest.FixtureRequest,
        k8s_app_config: AppConfig,
        agent_sandbox_app_config: AppConfig,
        mock_batchsandbox_response: dict,
    ) -> Iterator[EndpointRuntime]:
        from opensandbox_server.tenants.context import get_current_tenant, set_current_tenant
        from opensandbox_server.tenants.models import TenantEntry

        agent = request.param == "agent-sandbox"
        config = agent_sandbox_app_config if agent else k8s_app_config
        with patch("kubernetes.config.load_kube_config"):
            service = KubernetesSandboxService(config)
        api = MagicMock()
        service.k8s_client._custom_objects_api = api
        live_get = api.get_namespaced_custom_object
        metadata = mock_batchsandbox_response["metadata"]
        metadata["resourceVersion"] = "102"
        if agent:
            metadata["annotations"] = {}
            live_get.return_value = {
                "metadata": metadata,
                "status": {"podIPs": ["10.0.0.1"], "serviceFQDN": "test-id.test-namespace.svc"},
            }
        else:
            live_get.return_value = mock_batchsandbox_response
        metadata["annotations"][SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY] = "current"
        pending = {
            "metadata": {
                "name": metadata["name"],
                "namespace": metadata["namespace"],
                "uid": metadata["uid"],
                "resourceVersion": "101",
                "annotations": {SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY: "old"},
            }
        }
        informer = _install_endpoint_informer(service, pending)
        namespace = metadata["namespace"]
        previous = get_current_tenant()
        set_current_tenant(TenantEntry(name="owner", namespace=namespace, api_keys=("k",)))
        try:
            yield service, informer, pending, live_get
        finally:
            set_current_tenant(previous)
            service.close()

    @_endpoint_routes
    def test_inflight_list_publishes_old_snapshot_after_ready_ping(
        self, endpoint_runtime: EndpointRuntime, internal: bool, port: int
    ) -> None:
        service, informer, pending, live_get = endpoint_runtime
        started = threading.Event()
        publish = threading.Event()
        list_fn = informer.list_fn

        def delayed_list() -> dict:
            snapshot = list_fn()
            started.set()
            assert publish.wait(timeout=5)
            return snapshot

        informer.track_write(pending)
        informer.list_fn = delayed_list
        with ThreadPoolExecutor(max_workers=1) as executor:
            resync = executor.submit(informer._full_resync)
            try:
                assert started.wait(timeout=5)
                ping = service.get_endpoint("test-id", 44772, resolve_internal=True)
                assert ping.endpoint == "10.0.0.1:44772"
                live_get.assert_called_once()
            finally:
                publish.set()
            assert resync.result(timeout=5)

        _assert_pending_snapshot(informer, pending)
        live_get.reset_mock()
        endpoint = service.get_endpoint("test-id", port, resolve_internal=internal)

        assert endpoint.endpoint == f"10.0.0.1:{port}"
        assert endpoint.headers == {OPEN_SANDBOX_SECURE_ACCESS_HEADER: "current"}
        provider = service.workload_provider
        live_get.assert_called_once_with(
            group=provider.group, version=provider.version, namespace=service.namespace,
            plural=provider.plural, name="test-id",
        )
        # Live GETs must not overwrite the LIST/WATCH snapshot.
        _assert_pending_snapshot(informer, pending)

    @_endpoint_routes
    def test_lagging_watch_then_ready_event(
        self, endpoint_runtime: EndpointRuntime, internal: bool, port: int
    ) -> None:
        service, informer, pending, live_get = endpoint_runtime
        informer.list_fn = lambda: {"items": [], "metadata": {"resourceVersion": "100"}}
        informer._full_resync()
        informer.track_write(pending)
        ping = service.get_endpoint("test-id", port, resolve_internal=internal)
        assert ping.endpoint == f"10.0.0.1:{port}"
        live_get.assert_called_once()

        informer._handle_event({"type": "ADDED", "object": pending})
        _assert_pending_snapshot(informer, pending)
        live_get.reset_mock()
        endpoint = service.get_endpoint("test-id", port, resolve_internal=internal)
        assert endpoint.endpoint == f"10.0.0.1:{port}"
        live_get.assert_called_once()

        informer._handle_event({"type": "MODIFIED", "object": live_get.return_value})
        live_get.reset_mock()
        assert service.get_endpoint("test-id", port, resolve_internal=internal) == endpoint
        live_get.assert_not_called()

    def test_lagging_replica_refreshes_without_changing_either_cache(
        self, endpoint_runtime: EndpointRuntime, client: TestClient, auth_headers: dict[str, str]
    ) -> None:
        replica_b, informer_b, pending, live_get = endpoint_runtime
        assert informer_b._full_resync()
        with patch("kubernetes.config.load_kube_config"):
            replica_a = KubernetesSandboxService(replica_b.app_config)
        with closing(replica_a):
            replica_a.k8s_client._custom_objects_api = replica_b.k8s_client.get_custom_objects_api()
            ready = copy.deepcopy(live_get.return_value)
            informer_a = _install_endpoint_informer(replica_a, ready)
            assert informer_a._full_resync()

            url = "/v1/sandboxes/test-id/endpoints/22"
            with patch.object(lifecycle, "sandbox_service", replica_a):
                response_a = client.get(url, headers=auth_headers)
            assert response_a.status_code == 200
            assert response_a.json()["endpoint"] == "10.0.0.1:22"
            live_get.assert_not_called()
            _assert_pending_snapshot(informer_b, pending)

            with patch.object(lifecycle, "sandbox_service", replica_b):
                response_b = client.get(url, headers=auth_headers)
            assert response_b.status_code == 200
            assert response_b.json() == response_a.json()
            assert response_b.json()["headers"] == {OPEN_SANDBOX_SECURE_ACCESS_HEADER: "current"}
            provider = replica_b.workload_provider
            live_get.assert_called_once_with(
                group=provider.group, version=provider.version, namespace=replica_b.namespace,
                plural=provider.plural, name="test-id",
            )
            assert informer_a.get_if_synced("test-id") is ready
            assert ready == live_get.return_value
            _assert_pending_snapshot(informer_b, pending)

    def test_delayed_delete_keeps_recreation_pending_until_watched(
        self, endpoint_runtime: EndpointRuntime
    ) -> None:
        service, informer, pending, live_get = endpoint_runtime
        informer._full_resync()
        informer.track_delete("test-id", {"kind": "Status"})
        ready = live_get.return_value
        ready["metadata"]["uid"] = "new-uid"
        informer.track_write(ready)
        informer._handle_event({"type": "DELETED", "object": pending})

        assert service.get_endpoint("test-id", 22).endpoint == "10.0.0.1:22"
        live_get.assert_called_once()
        assert informer.list_if_synced() is None

        informer._handle_event({"type": "ADDED", "object": ready})
        assert informer.list_if_synced() == [ready]
        assert service.get_endpoint("test-id", 22).endpoint == "10.0.0.1:22"
        live_get.assert_called_once()

    @pytest.mark.parametrize(
        "port, header, value",
        [
            (18080, OPEN_SANDBOX_EGRESS_AUTH_HEADER, "egress"),
            (44772, OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER, "execd"),
        ],
    )
    def test_refresh_uses_current_auth_headers(
        self, endpoint_runtime: EndpointRuntime, port: int, header: str, value: str
    ) -> None:
        service, informer, pending, live_get = endpoint_runtime
        agent = isinstance(service.workload_provider, AgentSandboxProvider)
        template = "podTemplate" if agent else "template"
        for workload, token in [(pending, "old"), (live_get.return_value, "current")]:
            annotations = workload["metadata"]["annotations"]
            annotations[SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY] = f"{token}-egress"
            env = [{"name": EXECD_ACCESS_TOKEN_ENV, "value": f"{token}-execd"}]
            workload["spec"] = {template: {"spec": {"containers": [{"env": env}]}}}
        informer._full_resync()

        endpoint = service.get_endpoint("test-id", port, resolve_internal=port == 44772)

        assert endpoint.endpoint == f"10.0.0.1:{port}"
        assert endpoint.headers == {
            OPEN_SANDBOX_SECURE_ACCESS_HEADER: "current",
            header: f"current-{value}",
        }
        live_get.assert_called_once()

    @_endpoint_routes
    def test_legacy_cache_hit_refreshes_only_the_matched_name(
        self, endpoint_runtime: EndpointRuntime, internal: bool, port: int
    ) -> None:
        service, informer, pending, live_get = endpoint_runtime
        ready = live_get.return_value
        pending["metadata"]["name"] = ready["metadata"]["name"] = "sandbox-test-id"
        informer._full_resync()
        live_get.side_effect = [ApiException(status=404), ready]

        endpoint = service.get_endpoint("test-id", port, resolve_internal=internal)

        assert endpoint.endpoint == f"10.0.0.1:{port}"
        assert [call.kwargs["name"] for call in live_get.call_args_list] == [
            "test-id", "sandbox-test-id"
        ]

    @pytest.mark.parametrize("endpoint_runtime", ["agent-sandbox"], indirect=True)
    @pytest.mark.parametrize("name", ["sandbox-1234", "1234"])
    def test_agent_refresh_preserves_dns_or_raw_name(
        self, endpoint_runtime: EndpointRuntime, name: str
    ) -> None:
        service, informer, pending, live_get = endpoint_runtime
        pending["metadata"]["name"] = live_get.return_value["metadata"]["name"] = name
        informer._full_resync()
        if name == "1234":
            live_get.side_effect = [ApiException(status=404), live_get.return_value]
        assert service.get_endpoint("1234", 22, resolve_internal=True).endpoint == "10.0.0.1:22"
        expected = ["sandbox-1234", "1234"] if name == "1234" else ["sandbox-1234"]
        assert [call.kwargs["name"] for call in live_get.call_args_list] == expected

    @_endpoint_routes
    def test_pending_write_after_cache_hit_does_not_hide_read_source(
        self, endpoint_runtime: EndpointRuntime, internal: bool, port: int
    ) -> None:
        service, informer, _, live_get = endpoint_runtime
        informer._full_resync()
        read = informer.get_if_synced

        def read_then_patch(name: str) -> dict | None:
            cached = read(name)
            informer.track_write({"metadata": {"name": name, "resourceVersion": "103"}})
            return cached

        with patch.object(informer, "get_if_synced", side_effect=read_then_patch):
            endpoint = service.get_endpoint("test-id", port, resolve_internal=internal)
        assert endpoint.endpoint == f"10.0.0.1:{port}"
        live_get.assert_called_once()
        assert informer.get_if_synced("test-id") is None

    def test_list_during_live_get_does_not_trigger_another_get(
        self, endpoint_runtime: EndpointRuntime
    ) -> None:
        from opensandbox_server.tenants.context import set_current_tenant

        service, informer, pending, live_get = endpoint_runtime
        set_current_tenant(None)

        def get_during_sync(**kwargs: object) -> dict:
            informer._full_resync()
            return pending

        live_get.side_effect = get_during_sync
        with pytest.raises(HTTPException) as exc:
            service.get_endpoint("test-id", 22)

        assert exc.value.status_code == 404
        assert cast(dict, exc.value.detail)["code"] == SandboxErrorCodes.K8S_POD_IP_NOT_AVAILABLE
        live_get.assert_called_once()

    @pytest.mark.parametrize(
        "outcome, code",
        [
            ("pending", SandboxErrorCodes.K8S_POD_IP_NOT_AVAILABLE),
            ("uncached", SandboxErrorCodes.K8S_POD_IP_NOT_AVAILABLE),
            ("deleted", SandboxErrorCodes.K8S_SANDBOX_NOT_FOUND),
            ("replaced", SandboxErrorCodes.K8S_SANDBOX_NOT_FOUND),
            ("other-tenant", SandboxErrorCodes.K8S_SANDBOX_NOT_FOUND),
        ],
    )
    def test_endpoint_errors_use_one_live_read(
        self, endpoint_runtime: EndpointRuntime, outcome: str, code: str
    ) -> None:
        service, informer, pending, live_get = endpoint_runtime
        if outcome != "uncached":
            informer._full_resync()
        if outcome in ("pending", "uncached"):
            live_get.return_value = pending
        elif outcome == "deleted":
            live_get.side_effect = ApiException(status=404)
        elif outcome == "replaced":
            live_get.return_value["metadata"]["uid"] = "new-uid"
        else:
            live_get.return_value["metadata"]["labels"][SANDBOX_TENANT_LABEL] = "other"

        with pytest.raises(HTTPException) as exc:
            service.get_endpoint("test-id", 22)
        assert exc.value.status_code == 404
        assert cast(dict, exc.value.detail)["code"] == code
        live_get.assert_called_once()

    def test_missing_endpoint_is_not_negatively_cached(
        self, endpoint_runtime: EndpointRuntime
    ) -> None:
        service, informer, pending, live_get = endpoint_runtime
        informer._full_resync()
        live_get.side_effect = [pending, live_get.return_value]
        with pytest.raises(HTTPException) as exc:
            service.get_endpoint("test-id", 22)
        assert exc.value.status_code == 404
        assert service.get_endpoint("test-id", 22).endpoint == "10.0.0.1:22"
        assert live_get.call_count == 2

    @pytest.mark.parametrize("status", [403, 500, 503, None], ids=["403", "500", "503", "timeout"])
    def test_refresh_api_error_is_not_a_missing_endpoint(
        self, endpoint_runtime: EndpointRuntime, status: int | None
    ) -> None:
        service, informer, _, live_get = endpoint_runtime
        informer._full_resync()
        error = (
            ApiException(status=status, reason="key not found") if status else TimeoutError("timed out")
        )
        live_get.side_effect = error

        with pytest.raises(HTTPException) as exc:
            service.get_endpoint("test-id", 22)

        assert exc.value.status_code == 500
        assert cast(dict, exc.value.detail)["code"] == SandboxErrorCodes.K8S_API_ERROR
        assert exc.value.__cause__ is error
        live_get.assert_called_once()

    def test_ingress_hit_needs_no_live_read(self, endpoint_runtime: EndpointRuntime) -> None:
        service, informer, _, live_get = endpoint_runtime
        provider = cast(BatchSandboxProvider | AgentSandboxProvider, service.workload_provider)
        service.ingress_config = provider.ingress_config = _signed_gateway()
        informer._full_resync()

        assert service.get_endpoint("test-id", 22).endpoint == "test-id-22.sandbox.example.com"
        live_get.assert_not_called()

    @_endpoint_routes
    def test_tenant_endpoint_refresh_uses_resolved_namespace(
        self, endpoint_runtime: EndpointRuntime, internal: bool, port: int
    ) -> None:
        from opensandbox_server.tenants.context import set_current_tenant
        from opensandbox_server.tenants.models import TenantEntry

        service, default_informer, pending, live_get = endpoint_runtime
        tenant = TenantEntry(name="owner", namespace="tenant-ns")
        tenants = MagicMock()
        tenants.list_tenants.return_value = [tenant]
        service.set_tenant_provider(tenants)
        set_current_tenant(tenant)

        default_informer.list_fn = lambda: {"items": [], "metadata": {"resourceVersion": "101"}}
        assert default_informer._full_resync()
        ready = live_get.return_value
        for workload in (pending, ready):
            workload["metadata"]["namespace"] = tenant.namespace
            workload["metadata"].setdefault("labels", {})[SANDBOX_TENANT_LABEL] = tenant.name
        informer = _install_endpoint_informer(service, pending)
        assert informer._full_resync()

        def read_live(*, namespace: str, **kwargs: str) -> dict:
            if namespace != tenant.namespace:
                raise ApiException(status=404)
            return ready

        live_get.side_effect = read_live
        provider = service.workload_provider
        with patch.object(provider, "get_internal_endpoint", wraps=provider.get_internal_endpoint) as resolve:
            if internal:
                # A proxy lookup starts without either a tenant or a memoized namespace.
                endpoint = Context().run(service.get_endpoint, "test-id", port, resolve_internal=True)
                tenants.list_tenants.assert_called_once_with()
                probes = [(service.namespace, "test-id"), (service.namespace, "sandbox-test-id")]
            else:
                endpoint = service.get_endpoint("test-id", port)
                tenants.list_tenants.assert_not_called()
                probes = []

        assert endpoint.endpoint == f"10.0.0.1:{port}"
        assert endpoint.headers == {OPEN_SANDBOX_SECURE_ACCESS_HEADER: "current"}
        assert [call.args[0] for call in resolve.call_args_list] == [pending, ready]
        assert [(c.kwargs["namespace"], c.kwargs["name"]) for c in live_get.call_args_list] == [
            *probes, (tenant.namespace, "test-id")
        ]

        informer._handle_event({"type": "MODIFIED", "object": ready})
        live_get.reset_mock()
        assert service.get_endpoint("test-id", port, resolve_internal=internal) == endpoint
        live_get.assert_not_called()

    @pytest.mark.parametrize("route", ["signed", "internal", "external"])
    def test_other_cached_tenant_is_hidden_before_resolution(
        self, endpoint_runtime: EndpointRuntime, route: str
    ) -> None:
        service, informer, pending, live_get = endpoint_runtime
        service.ingress_config = _signed_gateway()
        pending["metadata"]["labels"] = {SANDBOX_TENANT_LABEL: "other"}
        informer._full_resync()
        expires = int(time.time()) + 3600 if route == "signed" else None
        with pytest.raises(HTTPException) as exc:
            service.get_endpoint("test-id", 22, resolve_internal=route == "internal", expires=expires)
        assert exc.value.status_code == 404
        assert cast(dict, exc.value.detail)["code"] == SandboxErrorCodes.K8S_SANDBOX_NOT_FOUND
        live_get.assert_not_called()

    def test_signed_endpoint_does_not_resolve_or_refresh(
        self, endpoint_runtime: EndpointRuntime
    ) -> None:
        service, informer, pending, live_get = endpoint_runtime
        service.ingress_config = _signed_gateway()
        pending["metadata"]["labels"] = {SANDBOX_TENANT_LABEL: "owner"}
        informer._full_resync()
        with patch.object(service.workload_provider, "get_endpoint_info") as resolve:
            endpoint = service.get_endpoint("test-id", 22, expires=int(time.time()) + 3600)
        assert endpoint.endpoint.startswith("test-id-22-")
        assert endpoint.endpoint.endswith(".sandbox.example.com")
        assert OPEN_SANDBOX_SECURE_ACCESS_HEADER not in (endpoint.headers or {})
        resolve.assert_not_called()
        live_get.assert_not_called()

    def test_source_read_respects_no_informer_start(self, endpoint_runtime: EndpointRuntime) -> None:
        service, informer, pending, live_get = endpoint_runtime
        provider = service.workload_provider
        informer._full_resync()
        with patch.object(service.k8s_client, "_get_informer", side_effect=AssertionError("start")):
            cached, hit = provider.get_workload_with_source(
                "test-id", service.namespace, allow_informer_start=False
            )
            assert hit and cached is pending
            assert provider.get_workload(
                "test-id", service.namespace, allow_informer_start=False
            ) is pending
            live_get.assert_not_called()
            service.k8s_client.stop_informers()
            fresh, hit = provider.get_workload_with_source(
                "test-id", service.namespace, allow_informer_start=False
            )
            assert not hit and fresh is live_get.return_value
            live_get.assert_called_once()

    @_endpoint_routes
    @pytest.mark.parametrize("inherited", [False, True], ids=["subclass", "grandchild"])
    def test_get_workload_filter_hides_cached_endpoint(
        self, endpoint_runtime: EndpointRuntime, internal: bool, port: int, inherited: bool
    ) -> None:
        service, informer, _, live_get = endpoint_runtime

        class FilteredProvider(type(service.workload_provider)):
            def get_workload(self, sandbox_id: str, namespace: str) -> dict | None:
                if sandbox_id == "test-id":
                    return None
                return super().get_workload(sandbox_id, namespace)

        class InheritedFilter(FilteredProvider):
            pass

        provider = InheritedFilter if inherited else FilteredProvider
        service.workload_provider = provider(service.k8s_client)
        assert informer._full_resync()
        informer._handle_event({"type": "MODIFIED", "object": live_get.return_value})

        with pytest.raises(HTTPException) as exc:
            service.get_endpoint("test-id", port, resolve_internal=internal)
        assert exc.value.status_code == 404
        assert cast(dict, exc.value.detail)["code"] == SandboxErrorCodes.K8S_SANDBOX_NOT_FOUND
        live_get.assert_not_called()

    @_endpoint_routes
    def test_get_workload_remap_does_not_refresh_by_private_name(
        self, endpoint_runtime: EndpointRuntime, internal: bool, port: int
    ) -> None:
        service, informer, pending, live_get = endpoint_runtime

        class RemappedProvider(type(service.workload_provider)):
            def get_workload(self, sandbox_id: str, namespace: str) -> dict | None:
                return super().get_workload(sandbox_id.removeprefix("public-"), namespace)

        service.workload_provider = RemappedProvider(service.k8s_client)
        assert informer._full_resync()
        _assert_pending_snapshot(informer, pending)
        with pytest.raises(HTTPException) as exc:
            service.get_endpoint("public-test-id", port, resolve_internal=internal)
        assert exc.value.status_code == 404
        assert cast(dict, exc.value.detail)["code"] == SandboxErrorCodes.K8S_POD_IP_NOT_AVAILABLE
        live_get.assert_not_called()

    @_endpoint_routes
    @pytest.mark.parametrize(
        "sandbox_id, expected_code",
        [
            ("test-id", SandboxErrorCodes.K8S_SANDBOX_NOT_FOUND),
            ("public-test-id", SandboxErrorCodes.K8S_POD_IP_NOT_AVAILABLE),
        ],
    )
    def test_left_mixin_filters_and_remaps_unsigned_endpoints(
        self, endpoint_runtime: EndpointRuntime, internal: bool, port: int,
        sandbox_id: str, expected_code: str,
    ) -> None:
        service, informer, _, live_get = endpoint_runtime

        class FilterMixin:
            def get_workload(self, sandbox_id: str, namespace: str) -> dict[str, object] | None:
                if sandbox_id == "test-id":
                    return None
                return super().get_workload(sandbox_id.removeprefix("public-"), namespace)

        class Combined(FilterMixin, type(service.workload_provider)):
            pass

        service.workload_provider = Combined(service.k8s_client)
        assert informer._full_resync()
        if sandbox_id == "test-id":
            informer._handle_event({"type": "MODIFIED", "object": live_get.return_value})

        with pytest.raises(HTTPException) as exc:
            service.get_endpoint(sandbox_id, port, resolve_internal=internal)
        assert exc.value.status_code == 404
        assert cast(dict, exc.value.detail)["code"] == expected_code
        live_get.assert_not_called()

    @_endpoint_routes
    def test_source_aware_grandchild_delegates_to_parent_getter(
        self, endpoint_runtime: EndpointRuntime, internal: bool, port: int
    ) -> None:
        service, informer, pending, live_get = endpoint_runtime

        class Parent(type(service.workload_provider)):
            def get_workload(
                self, sandbox_id: str, namespace: str, *, allow_informer_start: bool = True
            ) -> dict[str, object] | None:
                return super().get_workload(
                    sandbox_id.removeprefix("public-"), namespace,
                    allow_informer_start=allow_informer_start,
                )

        class GrandChild(Parent):
            def get_workload(
                self, sandbox_id: str, namespace: str, *, allow_informer_start: bool = True
            ) -> dict[str, object] | None:
                return self.get_workload_with_source(
                    sandbox_id, namespace, allow_informer_start=allow_informer_start
                )[0]

            def get_workload_with_source(
                self, sandbox_id: str, namespace: str, *, allow_informer_start: bool = True
            ) -> tuple[dict[str, object] | None, bool]:
                return super().get_workload_with_source(
                    sandbox_id, namespace, allow_informer_start=allow_informer_start
                )

        provider = GrandChild(service.k8s_client)
        service.workload_provider = provider
        assert informer._full_resync()
        alias = "public-test-id"
        workload = provider.get_workload(alias, service.namespace, allow_informer_start=False)
        assert workload is pending
        assert provider.get_workload_with_source(alias, service.namespace) == (pending, False)

        informer._handle_event({"type": "MODIFIED", "object": live_get.return_value})
        endpoint = service.get_endpoint(alias, port, resolve_internal=internal)
        assert endpoint.endpoint == f"10.0.0.1:{port}"
        live_get.assert_not_called()

    @pytest.mark.parametrize("endpoint_runtime", ["batchsandbox"], indirect=True)
    def test_custom_name_candidates_keep_cache_refresh(self, endpoint_runtime: EndpointRuntime) -> None:
        service, informer, _, live_get = endpoint_runtime

        class AliasProvider(BatchSandboxProvider):
            def _resource_name_candidates(self, sandbox_id: str) -> Iterator[str]:
                yield sandbox_id.removeprefix("public-")

        service.workload_provider = AliasProvider(service.k8s_client)
        assert informer._full_resync()
        assert service.get_endpoint("public-test-id", 22).endpoint == "10.0.0.1:22"
        live_get.assert_called_once()
        assert live_get.call_args.kwargs["name"] == "test-id"

    def test_legacy_custom_provider_is_authoritative(
        self, k8s_service: KubernetesSandboxService, mock_workload: dict
    ) -> None:
        from opensandbox_server.services.k8s.workload_provider import WorkloadProvider

        class LegacyProvider(WorkloadProvider):
            create_workload = delete_workload = list_workloads = MagicMock()
            get_expiration = get_status = MagicMock()

            def get_workload(self, sandbox_id: str, namespace: str) -> dict:
                return mock_workload

            def get_endpoint_info(
                self, workload: dict, port: int, sandbox_id: str
            ) -> Endpoint | None:
                return Endpoint(endpoint="10.244.0.9:8080") if port == 8080 else None

        k8s_service.workload_provider = LegacyProvider(k8s_service.k8s_client)
        assert k8s_service.get_endpoint("test-sandbox-123", 8080).endpoint == "10.244.0.9:8080"
        with pytest.raises(HTTPException) as exc:
            k8s_service.get_endpoint("test-sandbox-123", 22)
        assert exc.value.status_code == 404
        assert cast(dict, exc.value.detail)["code"] == SandboxErrorCodes.K8S_POD_IP_NOT_AVAILABLE
        k8s_service.k8s_client.get_custom_object.assert_not_called()
        k8s_service.k8s_client.get_custom_object_with_source.assert_not_called()

    @pytest.mark.parametrize("endpoint_runtime", ["agent-sandbox"], indirect=True)
    @pytest.mark.parametrize(
        "first_list, ready",
        [
            (ApiException(status=503), True),
            ([{"status": {"phase": "Pending"}}], True),
            ([], True),
            ([], False),
        ],
        ids=["list-failed", "pod-without-ip", "no-pod", "service-fallback"],
    )
    def test_agent_retries_unchanged_selector_after_refresh(
        self, endpoint_runtime: EndpointRuntime, first_list: ApiException | list[dict], ready: bool
    ) -> None:
        service, informer, pending, live_get = endpoint_runtime
        pending["status"] = {"selector": "app=current"}
        live_get.return_value["status"].update(selector="app=current", podIPs=[])
        informer._full_resync()
        running = SimpleNamespace(status=SimpleNamespace(phase="Running", pod_ip="10.0.0.7"))
        results = [first_list, [running] if ready else []]
        with patch.object(service.k8s_client, "list_pods", side_effect=results) as pods:
            endpoint = service.get_endpoint("test-id", 22)

        host = "10.0.0.7" if ready else "test-id.test-namespace.svc"
        assert endpoint.endpoint == f"{host}:22"
        assert endpoint.headers == {OPEN_SANDBOX_SECURE_ACCESS_HEADER: "current"}
        assert [c.kwargs["label_selector"] for c in pods.call_args_list] == ["app=current"] * 2
        live_get.assert_called_once()

    @pytest.mark.parametrize("endpoint_runtime", ["agent-sandbox"], indirect=True)
    @pytest.mark.parametrize(
        "old_selector, pod_ips, selectors, host",
        [
            (None, [], ["app=current"], "10.0.0.7"),
            ("app=old", [], ["app=old", "app=current"], "10.0.0.7"),
            ("app=current", ["10.0.0.1"], ["app=current"], "10.0.0.1"),
            ("app=old", ["10.0.0.1"], ["app=old"], "10.0.0.1"),
        ],
    )
    def test_agent_refresh_prefers_status_ip_then_current_selector(
        self,
        endpoint_runtime: EndpointRuntime,
        old_selector: str | None,
        pod_ips: list[str],
        selectors: list[str],
        host: str,
    ) -> None:
        service, informer, pending, live_get = endpoint_runtime
        pending["status"] = {"selector": old_selector} if old_selector else None
        live_get.return_value["status"].update(selector="app=current", podIPs=pod_ips)
        informer._full_resync()
        running = {"status": {"phase": "Running", "podIP": "10.0.0.7"}}
        with patch.object(service.k8s_client, "list_pods") as pods:
            pods.side_effect = [[], [running]] if old_selector else [[running]]
            endpoint = service.get_endpoint("test-id", 22)
        assert endpoint.endpoint == f"{host}:22"
        assert [c.kwargs["label_selector"] for c in pods.call_args_list] == selectors
        live_get.assert_called_once()

    @pytest.mark.parametrize("endpoint_runtime", ["agent-sandbox"], indirect=True)
    def test_agent_running_pod_needs_no_refresh(self, endpoint_runtime: EndpointRuntime) -> None:
        service, informer, pending, live_get = endpoint_runtime
        pending["status"] = {"selector": "app=current"}
        informer._full_resync()
        running = {"status": {"phase": "Running", "podIP": "10.0.0.7"}}
        with patch.object(service.k8s_client, "list_pods", return_value=[running]) as pods:
            endpoint = service.get_endpoint("test-id", 22)
        assert endpoint.endpoint == "10.0.0.7:22"
        pods.assert_called_once()
        live_get.assert_not_called()

    @pytest.mark.parametrize("endpoint_runtime", ["agent-sandbox"], indirect=True)
    @pytest.mark.parametrize("allow", [False, True], ids=["deny", "custom-address"])
    def test_agent_refresh_respects_custom_resolver(
        self, endpoint_runtime: EndpointRuntime, allow: bool
    ) -> None:
        service, informer, _, live_get = endpoint_runtime

        class CustomAgent(AgentSandboxProvider):
            def get_endpoint_info(
                self, workload: dict, port: int, sandbox_id: str
            ) -> Endpoint | None:
                if allow and (workload.get("status") or {}).get("serviceFQDN"):
                    return Endpoint(endpoint=f"custom.internal:{port}")
                return None

        service.workload_provider = CustomAgent(service.k8s_client)
        informer._full_resync()
        if allow:
            endpoint = service.get_endpoint("test-id", 22)
            assert endpoint.endpoint == "custom.internal:22"
            assert endpoint.headers == {OPEN_SANDBOX_SECURE_ACCESS_HEADER: "current"}
        else:
            with pytest.raises(HTTPException) as exc:
                service.get_endpoint("test-id", 22)
            assert exc.value.status_code == 404
            assert cast(dict, exc.value.detail)["code"] == SandboxErrorCodes.K8S_POD_IP_NOT_AVAILABLE
        live_get.assert_called_once()


class TestSharedNamespaceTenantIsolation:
    """Same-namespace tenants must only see sandboxes stamped with their name."""

    def _as_tenant(self, name: str):
        from opensandbox_server.tenants.context import get_current_tenant, set_current_tenant
        from opensandbox_server.tenants.models import TenantEntry

        previous = get_current_tenant()
        set_current_tenant(TenantEntry(name=name, namespace="opensandbox-system", api_keys=("k",)))
        return previous

    def _clear_tenant(self, previous) -> None:
        from opensandbox_server.tenants.context import set_current_tenant

        set_current_tenant(previous)

    def _labeled_workload(self, mock_workload, sandbox_id: str, tenant: str | None):
        from copy import deepcopy

        workload = deepcopy(mock_workload)
        workload["metadata"]["name"] = sandbox_id
        workload["metadata"]["labels"] = {"opensandbox.io/id": sandbox_id}
        if tenant is not None:
            workload["metadata"]["labels"]["opensandbox.io/tenant"] = tenant
        return workload

    def _stub_list_status(self, k8s_service) -> None:
        k8s_service.workload_provider.get_status.return_value = {
            "state": "Running",
            "reason": "",
            "message": "Running",
            "last_transition_at": datetime.now(timezone.utc),
        }
        k8s_service.workload_provider.get_endpoint_info.return_value = "10.0.0.1:8080"
        k8s_service.workload_provider.get_expiration.return_value = datetime.now(timezone.utc) + timedelta(hours=1)

    @pytest.mark.asyncio
    async def test_create_stamps_tenant_label(
        self, k8s_service, create_sandbox_request, mock_workload
    ):
        previous = self._as_tenant("gdds")
        try:
            k8s_service.workload_provider.create_workload.return_value = {
                "name": "test-sandbox-123",
                "uid": "abc-123",
            }
            k8s_service.workload_provider.get_workload.return_value = mock_workload
            self._stub_list_status(k8s_service)

            await k8s_service.create_sandbox(create_sandbox_request)

            labels = k8s_service.workload_provider.create_workload.call_args.kwargs["labels"]
            assert labels["opensandbox.io/tenant"] == "gdds"
        finally:
            self._clear_tenant(previous)

    def test_list_hides_other_tenant_keeps_own_and_legacy(
        self, k8s_service, mock_workload
    ):
        own = self._labeled_workload(mock_workload, "own-id", "gdds")
        other = self._labeled_workload(mock_workload, "other-id", "geip")
        legacy = self._labeled_workload(mock_workload, "legacy-id", None)
        k8s_service.workload_provider.list_workloads.return_value = [own, other, legacy]
        self._stub_list_status(k8s_service)

        previous = self._as_tenant("gdds")
        try:
            from opensandbox_server.api.schema import PaginationRequest

            response = k8s_service.list_sandboxes(
                ListSandboxesRequest(pagination=PaginationRequest(page=1, page_size=20))
            )
            assert {item.id for item in response.items} == {"own-id", "legacy-id"}
        finally:
            self._clear_tenant(previous)

    def test_get_other_tenant_returns_404(self, k8s_service, mock_workload):
        other = self._labeled_workload(mock_workload, "other-id", "geip")
        k8s_service.workload_provider.get_workload.return_value = other
        self._stub_list_status(k8s_service)

        previous = self._as_tenant("gdds")
        try:
            with pytest.raises(HTTPException) as exc_info:
                k8s_service.get_sandbox("other-id")
            assert exc_info.value.status_code == 404
        finally:
            self._clear_tenant(previous)

    def test_get_own_tenant_succeeds(self, k8s_service, mock_workload):
        own = self._labeled_workload(mock_workload, "own-id", "gdds")
        k8s_service.workload_provider.get_workload.return_value = own
        self._stub_list_status(k8s_service)

        previous = self._as_tenant("gdds")
        try:
            sandbox = k8s_service.get_sandbox("own-id")
            assert sandbox.id == "own-id"
        finally:
            self._clear_tenant(previous)

    def test_delete_other_tenant_returns_404(self, k8s_service, mock_workload):
        other = self._labeled_workload(mock_workload, "other-id", "geip")
        k8s_service.workload_provider.get_workload.return_value = other

        previous = self._as_tenant("gdds")
        try:
            with patch.object(k8s_service, "_cleanup_managed_pvcs") as mock_cleanup:
                with pytest.raises(HTTPException) as exc_info:
                    k8s_service.delete_sandbox("other-id")
            assert exc_info.value.status_code == 404
            k8s_service.workload_provider.delete_workload.assert_not_called()
            mock_cleanup.assert_not_called()
        finally:
            self._clear_tenant(previous)

    def test_pause_other_tenant_returns_404(self, k8s_service, mock_workload):
        other = self._labeled_workload(mock_workload, "other-id", "geip")
        k8s_service.workload_provider.get_workload.return_value = other

        previous = self._as_tenant("gdds")
        try:
            with pytest.raises(HTTPException) as exc_info:
                k8s_service.pause_sandbox("other-id")
            assert exc_info.value.status_code == 404
            k8s_service.workload_provider.pause_sandbox.assert_not_called()
        finally:
            self._clear_tenant(previous)

    def test_resume_other_tenant_returns_404(self, k8s_service, mock_workload):
        other = self._labeled_workload(mock_workload, "other-id", "geip")
        k8s_service.workload_provider.get_workload.return_value = other

        previous = self._as_tenant("gdds")
        try:
            with pytest.raises(HTTPException) as exc_info:
                k8s_service.resume_sandbox("other-id")
            assert exc_info.value.status_code == 404
            k8s_service.workload_provider.resume_sandbox.assert_not_called()
        finally:
            self._clear_tenant(previous)


@pytest.mark.parametrize("reason,expected_status", [("ContainerFailed", 409), ("PodDisrupted", 409), ("ErrImagePull", 202)])
def test_resume_failed_batchsandbox_http_response(
    k8s_service, client, auth_headers, monkeypatch, reason, expected_status
):
    k8s_client = k8s_service.k8s_client
    k8s_client.get_custom_object.return_value = {
        "metadata": {"name": "sbx-001"},
        "status": {
            "phase": "Failed",
            "conditions": [
                {"type": "ResumeFailed", "status": "True", "reason": reason},
                {"type": "PodFailed", "status": "True", "reason": reason},
            ],
        },
    }
    k8s_service.workload_provider = BatchSandboxProvider(k8s_client)
    monkeypatch.setattr(lifecycle, "sandbox_service", k8s_service)

    response = client.post("/v1/sandboxes/sbx-001/resume", headers=auth_headers)

    assert response.status_code == expected_status
    if expected_status == 409:
        assert response.json()["code"] == SandboxErrorCodes.INVALID_STATE
        k8s_client.patch_custom_object.assert_not_called()
    else:
        assert [call.kwargs["body"] for call in k8s_client.patch_custom_object.call_args_list] == [
            {"spec": {"pause": None}},
            {"spec": {"pause": False}},
        ]


@pytest.mark.asyncio
@pytest.mark.parametrize("notification", [
    "MODIFIED", "ADDED", "SYNC", "during_read", "DELETED", "replaced",
    "missing_version", "deleting", "burst",
])
async def test_create_wait_uses_event_object(k8s_service, notification):
    provider = k8s_service.workload_provider
    pending_seen = asyncio.Event()
    unsubscribe = MagicMock()
    callback = None
    pending = {
        "metadata": {"name": "test-sandbox-id", "uid": "uid-1", "resourceVersion": "one"},
        "status": {"state": "Pending", "reason": "", "message": "pending"},
    }
    ready = {
        "metadata": {**pending["metadata"], "resourceVersion": "two"},
        "status": {"state": "Running", "reason": "", "message": "ready"},
    }
    event = {**ready, "metadata": dict(ready["metadata"])}
    if notification == "replaced":
        event["metadata"]["uid"] = "different"
    elif notification == "missing_version":
        event["metadata"].pop("resourceVersion")
    elif notification == "deleting":
        event["metadata"]["deletionTimestamp"] = "2026-09-23T00:00:00Z"

    def subscribe(sandbox_id, namespace, notify):
        nonlocal callback
        callback = notify
        return unsubscribe

    provider.subscribe_workload.side_effect = subscribe
    reads = 0

    def read(**kwargs):
        nonlocal reads
        reads += 1
        assert callback is not None
        if reads == 1:
            if notification == "during_read":
                callback("MODIFIED", event)
            return pending
        return ready

    provider.get_workload.side_effect = read

    def status(workload):
        pending_seen.set()
        return workload["status"]

    provider.get_status.side_effect = status
    task = asyncio.create_task(k8s_service._wait_for_sandbox_ready(
        "test-sandbox-id", timeout_seconds=60, poll_interval_seconds=1,
    ))
    try:
        await asyncio.wait_for(pending_seen.wait(), timeout=1)
        assert callback is not None
        if notification != "during_read":
            def dispatch():
                if notification == "burst":
                    callback("MODIFIED", pending)
                callback(notification if notification in ("ADDED", "SYNC", "DELETED") else "MODIFIED", event)
            await asyncio.to_thread(dispatch)
        result = await asyncio.wait_for(task, timeout=0.5)
        direct_event = notification in ("MODIFIED", "ADDED", "SYNC", "burst")
        assert result is (event if direct_event else ready)
        assert provider.get_workload.call_count == (1 if direct_event else 2)
        unsubscribe.assert_called_once_with()
        callback("MODIFIED", event)  # Late delivery after cleanup is harmless.
        await asyncio.sleep(0)
        assert provider.get_workload.call_count == (1 if direct_event else 2)
    finally:
        if not task.done():
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task


@pytest.mark.asyncio
@pytest.mark.parametrize("subscription", ["supported", "unsupported", "failed"])
async def test_create_wait_falls_back_without_notifications(k8s_service, mock_workload, subscription):
    provider = k8s_service.workload_provider
    unsubscribe = MagicMock()
    provider.subscribe_workload.return_value = unsubscribe if subscription == "supported" else None
    if subscription == "failed":
        provider.subscribe_workload.side_effect = RuntimeError("watch unavailable")
    provider.get_workload.return_value = mock_workload
    provider.get_status.side_effect = [
        {"state": "Pending", "reason": "", "message": "pending"},
        {"state": "Running", "reason": "", "message": "ready"},
    ]
    result = await asyncio.wait_for(k8s_service._wait_for_sandbox_ready(
        "test-sandbox-id", timeout_seconds=10, poll_interval_seconds=0.01,
    ), timeout=1)
    assert result == mock_workload
    if subscription == "supported":
        unsubscribe.assert_called_once_with()


@pytest.mark.asyncio
@pytest.mark.parametrize("outcome", ["ready", "failed", "timeout", "pool_timeout", "cancelled"])
async def test_create_wait_cleans_up_and_honors_deadlines(k8s_service, mock_workload, outcome):
    provider = k8s_service.workload_provider
    unsubscribe = MagicMock()
    provider.subscribe_workload.return_value = unsubscribe
    provider.get_workload.return_value = mock_workload
    observed = asyncio.Event()

    def status(workload):
        observed.set()
        return {
            "state": {"ready": "Running", "failed": "Failed"}.get(outcome, "Pending"),
            "reason": "POOL_CAPACITY_EXHAUSTED" if outcome == "pool_timeout" else "",
            "message": "test",
        }

    provider.get_status.side_effect = status
    task = asyncio.create_task(k8s_service._wait_for_sandbox_ready(
        "test-sandbox-id", timeout_seconds=0.1 if outcome == "timeout" else 60,
        poll_interval_seconds=30, pool_acquisition_timeout_seconds=0.02,
    ))
    try:
        await asyncio.wait_for(observed.wait(), timeout=1)
        if outcome == "cancelled":
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task
        elif outcome == "ready":
            assert await asyncio.wait_for(task, timeout=1) == mock_workload
        else:
            with pytest.raises(HTTPException) as exc_info:
                await asyncio.wait_for(task, timeout=2)
            assert exc_info.value.status_code == {"failed": 500, "timeout": 504, "pool_timeout": 429}[outcome]
        unsubscribe.assert_called_once_with()
    finally:
        if not task.done():
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task
