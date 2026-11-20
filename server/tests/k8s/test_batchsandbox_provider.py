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

import json
import pytest
import yaml
from types import SimpleNamespace
from datetime import datetime, timezone
from unittest.mock import MagicMock
from fastapi import HTTPException
from kubernetes.client import ApiException

from opensandbox_server.api.schema import (
    CreateSandboxRequest,
    ImageSpec,
    ImageAuth,
    NetworkPolicy,
    NetworkRule,
    PlatformSpec,
)
from opensandbox_server.config import (
    AppConfig,
    EGRESS_MODE_DNS,
    EGRESS_MODE_DNS_NFT,
    EgressUpstreamProxyConfig,
    ExecdInitResources,
    KubernetesRuntimeConfig,
    RuntimeConfig,
)
from opensandbox_server.services.constants import (
    SANDBOX_MANAGED_PVCS_ANNOTATION,
    EGRESS_UPSTREAM_EXTRA_CA_PATH,
    EGRESS_UPSTREAM_EXTRA_CA_SECRET_KEY,
    EGRESS_UPSTREAM_EXTRA_CA_VOLUME_NAME,
    OPEN_SANDBOX_EGRESS_AUTH_HEADER,
    OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT,
    OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_EXTRA_CA,
    OPENSANDBOX_RUNTIME_MOUNT_PATH,
    OPENSANDBOX_RUNTIME_VOLUME_NAME,
    SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY,
)
from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider
from opensandbox_server.services.k8s.workload_provider import EgressWorkloadSettings
from opensandbox_server.services.constants import OPENSANDBOX_EGRESS_TOKEN
from opensandbox_server.services.k8s.image_pull_secret_helper import IMAGE_AUTH_SECRET_PREFIX
from opensandbox_server.services.k8s.status_helpers import (
    POOL_CAPACITY_EXHAUSTED_REASON,
    _is_pool_capacity_exhausted_status,
)
from opensandbox_server.services.k8s.volume_helper import apply_volumes_to_pod_spec


class _CapturingHandler(logging.Handler):
    """Collect records directly on the target logger.

    The app's dictConfig disables propagation, so pytest's caplog cannot see
    app records; attach our own (same pattern as test_renew_intent_restart.py).
    """

    def __init__(self) -> None:
        super().__init__(level=logging.WARNING)
        self.records: list = []

    def emit(self, record: logging.LogRecord) -> None:
        self.records.append(record)


def _app_config_with_template(template_file_path: str) -> AppConfig:
    """Build an AppConfig with a batchsandbox_template_file set."""
    return AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="execd:test"),
        kubernetes=KubernetesRuntimeConfig(
            namespace="test-ns",
            batchsandbox_template_file=template_file_path,
        ),
    )


def _app_config_with_execd_resources(execd_init_resources: ExecdInitResources) -> AppConfig:
    """Build an AppConfig with execd_init_resources set."""
    return AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="execd:test"),
        kubernetes=KubernetesRuntimeConfig(
            namespace="test-ns",
            execd_init_resources=execd_init_resources,
        ),
    )


def _app_config_with_image_pull_policy(image_pull_policy: str) -> AppConfig:
    """Build an AppConfig with image_pull_policy set."""
    return AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="execd:test"),
        kubernetes=KubernetesRuntimeConfig(
            namespace="test-ns",
            image_pull_policy=image_pull_policy,
        ),
    )


def _egress_settings(
    network_policy: NetworkPolicy,
    *,
    image: str = "opensandbox/egress:v1.1.7",
    mode: str = EGRESS_MODE_DNS,
    auth_token: str | None = None,
    credential_proxy_enabled: bool = False,
    disable_ipv6: bool = True,
    upstream_proxy: EgressUpstreamProxyConfig | None = None,
) -> EgressWorkloadSettings:
    return EgressWorkloadSettings(
        network_policy=network_policy,
        image=image,
        mode=mode,
        auth_token=auth_token,
        credential_proxy_enabled=credential_proxy_enabled,
        env={},
        disable_ipv6=disable_ipv6,
        resource_requests=None,
        resource_limits=None,
        upstream_proxy=upstream_proxy,
    )


class TestBatchSandboxProvider:
    def test_init_without_template_creates_provider(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)

        assert provider.k8s_client == mock_k8s_client
        assert provider.template_manager._template is None
        assert provider.group == "sandbox.opensandbox.io"
        assert provider.version == "v1alpha1"
        assert provider.plural == "batchsandboxes"

    def test_init_with_template_loads_template(self, mock_k8s_client, tmp_path):
        template_file = tmp_path / "template.yaml"
        template_file.write_text("spec:\n  replicas: 1")

        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )

        assert provider.template_manager._template is not None

    def test_init_warns_when_template_opts_into_restartable_policy(
        self, mock_k8s_client, tmp_path
    ):
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
            "spec:\n  template:\n    spec:\n      restartPolicy: Always\n"
        )

        handler = _CapturingHandler()
        provider_logger = logging.getLogger(
            "opensandbox_server.services.k8s.batchsandbox_provider"
        )
        provider_logger.addHandler(handler)
        try:
            BatchSandboxProvider(
                mock_k8s_client, _app_config_with_template(str(template_file))
            )
        finally:
            provider_logger.removeHandler(handler)

        assert any(
            "restartPolicy=Always" in record.getMessage() for record in handler.records
        )

    @pytest.mark.parametrize("restart_policy", [None, "Never"])
    def test_init_stays_silent_without_restartable_template_policy(
        self, mock_k8s_client, tmp_path, restart_policy
    ):
        template_spec = f"    spec:\n      restartPolicy: {restart_policy}\n" if restart_policy else "    spec: {}\n"
        template_file = tmp_path / "template.yaml"
        template_file.write_text(f"spec:\n  template:\n{template_spec}")

        handler = _CapturingHandler()
        provider_logger = logging.getLogger(
            "opensandbox_server.services.k8s.batchsandbox_provider"
        )
        provider_logger.addHandler(handler)
        try:
            BatchSandboxProvider(
                mock_k8s_client, _app_config_with_template(str(template_file))
            )
        finally:
            provider_logger.removeHandler(handler)

        assert handler.records == []

    def test_list_workloads_all_namespaces_delegates_to_client(self, mock_k8s_client):
        """Cluster-wide lookup for the renew fallback must not no-op for batch."""
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.list_custom_objects_all_namespaces.return_value = [
            {"metadata": {"namespace": "tenant-alpha"}}
        ]

        result = provider.list_workloads_all_namespaces("opensandbox.io/id=sbx-1")

        assert result == [{"metadata": {"namespace": "tenant-alpha"}}]
        mock_k8s_client.list_custom_objects_all_namespaces.assert_called_once_with(
            group="sandbox.opensandbox.io",
            version="v1alpha1",
            plural="batchsandboxes",
            label_selector="opensandbox.io/id=sbx-1",
        )

    def test_template_source_without_image_is_rejected_before_runtime_write(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        with pytest.raises(ValueError, match="image"):
            provider.create_workload(
                sandbox_id="missing-image",
                namespace="test-ns",
                image_spec=None,
                entrypoint=["/bin/sh"],
                env={},
                resource_limits={"cpu": "1", "memory": "1Gi"},
                labels={},
                expires_at=None,
                execd_image="execd:test",
            )
        mock_k8s_client.create_custom_object.assert_not_called()

    def test_create_workload_builds_correct_manifest(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        expires_at = datetime(2025, 12, 31, 10, 0, 0, tzinfo=timezone.utc)

        result = provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={"FOO": "bar"},
            resource_limits={"cpu": "1", "memory": "1Gi"},
            labels={"opensandbox.io/id": "test-id"},
            expires_at=expires_at,
            execd_image="execd:latest",
            extensions={"kubernetes.podNamePrefix": prefix} if prefix is not None else {},
        )
        
        assert result == {"name": "test-id", "uid": "test-uid", "apiVersion": "sandbox.opensandbox.io/v1alpha1", "kind": "BatchSandbox"}

        call_args = mock_k8s_client.create_custom_object.call_args
        body = call_args.kwargs["body"]

        assert body["apiVersion"] == "sandbox.opensandbox.io/v1alpha1"
        assert body["kind"] == "BatchSandbox"
        assert body["metadata"]["name"] == "test-id"
        assert body["metadata"]["namespace"] == "test-ns"
        if prefix is None:
            assert "podNamePrefix" not in body["spec"]
        else:
            assert body["spec"]["podNamePrefix"] == prefix
        assert body["spec"]["replicas"] == 1
        assert body["spec"]["expireTime"] == "2025-12-31T10:00:00+00:00"
        assert "template" in body["spec"]
        assert body["spec"]["template"]["spec"]["automountServiceAccountToken"] is False
        assert body["spec"]["template"]["spec"]["restartPolicy"] == "Never"
        assert "initContainers" in body["spec"]["template"]["spec"]
        assert "containers" in body["spec"]["template"]["spec"]
        assert "volumes" in body["spec"]["template"]["spec"]

    def test_accepts_max_length_pod_name_prefix(self, mock_k8s_client):
        request = CreateSandboxRequest(
            image=ImageSpec(uri="alpine"), entrypoint=["sleep"], resourceLimits={"cpu": "1"},
            extensions={"kubernetes.podNamePrefix": "a" * 62 + "." + "b" * 63},
        )
        BatchSandboxProvider(mock_k8s_client).validate_create_request(request, "test-ns")

    @pytest.mark.parametrize("prefix", ["", "Upper", "two..dots", "-start", "end-", "a" * 63 + "." + "b" * 63])
    def test_rejects_invalid_pod_name_prefix(self, mock_k8s_client, prefix):
        request = CreateSandboxRequest(
            image=ImageSpec(uri="alpine"), entrypoint=["sleep"], resourceLimits={"cpu": "1"},
            extensions={"kubernetes.podNamePrefix": prefix},
        )
        with pytest.raises(ValueError, match="DNS subdomain"):
            BatchSandboxProvider(mock_k8s_client).validate_create_request(request, "test-ns")

    @pytest.mark.parametrize("pool", ["shared", "*"])
    def test_rejects_pod_name_prefix_before_pool_lookup(self, mock_k8s_client, pool):
        request = CreateSandboxRequest(extensions={"poolRef": pool, "kubernetes.podNamePrefix": "runtime"})
        with pytest.raises(ValueError, match="poolRef"):
            BatchSandboxProvider(mock_k8s_client).validate_create_request(request, "test-ns")
        mock_k8s_client.get_custom_object.assert_not_called()

    def test_rejects_pod_name_prefix_with_template_pool(self, mock_k8s_client, tmp_path):
        template = tmp_path / "pool.yaml"
        template.write_text("spec:\n  poolRef: shared\n")
        provider = BatchSandboxProvider(mock_k8s_client, _app_config_with_template(str(template)))
        request = CreateSandboxRequest(
            image=ImageSpec(uri="alpine"), entrypoint=["sleep"], resourceLimits={"cpu": "1"},
            extensions={"kubernetes.podNamePrefix": "worker"},
        )
        with pytest.raises(ValueError, match="poolRef"):
            provider.validate_create_request(request, "test-ns")

    def test_sync_labels_on_existing_pod_after_prefix_changes(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        provider.metadata_sync_pods = True
        workload = {
            "metadata": {"name": "sandbox", "uid": "uid", "resourceVersion": "1"},
            "spec": {"podNamePrefix": "worker-v3"},
        }

        def pod(name, uid):
            ref = SimpleNamespace(controller=True, uid=uid)
            return SimpleNamespace(metadata=SimpleNamespace(name=name, owner_references=[ref]))

        mock_k8s_client.list_pods.return_value = [pod("worker-v2-123-0", "uid"), pod("other", "other-uid")]
        provider.sync_pod_metadata_labels(workload, "ns", {"stage": "ready"})
        mock_k8s_client.patch_pod_labels.assert_called_once_with("ns", "worker-v2-123-0", {"stage": "ready"})

    def test_create_workload_keeps_pvc_inventory_off_pod_template(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={"cpu": "1", "memory": "1Gi"},
            labels={"opensandbox.io/id": "test-id"},
            annotations={SANDBOX_MANAGED_PVCS_ANNOTATION: "[]", "opensandbox.io/extensions.a": "b"},
            expires_at=None,
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        assert body["metadata"]["annotations"][SANDBOX_MANAGED_PVCS_ANNOTATION] == "[]"
        assert body["spec"]["template"]["metadata"]["annotations"] == {"opensandbox.io/extensions.a": "b"}

    def test_create_workload_template_restart_policy_wins_over_never_default(
        self, mock_k8s_client, tmp_path
    ):
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
            """
spec:
  template:
    spec:
      restartPolicy: Always
"""
        )
        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=None,
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        assert body["spec"]["template"]["spec"]["restartPolicy"] == "Always"

    def test_create_workload_injects_platform_node_selector(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={"cpu": "1", "memory": "1Gi"},
            labels={"opensandbox.io/id": "test-id"},
            expires_at=None,
            execd_image="execd:latest",
            platform=PlatformSpec(os="linux", arch="arm64"),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        node_selector = body["spec"]["template"]["spec"]["nodeSelector"]
        assert node_selector["kubernetes.io/os"] == "linux"
        assert node_selector["kubernetes.io/arch"] == "arm64"

    def test_create_workload_windows_profile_uses_windows_runtime_shape(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="dockurr/windows:latest"),
            entrypoint=["cmd", "/c", "echo hello"],
            env={"VERSION": "11"},
            resource_limits={"cpu": "4", "memory": "8G", "disk": "64G"},
            labels={"opensandbox.io/id": "test-id"},
            expires_at=None,
            execd_image="execd:latest",
            platform=PlatformSpec(os="windows", arch="amd64"),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]

        # dockur/windows relies on container restart for multi-phase install;
        # the windows profile must keep Always despite the Never default.
        assert pod_spec["restartPolicy"] == "Always"

        node_selector = pod_spec.get("nodeSelector", {})
        assert node_selector["kubernetes.io/arch"] == "amd64"
        assert "kubernetes.io/os" not in node_selector

        init_container = pod_spec["initContainers"][0]
        assert init_container["command"] == ["/bin/sh", "-c"]
        assert "install.bat" in init_container["args"][0]
        assert "execd.exe" in init_container["args"][0]

        main_container = pod_spec["containers"][0]
        assert main_container["command"] == ["cmd", "/c", "echo hello"]
        # Resources include QEMU memory overhead (8G + 2Gi overhead = 10Gi)
        assert main_container["resources"]["limits"]["cpu"] == "4"
        assert main_container["resources"]["limits"]["memory"] == "10Gi"

        env_dict = {item["name"]: item["value"] for item in main_container.get("env", [])}
        assert env_dict["VERSION"] == "11"
        assert env_dict["CPU_CORES"] == "4"
        assert env_dict["RAM_SIZE"] == "8G"
        assert env_dict["DISK_SIZE"] == "64G"
        assert env_dict["USER_PORTS"] == "44772,8080,3389,8006"

        volume_names = {volume["name"] for volume in pod_spec.get("volumes", [])}
        assert "opensandbox-win-oem" in volume_names
        assert "opensandbox-win-kvm" in volume_names
        assert "opensandbox-win-tun" in volume_names

    def test_create_workload_windows_profile_default_entrypoint_uses_image_entrypoint(
        self, mock_k8s_client
    ):
        """When entrypoint is the SDK default, command is removed so image ENTRYPOINT runs."""
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="dockurr/windows:latest"),
            entrypoint=["tail", "-f", "/dev/null"],
            env={"VERSION": "11"},
            resource_limits={"cpu": "4", "memory": "8G", "disk": "64G"},
            labels={"opensandbox.io/id": "test-id"},
            expires_at=None,
            execd_image="execd:latest",
            platform=PlatformSpec(os="windows", arch="amd64"),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]
        main_container = pod_spec["containers"][0]
        assert "command" not in main_container
        assert "args" not in main_container

    def test_create_workload_windows_profile_merges_user_ports(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="dockurr/windows:latest"),
            entrypoint=["cmd", "/c", "echo hello"],
            env={"VERSION": "11", "USER_PORTS": "3000,44772"},
            resource_limits={"cpu": "4", "memory": "8G", "disk": "64G"},
            labels={"opensandbox.io/id": "test-id"},
            expires_at=None,
            execd_image="execd:latest",
            platform=PlatformSpec(os="windows", arch="amd64"),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]
        main_container = pod_spec["containers"][0]
        env_dict = {item["name"]: item["value"] for item in main_container.get("env", [])}
        assert env_dict["USER_PORTS"] == "3000,44772,8080,3389,8006"

    def test_create_workload_windows_profile_rejects_arch_conflict_with_template_selector(
        self, mock_k8s_client, tmp_path
    ):
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
            """
spec:
  template:
    spec:
      nodeSelector:
        kubernetes.io/arch: arm64
"""
        )
        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )

        with pytest.raises(ValueError, match="platform conflict with template nodeSelector"):
            provider.create_workload(
                sandbox_id="test-id",
                namespace="test-ns",
                image_spec=ImageSpec(uri="dockurr/windows:latest"),
                entrypoint=["cmd", "/c", "echo hello"],
                env={"VERSION": "11"},
                resource_limits={"cpu": "4", "memory": "8G", "disk": "64G"},
                labels={"opensandbox.io/id": "test-id"},
                expires_at=None,
                execd_image="execd:latest",
                platform=PlatformSpec(os="windows", arch="amd64"),
            )

    def test_create_workload_rejects_platform_conflict_with_template_selector(
        self, mock_k8s_client, tmp_path
    ):
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
            """
spec:
  template:
    spec:
      nodeSelector:
        kubernetes.io/os: linux
        kubernetes.io/arch: amd64
"""
        )
        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )

        with pytest.raises(ValueError, match="platform conflict with template nodeSelector"):
            provider.create_workload(
                sandbox_id="test-id",
                namespace="test-ns",
                image_spec=ImageSpec(uri="python:3.11"),
                entrypoint=["/bin/bash"],
                env={},
                resource_limits={"cpu": "1", "memory": "1Gi"},
                labels={"opensandbox.io/id": "test-id"},
                expires_at=None,
                execd_image="execd:latest",
                platform=PlatformSpec(os="linux", arch="arm64"),
            )

    def test_create_workload_rejects_platform_conflict_with_template_node_affinity(
        self, mock_k8s_client, tmp_path
    ):
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
            """
spec:
  template:
    spec:
      affinity:
        nodeAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            nodeSelectorTerms:
              - matchExpressions:
                  - key: kubernetes.io/arch
                    operator: In
                    values: ["amd64"]
"""
        )
        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )

        with pytest.raises(ValueError, match="platform conflict with template nodeAffinity"):
            provider.create_workload(
                sandbox_id="test-id",
                namespace="test-ns",
                image_spec=ImageSpec(uri="python:3.11"),
                entrypoint=["/bin/bash"],
                env={},
                resource_limits={"cpu": "1", "memory": "1Gi"},
                labels={"opensandbox.io/id": "test-id"},
                expires_at=None,
                execd_image="execd:latest",
                platform=PlatformSpec(os="linux", arch="arm64"),
            )

    def test_create_workload_builds_execd_init_container(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:test",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        init_container = body["spec"]["template"]["spec"]["initContainers"][0]

        assert init_container["name"] == "execd-installer"
        assert init_container["image"] == "execd:test"
        assert init_container["command"] == ["/bin/sh", "-c"]
        init_script = init_container["args"][0]
        assert "bootstrap.sh" in init_script
        assert (
            "cp /usr/local/libexec/opensandbox-session-gate "
            "/opt/opensandbox/opensandbox-session-gate"
        ) in init_script
        assert (
            "test ! -e /usr/local/libexec/opensandbox-session-gate || "
            "(cp /usr/local/libexec/opensandbox-session-gate"
        ) in init_script
        assert "chmod 0555 /opt/opensandbox/opensandbox-session-gate" in init_script
        assert init_container["volumeMounts"][0]["name"] == "opensandbox-bin"
        assert "resources" not in init_container

    def test_create_workload_init_container_with_configured_resources(self, mock_k8s_client):
        provider = BatchSandboxProvider(
            mock_k8s_client,
            _app_config_with_execd_resources(
                ExecdInitResources(
                    limits={"cpu": "100m", "memory": "128Mi"},
                    requests={"cpu": "50m", "memory": "64Mi"},
                )
            ),
        )
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:test",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        init_container = body["spec"]["template"]["spec"]["initContainers"][0]
        assert init_container["resources"]["limits"] == {"cpu": "100m", "memory": "128Mi"}
        assert init_container["resources"]["requests"] == {"cpu": "50m", "memory": "64Mi"}

    def test_create_workload_sets_configured_image_pull_policy(self, mock_k8s_client):
        provider = BatchSandboxProvider(
            mock_k8s_client,
            _app_config_with_image_pull_policy("Always"),
        )
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:test",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        main_container = body["spec"]["template"]["spec"]["containers"][0]
        assert main_container["imagePullPolicy"] == "Always"

    def test_create_workload_wraps_entrypoint_with_bootstrap(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/usr/bin/python", "app.py"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        main_container = body["spec"]["template"]["spec"]["containers"][0]

        assert main_container["command"] == [
            "/opt/opensandbox/bootstrap.sh",
            "/usr/bin/python",
            "app.py",
        ]

    def test_create_workload_converts_env_to_list(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={"FOO": "bar", "BAZ": "qux"},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        env_vars = body["spec"]["template"]["spec"]["containers"][0]["env"]

        assert len(env_vars) == 4
        env_dict = {e["name"]: e["value"] for e in env_vars}
        assert env_dict["FOO"] == "bar"
        assert env_dict["BAZ"] == "qux"
        assert env_dict["EXECD"] == "/opt/opensandbox/execd"

    def test_create_workload_merges_template_volumes_and_mounts(self, mock_k8s_client, tmp_path):
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
            """
spec:
  template:
    spec:
      volumes:
        - name: sandbox-shared-data
          emptyDir: {}
      containers:
        - name: sandbox
          image: ubuntu:latest
          volumeMounts:
            - name: sandbox-shared-data
              mountPath: /data
"""
        )
        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        spec = body["spec"]["template"]["spec"]

        volume_names = [v["name"] for v in spec["volumes"]]
        assert "sandbox-shared-data" in volume_names
        assert "opensandbox-bin" in volume_names

        container = spec["containers"][0]
        assert container["name"] == "sandbox"
        assert container["image"] == "python:3.11"

        mount_names = [m["name"] for m in container["volumeMounts"]]
        assert "sandbox-shared-data" in mount_names
        assert "opensandbox-bin" in mount_names

    def test_create_workload_dedupes_template_volume_and_mount_names(
        self, mock_k8s_client, tmp_path
    ):
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
            """
spec:
  template:
    spec:
      volumes:
        - name: opensandbox-bin
          emptyDir: {}
        - name: sandbox-shared-data
          emptyDir: {}
      containers:
        - name: sandbox
          volumeMounts:
            - name: opensandbox-bin
              mountPath: /opt/opensandbox
            - name: sandbox-shared-data
              mountPath: /data
"""
        )
        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        spec = body["spec"]["template"]["spec"]

        volume_names = [v["name"] for v in spec["volumes"]]
        assert volume_names.count("opensandbox-bin") == 1
        assert "sandbox-shared-data" in volume_names

        mount_names = [m["name"] for m in spec["containers"][0]["volumeMounts"]]
        assert mount_names.count("opensandbox-bin") == 1
        assert "sandbox-shared-data" in mount_names

    def test_create_workload_keeps_template_mounts_sharing_a_volume(
        self, mock_k8s_client, tmp_path
    ):
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
            """
spec:
  template:
    spec:
      volumes:
        - name: sandbox-config
          configMap:
            name: sandbox-config
      containers:
        - name: sandbox
          volumeMounts:
            - name: sandbox-config
              mountPath: /etc/opensandbox/isolation.toml
              subPath: isolation.toml
              readOnly: true
            - name: sandbox-config
              mountPath: /etc/app/app.conf
              subPath: app.conf
              readOnly: true
"""
        )
        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        mounts = body["spec"]["template"]["spec"]["containers"][0]["volumeMounts"]
        assert [
            (m["name"], m["mountPath"]) for m in mounts if m["name"] == "sandbox-config"
        ] == [
            ("sandbox-config", "/etc/opensandbox/isolation.toml"),
            ("sandbox-config", "/etc/app/app.conf"),
        ]

    @pytest.mark.parametrize(
        "target, handler, port, expected_port",
        [
            ("sandbox", "httpGet", 8080, 8080),
            ("sandbox", "httpGet", "execd", 44772),
            ("sandbox", "tcpSocket", "execd", 44772),
            ("sandbox", "tcpSocket", "metrics", "metrics"),
            ("sandbox", None, None, None),
            ("other", "httpGet", "execd", None),
        ],
    )
    def test_template_readiness_probe_only_applies_to_named_sandbox(
        self, mock_k8s_client, tmp_path, target, handler, port, expected_port
    ):
        template_file = tmp_path / "template.yaml"
        containers = [
            {
                "name": "sidecar",
                "ports": [{"name": "metrics", "containerPort": 9000}],
                "readinessProbe": {"tcpSocket": {"port": 9000}},
            },
            {
                "name": target,
                "image": "ignored:test",
                "ports": [
                    {"name": "web", "containerPort": 8080},
                    {"name": "execd", "containerPort": 44772},
                ],
            },
        ]
        action = {"path": "/ping"} if handler == "httpGet" else {}
        if handler:
            containers[1]["readinessProbe"] = {
                handler: {**action, "port": port},
                "periodSeconds": 1,
                "failureThreshold": 5,
            }
        template_file.write_text(
            yaml.safe_dump({"spec": {"template": {"spec": {"containers": containers}}}})
        )
        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11", auth=None),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=None,
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        (container,) = body["spec"]["template"]["spec"]["containers"]
        assert container["image"] == "python:3.11"
        if expected_port is None:
            assert "readinessProbe" not in container
        else:
            assert container["readinessProbe"] == {
                handler: {**action, "port": expected_port},
                "periodSeconds": 1,
                "failureThreshold": 5,
            }

    def test_create_workload_applies_template_container_security_context(self, mock_k8s_client, tmp_path):
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
            """
spec:
  template:
    spec:
      containers:
        - name: sandbox
          image: ubuntu:latest
          securityContext:
            runAsNonRoot: true
            seccompProfile:
              type: Unconfined
"""
        )
        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        container = body["spec"]["template"]["spec"]["containers"][0]

        # Template image must not override the runtime image, but its container
        # securityContext should be propagated to the generated Pod.
        assert container["name"] == "sandbox"
        assert container["image"] == "python:3.11"
        assert container["securityContext"] == {
            "runAsNonRoot": True,
            "seccompProfile": {"type": "Unconfined"},
        }

    def test_create_workload_merges_template_security_context_with_runtime_network_policy(
        self, mock_k8s_client, tmp_path
    ):
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
            """
spec:
  template:
    spec:
      containers:
        - name: sandbox
          image: ubuntu:latest
          securityContext:
            runAsNonRoot: true
"""
        )
        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
            egress_settings=_egress_settings(
                NetworkPolicy(default_action="deny", egress=[])
            ),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        container = body["spec"]["template"]["spec"]["containers"][0]

        # Runtime-provided securityContext keys (network policy capabilities) win;
        # template-provided keys supplement rather than replace them.
        assert container["securityContext"] == {
            "runAsNonRoot": True,
            "capabilities": {"drop": ["NET_ADMIN"]},
        }

    def test_create_workload_merges_template_nested_capabilities_with_runtime_network_policy(
        self, mock_k8s_client, tmp_path
    ):
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
            """
spec:
  template:
    spec:
      containers:
        - name: sandbox
          image: ubuntu:latest
          securityContext:
            capabilities:
              add:
                - SYS_PTRACE
"""
        )
        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
            egress_settings=_egress_settings(
                NetworkPolicy(default_action="deny", egress=[])
            ),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        container = body["spec"]["template"]["spec"]["containers"][0]

        # Nested dicts merge: the template's capabilities.add survives even though
        # network-policy wiring populates a different member (capabilities.drop).
        assert container["securityContext"] == {
            "capabilities": {
                "add": ["SYS_PTRACE"],
                "drop": ["NET_ADMIN"],
            },
        }

    @pytest.mark.parametrize("credential_proxy_enabled", [False, True])
    @pytest.mark.parametrize(
        ("template_drop", "expected_drop"),
        [
            pytest.param(["NET_RAW"], ["NET_RAW", "NET_ADMIN"], id="net-raw"),
            pytest.param(["ALL"], ["ALL", "NET_ADMIN"], id="all"),
            pytest.param(
                ["NET_RAW", "NET_ADMIN", "NET_RAW", "SYS_PTRACE", "NET_ADMIN"],
                ["NET_RAW", "NET_ADMIN", "SYS_PTRACE"],
                id="stable-deduplicated-union",
            ),
            pytest.param([], ["NET_ADMIN"], id="empty-template-drop"),
        ],
    )
    def test_create_workload_preserves_template_capability_drops_with_network_policy(
        self, mock_k8s_client, tmp_path, template_drop, expected_drop, credential_proxy_enabled
    ):
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
            f"""
spec:
  template:
    spec:
      containers:
        - name: sandbox
          image: ubuntu:latest
          securityContext:
            capabilities:
              drop: {template_drop}
"""
        )
        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
            egress_settings=_egress_settings(
                NetworkPolicy(default_action="deny", egress=[]),
                credential_proxy_enabled=credential_proxy_enabled,
            ),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        container = body["spec"]["template"]["spec"]["containers"][0]

        # Administrator restrictions survive alongside runtime-critical drops,
        # in template-first order with each capability appearing only once.
        assert container["securityContext"] == {
            "capabilities": {"drop": expected_drop},
        }
        mock_k8s_client.create_custom_object.assert_called_once()

    @pytest.mark.parametrize(
        ("has_network_policy", "credential_proxy_enabled", "baseline_context", "expected_drop"),
        [
            pytest.param(False, False, None, ["NET_RAW"], id="ordinary-no-credentials"),
            pytest.param(
                True,
                False,
                {"capabilities": {"drop": ["NET_ADMIN"]}},
                ["NET_RAW", "NET_ADMIN"],
                id="network-only-no-credentials",
            ),
            pytest.param(
                True,
                True,
                {"capabilities": {"drop": ["NET_ADMIN"]}},
                ["NET_RAW", "NET_ADMIN"],
                id="network-with-credentials",
            ),
        ],
    )
    def test_create_workload_template_drop_changes_only_administrator_restrictions(
        self, mock_k8s_client, tmp_path, has_network_policy, credential_proxy_enabled,
        baseline_context, expected_drop
    ):
        baseline_file = tmp_path / "baseline.yaml"
        baseline_file.write_text("spec: {}\n")
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
            """
spec:
  template:
    spec:
      containers:
        - name: sandbox
          securityContext:
            capabilities:
              drop: [NET_RAW]
"""
        )
        egress_settings = (
            _egress_settings(
                NetworkPolicy(default_action="deny", egress=[]),
                credential_proxy_enabled=credential_proxy_enabled,
            )
            if has_network_policy else None
        )
        submitted = []
        for template in (baseline_file, template_file):
            provider = BatchSandboxProvider(
                mock_k8s_client, _app_config_with_template(str(template))
            )
            provider.create_workload(
                sandbox_id="test-id",
                namespace="test-ns",
                image_spec=ImageSpec(uri="python:3.11"),
                entrypoint=["/bin/bash"],
                env={},
                resource_limits={},
                labels={},
                expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
                execd_image="execd:latest",
                egress_settings=egress_settings,
            )
            submitted.append(mock_k8s_client.create_custom_object.call_args.kwargs["body"])

        baseline, restricted = submitted
        baseline_main = baseline["spec"]["template"]["spec"]["containers"][0]
        assert baseline_main.get("securityContext") == baseline_context
        baseline_main.setdefault("securityContext", {}).setdefault("capabilities", {})[
            "drop"
        ] = expected_drop
        # Compare the entire final submission: no forced privilege, namespace,
        # mount, sidecar, installer, or credential changes accompany drop retention.
        assert restricted == baseline
        assert mock_k8s_client.create_custom_object.call_count == 2

    def test_create_workload_drop_union_does_not_change_other_runtime_priorities(
        self, mock_k8s_client, tmp_path
    ):
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
            """
spec:
  template:
    spec:
      containers:
        - name: sandbox
          command: [template-command]
          env:
            - name: TEMPLATE_ONLY
              value: ignored
          securityContext:
            capabilities:
              add: [SYS_PTRACE]
              drop: [NET_RAW]
            seccompProfile:
              type: RuntimeDefault
            appArmorProfile:
              type: RuntimeDefault
"""
        )
        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )
        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={"RUNTIME_ONLY": "retained"},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
            extensions={"bootstrap.execd.isolation": "enable"},
            egress_settings=_egress_settings(
                NetworkPolicy(default_action="deny", egress=[]),
                credential_proxy_enabled=True,
            ),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        container = body["spec"]["template"]["spec"]["containers"][0]
        assert container["command"] == ["/opt/opensandbox/bootstrap.sh", "/bin/bash"]
        env = {entry["name"]: entry["value"] for entry in container["env"]}
        assert env["RUNTIME_ONLY"] == "retained"
        assert "TEMPLATE_ONLY" not in env
        # Only capabilities.drop is unioned. Runtime add/profile conflicts still
        # win, even for credentials: this narrow fix is not full Pod isolation.
        assert container["securityContext"] == {
            "capabilities": {"add": ["SYS_ADMIN"], "drop": ["NET_RAW", "NET_ADMIN"]},
            "seccompProfile": {"type": "Unconfined"},
            "appArmorProfile": {"type": "Unconfined"},
        }
        mock_k8s_client.create_custom_object.assert_called_once()

    @pytest.mark.parametrize("with_network_policy", [False, True])
    def test_create_workload_rejects_execd_isolation_when_template_drops_sys_admin(
        self, mock_k8s_client, tmp_path, with_network_policy
    ):
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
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
        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )
        with pytest.raises(HTTPException) as error:
            provider.create_workload(
                sandbox_id="test-id",
                namespace="test-ns",
                image_spec=ImageSpec(uri="python:3.11"),
                entrypoint=["/bin/bash"],
                env={},
                resource_limits={},
                labels={},
                expires_at=None,
                execd_image="execd:latest",
                extensions={"bootstrap.execd.isolation": "enable"},
                egress_settings=(
                    _egress_settings(NetworkPolicy(default_action="deny", egress=[]))
                    if with_network_policy
                    else None
                ),
            )

        assert error.value.status_code == 400
        assert "execd isolation requires SYS_ADMIN" in error.value.detail["message"]
        mock_k8s_client.create_custom_object.assert_not_called()

    def test_create_workload_sets_resource_limits_and_requests(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={"cpu": "1", "memory": "1Gi"},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        resources = body["spec"]["template"]["spec"]["containers"][0]["resources"]

        assert resources["limits"] == {"cpu": "1", "memory": "1Gi"}
        assert resources["requests"] == {"cpu": "1", "memory": "1Gi"}

    @pytest.mark.parametrize(
        "limits", [{"cpu": "2", "memory": "2Gi"}, {}], ids=["with-limits", "without-limits"]
    )
    def test_create_workload_uses_separate_resource_requests(self, mock_k8s_client, limits):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits=limits,
            resource_requests={"cpu": "500m", "memory": "512Mi"},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        resources = body["spec"]["template"]["spec"]["containers"][0]["resources"]

        assert resources.get("limits") == (limits or None)
        assert resources["requests"] == {"cpu": "500m", "memory": "512Mi"}

    def test_create_workload_handles_empty_resource_limits(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        container = body["spec"]["template"]["spec"]["containers"][0]

        assert "resources" not in container

    def test_create_workload_translates_gpu_to_nvidia_extended_resource(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={"cpu": "1", "memory": "1Gi", "gpu": "2"},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        resources = body["spec"]["template"]["spec"]["containers"][0]["resources"]

        assert resources["limits"]["nvidia.com/gpu"] == "2"
        assert resources["requests"]["nvidia.com/gpu"] == "2"
        # Raw key must not leak through as an unknown extended resource.
        assert "gpu" not in resources["limits"]
        assert "gpu" not in resources["requests"]

    def test_create_workload_without_gpu_omits_nvidia_extended_resource(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test", "uid": "uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={"cpu": "1", "memory": "1Gi"},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        resources = body["spec"]["template"]["spec"]["containers"][0]["resources"]

        assert "nvidia.com/gpu" not in resources["limits"]
        assert "nvidia.com/gpu" not in resources["requests"]

    def test_create_workload_rejects_gpu_all_sentinel(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)

        with pytest.raises(HTTPException) as excinfo:
            provider.create_workload(
                sandbox_id="test-id",
                namespace="test-ns",
                image_spec=ImageSpec(uri="python:3.11"),
                entrypoint=["/bin/bash"],
                env={},
                resource_limits={"cpu": "1", "gpu": "all"},
                labels={},
                expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
                execd_image="execd:latest",
            )
        assert excinfo.value.status_code == 400

    def test_get_workload_finds_existing_sandbox(
        self, mock_k8s_client, mock_batchsandbox_list_response
    ):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.get_custom_object.return_value = mock_batchsandbox_list_response["items"][0]

        result = provider.get_workload("test-id", "test-ns")

        assert result is not None
        assert result["metadata"]["name"] == "test-id"

    def test_get_workload_returns_none_when_not_found(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.get_custom_object.return_value = None

        result = provider.get_workload("test-id", "test-ns")

        assert result is None

    def test_get_workload_falls_back_to_legacy_name(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.get_custom_object.side_effect = [
            None,
            {"metadata": {"name": "sandbox-test-id"}},
        ]

        result = provider.get_workload("test-id", "test-ns")

        assert result["metadata"]["name"] == "sandbox-test-id"
        assert mock_k8s_client.get_custom_object.call_args_list[0].kwargs["name"] == "test-id"
        assert (
            mock_k8s_client.get_custom_object.call_args_list[1].kwargs["name"] == "sandbox-test-id"
        )

    def test_get_workload_reraises_non_404_exceptions(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)

        error = ApiException(status=500)
        mock_k8s_client.get_custom_object.side_effect = error

        with pytest.raises(ApiException) as exc_info:
            provider.get_workload("test-id", "test-ns")

        assert exc_info.value.status == 500

    def test_list_workloads_returns_items(self, mock_k8s_client, mock_batchsandbox_list_response):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.list_custom_objects.return_value = mock_batchsandbox_list_response["items"]

        result = provider.list_workloads("test-ns", "opensandbox.io/id")

        assert len(result) == 1
        assert result[0]["metadata"]["name"] == "test-id"

    @pytest.mark.parametrize("task_template, propagation", [(None, "Foreground"), ({}, "Background")])
    def test_delete_workload_deletes_existing_sandbox(
        self, mock_k8s_client, mock_batchsandbox_list_response, task_template, propagation
    ):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.get_custom_object.return_value = mock_batchsandbox_list_response["items"][0]

        mock_k8s_client.get_custom_object.return_value.setdefault("spec", {})["taskTemplate"] = task_template

        provider.delete_workload("test-id", "test-ns")

        mock_k8s_client.delete_custom_object.assert_called_once_with(
            group="sandbox.opensandbox.io",
            version="v1alpha1",
            namespace="test-ns",
            plural="batchsandboxes",
            name="test-id",
            grace_period_seconds=0,
            propagation_policy=propagation,
        )

    def test_delete_workload_returns_deleted_object(
        self, mock_k8s_client, mock_batchsandbox_list_response
    ):
        provider = BatchSandboxProvider(mock_k8s_client)
        workload = mock_batchsandbox_list_response["items"][0]
        mock_k8s_client.get_custom_object.return_value = workload

        assert provider.delete_workload("test-id", "test-ns") is workload

    def test_delete_workload_raises_when_not_found(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.get_custom_object.return_value = None

        with pytest.raises(Exception) as exc_info:
            provider.delete_workload("test-id", "test-ns")

        assert "not found" in str(exc_info.value)

    def test_delete_workload_sets_grace_period_zero(
        self, mock_k8s_client, mock_batchsandbox_list_response
    ):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.get_custom_object.return_value = mock_batchsandbox_list_response["items"][0]

        provider.delete_workload("test-id", "test-ns")

        call_kwargs = mock_k8s_client.delete_custom_object.call_args.kwargs
        assert call_kwargs["grace_period_seconds"] == 0

    def test_update_expiration_patches_spec(self, mock_k8s_client, mock_batchsandbox_list_response):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.get_custom_object.return_value = mock_batchsandbox_list_response["items"][0]

        expires_at = datetime(2025, 12, 31, 0, 0, 0, tzinfo=timezone.utc)
        provider.update_expiration("test-id", "test-ns", expires_at)

        call_kwargs = mock_k8s_client.patch_custom_object.call_args.kwargs
        assert call_kwargs["body"] == {"spec": {"expireTime": "2025-12-31T00:00:00+00:00"}}

    def test_get_expiration_parses_iso_format(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {"spec": {"expireTime": "2025-12-31T10:00:00+00:00"}}

        result = provider.get_expiration(workload)

        assert result == datetime(2025, 12, 31, 10, 0, 0, tzinfo=timezone.utc)

    def test_get_expiration_handles_z_suffix(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {"spec": {"expireTime": "2025-12-31T10:00:00Z"}}

        result = provider.get_expiration(workload)

        assert result == datetime(2025, 12, 31, 10, 0, 0, tzinfo=timezone.utc)

    def test_get_expiration_returns_none_on_invalid_format(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {"spec": {"expireTime": "invalid-date"}}

        result = provider.get_expiration(workload)

        assert result is None

    def test_get_expiration_returns_none_when_missing(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {"spec": {}}

        result = provider.get_expiration(workload)

        assert result is None

    def test_get_status_running_with_ip(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "status": {"replicas": 1, "ready": 1, "allocated": 1},
            "metadata": {
                "annotations": {"sandbox.opensandbox.io/endpoints": '["10.0.0.1"]'},
                "creationTimestamp": "2025-12-24T10:00:00Z",
            },
        }

        result = provider.get_status(workload)

        assert result["state"] == "Running"
        assert result["reason"] == "POD_READY_WITH_IP"
        assert "IP" in result["message"]

    def test_get_status_allocated_with_ip_not_ready(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "status": {"replicas": 1, "ready": 0, "allocated": 1},
            "metadata": {
                "annotations": {"sandbox.opensandbox.io/endpoints": '["10.0.0.1"]'},
                "creationTimestamp": "2025-12-24T10:00:00Z",
            },
        }

        result = provider.get_status(workload)

        assert result["state"] == "Allocated"
        assert result["reason"] == "IP_ASSIGNED"

    def test_get_status_pending_scheduled(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "status": {"replicas": 1, "ready": 0, "allocated": 1},
            "metadata": {"creationTimestamp": "2025-12-24T10:00:00Z"},
        }

        result = provider.get_status(workload)

        assert result["state"] == "Pending"
        assert result["reason"] == "POD_SCHEDULED"

    def test_get_status_pending_when_endpoints_invalid_json(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "status": {"replicas": 1, "ready": 0, "allocated": 1},
            "metadata": {
                "annotations": {"sandbox.opensandbox.io/endpoints": "invalid-json"},
                "creationTimestamp": "2025-12-24T10:00:00Z",
            },
        }

        result = provider.get_status(workload)

        assert result["state"] == "Pending"
        assert result["reason"] == "POD_SCHEDULED"

    def test_get_status_pending_when_endpoints_empty_array(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "status": {"replicas": 1, "ready": 0, "allocated": 1},
            "metadata": {
                "annotations": {"sandbox.opensandbox.io/endpoints": "[]"},
                "creationTimestamp": "2025-12-24T10:00:00Z",
            },
        }

        result = provider.get_status(workload)

        assert result["state"] == "Pending"
        assert result["reason"] == "POD_SCHEDULED"

    def test_get_status_pending_unallocated(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "status": {"replicas": 1, "ready": 0, "allocated": 0},
            "metadata": {"creationTimestamp": "2025-12-24T10:00:00Z"},
        }

        result = provider.get_status(workload)

        assert result["state"] == "Pending"
        assert result["reason"] == "BATCHSANDBOX_PENDING"

    @pytest.mark.parametrize("kubelet_reason", ["ErrImagePull", "ImagePullBackOff"])
    def test_get_status_pending_reports_image_pull_failure(self, kubelet_reason):
        provider = BatchSandboxProvider(MagicMock())
        message = f"Pod sbx-0: {kubelet_reason} - manifest unknown"
        workload = {
            "status": {
                "phase": "Pending",
                "replicas": 1,
                "ready": 0,
                "allocated": 1,
                "conditions": [
                    {"type": "Progressing", "status": "True", "reason": kubelet_reason, "message": message},
                ],
            },
            "metadata": {"creationTimestamp": "2025-12-24T10:00:00Z"},
        }

        result = provider.get_status(workload)

        assert result["state"] == "Pending"
        assert result["reason"] == "IMAGE_PULL_FAILING"
        assert result["message"] == message

    def test_get_status_pending_keeps_creating_for_ordinary_progress(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "status": {
                "phase": "Pending",
                "replicas": 1,
                "ready": 0,
                "allocated": 1,
                "conditions": [
                    {"type": "Progressing", "status": "True", "reason": "Creating", "message": "Sandbox is being created"},
                ],
            },
            "metadata": {"creationTimestamp": "2025-12-24T10:00:00Z"},
        }

        result = provider.get_status(workload)

        assert result["state"] == "Pending"
        assert result["reason"] == "CREATING"

    def test_get_status_reports_pool_capacity_condition(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "status": {
                "phase": "Pending",
                "replicas": 0,
                "ready": 0,
                "allocated": 0,
                "conditions": [
                    {
                        "type": "PoolAllocationPending",
                        "status": "True",
                        "reason": "PoolCapacityExhausted",
                        "message": "Pool example-pool is at capacity",
                    }
                ],
            },
            "metadata": {"creationTimestamp": "2025-12-24T10:00:00Z"},
        }

        result = provider.get_status(workload)

        assert result["state"] == "Pending"
        assert result["reason"] == POOL_CAPACITY_EXHAUSTED_REASON
        assert _is_pool_capacity_exhausted_status(result)
        assert result["message"] == "Pool example-pool is at capacity"

    def test_get_status_succeed_phase_wins_over_stale_pool_capacity_condition(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "status": {
                "phase": "Succeed",
                "replicas": 1,
                "ready": 1,
                "allocated": 1,
                "conditions": [
                    {
                        "type": "PoolAllocationPending",
                        "status": "True",
                        "reason": "PoolCapacityExhausted",
                    }
                ],
            },
            "metadata": {"creationTimestamp": "2025-12-24T10:00:00Z"},
        }

        result = provider.get_status(workload)

        assert result["state"] == "Running"
        assert result["reason"] == "RUNNING"

    def test_get_status_failed_carries_oom_detail_from_pod_failed_condition(self):
        provider = BatchSandboxProvider(MagicMock())
        message = (
            "1/1 observed pods failed; primary reason=ContainerFailed; sample pod=sbx-0; "
            "sample detail=Pod sbx-0 container sandbox exited with code 137 (OOMKilled)"
        )
        workload = {
            "status": {
                "phase": "Failed",
                "conditions": [
                    {"type": "PodFailed", "status": "True", "reason": "ContainerFailed", "message": message},
                ],
            },
            "metadata": {"creationTimestamp": "2025-12-24T10:00:00Z"},
        }

        result = provider.get_status(workload)

        assert result["state"] == "Failed"
        assert result["message"] == message

    # The controller keeps phase Pending while no pod is ready; older
    # BatchSandboxes may carry no phase at all.
    @pytest.mark.parametrize("phase", [None, "Pending"])
    def test_get_unschedulable_status_returns_failed_when_pod_unschedulable(self, phase):
        mock_k8s_client = MagicMock()
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.list_pods.return_value = [
            SimpleNamespace(
                status=SimpleNamespace(
                    phase="Pending",
                    pod_ip=None,
                    conditions=[
                        SimpleNamespace(
                            type="PodScheduled",
                            status="False",
                            reason="Unschedulable",
                            message="0/1 nodes are available: 1 node(s) didn't match Pod's node affinity.",
                        )
                    ],
                )
            )
        ]
        workload = {
            "spec": {
                "template": {
                    "spec": {
                        "nodeSelector": {
                            "kubernetes.io/os": "linux",
                            "kubernetes.io/arch": "arm64",
                        }
                    }
                }
            },
            "status": {
                "replicas": 1,
                "ready": 0,
                "allocated": 0,
            },
            "metadata": {
                "name": "sandbox-1",
                "namespace": "test-ns",
                "creationTimestamp": "2025-12-24T10:00:00Z",
            },
        }
        if phase is not None:
            workload["status"]["phase"] = phase

        # get_status serves every read, so it never lists pods.
        assert provider.get_status(workload)["state"] == "Pending"
        mock_k8s_client.list_pods.assert_not_called()

        result = provider.get_unschedulable_status(workload)

        assert result is not None
        assert result["state"] == "Failed"
        assert result["reason"] == "POD_PLATFORM_UNSCHEDULABLE"
        assert "didn't match Pod's node affinity" in result["message"]
        # The controller labels its pods with the BatchSandbox name.
        mock_k8s_client.list_pods.assert_called_once_with(
            namespace="test-ns",
            label_selector="batch-sandbox.sandbox.opensandbox.io/name=sandbox-1",
        )

    def test_get_unschedulable_status_is_none_for_generic_failed_scheduling(self):
        mock_k8s_client = MagicMock()
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.list_pods.return_value = [
            SimpleNamespace(
                status=SimpleNamespace(
                    phase="Pending",
                    pod_ip=None,
                    conditions=[
                        SimpleNamespace(
                            type="PodScheduled",
                            status="False",
                            reason="Unschedulable",
                            message="0/1 nodes are available: 1 Insufficient cpu.",
                        )
                    ],
                )
            )
        ]
        workload = {
            "status": {
                "replicas": 1,
                "ready": 0,
                "allocated": 0,
            },
            "metadata": {
                "name": "sandbox-1",
                "namespace": "test-ns",
                "creationTimestamp": "2025-12-24T10:00:00Z",
            },
        }

        assert provider.get_unschedulable_status(workload) is None

    def test_get_unschedulable_status_is_none_when_non_platform_affinity_mismatch(self):
        mock_k8s_client = MagicMock()
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.list_pods.return_value = [
            SimpleNamespace(
                status=SimpleNamespace(
                    phase="Pending",
                    pod_ip=None,
                    conditions=[
                        SimpleNamespace(
                            type="PodScheduled",
                            status="False",
                            reason="Unschedulable",
                            message="0/1 nodes are available: 1 node(s) didn't match Pod's node affinity.",
                        )
                    ],
                )
            )
        ]
        workload = {
            "spec": {
                "template": {
                    "spec": {
                        "nodeSelector": {
                            "kubernetes.io/os": "linux",
                            "kubernetes.io/arch": "arm64",
                            "zone": "cn-hz-a",
                        }
                    }
                }
            },
            "status": {
                "replicas": 1,
                "ready": 0,
                "allocated": 0,
            },
            "metadata": {
                "name": "sandbox-1",
                "namespace": "test-ns",
                "creationTimestamp": "2025-12-24T10:00:00Z",
            },
        }

        assert provider.get_unschedulable_status(workload) is None
        mock_k8s_client.list_pods.assert_called_once()

    def test_get_unschedulable_status_is_none_for_mixed_capacity_and_affinity_message(self):
        mock_k8s_client = MagicMock()
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.list_pods.return_value = [
            SimpleNamespace(
                status=SimpleNamespace(
                    phase="Pending",
                    pod_ip=None,
                    conditions=[
                        SimpleNamespace(
                            type="PodScheduled",
                            status="False",
                            reason="Unschedulable",
                            message=(
                                "0/2 nodes are available: 1 Insufficient cpu, "
                                "1 node(s) didn't match Pod's node affinity/selector."
                            ),
                        )
                    ],
                )
            )
        ]
        workload = {
            "spec": {
                "template": {
                    "spec": {
                        "nodeSelector": {
                            "kubernetes.io/os": "linux",
                            "kubernetes.io/arch": "arm64",
                        }
                    }
                }
            },
            "status": {
                "replicas": 1,
                "ready": 0,
                "allocated": 0,
            },
            "metadata": {
                "name": "sandbox-1",
                "namespace": "test-ns",
                "creationTimestamp": "2025-12-24T10:00:00Z",
            },
        }

        assert provider.get_unschedulable_status(workload) is None
        mock_k8s_client.list_pods.assert_called_once()

    def test_get_endpoint_info_parses_json_annotation(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "metadata": {"annotations": {"sandbox.opensandbox.io/endpoints": '["10.0.0.1"]'}}
        }

        result = provider.get_endpoint_info(workload, 8080, "sandbox-123")

        assert result.endpoint == "10.0.0.1:8080"
        assert result.headers is None

    def test_get_internal_endpoint_uses_first_ip(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "metadata": {
                "annotations": {"sandbox.opensandbox.io/endpoints": '["10.0.0.1", "10.0.0.2"]'}
            }
        }

        result = provider.get_internal_endpoint(workload, 8080, "sandbox-123")

        assert result.endpoint == "10.0.0.1:8080"
        assert result.headers is None

    def test_get_internal_endpoint_brackets_ipv6_pod_ip(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "metadata": {"annotations": {"sandbox.opensandbox.io/endpoints": '["fd00::9"]'}}
        }

        assert provider.get_internal_endpoint(workload, 8080, "sandbox-123").endpoint == "[fd00::9]:8080"
        assert provider.get_endpoint_info(workload, 8080, "sandbox-123").endpoint == "[fd00::9]:8080"

    def test_get_internal_endpoint_returns_none_when_missing(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {"metadata": {"annotations": {}}}

        result = provider.get_internal_endpoint(workload, 8080, "sandbox-123")

        assert result is None

    def test_get_internal_endpoint_returns_none_on_invalid_json(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "metadata": {"annotations": {"sandbox.opensandbox.io/endpoints": "invalid-json"}}
        }

        result = provider.get_internal_endpoint(workload, 8080, "sandbox-123")

        assert result is None

    def test_get_internal_endpoint_returns_none_on_empty_array(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {"metadata": {"annotations": {"sandbox.opensandbox.io/endpoints": "[]"}}}

        result = provider.get_internal_endpoint(workload, 8080, "sandbox-123")

        assert result is None

    def test_create_workload_poolref_ignores_image_spec(self, mock_k8s_client):
        """Pool already defines the image, so image_spec is ignored (backward compat)."""
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test-id", "uid": "test-uid"}
        }

        result = provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["python", "app.py"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
            extensions={"poolRef": "my-pool"},
        )

        assert result == {"name": "sandbox-test-id", "uid": "test-uid", "apiVersion": "sandbox.opensandbox.io/v1alpha1", "kind": "BatchSandbox"}

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        assert body["spec"]["poolRef"] == "my-pool"

    def test_create_workload_poolref_ignores_resource_limits(self, mock_k8s_client):
        """Pool already defines resources, so resource_limits is ignored (backward compat)."""
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test-id", "uid": "test-uid"}
        }

        result = provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri=""),
            entrypoint=["python", "app.py"],
            env={},
            resource_limits={"cpu": "1", "memory": "1Gi"},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
            extensions={"poolRef": "my-pool"},
        )

        assert result == {"name": "sandbox-test-id", "uid": "test-uid", "apiVersion": "sandbox.opensandbox.io/v1alpha1", "kind": "BatchSandbox"}

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        assert body["spec"]["poolRef"] == "my-pool"

    def test_create_workload_poolref_rejects_network_policy(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)

        with pytest.raises(ValueError, match="Pool mode does not support networkPolicy"):
            provider.create_workload(
                sandbox_id="test-id",
                namespace="test-ns",
                image_spec=ImageSpec(uri="python:3.11"),
                entrypoint=["/bin/bash"],
                env={},
                resource_limits={},
                labels={},
                expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
                execd_image="execd:latest",
                extensions={"poolRef": "my-pool"},
                egress_settings=_egress_settings(
                    NetworkPolicy(default_action="deny", egress=[])
                ),
            )

        mock_k8s_client.create_custom_object.assert_not_called()

    def test_create_workload_poolref_allows_entrypoint_and_env(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test-id", "uid": "test-uid"}
        }

        result = provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri=""),
            entrypoint=["python", "app.py"],
            env={"FOO": "bar"},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
            extensions={"poolRef": "my-pool"},
        )
        
        assert result == {"name": "sandbox-test-id", "uid": "test-uid", "apiVersion": "sandbox.opensandbox.io/v1alpha1", "kind": "BatchSandbox"}

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        assert body["spec"]["poolRef"] == "my-pool"
        assert "taskTemplate" in body["spec"]

        task_template = body["spec"]["taskTemplate"]
        assert "spec" in task_template
        assert "process" in task_template["spec"]
        command = task_template["spec"]["process"]["command"]
        assert command[0] == "/bin/sh"
        assert command[1] == "-c"
        assert command[2] == "exec /opt/opensandbox/bootstrap.sh python app.py"
        assert task_template["spec"]["process"]["env"] == [
            {"name": "FOO", "value": "bar"},
            {"name": "OPENSANDBOX_ID", "value": "test-id"},
        ]

    def test_create_workload_poolref_default_generates_task_template(
        self, mock_k8s_client
    ):
        """Default Pool allocation starts bootstrap with the SDK keepalive."""
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sandbox-test-id", "uid": "test-uid"}
        }

        result = provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri=""),
            entrypoint=[],  # default entrypoint
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
            extensions={"poolRef": "my-pool"},
        )

        assert result == {"name": "sandbox-test-id", "uid": "test-uid", "apiVersion": "sandbox.opensandbox.io/v1alpha1", "kind": "BatchSandbox"}

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        assert body["spec"]["poolRef"] == "my-pool"
        process = body["spec"]["taskTemplate"]["spec"]["process"]
        assert process["command"] == [
            "/bin/sh",
            "-c",
            "exec /opt/opensandbox/bootstrap.sh tail -f /dev/null",
        ]
        assert process["env"] == [
            {"name": "OPENSANDBOX_ID", "value": "test-id"}
        ]

    def test_build_task_template_with_env(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)

        result = provider._build_task_template(
            entrypoint=["/usr/bin/python", "app.py"], env={"KEY1": "value1", "KEY2": "value2"}, sandbox_id="bs-1"
        )

        assert "spec" in result
        assert "process" in result["spec"]
        process_task = result["spec"]["process"]

        command = process_task["command"]
        assert command[0] == "/bin/sh"
        assert command[1] == "-c"
        assert command[2] == "exec /opt/opensandbox/bootstrap.sh /usr/bin/python app.py"
        assert not command[2].endswith(" &")

        assert process_task["env"] == [
            {"name": "KEY1", "value": "value1"},
            {"name": "KEY2", "value": "value2"},
            {"name": "OPENSANDBOX_ID", "value": "bs-1"},
        ]

    def test_build_task_template_injects_execd_run_as_init_when_enabled(self, mock_k8s_client):
        config = AppConfig(
            runtime=RuntimeConfig(type="kubernetes", execd_image="execd:test", execd_run_as_init=True),
            kubernetes=KubernetesRuntimeConfig(namespace="test-ns"),
        )
        provider = BatchSandboxProvider(mock_k8s_client, config)

        result = provider._build_task_template(
            entrypoint=["/usr/bin/python", "app.py"], env={"KEY1": "value1"}, sandbox_id="bs-1"
        )

        env = result["spec"]["process"]["env"]
        assert {"name": "EXECD_INIT", "value": "1"} in env
        assert {"name": "KEY1", "value": "value1"} in env
        assert {"name": "OPENSANDBOX_ID", "value": "bs-1"} in env

        # With execd_run_as_init the task is NOT backgrounded: the shim's
        # shell execs bootstrap.sh, which execs `execd --init` as the root of
        # the task process tree (orphan reaping + exit-code propagation).
        command = result["spec"]["process"]["command"]
        assert command[0] == "/bin/sh"
        assert command[1] == "-c"
        assert "/opt/opensandbox/bootstrap.sh /usr/bin/python app.py" in command[2]
        assert " &" not in command[2]

    def test_build_task_template_without_env(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)

        result = provider._build_task_template(entrypoint=["/usr/bin/python", "app.py"], env={}, sandbox_id="bs-1")

        assert "spec" in result
        assert "process" in result["spec"]
        process_task = result["spec"]["process"]
        assert process_task["env"] == [{"name": "OPENSANDBOX_ID", "value": "bs-1"}]
        command = process_task["command"]
        assert command[0] == "/bin/sh"
        assert command[1] == "-c"
        assert command[2] == "exec /opt/opensandbox/bootstrap.sh /usr/bin/python app.py"

    def test_build_task_template_uses_default_env_path(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)

        result = provider._build_task_template(
            entrypoint=["python", "app.py"], env={"TEST_VAR": "test_value"}, sandbox_id="bs-1"
        )

        command = result["spec"]["process"]["command"][2]
        # Bootstrap remains the foreground task process until cleanup.
        assert command == "exec /opt/opensandbox/bootstrap.sh python app.py"

    def test_build_task_template_escapes_special_characters(self, mock_k8s_client):
        """Shell escaping prevents injection and preserves args with spaces/quotes."""
        provider = BatchSandboxProvider(mock_k8s_client)

        result = provider._build_task_template(
            entrypoint=["python", "-c", 'print("hello world")'],
            env={"KEY": "value with spaces", "QUOTE": "it's fine"},
            sandbox_id="bs-1",
        )

        command = result["spec"]["process"]["command"][2]

        assert "python" in command
        assert "-c" in command
        assert "'print(" in command or '"print(' in command

        env_list = result["spec"]["process"]["env"]
        assert {"name": "KEY", "value": "value with spaces"} in env_list
        assert {"name": "QUOTE", "value": "it's fine"} in env_list

    def test_create_workload_poolref_builds_correct_manifest(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        expires_at = datetime(2025, 12, 31, 10, 0, 0, tzinfo=timezone.utc)

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri=""),
            entrypoint=["python", "app.py"],
            env={"FOO": "bar"},
            resource_limits={},
            labels={"test": "label"},
            expires_at=expires_at,
            execd_image="execd:latest",
            extensions={"poolRef": "test-pool"},
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]

        assert body["apiVersion"] == "sandbox.opensandbox.io/v1alpha1"
        assert body["kind"] == "BatchSandbox"
        assert body["metadata"]["name"] == "test-id"
        assert body["metadata"]["labels"] == {"test": "label"}

        assert body["spec"]["replicas"] == 1
        assert body["spec"]["poolRef"] == "test-pool"
        assert body["spec"]["expireTime"] == "2025-12-31T10:00:00+00:00"
        assert "taskTemplate" in body["spec"]

        assert "template" not in body["spec"]

    def test_create_workload_poolref_default_entrypoint_no_env_includes_task_template(
        self, mock_k8s_client
    ):
        """Explicit SDK default entrypoint still generates an interactive task."""
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="dockurr/windows:latest"),
            entrypoint=["tail", "-f", "/dev/null"],
            env={},
            resource_limits={},
            labels={},
            expires_at=None,
            execd_image="execd:latest",
            extensions={"poolRef": "my-pool"},
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        assert body["spec"]["poolRef"] == "my-pool"
        process = body["spec"]["taskTemplate"]["spec"]["process"]
        assert process["command"] == [
            "/bin/sh",
            "-c",
            "exec /opt/opensandbox/bootstrap.sh tail -f /dev/null",
        ]
        assert process["env"] == [
            {"name": "OPENSANDBOX_ID", "value": "test-id"}
        ]

    def test_create_workload_poolref_default_entrypoint_with_env_includes_task_template(
        self, mock_k8s_client
    ):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="dockurr/windows:latest"),
            entrypoint=["tail", "-f", "/dev/null"],
            env={"VERSION": "11"},
            resource_limits={},
            labels={},
            expires_at=None,
            execd_image="execd:latest",
            extensions={"poolRef": "my-pool"},
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        assert body["spec"]["poolRef"] == "my-pool"
        assert "taskTemplate" in body["spec"]
        task_template = body["spec"]["taskTemplate"]
        assert task_template["spec"]["process"]["env"] == [
            {"name": "VERSION", "value": "11"},
            {"name": "OPENSANDBOX_ID", "value": "test-id"},
        ]

    def test_create_workload_poolref_none_entrypoint_no_env_uses_default_task(
        self, mock_k8s_client
    ):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=None,
            env={},
            resource_limits={},
            labels={},
            expires_at=None,
            execd_image="execd:latest",
            extensions={"poolRef": "my-pool"},
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        assert body["spec"]["poolRef"] == "my-pool"
        process = body["spec"]["taskTemplate"]["spec"]["process"]
        assert process["command"] == [
            "/bin/sh",
            "-c",
            "exec /opt/opensandbox/bootstrap.sh tail -f /dev/null",
        ]
        assert process["env"] == [
            {"name": "OPENSANDBOX_ID", "value": "test-id"}
        ]


class TestBatchSandboxProviderEgress:
    def test_create_workload_without_network_policy_no_sidecar(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        expires_at = datetime(2025, 12, 31, 10, 0, 0, tzinfo=timezone.utc)

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=expires_at,
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]
        containers = pod_spec["containers"]

        assert len(containers) == 1
        assert containers[0]["name"] == "sandbox"
        assert "securityContext" not in pod_spec or "sysctls" not in pod_spec.get(
            "securityContext", {}
        )

    def test_create_workload_with_network_policy_adds_sidecar(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        expires_at = datetime(2025, 12, 31, 10, 0, 0, tzinfo=timezone.utc)
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="pypi.org")],
        )

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=expires_at,
            execd_image="execd:latest",
            egress_settings=_egress_settings(
                network_policy,
                credential_proxy_enabled=True,
            ),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]
        containers = pod_spec["containers"]

        assert len(containers) == 2

        sidecar = next((c for c in containers if c["name"] == "egress"), None)
        assert sidecar is not None
        assert sidecar["image"] == "opensandbox/egress:v1.1.7"

        env_vars = {e["name"]: e["value"] for e in sidecar.get("env", [])}
        assert "OPENSANDBOX_EGRESS_RULES" in env_vars
        assert env_vars["OPENSANDBOX_EGRESS_MODE"] == EGRESS_MODE_DNS
        assert env_vars[OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT] == "true"

        caps = sidecar.get("securityContext", {}).get("capabilities", {})
        assert "NET_ADMIN" in caps.get("add", [])
        assert sidecar.get("securityContext", {}).get("privileged") is not True
        assert "command" not in sidecar
        assert sidecar["readinessProbe"]["httpGet"]["path"] == "/healthz"
        assert sidecar["readinessProbe"]["httpGet"]["port"] == 18080

        inits = pod_spec.get("initContainers", [])
        assert len(inits) == 1
        execd_init = inits[0]
        assert execd_init["name"] == "execd-installer"
        assert execd_init["image"] == "execd:latest"
        assert execd_init.get("securityContext", {}).get("privileged") is True
        assert "/proc/sys/net/ipv6/conf/all/disable_ipv6" in execd_init["args"][0]

        main = next(c for c in containers if c["name"] == "sandbox")
        main_env = {e["name"]: e["value"] for e in main["env"]}
        assert main_env[OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT] == "true"
        assert "SSL_CERT_FILE" not in main_env
        assert "REQUESTS_CA_BUNDLE" not in main_env
        assert "CURL_CA_BUNDLE" not in main_env
        assert "GIT_SSL_CAINFO" not in main_env
        assert "NODE_EXTRA_CA_CERTS" not in main_env
        assert "opensandbox-mitm-ca" not in {v["name"] for v in pod_spec["volumes"]}
        assert {
            "name": OPENSANDBOX_RUNTIME_VOLUME_NAME,
            "mountPath": OPENSANDBOX_RUNTIME_MOUNT_PATH,
        } in main["volumeMounts"]
        assert {
            "name": OPENSANDBOX_RUNTIME_VOLUME_NAME,
            "mountPath": OPENSANDBOX_RUNTIME_MOUNT_PATH,
        } in sidecar["volumeMounts"]

    def test_create_workload_windows_profile_with_network_policy_keeps_ipv6_disable(
        self, mock_k8s_client
    ):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="dockurr/windows:latest"),
            entrypoint=["cmd", "/c", "echo hello"],
            env={"VERSION": "11"},
            resource_limits={"cpu": "4", "memory": "8G", "disk": "64G"},
            labels={},
            expires_at=None,
            execd_image="execd:latest",
            platform=PlatformSpec(os="windows", arch="amd64"),
            egress_settings=_egress_settings(
                NetworkPolicy(default_action="deny", egress=[])
            ),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]

        sidecar = next((c for c in pod_spec["containers"] if c["name"] == "egress"), None)
        assert sidecar is not None

        main_container = next((c for c in pod_spec["containers"] if c["name"] == "sandbox"), None)
        assert main_container is not None
        main_caps = main_container.get("securityContext", {}).get("capabilities", {})
        assert "NET_ADMIN" in main_caps.get("add", [])
        assert "NET_RAW" in main_caps.get("add", [])
        assert "NET_ADMIN" not in main_caps.get("drop", [])

        execd_init = pod_spec["initContainers"][0]
        assert execd_init.get("securityContext", {}).get("privileged") is True
        assert "/proc/sys/net/ipv6/conf/all/disable_ipv6" in execd_init["args"][0]

    def test_create_workload_with_network_policy_persists_annotation_and_sidecar_token(
        self, mock_k8s_client
    ):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=None,
            execd_image="execd:latest",
            annotations={SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY: "egress-token"},
            egress_settings=_egress_settings(
                NetworkPolicy(default_action="deny", egress=[]),
                auth_token="egress-token",
            ),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        assert (
            body["metadata"]["annotations"][SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY]
            == "egress-token"
        )

        containers = body["spec"]["template"]["spec"]["containers"]
        sidecar = next((c for c in containers if c["name"] == "egress"), None)
        assert sidecar is not None
        env_vars = {e["name"]: e["value"] for e in sidecar.get("env", [])}
        assert env_vars[OPENSANDBOX_EGRESS_TOKEN] == "egress-token"
        assert env_vars["OPENSANDBOX_EGRESS_MODE"] == EGRESS_MODE_DNS
        assert sidecar["readinessProbe"]["httpGet"]["httpHeaders"] == [
            {"name": OPEN_SANDBOX_EGRESS_AUTH_HEADER, "value": "egress-token"}
        ]

    def test_create_workload_with_egress_mode_dns_nft(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=None,
            execd_image="execd:latest",
            egress_settings=_egress_settings(
                NetworkPolicy(default_action="deny", egress=[]),
                mode=EGRESS_MODE_DNS_NFT,
            ),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        containers = body["spec"]["template"]["spec"]["containers"]
        sidecar = next((c for c in containers if c["name"] == "egress"), None)
        assert sidecar is not None
        env_vars = {e["name"]: e["value"] for e in sidecar.get("env", [])}
        assert env_vars["OPENSANDBOX_EGRESS_MODE"] == EGRESS_MODE_DNS_NFT

    def test_create_workload_with_network_policy_does_not_add_pod_ipv6_sysctls(
        self, mock_k8s_client
    ):
        """IPv6 all.disable is applied in privileged execd init, not Pod sysctls."""
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        expires_at = datetime(2025, 12, 31, 10, 0, 0, tzinfo=timezone.utc)
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=expires_at,
            execd_image="execd:latest",
            egress_settings=_egress_settings(network_policy),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]

        assert "securityContext" not in pod_spec or "sysctls" not in pod_spec.get(
            "securityContext", {}
        )

        sidecar = next(c for c in pod_spec["containers"] if c["name"] == "egress")
        assert "command" not in sidecar
        execd_init = pod_spec["initContainers"][0]
        assert execd_init["name"] == "execd-installer"
        assert "/proc/sys/net/ipv6/conf/all/disable_ipv6" in execd_init["args"][0]

    def test_create_workload_with_egress_skips_ipv6_disable_when_not_configured(
        self, mock_k8s_client
    ):
        """With ``egress.disable_ipv6`` false, execd init is not privileged and does not write disable_ipv6."""
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=None,
            execd_image="execd:latest",
            egress_settings=_egress_settings(network_policy, disable_ipv6=False),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]
        execd_init = pod_spec["initContainers"][0]
        assert execd_init["name"] == "execd-installer"
        assert "securityContext" not in execd_init
        assert "/proc/sys/net/ipv6/conf/all/disable_ipv6" not in execd_init["args"][0]

    def test_create_workload_with_network_policy_drops_net_admin_from_main_container(
        self, mock_k8s_client
    ):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        expires_at = datetime(2025, 12, 31, 10, 0, 0, tzinfo=timezone.utc)
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=expires_at,
            execd_image="execd:latest",
            egress_settings=_egress_settings(network_policy),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]
        containers = pod_spec["containers"]

        main_container = next((c for c in containers if c["name"] == "sandbox"), None)
        assert main_container is not None

        assert "securityContext" in main_container
        assert "capabilities" in main_container["securityContext"]
        assert "drop" in main_container["securityContext"]["capabilities"]
        assert "NET_ADMIN" in main_container["securityContext"]["capabilities"]["drop"]

    def test_egress_sidecar_contains_network_policy_in_env(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        expires_at = datetime(2025, 12, 31, 10, 0, 0, tzinfo=timezone.utc)
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[
                NetworkRule(action="allow", target="pypi.org"),
                NetworkRule(action="deny", target="*.malicious.com"),
            ],
        )

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=expires_at,
            execd_image="execd:latest",
            egress_settings=_egress_settings(network_policy),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]
        containers = pod_spec["containers"]

        sidecar = next((c for c in containers if c["name"] == "egress"), None)
        assert sidecar is not None

        env_vars = {e["name"]: e["value"] for e in sidecar.get("env", [])}
        assert "OPENSANDBOX_EGRESS_RULES" in env_vars

        import json

        policy_json = json.loads(env_vars["OPENSANDBOX_EGRESS_RULES"])
        assert policy_json["defaultAction"] == "deny"
        assert len(policy_json["egress"]) == 2
        assert policy_json["egress"][0]["action"] == "allow"
        assert policy_json["egress"][0]["target"] == "pypi.org"

    def test_create_workload_mounts_upstream_proxy_ca_secret_only_on_egress(
        self, mock_k8s_client
    ):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="pypi.org")],
        )

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, 10, 0, 0, tzinfo=timezone.utc),
            execd_image="execd:latest",
            egress_settings=_egress_settings(
                network_policy,
                credential_proxy_enabled=True,
                upstream_proxy=EgressUpstreamProxyConfig(
                    url="https://proxy.local:8443",
                    ca_secret_name="corp-proxy-ca",
                ),
            ),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]
        containers = pod_spec["containers"]

        ca_volume = {
            "name": EGRESS_UPSTREAM_EXTRA_CA_VOLUME_NAME,
            "secret": {
                "secretName": "corp-proxy-ca",
                "items": [
                    {
                        "key": EGRESS_UPSTREAM_EXTRA_CA_SECRET_KEY,
                        "path": EGRESS_UPSTREAM_EXTRA_CA_SECRET_KEY,
                    }
                ],
            },
        }
        assert ca_volume in pod_spec["volumes"]

        sidecar = next(c for c in containers if c["name"] == "egress")
        assert {
            "name": EGRESS_UPSTREAM_EXTRA_CA_VOLUME_NAME,
            "mountPath": EGRESS_UPSTREAM_EXTRA_CA_PATH,
            "subPath": EGRESS_UPSTREAM_EXTRA_CA_SECRET_KEY,
            "readOnly": True,
        } in sidecar["volumeMounts"]
        env_vars = {e["name"]: e["value"] for e in sidecar["env"]}
        assert (
            env_vars[OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_EXTRA_CA]
            == EGRESS_UPSTREAM_EXTRA_CA_PATH
        )

        main = next(c for c in containers if c["name"] == "sandbox")
        assert EGRESS_UPSTREAM_EXTRA_CA_VOLUME_NAME not in {
            m["name"] for m in main.get("volumeMounts", [])
        }
        assert (
            OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_EXTRA_CA
            not in {e["name"] for e in main.get("env", [])}
        )

    def test_main_container_no_security_context_without_network_policy(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        expires_at = datetime(2025, 12, 31, 10, 0, 0, tzinfo=timezone.utc)

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=expires_at,
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]
        containers = pod_spec["containers"]

        main_container = containers[0]
        assert "securityContext" not in main_container

    def test_create_workload_with_network_policy_works_with_template(
        self, mock_k8s_client, tmp_path
    ):
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
            """
spec:
  template:
    spec:
      volumes:
        - name: sandbox-shared-data
          emptyDir: {}
"""
        )
        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        expires_at = datetime(2025, 12, 31, 10, 0, 0, tzinfo=timezone.utc)
        network_policy = NetworkPolicy(
            default_action="deny",
            egress=[NetworkRule(action="allow", target="example.com")],
        )

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=expires_at,
            execd_image="execd:latest",
            egress_settings=_egress_settings(network_policy),
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]
        containers = pod_spec["containers"]

        assert len(containers) == 2

        sidecar = next((c for c in containers if c["name"] == "egress"), None)
        assert sidecar is not None

        # Pod-level IPv6 sysctls are not injected for egress (sidecar startup handles all.disable)
        assert "securityContext" not in pod_spec or "sysctls" not in pod_spec.get(
            "securityContext", {}
        )

        volume_names = [v["name"] for v in pod_spec["volumes"]]
        assert "sandbox-shared-data" in volume_names
        assert "opensandbox-bin" in volume_names

    def test_pause_sandbox_running_allows(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.get_custom_object.return_value = {
            "metadata": {"name": "test-id", "namespace": "test-ns"},
            "status": {"phase": "Succeed", "conditions": []},
        }
        mock_k8s_client.read_pod.return_value = {"spec": {}, "status": {"phase": "Running"}}
        mock_k8s_client.patch_custom_object.return_value = {}

        provider.pause_sandbox("test-id", "test-ns")

        mock_k8s_client.patch_custom_object.assert_called_once()
        call_kwargs = mock_k8s_client.patch_custom_object.call_args.kwargs
        assert call_kwargs["body"] == {"spec": {"pause": True}}

    def test_pause_sandbox_running_with_pause_failed_allows_retry(self, mock_k8s_client):
        """Pause retry performs an internal nil->true double patch."""
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.get_custom_object.return_value = {
            "metadata": {"name": "test-id", "namespace": "test-ns"},
            "status": {
                "phase": "Succeed",
                "conditions": [
                    {"type": "PauseFailed", "status": "True", "reason": "SnapshotFailed"}
                ],
            },
        }
        mock_k8s_client.read_pod.return_value = {"spec": {}, "status": {"phase": "Running"}}
        mock_k8s_client.patch_custom_object.return_value = {}

        provider.pause_sandbox("test-id", "test-ns")

        assert mock_k8s_client.patch_custom_object.call_count == 2
        first_patch = mock_k8s_client.patch_custom_object.call_args_list[0].kwargs["body"]
        second_patch = mock_k8s_client.patch_custom_object.call_args_list[1].kwargs["body"]
        assert first_patch == {"spec": {"pause": None}}
        assert second_patch == {"spec": {"pause": True}}

    def test_patch_pause_with_retry_bridge_accepts_second_patch_timeout_when_readback_matches_target(
        self, mock_k8s_client
    ):
        provider = BatchSandboxProvider(mock_k8s_client)
        provider.patch_workload = MagicMock(
            side_effect=[{}, ApiException(status=500, reason="timeout")]
        )
        provider.get_workload = MagicMock(
            return_value={
                "metadata": {"name": "test-id", "namespace": "test-ns"},
                "spec": {"pause": True},
            }
        )

        provider._patch_pause_with_retry_bridge("test-id", "test-ns", True)

        assert provider.patch_workload.call_count == 2
        first_call = provider.patch_workload.call_args_list[0].args
        second_call = provider.patch_workload.call_args_list[1].args
        assert first_call == ("test-id", "test-ns", {"spec": {"pause": None}})
        assert second_call == ("test-id", "test-ns", {"spec": {"pause": True}})
        provider.get_workload.assert_called_once_with("test-id", "test-ns")

    def test_patch_pause_with_retry_bridge_retries_target_when_readback_still_nil(
        self, mock_k8s_client
    ):
        provider = BatchSandboxProvider(mock_k8s_client)
        provider.patch_workload = MagicMock(
            side_effect=[{}, ApiException(status=500, reason="timeout"), {}]
        )
        provider.get_workload = MagicMock(
            return_value={
                "metadata": {"name": "test-id", "namespace": "test-ns"},
                "spec": {"pause": None},
            }
        )

        provider._patch_pause_with_retry_bridge("test-id", "test-ns", True)

        assert provider.patch_workload.call_count == 3
        first_call = provider.patch_workload.call_args_list[0].args
        second_call = provider.patch_workload.call_args_list[1].args
        third_call = provider.patch_workload.call_args_list[2].args
        assert first_call == ("test-id", "test-ns", {"spec": {"pause": None}})
        assert second_call == ("test-id", "test-ns", {"spec": {"pause": True}})
        assert third_call == ("test-id", "test-ns", {"spec": {"pause": True}})
        provider.get_workload.assert_called_once_with("test-id", "test-ns")

    @pytest.mark.parametrize("disappears_at", ["readback", "retry"])
    def test_patch_pause_with_retry_bridge_reports_disappearance_after_timeout(
        self, mock_k8s_client, disappears_at
    ):
        provider = BatchSandboxProvider(mock_k8s_client)
        workload = {"metadata": {"name": "test-id"}, "spec": {"pause": None}}
        mock_k8s_client.get_custom_object.side_effect = (
            [workload, workload, None, None] if disappears_at == "readback" else [workload] * 4
        )
        mock_k8s_client.patch_custom_object.side_effect = [
            {}, ApiException(status=500, reason="timeout"), ApiException(status=404)
        ]

        with pytest.raises(ValueError, match="Sandbox 'test-id' not found"):
            provider._patch_pause_with_retry_bridge("test-id", "test-ns", False)

        assert mock_k8s_client.patch_custom_object.call_count == (2 if disappears_at == "readback" else 3)

    @pytest.mark.parametrize(
        "phase,conditions,expected_match",
        [
            ("Pausing", [], "operation in progress"),
            ("Resuming", [], "operation in progress"),
            ("Paused", [], "already paused"),
            ("Failed", [], "not available"),
            (
                "Failed",
                [{"type": "PauseFailed", "status": "True", "reason": "PodNotFound"}],
                "pause caused pod loss",
            ),
            ("Pending", [], "being created"),
            ("Completed", [], "has completed"),
        ],
        ids=["pausing", "resuming", "paused", "failed", "failed-pause-failed", "pending", "completed"],
    )
    def test_pause_sandbox_rejects_non_pausable_phase(self, mock_k8s_client, phase, conditions, expected_match):
        """Pause is rejected unless the workload phase is Succeed/Running."""
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.get_custom_object.return_value = {
            "metadata": {"name": "test-id", "namespace": "test-ns"},
            "status": {"phase": phase, "conditions": conditions},
        }

        with pytest.raises(ValueError, match=expected_match):
            provider.pause_sandbox("test-id", "test-ns")

    def test_pause_sandbox_rejects_sandbox_being_deleted(self, mock_k8s_client):
        """A deleting BatchSandbox keeps phase Succeed while its Pod terminates."""
        provider = BatchSandboxProvider(mock_k8s_client)
        workload = {
            "metadata": {
                "name": "test-id",
                "namespace": "test-ns",
                "deletionTimestamp": "2026-12-10T10:33:47Z",
            },
            "status": {"phase": "Succeed", "conditions": []},
        }
        mock_k8s_client.get_custom_object.return_value = workload

        assert provider.get_status(workload)["state"] == "Stopping"
        with pytest.raises(ValueError, match="being deleted"):
            provider.pause_sandbox("test-id", "test-ns")
        mock_k8s_client.patch_custom_object.assert_not_called()

    @pytest.mark.parametrize(
        "phase,conditions",
        [
            ("Paused", []),
            ("Failed", [{"type": "ResumeFailed", "status": "True"}]),
        ],
    )
    def test_resume_sandbox_rejects_sandbox_being_deleted(
        self, mock_k8s_client, phase, conditions
    ):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.get_custom_object.return_value = {
            "metadata": {"name": "test-id", "deletionTimestamp": "2026-12-10T10:33:47Z"},
            "status": {"phase": phase, "conditions": conditions},
        }

        with pytest.raises(ValueError, match="being deleted"):
            provider.resume_sandbox("test-id", "test-ns")

        mock_k8s_client.patch_custom_object.assert_not_called()
        mock_k8s_client.create_secret.assert_not_called()

    def test_resume_sandbox_paused_allows(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.get_custom_object.return_value = {
            "metadata": {"name": "test-id", "namespace": "test-ns"},
            "status": {"phase": "Paused", "conditions": []},
        }
        mock_k8s_client.patch_custom_object.return_value = {}

        provider.resume_sandbox("test-id", "test-ns")

        mock_k8s_client.patch_custom_object.assert_called_once()
        call_kwargs = mock_k8s_client.patch_custom_object.call_args.kwargs
        assert call_kwargs["body"] == {"spec": {"pause": False}}

    @pytest.mark.parametrize(
        "retry, missing_read, failed_patch, expected_patches",
        [
            (False, 2, None, 0),
            (True, 2, None, 0),
            (True, 3, None, 1),
            (False, None, 1, 1),
            (True, None, 1, 1),
            (True, None, 2, 2),
        ],
        ids=[
            "second-read", "retry-reset-read", "retry-target-read",
            "patch-404", "retry-reset-404", "retry-target-404",
        ],
    )
    def test_resume_sandbox_reports_disappeared_workload(
        self, mock_k8s_client, retry, missing_read, failed_patch, expected_patches
    ):
        provider = BatchSandboxProvider(mock_k8s_client)
        workload = {
            "metadata": {"name": "test-id", "namespace": "test-ns"},
            "status": {
                "phase": "Paused",
                "conditions": [{"type": "ResumeFailed", "status": "True"}] if retry else [],
            },
        }
        mock_k8s_client.get_custom_object.return_value = workload
        if missing_read is not None:
            mock_k8s_client.get_custom_object.side_effect = (
                [workload] * (missing_read - 1) + [None] * 4
            )
        mock_k8s_client.patch_custom_object.return_value = {}
        if failed_patch is not None:
            mock_k8s_client.patch_custom_object.side_effect = (
                [{}] * (failed_patch - 1) + [ApiException(status=404)]
            )

        with pytest.raises(ValueError, match="Sandbox 'test-id' not found"):
            provider.resume_sandbox("test-id", "test-ns")

        assert mock_k8s_client.patch_custom_object.call_count == expected_patches

    @pytest.mark.parametrize(
        "phase,reason,pod_failed",
        [
            ("Paused", "SnapshotNotReady", []),
            ("Failed", "ErrImagePull", [{"type": "PodFailed", "status": "True", "reason": "ErrImagePull"}]),
            ("Failed", "ImagePullBackOff", [{"type": "PodFailed", "status": "False", "reason": "PodFailed"}]),
        ],
    )
    def test_resume_sandbox_with_resume_failed_allows_retry(self, mock_k8s_client, phase, reason, pod_failed):
        """Resume retry performs an internal nil->false double patch."""
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.get_custom_object.return_value = {
            "metadata": {"name": "test-id", "namespace": "test-ns"},
            "status": {
                "phase": phase,
                "conditions": [
                    {"type": "ResumeFailed", "status": "True", "reason": reason},
                    *pod_failed,
                ],
            },
        }
        mock_k8s_client.patch_custom_object.return_value = {}

        provider.resume_sandbox("test-id", "test-ns")

        assert mock_k8s_client.patch_custom_object.call_count == 2
        first_patch = mock_k8s_client.patch_custom_object.call_args_list[0].kwargs["body"]
        second_patch = mock_k8s_client.patch_custom_object.call_args_list[1].kwargs["body"]
        assert first_patch == {"spec": {"pause": None}}
        assert second_patch == {"spec": {"pause": False}}

    @pytest.mark.parametrize("reason", ["PodFailed", "PodDisrupted", "ContainerFailed", "InitContainerFailed"])
    def test_resume_sandbox_rejects_terminal_pod_failure(self, mock_k8s_client, reason):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.get_custom_object.return_value = {
            "metadata": {"name": "test-id", "namespace": "test-ns"},
            "status": {
                "phase": "Failed",
                "conditions": [
                    {"type": "ResumeFailed", "status": "True", "reason": reason},
                    {"type": "PodFailed", "status": "True", "reason": reason},
                ],
            },
        }

        with pytest.raises(ValueError, match="terminal Pod failure"):
            provider.resume_sandbox("test-id", "test-ns")

        mock_k8s_client.patch_custom_object.assert_not_called()

    @pytest.mark.parametrize(
        "phase,conditions,expected_match",
        [
            ("Resuming", [], "operation in progress"),
            ("Pausing", [], "operation in progress"),
            ("Succeed", [], "Cannot resume sandbox in state Running, expected Paused"),
            ("Failed", [], "not available"),
            (
                "Failed",
                [{"type": "ResumeFailed", "status": "False", "reason": "PodStartFailed"}],
                "not available",
            ),
            ("Pending", [], "being created"),
            ("Completed", [], "has completed"),
        ],
        ids=["resuming", "pausing", "running", "failed", "failed-resume-condition-false", "pending", "completed"],
    )
    def test_resume_sandbox_rejects_non_resumable_phase(self, mock_k8s_client, phase, conditions, expected_match):
        """Resume is rejected unless the workload phase is Paused."""
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.get_custom_object.return_value = {
            "metadata": {"name": "test-id", "namespace": "test-ns"},
            "status": {"phase": phase, "conditions": conditions},
        }

        with pytest.raises(ValueError, match=expected_match):
            provider.resume_sandbox("test-id", "test-ns")

    @pytest.mark.parametrize("phase", ["", "Pending", "Succeed", "Running", "Failed", "Pausing", "Paused", "Resuming"])
    @pytest.mark.parametrize("task_failed", [0, 1])
    def test_get_status_deleting_overrides_runtime_status(self, phase, task_failed):
        provider = BatchSandboxProvider(MagicMock())
        deletion_timestamp = "2026-10-08T10:00:00Z"
        workload = {
            "metadata": {
                "creationTimestamp": "2026-10-08T09:00:00Z",
                "deletionTimestamp": deletion_timestamp,
            },
            "status": {
                "phase": phase,
                "ready": 1,
                "taskFailed": task_failed,
                "conditions": [{"type": "PoolAllocationPending", "status": "True"}],
            },
        }

        assert provider.get_status(workload) == {
            "state": "Stopping",
            "reason": "DELETING",
            "message": "Sandbox is being deleted",
            "last_transition_at": deletion_timestamp,
        }

    def test_get_status_succeed_phase_maps_to_running_state(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "status": {"phase": "Succeed"},
            "metadata": {"creationTimestamp": "2025-12-24T10:00:00Z"},
        }

        result = provider.get_status(workload)

        assert result["state"] == "Running"
        assert result["reason"] == "RUNNING"
        assert result["message"] == "Sandbox is running"

    def test_get_status_completed_phase_maps_to_terminated_state(self):
        """A workload whose main container exited 0 is terminal, not running."""
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "status": {"phase": "Completed"},
            "metadata": {"creationTimestamp": "2026-11-10T10:00:00Z"},
        }

        result = provider.get_status(workload)

        assert result["state"] == "Terminated"
        assert result["reason"] == "SANDBOX_COMPLETED"
        assert result["message"] == "Sandbox workload completed"
        assert result["last_transition_at"] == "2026-11-10T10:00:00Z"

    def test_get_status_completed_phase_surfaces_exit_detail(self):
        """The controller's completion condition carries pod/exit-code/finishedAt
        detail and marks the completion moment."""
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "status": {
                "phase": "Completed",
                "conditions": [
                    {
                        "type": "Ready",
                        "status": "False",
                        "reason": "Completed",
                        "message": "Pod sbx-0 container sandbox exited with code 0 at 2026-11-10T10:05:00Z",
                        "lastTransitionTime": "2026-11-10T10:05:00Z",
                    }
                ],
            },
            "metadata": {"creationTimestamp": "2026-11-10T10:00:00Z"},
        }

        result = provider.get_status(workload)

        assert result["state"] == "Terminated"
        assert result["reason"] == "SANDBOX_COMPLETED"
        assert result["message"] == (
            "Pod sbx-0 container sandbox exited with code 0 at 2026-11-10T10:05:00Z"
        )
        assert result["last_transition_at"] == "2026-11-10T10:05:00Z"

    @pytest.mark.parametrize(
        ("phase", "condition_type", "state"),
        [
            ("Succeed", "Ready", "Running"),
            ("Running", "Ready", "Running"),
            ("Pausing", "Progressing", "Pausing"),
            ("Paused", "Paused", "Paused"),
            ("Resuming", "Progressing", "Resuming"),
            ("Failed", "PodFailed", "Failed"),
            ("Failed", "ResumeFailed", "Failed"),
            ("Failed", "PauseFailed", "Failed"),
        ],
    )
    def test_get_status_reports_when_the_phase_was_entered(self, phase, condition_type, state):
        """The controller keeps only True conditions, stamped when they turn on,
        so the phase's condition marks the transition, not the creation time."""
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "status": {
                "phase": phase,
                "conditions": [
                    {
                        "type": condition_type,
                        "status": "True",
                        "reason": "Observed",
                        "lastTransitionTime": "2026-11-10T10:05:00Z",
                    }
                ],
            },
            "metadata": {"creationTimestamp": "2026-11-10T10:00:00Z"},
        }

        result = provider.get_status(workload)

        assert result["state"] == state
        assert result["last_transition_at"] == "2026-11-10T10:05:00Z"

    def test_get_status_falls_back_to_creation_time_without_a_phase_condition(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "status": {"phase": "Paused"},
            "metadata": {"creationTimestamp": "2026-11-10T10:00:00Z"},
        }

        result = provider.get_status(workload)

        assert result["last_transition_at"] == "2026-11-10T10:00:00Z"

    def test_get_status_failed_uses_condition_message(self):
        provider = BatchSandboxProvider(MagicMock())
        workload = {
            "status": {
                "phase": "Failed",
                "conditions": [
                    {
                        "type": "ResumeFailed",
                        "status": "True",
                        "reason": "PodStartFailed",
                        "message": "Pod sandbox-abc-0: ImagePullBackOff - image not found",
                    }
                ],
            },
            "metadata": {"creationTimestamp": "2025-12-24T10:00:00Z"},
        }

        result = provider.get_status(workload)

        assert result["state"] == "Failed"
        assert result["reason"] == "FAILED"
        assert result["message"] == "Pod sandbox-abc-0: ImagePullBackOff - image not found"

    def test_supports_image_auth_returns_true(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        assert provider.supports_image_auth() is True

    @pytest.mark.parametrize(
        "template_names, expected_names",
        [
            ([], [f"{IMAGE_AUTH_SECRET_PREFIX}-test-id"]),
            (
                ["execd-regcred", "mirror-regcred"],
                ["execd-regcred", "mirror-regcred", f"{IMAGE_AUTH_SECRET_PREFIX}-test-id"],
            ),
            (
                [f"{IMAGE_AUTH_SECRET_PREFIX}-test-id", "execd-regcred"],
                [f"{IMAGE_AUTH_SECRET_PREFIX}-test-id", "execd-regcred"],
            ),
        ],
        ids=["request-only", "preserve-template", "already-referenced"],
    )
    def test_create_workload_with_image_auth_injects_image_pull_secrets(
        self, mock_k8s_client, template_names, expected_names
    ):
        provider = BatchSandboxProvider(mock_k8s_client)
        if template_names:
            template_spec = {"imagePullSecrets": [{"name": name} for name in template_names]}
            provider.template_manager._template = {"spec": {"template": {"spec": template_spec}}}
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "uid-123"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(
                uri="registry.example.com/img:tag",
                auth=ImageAuth(username="user", password="pass"),
            ),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pull_secrets = body["spec"]["template"]["spec"].get("imagePullSecrets")
        assert pull_secrets == [{"name": name} for name in expected_names]

    def test_create_workload_with_image_auth_creates_secret(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "uid-abc"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(
                uri="registry.example.com/img:tag",
                auth=ImageAuth(username="user", password="pass"),
            ),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
        )

        mock_k8s_client.create_secret.assert_called_once()
        call_kwargs = mock_k8s_client.create_secret.call_args.kwargs
        assert call_kwargs["namespace"] == "test-ns"
        secret = call_kwargs["body"]
        assert secret.type == "kubernetes.io/dockerconfigjson"
        ref = secret.metadata.owner_references[0]
        assert ref.uid == "uid-abc"
        assert ref.kind == "BatchSandbox"
        assert ref.name == "test-id"

    def test_create_workload_without_image_auth_skips_secret(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "uid-123"}
        }

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
        )

        mock_k8s_client.create_secret.assert_not_called()
        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        assert "imagePullSecrets" not in body["spec"]["template"]["spec"]

    @pytest.mark.parametrize("task_mode", [False, True])
    def test_create_workload_with_image_auth_secret_failure_rolls_back_batchsandbox(
        self, mock_k8s_client, tmp_path, task_mode
    ):
        template_file = tmp_path / "template.yaml"
        template_file.write_text(
            "spec:\n  taskTemplate:\n    spec:\n      process:\n        command: [sleep, '3600']\n"
            if task_mode else "spec: {}\n"
        )
        provider = BatchSandboxProvider(
            mock_k8s_client, _app_config_with_template(str(template_file))
        )
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "uid-123"}
        }
        mock_k8s_client.create_secret.side_effect = ApiException(status=403)

        with pytest.raises(ApiException):
            provider.create_workload(
                sandbox_id="test-id",
                namespace="test-ns",
                image_spec=ImageSpec(
                    uri="registry.example.com/img:tag",
                    auth=ImageAuth(username="user", password="pass"),
                ),
                entrypoint=["/bin/bash"],
                env={},
                resource_limits={},
                labels={},
                expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
                execd_image="execd:latest",
            )

        mock_k8s_client.delete_custom_object.assert_called_once_with(
            group=provider.group,
            version=provider.version,
            namespace="test-ns",
            plural=provider.plural,
            name="test-id",
            grace_period_seconds=0,
            propagation_policy="Background" if task_mode else "Foreground",
        )

    def test_create_workload_poolref_rejects_platform(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)

        with pytest.raises(
            ValueError, match="platform is not supported together with extensions.poolRef"
        ):
            provider.create_workload(
                sandbox_id="test-id",
                namespace="test-ns",
                image_spec=ImageSpec(uri="python:3.11"),
                entrypoint=["/bin/bash"],
                env={},
                resource_limits={},
                labels={"opensandbox.io/id": "test-id"},
                expires_at=None,
                execd_image="execd:latest",
                extensions={"poolRef": "warm-pool"},
                platform=PlatformSpec(os="linux", arch="amd64"),
            )

    @pytest.mark.parametrize("claim_name", ["models-pvc", "models.pvc"])
    def test_create_workload_with_pvc_volume_readonly(self, mock_k8s_client, claim_name):
        from opensandbox_server.api.schema import Volume, PVC

        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        volumes = [
            Volume(
                name="models-volume",
                pvc=PVC(claim_name=claim_name),
                mount_path="/mnt/models",
                read_only=True,
            )
        ]

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
            volumes=volumes,
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]

        main_container = pod_spec["containers"][0]
        mounts = main_container.get("volumeMounts", [])
        models_mount = next((m for m in mounts if m["name"] == "models-volume"), None)
        models_volume = next((v for v in pod_spec["volumes"] if v["name"] == "models-volume"), None)
        assert models_mount is not None
        assert models_mount["readOnly"] is True
        assert models_volume is not None
        assert models_volume["persistentVolumeClaim"]["claimName"] == claim_name
        assert models_volume["persistentVolumeClaim"]["readOnly"] is True

    def test_create_workload_with_pvc_volume_subpath(self, mock_k8s_client):
        from opensandbox_server.api.schema import Volume, PVC

        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        volumes = [
            Volume(
                name="data-volume",
                pvc=PVC(claim_name="shared-pvc"),
                mount_path="/mnt/data",
                sub_path="task-001",
                read_only=False,
            )
        ]

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
            volumes=volumes,
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]

        main_container = pod_spec["containers"][0]
        mounts = main_container.get("volumeMounts", [])
        data_mount = next((m for m in mounts if m["name"] == "data-volume"), None)
        assert data_mount is not None
        assert data_mount.get("subPath") == "task-001"

    def test_create_workload_with_host_volume(self, mock_k8s_client):
        from opensandbox_server.api.schema import Volume, Host

        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        volumes = [
            Volume(
                name="host-volume",
                host=Host(path="/data/shared"),
                mount_path="/mnt/host",
                read_only=True,
            )
        ]

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
            volumes=volumes,
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]

        volumes_list = pod_spec.get("volumes", [])
        host_volume = next((v for v in volumes_list if v["name"] == "host-volume"), None)
        assert host_volume is not None
        assert host_volume["hostPath"]["path"] == "/data/shared"
        assert host_volume["hostPath"]["type"] == "DirectoryOrCreate"

        main_container = pod_spec["containers"][0]
        mounts = main_container.get("volumeMounts", [])
        host_mount = next((m for m in mounts if m["name"] == "host-volume"), None)
        assert host_mount is not None
        assert host_mount["mountPath"] == "/mnt/host"
        assert host_mount["readOnly"] is True

    def test_create_workload_with_multiple_volumes(self, mock_k8s_client):
        from opensandbox_server.api.schema import Volume, PVC, Host

        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "test-id", "uid": "test-uid"}
        }

        volumes = [
            Volume(
                name="pvc-volume",
                pvc=PVC(claim_name="data-pvc"),
                mount_path="/mnt/data",
                read_only=False,
            ),
            Volume(
                name="host-volume",
                host=Host(path="/tmp/cache"),
                mount_path="/mnt/cache",
                read_only=True,
            ),
        ]

        provider.create_workload(
            sandbox_id="test-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/bash"],
            env={},
            resource_limits={},
            labels={},
            expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
            execd_image="execd:latest",
            volumes=volumes,
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        pod_spec = body["spec"]["template"]["spec"]

        volumes_list = pod_spec.get("volumes", [])
        assert len([v for v in volumes_list if v["name"] in ("pvc-volume", "host-volume")]) == 2

        main_container = pod_spec["containers"][0]
        mounts = main_container.get("volumeMounts", [])
        mount_names = {m["name"] for m in mounts}
        assert "pvc-volume" in mount_names
        assert "host-volume" in mount_names

    def test_create_workload_restore_writes_structured_marker_and_snapshot_label(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "restore-id", "uid": "restore-uid"}
        }

        provider.create_workload(
            sandbox_id="restore-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="osb-vm-snap/osb-snap-0fded8723191685b4f9b452c578723b0"),
            entrypoint=["/bin/sh"],
            env={},
            resource_limits={"cpu": "2", "memory": "4Gi"},
            labels={"opensandbox.io/id": "restore-id"},
            expires_at=None,
            execd_image="execd:latest",
            restore_from_snapshot="snap-vm-001",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        # The marker carries the public SandboxSnapshot CR name, not the raw
        # server snapshot id: the controller resolves the marker directly as
        # the SandboxSnapshot CR name.
        assert body["spec"]["restoreFromSnapshot"] == "osb-snap-0fded8723191685b4f9b452c578723b0"
        # The label keeps the raw server snapshot id so the BatchSandbox can
        # still be joined back to the server-side snapshot record.
        assert body["metadata"]["labels"]["opensandbox.io/snapshot-id"] == "snap-vm-001"

    def test_create_workload_vm_restore_marker_matches_snapshot_runtime_public_cr_name(self, mock_k8s_client):
        """Cross-layer naming contract: the restore marker must be exactly the
        SandboxSnapshot CR name the snapshot runtime creates for the same
        snapshot id (build_public_snapshot_name), pinned by the shared vector."""
        from opensandbox_server.services.k8s.snapshot_runtime import build_public_snapshot_name

        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "restore-id", "uid": "restore-uid"}
        }

        provider.create_workload(
            sandbox_id="restore-id",
            namespace="test-ns",
            image_spec=None,
            entrypoint=["/bin/sh"],
            env={},
            resource_limits={"cpu": "2", "memory": "4Gi"},
            labels={"opensandbox.io/id": "restore-id"},
            expires_at=None,
            execd_image="execd:latest",
            restore_from_snapshot="snap-vm-001",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        marker = body["spec"]["restoreFromSnapshot"]
        assert marker == build_public_snapshot_name("snap-vm-001")
        # Shared vector pinned with the Go controller contract test: the CR
        # the controller resolves for snapshot id "snap-vm-001" carries this
        # exact name. Both layers must move together if the hash changes.
        assert marker == "osb-snap-0fded8723191685b4f9b452c578723b0"

    def test_create_workload_vm_restore_derives_image_from_public_snapshot_cr_name(self, mock_k8s_client):
        """The pod-template CRI reference must derive from the same public CR
        name (osb-vm-snap/<publicName>, OSEP-0015 §5), not the raw id."""
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "restore-id", "uid": "restore-uid"}
        }

        provider.create_workload(
            sandbox_id="restore-id",
            namespace="test-ns",
            image_spec=None,
            entrypoint=["/bin/sh"],
            env={},
            resource_limits={"cpu": "2", "memory": "4Gi"},
            labels={},
            expires_at=None,
            execd_image="execd:latest",
            restore_from_snapshot="snap-vm-001",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        marker = body["spec"]["restoreFromSnapshot"]
        containers = body["spec"]["template"]["spec"]["containers"]
        main = next(c for c in containers if c["name"] == "sandbox")
        assert main["image"] == f"osb-vm-snap/{marker}"
        assert main["image"] == "osb-vm-snap/osb-snap-0fded8723191685b4f9b452c578723b0"

    def test_create_workload_vm_restore_is_single_container_without_execd_init_or_runtime_volume(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "restore-id", "uid": "restore-uid"}
        }

        provider.create_workload(
            sandbox_id="restore-id",
            namespace="test-ns",
            image_spec=None,
            entrypoint=["/bin/sh"],
            env={},
            resource_limits={"cpu": "2", "memory": "4Gi"},
            labels={},
            expires_at=None,
            execd_image="execd:latest",
            restore_from_snapshot="snap-vm-001",
        )

        pod_spec = mock_k8s_client.create_custom_object.call_args.kwargs["body"]["spec"]["template"]["spec"]
        assert len(pod_spec["containers"]) == 1
        assert "initContainers" not in pod_spec
        assert "volumes" not in pod_spec
        main = pod_spec["containers"][0]
        assert main["imagePullPolicy"] == "Never"
        assert not any(key in main for key in ("command", "args", "env", "volumeMounts"))

    def test_vm_restore_uses_frozen_runtime_class(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        provider.runtime_class = "server-default"
        provider.create_workload(
            sandbox_id="restore-id", namespace="test-ns", image_spec=None,
            entrypoint=["/bin/sh"], env={}, resource_limits={"cpu": "2", "memory": "4Gi"},
            labels={}, expires_at=None, execd_image="execd:latest", restore_from_snapshot="snap-vm-001",
            extensions={"runtimeClassName": "kata-frozen"},
        )
        pod_spec = mock_k8s_client.create_custom_object.call_args.kwargs["body"]["spec"]["template"]["spec"]
        assert pod_spec["runtimeClassName"] == "kata-frozen"

    @pytest.mark.parametrize("extras", [
        {"initContainers": [{"name": "template-init", "image": "busybox"}]},
        {"ephemeralContainers": [{"name": "debug", "image": "busybox"}]},
        {"volumes": [{"name": "data", "emptyDir": {}}]},
        {"hostNetwork": True},
        {"hostPID": True},
        {"hostIPC": True},
        {"containers": [{"name": "sandbox", "volumeMounts": [{"name": "data", "mountPath": "/data"}]}]},
    ])
    def test_create_workload_vm_restore_rejects_incompatible_merged_template(self, mock_k8s_client, tmp_path, extras):
        template_file = tmp_path / "restore-template.yaml"
        template_file.write_text(json.dumps({"spec": {"template": {"spec": extras}}}), encoding="utf-8")
        provider = BatchSandboxProvider(mock_k8s_client, _app_config_with_template(str(template_file)))

        with pytest.raises(ValueError, match="restoreFromSnapshot"):
            provider.create_workload(
                sandbox_id="restore-id", namespace="test-ns", image_spec=None,
                entrypoint=["/bin/sh"], env={}, resource_limits={"cpu": "2", "memory": "4Gi"},
                labels={}, expires_at=None, execd_image="execd:latest", restore_from_snapshot="snap-vm-001",
            )
        mock_k8s_client.create_custom_object.assert_not_called()

    @pytest.mark.parametrize("limits,extensions", [
        ({"cpu": "2", "memory": "4Gi", "gpu": "1"}, {}),
        ({"cpu": "2", "memory": "4Gi"}, {"bootstrap.execd.isolation": "enable"}),
    ])
    def test_create_workload_vm_restore_rejects_devices_and_isolation(self, mock_k8s_client, limits, extensions):
        provider = BatchSandboxProvider(mock_k8s_client)
        with pytest.raises(ValueError, match="restoreFromSnapshot"):
            provider.create_workload(
                sandbox_id="restore-id", namespace="test-ns", image_spec=None,
                entrypoint=["/bin/sh"], env={}, resource_limits=limits,
                labels={}, expires_at=None, execd_image="execd:latest", restore_from_snapshot="snap-vm-001",
                extensions=extensions,
            )
        mock_k8s_client.create_custom_object.assert_not_called()

    def test_create_workload_normal_image_does_not_write_restore_marker(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "image-id", "uid": "image-uid"}
        }

        provider.create_workload(
            sandbox_id="image-id",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["/bin/sh"],
            env={},
            resource_limits={},
            labels={"opensandbox.io/id": "image-id"},
            expires_at=None,
            execd_image="execd:latest",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        assert "restoreFromSnapshot" not in body["spec"]
        assert "opensandbox.io/snapshot-id" not in body["metadata"]["labels"]

    def test_create_workload_restore_rejects_pool_mode(self, mock_k8s_client):
        provider = BatchSandboxProvider(mock_k8s_client)

        with pytest.raises(ValueError, match="restoreFromSnapshot.*poolRef"):
            provider.create_workload(
                sandbox_id="restore-id",
                namespace="test-ns",
                image_spec=ImageSpec(uri="osb-vm-snap/snap-vm-001"),
                entrypoint=["/bin/sh"],
                env={},
                resource_limits={},
                labels={},
                expires_at=None,
                execd_image="execd:latest",
                extensions={"poolRef": "warm-pool"},
                restore_from_snapshot="snap-vm-001",
            )

    def test_create_workload_restore_rejects_volumes_and_sidecar(self, mock_k8s_client):
        from opensandbox_server.api.schema import Volume, PVC

        provider = BatchSandboxProvider(mock_k8s_client)
        volume = Volume(
            name="data-volume",
            pvc=PVC(claim_name="data-pvc"),
            mount_path="/mnt/data",
        )

        with pytest.raises(ValueError, match="restoreFromSnapshot.*volumes"):
            provider.create_workload(
                sandbox_id="restore-id",
                namespace="test-ns",
                image_spec=ImageSpec(uri="osb-vm-snap/snap-vm-001"),
                entrypoint=["/bin/sh"],
                env={},
                resource_limits={},
                labels={},
                expires_at=None,
                execd_image="execd:latest",
                volumes=[volume],
                restore_from_snapshot="snap-vm-001",
            )

        with pytest.raises(ValueError, match="restoreFromSnapshot.*sidecar"):
            provider.create_workload(
                sandbox_id="restore-id",
                namespace="test-ns",
                image_spec=ImageSpec(uri="osb-vm-snap/snap-vm-001"),
                entrypoint=["/bin/sh"],
                env={},
                resource_limits={},
                labels={},
                expires_at=None,
                execd_image="execd:latest",
                network_policy=NetworkPolicy(egress=[]),
                egress_image="egress:latest",
                restore_from_snapshot="snap-vm-001",
            )

    def test_create_workload_pool_mode_rejects_volumes(self, mock_k8s_client):
        from opensandbox_server.api.schema import Volume, PVC

        provider = BatchSandboxProvider(mock_k8s_client)

        volumes = [
            Volume(
                name="data-volume",
                pvc=PVC(claim_name="my-pvc"),
                mount_path="/mnt/data",
            )
        ]

        with pytest.raises(ValueError, match="Pool mode does not support volumes"):
            provider.create_workload(
                sandbox_id="test-id",
                namespace="test-ns",
                image_spec=ImageSpec(uri="python:3.11"),
                entrypoint=["/bin/bash"],
                env={},
                resource_limits={},
                labels={},
                expires_at=datetime(2025, 12, 31, tzinfo=timezone.utc),
                execd_image="execd:latest",
                extensions={"poolRef": "my-pool"},
                volumes=volumes,
            )

    def test_apply_volumes_to_pod_spec_empty_volumes(self, mock_k8s_client):
        pod_spec = {
            "containers": [{"name": "main", "volumeMounts": []}],
            "volumes": [],
        }

        apply_volumes_to_pod_spec(pod_spec, [])

        assert pod_spec["volumes"] == []
        assert pod_spec["containers"][0]["volumeMounts"] == []

    def test_apply_volumes_to_pod_spec_no_containers(self, mock_k8s_client):
        from opensandbox_server.api.schema import Volume, PVC

        pod_spec = {"volumes": []}
        volumes = [Volume(name="test", pvc=PVC(claim_name="pvc"), mount_path="/mnt")]

        apply_volumes_to_pod_spec(pod_spec, volumes)

        assert pod_spec["volumes"] == []

    def test_apply_volumes_to_pod_spec_duplicate_internal_volume(self, mock_k8s_client):
        from opensandbox_server.api.schema import Volume, PVC

        pod_spec = {
            "containers": [{"name": "sandbox", "volumeMounts": []}],
            "volumes": [{"name": "opensandbox-bin", "emptyDir": {}}],
        }
        volumes = [Volume(name="opensandbox-bin", pvc=PVC(claim_name="pvc"), mount_path="/mnt")]

        with pytest.raises(ValueError) as exc_info:
            apply_volumes_to_pod_spec(pod_spec, volumes)

        assert "conflicts with an internal volume" in str(exc_info.value)

    def test_apply_volumes_to_pod_spec_same_pvc_multiple_mounts(self, mock_k8s_client):
        """
        When multiple Volume API objects share the same claim_name, only one
        Kubernetes volume is created; multiple volumeMounts reference it (avoids
        CSI driver issues from duplicate PVC volume definitions).
        """
        from opensandbox_server.api.schema import Volume, PVC

        pod_spec = {
            "containers": [{"name": "main", "volumeMounts": []}],
            "volumes": [],
        }
        volumes = [
            Volume(
                name="skills",
                pvc=PVC(claim_name="oss-pvc-r"),
                mount_path="/path/to/skills",
                sub_path="skill-hub/publish",
                read_only=True,
            ),
            Volume(
                name="draft",
                pvc=PVC(claim_name="oss-pvc-r"),
                mount_path="/path/to/draft",
                sub_path="skill-hub/draft",
                read_only=True,
            ),
        ]

        apply_volumes_to_pod_spec(pod_spec, volumes)

        assert len(pod_spec["volumes"]) == 1
        assert pod_spec["volumes"][0]["name"] == "skills"
        shared_volume = next((v for v in pod_spec["volumes"] if v["name"] == "skills"), None)
        assert shared_volume is not None
        assert shared_volume["persistentVolumeClaim"]["claimName"] == "oss-pvc-r"
        assert shared_volume["persistentVolumeClaim"]["readOnly"] is True

        mounts = pod_spec["containers"][0]["volumeMounts"]
        assert len(mounts) == 2
        by_path = {m["mountPath"]: m for m in mounts}
        assert by_path["/path/to/skills"]["name"] == "skills"
        assert by_path["/path/to/skills"].get("subPath") == "skill-hub/publish"
        assert by_path["/path/to/draft"]["name"] == "skills"
        assert by_path["/path/to/draft"].get("subPath") == "skill-hub/draft"

    def test_apply_volumes_to_pod_spec_same_pvc_multiple_mounts_readwrite(self, mock_k8s_client):
        """Shared PVC mounts with read_only=False should keep source-level readOnly false."""
        from opensandbox_server.api.schema import Volume, PVC

        pod_spec = {
            "containers": [{"name": "main", "volumeMounts": []}],
            "volumes": [],
        }
        volumes = [
            Volume(
                name="skills",
                pvc=PVC(claim_name="oss-pvc-rw"),
                mount_path="/path/to/skills",
                sub_path="skill-hub/publish",
                read_only=False,
            ),
            Volume(
                name="draft",
                pvc=PVC(claim_name="oss-pvc-rw"),
                mount_path="/path/to/draft",
                sub_path="skill-hub/draft",
                read_only=False,
            ),
        ]

        apply_volumes_to_pod_spec(pod_spec, volumes)

        assert len(pod_spec["volumes"]) == 1
        shared_volume = next((v for v in pod_spec["volumes"] if v["name"] == "skills"), None)
        assert shared_volume is not None
        assert shared_volume["persistentVolumeClaim"]["claimName"] == "oss-pvc-rw"
        assert shared_volume["persistentVolumeClaim"]["readOnly"] is False

        mounts = pod_spec["containers"][0]["volumeMounts"]
        assert len(mounts) == 2
        assert all(mount["name"] == "skills" for mount in mounts)
        assert all(mount["readOnly"] is False for mount in mounts)

    @pytest.mark.parametrize("read_only_order", [(True, False), (False, True)])
    def test_apply_volumes_to_pod_spec_same_pvc_mixed_read_only(
        self, mock_k8s_client, read_only_order
    ):
        """Shared PVC mounts should preserve independent mount-level read-only policies."""
        from opensandbox_server.api.schema import Volume, PVC

        pod_spec = {
            "containers": [{"name": "main", "volumeMounts": []}],
            "volumes": [],
        }
        volumes = [
            Volume(
                name="skills",
                pvc=PVC(claim_name="oss-pvc-mixed"),
                mount_path="/path/to/skills",
                sub_path="common/skills",
                read_only=read_only_order[0],
            ),
            Volume(
                name="user",
                pvc=PVC(claim_name="oss-pvc-mixed"),
                mount_path="/path/to/user",
                sub_path="user1",
                read_only=read_only_order[1],
            ),
        ]

        apply_volumes_to_pod_spec(pod_spec, volumes)

        assert pod_spec["volumes"] == [
            {
                "name": "skills",
                "persistentVolumeClaim": {
                    "claimName": "oss-pvc-mixed",
                    "readOnly": False,
                },
            }
        ]
        assert pod_spec["containers"][0]["volumeMounts"] == [
            {
                "name": "skills",
                "mountPath": "/path/to/skills",
                "readOnly": read_only_order[0],
                "subPath": "common/skills",
            },
            {
                "name": "skills",
                "mountPath": "/path/to/user",
                "readOnly": read_only_order[1],
                "subPath": "user1",
            },
        ]

    def test_validate_create_request_pool_api_error_raises_500(self, mock_k8s_client):
        from fastapi import HTTPException
        from opensandbox_server.api.schema import CreateSandboxRequest
        from opensandbox_server.services.constants import SandboxErrorCodes

        provider = BatchSandboxProvider(mock_k8s_client)
        mock_k8s_client.get_custom_object.side_effect = RuntimeError("apiserver down")

        with pytest.raises(HTTPException) as exc_info:
            provider.validate_create_request(
                CreateSandboxRequest(extensions={"poolRef": "my-pool"}),
                "test-ns",
            )

        assert exc_info.value.status_code == 500
        assert exc_info.value.detail["code"] == SandboxErrorCodes.K8S_POOL_API_ERROR

    def test_pool_spi_hooks_return_batchsandbox_implementations(self, mock_k8s_client):
        from opensandbox_server.services.k8s.pool_service import PoolService

        provider = BatchSandboxProvider(mock_k8s_client)
        assert isinstance(provider.create_pool_service("test-ns"), PoolService)
        workload = {
            "metadata": {
                "annotations": {
                    "sandbox.opensandbox.io/alloc-status": '{"pods":["pod-1"],"poolRef":"pool-a"}'
                },
                "finalizers": ["pool.sandbox.opensandbox.io/pool-allocation"],
            },
            "spec": {"poolRef": "pool-a"},
            "status": {"allocated": 1},
        }
        assert provider.get_allocation(workload).pool_ref == "pool-a"
        assert provider.get_allocated_pod_names(workload) == ["pod-1"]

    def test_validate_create_request_rejects_secure_access_with_pool_ref(
        self, mock_k8s_client
    ):
        from fastapi import HTTPException
        from opensandbox_server.api.schema import CreateSandboxRequest
        from opensandbox_server.services.constants import SandboxErrorCodes

        provider = BatchSandboxProvider(mock_k8s_client)
        request = CreateSandboxRequest(
            secure_access=True,
            extensions={"poolRef": "pool-a"},
        )

        with pytest.raises(HTTPException) as exc_info:
            provider.validate_create_request(request, "test-ns")

        assert exc_info.value.status_code == 400
        assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
        assert "pooled pods are pre-created" in exc_info.value.detail["message"]

    def test_create_workload_keeps_secure_access_annotation_on_cr_only(
        self, mock_k8s_client
    ):
        from opensandbox_server.api.schema import ImageSpec
        from opensandbox_server.services.constants import (
            SANDBOX_SECURE_ACCESS_ANNOTATION_KEY,
            SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY,
        )

        mock_k8s_client.create_custom_object.return_value = {
            "metadata": {"name": "sbx-sec", "uid": "uid-sec"}
        }
        provider = BatchSandboxProvider(mock_k8s_client)
        provider.create_workload(
            sandbox_id="sbx-sec",
            namespace="test-ns",
            image_spec=ImageSpec(uri="python:3.11"),
            entrypoint=["sleep", "infinity"],
            env={"EXECD_ACCESS_TOKEN": "fallback-tok"},
            resource_limits={"cpu": "500m", "memory": "512Mi"},
            labels={"opensandbox.io/id": "sbx-sec"},
            annotations={
                SANDBOX_SECURE_ACCESS_ANNOTATION_KEY: "v1:a",
                SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY: "legacy-tok",
                "custom.example.com/keep": "yes",
            },
            expires_at=None,
            execd_image="ghcr.io/opensandbox/execd:test",
        )

        body = mock_k8s_client.create_custom_object.call_args.kwargs["body"]
        cr_annotations = body["metadata"]["annotations"]
        pod_annotations = body["spec"]["template"]["metadata"]["annotations"]
        assert cr_annotations[SANDBOX_SECURE_ACCESS_ANNOTATION_KEY] == "v1:a"
        assert SANDBOX_SECURE_ACCESS_ANNOTATION_KEY not in pod_annotations
        assert SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY not in pod_annotations
        assert pod_annotations["custom.example.com/keep"] == "yes"
