# Copyright 2025 Alibaba Group Holding Ltd.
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
Factory for selecting the configured snapshot repository backend.
"""

from __future__ import annotations

from threading import RLock
from typing import TYPE_CHECKING, Optional

from opensandbox_server.config import AppConfig, get_config
if TYPE_CHECKING:
    from opensandbox_server.services.snapshot_repository import SnapshotRepository

_kubernetes_repositories = {}
_kubernetes_repositories_lock = RLock()


def create_checked_kubernetes_api(config: AppConfig):
    # Services import this factory while initializing restore helpers.
    from opensandbox_server.repositories.snapshots.preflight import create_checked_kubernetes_api as create_api

    return create_api(config)


def create_snapshot_repository(
    config: Optional[AppConfig] = None,
) -> SnapshotRepository:
    """
    Create the configured snapshot repository.
    """

    active_config = config or get_config()
    store_config = active_config.store

    if store_config.type == "sqlite":
        from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository

        return SQLiteSnapshotRepository(store_config.path)

    if store_config.type == "kubernetes":
        from opensandbox_server.repositories.snapshots.kubernetes import KubernetesSnapshotRepository

        k8s_config = active_config.kubernetes
        if k8s_config is None:
            raise ValueError("Kubernetes snapshot metadata requires Kubernetes runtime configuration")
        key = (k8s_config.kubeconfig_path, k8s_config.namespace)
        with _kubernetes_repositories_lock:
            repository = _kubernetes_repositories.get(key)
            if repository is None:
                repository = KubernetesSnapshotRepository(create_checked_kubernetes_api(active_config))
                _kubernetes_repositories[key] = repository
            return repository

    raise ValueError(
        f"Unsupported snapshot store type: {store_config.type}"
    )


__all__ = [
    "create_snapshot_repository",
]


def close_snapshot_repositories() -> None:
    with _kubernetes_repositories_lock:
        repositories = list(_kubernetes_repositories.values())
        _kubernetes_repositories.clear()
    for repository in repositories:
        close = getattr(repository, "close", None)
        if callable(close):
            close()
