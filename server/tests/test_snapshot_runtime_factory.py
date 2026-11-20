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

from __future__ import annotations

from typing import cast

from opensandbox_server.config import AppConfig, KubernetesRuntimeConfig, RuntimeConfig, SecureRuntimeConfig
from opensandbox_server.services.docker.snapshot_runtime import DockerSnapshotRuntime
from opensandbox_server.services.fast_sandbox.snapshot_runtime import FastSandboxSnapshotRuntime
from opensandbox_server.services.k8s.snapshot_runtime import KubernetesSnapshotRuntime
from opensandbox_server.services.snapshot_models import SnapshotCreateSource
from opensandbox_server.services.snapshot_runtime import SnapshotRuntime
from opensandbox_server.services.snapshot_runtime_factory import (
    CompositeSnapshotRuntime,
    create_snapshot_runtime,
)


def test_create_snapshot_runtime_selects_docker_runtime() -> None:
    config = AppConfig(runtime=RuntimeConfig(type="docker", execd_image="opensandbox/execd:test"))
    docker_client = object()

    runtime = create_snapshot_runtime(config, docker_client=docker_client)

    assert isinstance(runtime, DockerSnapshotRuntime)


def test_create_snapshot_runtime_composes_kubernetes_and_fsb_runtimes() -> None:
    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="opensandbox/execd:test"),
        kubernetes=KubernetesRuntimeConfig(namespace="default"),
    )
    k8s_client = object()

    runtime = create_snapshot_runtime(config, k8s_client=k8s_client)

    assert isinstance(runtime, CompositeSnapshotRuntime)
    k8s_runtime = runtime.default
    assert isinstance(k8s_runtime, KubernetesSnapshotRuntime)
    assert isinstance(runtime.fsb, FastSandboxSnapshotRuntime)
    assert k8s_runtime._postgresql_ha_enabled is False


def test_postgresql_kubernetes_runtime_enables_ha_recovery() -> None:
    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="opensandbox/execd:test"),
        kubernetes=KubernetesRuntimeConfig(namespace="default"),
        store=StoreConfig(
            type="postgresql",
            postgresql=PostgreSQLStoreConfig(
                dsn=SecretStr("postgresql://postgres:postgres@localhost/opensandbox"),
            ),
        ),
    )

    runtime = create_snapshot_runtime(config, k8s_client=object())

    assert isinstance(runtime, CompositeSnapshotRuntime)
    k8s_runtime = runtime.default
    assert isinstance(k8s_runtime, KubernetesSnapshotRuntime)
    assert k8s_runtime._postgresql_ha_enabled is True


def test_create_snapshot_runtime_disables_vm_snapshot_gate_by_default() -> None:
    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="opensandbox/execd:test"),
        kubernetes=KubernetesRuntimeConfig(namespace="default"),
    )

    runtime = create_snapshot_runtime(config, k8s_client=object())

    assert isinstance(runtime, KubernetesSnapshotRuntime)
    assert runtime._enable_vm_snapshot is False


def test_create_snapshot_runtime_wires_vm_snapshot_gate_from_config() -> None:
    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="opensandbox/execd:test"),
        kubernetes=KubernetesRuntimeConfig(
            namespace="default",
            enable_vm_snapshot=True,
        ),
    )

    runtime = create_snapshot_runtime(config, k8s_client=object())

    assert isinstance(runtime, KubernetesSnapshotRuntime)
    assert runtime._enable_vm_snapshot is True


@pytest.mark.parametrize("runtime_type,expected_vm,expected_rootfs", [
    ("firecracker", "exact-configured-class", None),
    ("kata", "exact-configured-class", None),
    ("gvisor", None, "exact-configured-class"),
])
def test_snapshot_source_classification_uses_secure_runtime_configuration(runtime_type, expected_vm, expected_rootfs):
    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="opensandbox/execd:test"),
        kubernetes=KubernetesRuntimeConfig(namespace="default"),
        secure_runtime=SecureRuntimeConfig(type=runtime_type, k8s_runtime_class="exact-configured-class"),
    )
    runtime = create_snapshot_runtime(config, k8s_client=object())
    assert runtime._vm_runtime_class_name == expected_vm
    assert runtime._rootfs_runtime_class_name == expected_rootfs


def test_create_snapshot_runtime_requires_docker_client_for_docker() -> None:
    config = AppConfig(runtime=RuntimeConfig(type="docker", execd_image="opensandbox/execd:test"))

    with pytest.raises(ValueError, match="docker_client is required"):
        create_snapshot_runtime(config)


def test_create_snapshot_runtime_selects_flux_runtime() -> None:
    from opensandbox_server.config import FluxSandboxRuntimeConfig

    config = AppConfig(
        runtime=RuntimeConfig(type="flux", execd_image="opensandbox/execd:test"),
        flux_sandbox=FluxSandboxRuntimeConfig(endpoint="localhost:9091", timeout_seconds=5.0),
    )

    runtime = create_snapshot_runtime(config)

    from opensandbox_server.services.flux.snapshot_runtime import FluxSnapshotRuntime

    assert isinstance(runtime, FluxSnapshotRuntime)
