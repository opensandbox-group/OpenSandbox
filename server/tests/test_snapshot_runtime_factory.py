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

from contextlib import nullcontext
from typing import cast

import pytest
from pydantic import SecretStr

from opensandbox_server.config import (
    AppConfig,
    KubernetesRuntimeConfig,
    PostgreSQLStoreConfig,
    RuntimeConfig,
    StoreConfig,
)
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


def test_create_snapshot_runtime_passes_docker_lifecycle_lock() -> None:
    config = AppConfig(runtime=RuntimeConfig(type="docker", execd_image="opensandbox/execd:test"))
    docker_client = object()

    def lock_factory(_sandbox_id: str):
        return nullcontext()

    runtime = create_snapshot_runtime(
        config,
        docker_client=docker_client,
        docker_lifecycle_lock=lock_factory,
    )

    assert isinstance(runtime, DockerSnapshotRuntime)
    assert runtime._lifecycle_lock is lock_factory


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


def test_create_snapshot_runtime_requires_docker_client_for_docker() -> None:
    config = AppConfig(runtime=RuntimeConfig(type="docker", execd_image="opensandbox/execd:test"))

    with pytest.raises(ValueError, match="docker_client is required"):
        create_snapshot_runtime(config)


class _DispatchStubRuntime:
    def __init__(self, name: str, *, synchronous: bool = True) -> None:
        self.name = name
        self.preflight: list[str] = []
        self.created: list[tuple[str, str, str | None]] = []
        self.inspected: list[tuple[str, str | None]] = []
        self.deleted: list[tuple[str, str | None]] = []
        self.watch_started = False
        self.closed = False
        self.supported_source_states = {"Running"}
        self.source_state_checks: list[tuple[str, str, str | None]] = []
        self._synchronous = synchronous

    def supports_create_snapshot(self) -> bool:
        return True

    def supports_snapshot_source_state(
        self,
        sandbox_id: str,
        state: str,
        *,
        namespace: str | None = None,
    ) -> bool:
        self.source_state_checks.append((sandbox_id, state, namespace))
        return state in self.supported_source_states

    def supports_synchronous_create(self) -> bool:
        return self._synchronous

    def create_snapshot_unsupported_message(self) -> str:
        return ""

    def preflight_create_snapshot(
        self,
        sandbox_id: str,
        *,
        namespace: str | None = None,
        mode: str | None = None,
    ) -> None:
        self.preflight.append(sandbox_id)

    def create_snapshot(
        self,
        snapshot_id: str,
        sandbox_id: str,
        *,
        namespace: str | None = None,
        mode: str | None = None,
        create_source: SnapshotCreateSource | None = None,
    ):
        self.created.append((snapshot_id, sandbox_id, namespace))
        return None

    def get_snapshot_status(self, snapshot_id: str):
        return None

    def delete_snapshot(
        self,
        snapshot_id: str,
        image=None,
        *,
        namespace: str | None = None,
        source_sandbox_id: str | None = None,
    ) -> None:
        self.deleted.append((snapshot_id, source_sandbox_id))

    def inspect_snapshot(
        self,
        snapshot_id: str,
        image=None,
        *,
        namespace: str | None = None,
        source_sandbox_id: str | None = None,
    ):
        self.inspected.append((snapshot_id, source_sandbox_id))

    def start_status_watch(self, on_change, namespaces=()) -> None:
        self.watch_started = True

    def close(self) -> None:
        self.closed = True


def _composite(
    default: _DispatchStubRuntime,
    fsb: _DispatchStubRuntime | None = None,
) -> CompositeSnapshotRuntime:
    return CompositeSnapshotRuntime(
        cast(SnapshotRuntime, default),
        cast(SnapshotRuntime, fsb) if fsb is not None else None,
    )


def test_composite_runtime_dispatches_by_source_sandbox_prefix() -> None:
    default = _DispatchStubRuntime("k8s")
    fsb = _DispatchStubRuntime("fsb")
    default.supported_source_states.add("Paused")
    composite = _composite(default, fsb)

    assert composite.supports_snapshot_source_state("sbx-001", "Paused") is True
    assert (
        composite.supports_snapshot_source_state(
            "fsb-001",
            "Paused",
            namespace="tenant-a",
        )
        is False
    )
    composite.preflight_create_snapshot("fsb-001", namespace="tenant-a")
    composite.preflight_create_snapshot("sbx-001")
    composite.create_snapshot("snap-1", "fsb-001", namespace="tenant-a")
    composite.create_snapshot("snap-2", "sbx-001")
    composite.inspect_snapshot("snap-1", source_sandbox_id="fsb-001")
    composite.inspect_snapshot("snap-2", source_sandbox_id="sbx-001")
    composite.delete_snapshot("snap-1", source_sandbox_id="fsb-001")
    composite.delete_snapshot("snap-2", source_sandbox_id="sbx-001")

    assert default.source_state_checks == [("sbx-001", "Paused", None)]
    assert fsb.source_state_checks == [("fsb-001", "Paused", "tenant-a")]
    assert fsb.preflight == ["fsb-001"]
    assert default.preflight == ["sbx-001"]
    assert [created[1] for created in fsb.created] == ["fsb-001"]
    assert [created[1] for created in default.created] == ["sbx-001"]
    assert fsb.inspected == [("snap-1", "fsb-001")]
    assert default.inspected == [("snap-2", "sbx-001")]
    assert fsb.deleted == [("snap-1", "fsb-001")]
    assert default.deleted == [("snap-2", "sbx-001")]


def test_composite_runtime_fans_out_watch_and_close() -> None:
    default = _DispatchStubRuntime("k8s")
    fsb = _DispatchStubRuntime("fsb")
    composite = _composite(default, fsb)

    composite.start_status_watch(lambda snapshot_id, namespace: None)
    composite.close()

    assert default.watch_started and fsb.watch_started
    assert default.closed and fsb.closed


def test_composite_runtime_defaults_without_fsb_runtime() -> None:
    default = _DispatchStubRuntime("k8s")
    composite = _composite(default)

    composite.preflight_create_snapshot("fsb-001")
    composite.inspect_snapshot("snap-1", source_sandbox_id="fsb-001")

    assert default.preflight == ["fsb-001"]
    assert default.inspected == [("snap-1", "fsb-001")]


def test_composite_supports_synchronous_create_only_when_all_backends_do() -> None:
    composite = _composite(_DispatchStubRuntime("k8s"), _DispatchStubRuntime("fsb"))
    assert composite.supports_synchronous_create() is True

    mixed = _composite(
        _DispatchStubRuntime("k8s"),
        _DispatchStubRuntime("fsb", synchronous=False),
    )
    assert mixed.supports_synchronous_create() is False

    solo = _composite(_DispatchStubRuntime("k8s"))
    assert solo.supports_synchronous_create() is True


def test_created_runtimes_declare_synchronous_create_capability() -> None:
    docker_config = AppConfig(
        runtime=RuntimeConfig(type="docker", execd_image="opensandbox/execd:test")
    )
    docker_runtime = create_snapshot_runtime(docker_config, docker_client=object())
    assert docker_runtime.supports_synchronous_create() is False

    k8s_config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="opensandbox/execd:test"),
        kubernetes=KubernetesRuntimeConfig(namespace="default"),
    )
    k8s_runtime = create_snapshot_runtime(k8s_config, k8s_client=object())
    assert k8s_runtime.supports_synchronous_create() is True


def test_create_snapshot_runtime_passes_workload_provider_to_k8s_runtime() -> None:
    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="opensandbox/execd:test"),
        kubernetes=KubernetesRuntimeConfig(
            namespace="default",
            workload_provider="agent-sandbox",
        ),
    )

    runtime = create_snapshot_runtime(config, k8s_client=object())

    assert isinstance(runtime, CompositeSnapshotRuntime)
    assert runtime.default.supports_create_snapshot() is False
    assert runtime.supports_create_snapshot() is True


def test_composite_runtime_forwards_restore_config_and_retire_snapshot_cr() -> None:
    from opensandbox_server.services.snapshot_models import SnapshotRestoreConfig

    class _ModernFsbStub(_DispatchStubRuntime):
        def __init__(self) -> None:
            super().__init__("fsb")
            self.deleted_with_cfg: list[tuple[str, SnapshotRestoreConfig | None]] = []
            self.retired: list[tuple[str, str | None, str | None]] = []

        def delete_snapshot(
            self,
            snapshot_id: str,
            image=None,
            *,
            namespace: str | None = None,
            source_sandbox_id: str | None = None,
            restore_config: SnapshotRestoreConfig | None = None,
        ) -> None:
            del image, namespace, source_sandbox_id
            self.deleted_with_cfg.append((snapshot_id, restore_config))

        def retire_snapshot_cr(
            self,
            snapshot_id: str,
            *,
            namespace: str | None = None,
            source_sandbox_id: str | None = None,
            restore_config: SnapshotRestoreConfig | None = None,
            mode: str | None = None,
        ) -> None:
            del source_sandbox_id, restore_config
            self.retired.append((snapshot_id, namespace, mode))

    default = _DispatchStubRuntime("k8s")
    fsb = _ModernFsbStub()
    composite = _composite(default, fsb)
    cfg = SnapshotRestoreConfig(
        image="oci://reg/snap@sha256:" + "a" * 64,
        backend="fsb",
        pool_ref="pool-a",
        fsb_snapshot_id="pair-1",
    )

    composite.delete_snapshot(
        "snap-fsb",
        image=cfg.image,
        namespace="tenant-a",
        source_sandbox_id="fsb-001",
        restore_config=cfg,
    )
    composite.delete_snapshot(
        "snap-k8s",
        image="img",
        namespace="tenant-a",
        source_sandbox_id="sbx-001",
        restore_config=cfg,
    )
    composite.retire_snapshot_cr(
        "snap-fsb",
        namespace="tenant-a",
        source_sandbox_id="fsb-001",
        restore_config=cfg,
        mode="rootfsOnly",
    )
    # Default backend without retire_snapshot_cr is a clean no-op.
    composite.retire_snapshot_cr(
        "snap-k8s",
        namespace="tenant-a",
        source_sandbox_id="sbx-001",
        restore_config=cfg,
    )

    assert fsb.deleted_with_cfg == [("snap-fsb", cfg)]
    assert default.deleted == [("snap-k8s", "sbx-001")]
    assert fsb.retired == [("snap-fsb", "tenant-a", "rootfsOnly")]
