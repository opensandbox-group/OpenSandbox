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

"""
Factory for creating snapshot runtime implementations.
"""

from __future__ import annotations

from typing import Callable, Iterable, Optional

from opensandbox_server.config import AppConfig, KubernetesRuntimeConfig, get_config
from opensandbox_server.services.snapshot_runtime import SnapshotRuntime


def create_snapshot_runtime(
    config: Optional[AppConfig] = None,
    *,
    docker_client=None,
    k8s_client=None,
) -> SnapshotRuntime:
    active_config = config or get_config()
    runtime_type = active_config.runtime.type.lower()

    if runtime_type == "docker":
        if docker_client is None:
            raise ValueError("docker_client is required when runtime.type = 'docker'.")
        from opensandbox_server.services.docker.snapshot_runtime import DockerSnapshotRuntime

        return DockerSnapshotRuntime(docker_client)

    if runtime_type == "kubernetes":

        from opensandbox_server.services.fast_sandbox.fastpath_client import FastPathClient
        from opensandbox_server.services.fast_sandbox.snapshot_runtime import (
            FastSandboxSnapshotRuntime,
        )
        from opensandbox_server.services.k8s.client import K8sClient
        from opensandbox_server.services.k8s.snapshot_runtime import KubernetesSnapshotRuntime

        kubernetes_config = getattr(active_config, "kubernetes", None) or KubernetesRuntimeConfig()
        if k8s_client is None:
            k8s_client = K8sClient(kubernetes_config)

        namespace = kubernetes_config.namespace or "default"
        from opensandbox_server.services.runtime_resolver import SecureRuntimeResolver

        resolver = SecureRuntimeResolver(active_config)
        runtime_class_name = resolver.get_k8s_runtime_class()
        secure_type = active_config.secure_runtime.type if active_config.secure_runtime else ""
        return KubernetesSnapshotRuntime(
            k8s_client,
            namespace=namespace,
            wait_timeout_seconds=kubernetes_config.snapshot_create_timeout_seconds,
            enable_vm_snapshot=kubernetes_config.enable_vm_snapshot,
            vm_runtime_class_name=runtime_class_name if secure_type in ("kata", "firecracker") else None,
            rootfs_runtime_class_name=runtime_class_name if secure_type == "gvisor" else None,
        )
        # fsb sandboxes (fsb-*) coexist with pod sandboxes under the same
        # Kubernetes-mode server; their snapshots go through FastPath. Both
        # runtimes share the client (informer keys differ by API group, and
        # stop_informers is idempotent).
        from opensandbox_server.services.fast_sandbox.auth import TokenSource

        fastpath_client = FastPathClient(
            endpoint=kubernetes_config.fastpath_endpoint,
            timeout_seconds=kubernetes_config.fastpath_timeout_seconds,
            checkpoint_timeout_seconds=kubernetes_config.fastpath_checkpoint_timeout_seconds,
            auth_enabled=kubernetes_config.fastpath_auth_enabled,
            token_source=(
                TokenSource(
                    lambda: k8s_client.get_core_v1_api(),
                    service_account=kubernetes_config.fastpath_caller_service_account,
                    in_cluster=not bool(kubernetes_config.kubeconfig_path),
                )
                if kubernetes_config.fastpath_auth_enabled
                else None
            ),
            tls_ca_file=kubernetes_config.fastpath_tls_ca_file,
            tls_server_name=kubernetes_config.fastpath_tls_server_name,
        )
        fsb_runtime: SnapshotRuntime = FastSandboxSnapshotRuntime(
            fastpath_client,
            k8s_client,
            namespace=namespace,
        )
        return CompositeSnapshotRuntime(kubernetes_runtime, fsb_runtime)

    if runtime_type == "flux":
        from opensandbox_server.services.flux.snapshot_runtime import FluxSnapshotRuntime

        flux_config = getattr(active_config, "flux_sandbox", None)
        if flux_config is None:
            raise ValueError("flux_sandbox configuration is required for snapshot support.")
        return FluxSnapshotRuntime(
            endpoint=flux_config.endpoint,
            auth_token=flux_config.auth_token,
            timeout_seconds=flux_config.timeout_seconds,
            use_tls=flux_config.use_tls,
        )

    raise ValueError(f"Unsupported snapshot runtime type: {runtime_type}")


__all__ = [
    "CompositeSnapshotRuntime",
    "create_snapshot_runtime",
]
