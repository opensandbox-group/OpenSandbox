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

import logging
from dataclasses import dataclass
from threading import Lock
from typing import Callable, Optional

from fastapi import HTTPException
from kubernetes.client import ApiException

from opensandbox_server.config import KubernetesRuntimeConfig
from opensandbox_server.services.k8s.client import K8sClient
from opensandbox_server.services.constants import SandboxErrorCodes

GROUP = "sandbox.fast.io"
VERSION = "v1alpha2"
PLURAL = "sandboxes"
POOL_PLURAL = "sandboxpools"

logger = logging.getLogger(__name__)

# fast-sandbox counts any non-null member as declared; "" and {} are rejected
# by the CRD schema and only make the gate fail safe here.
_ABSENT = (None, "", {})
_RESOURCE_AWARE_MODE = "ResourceAware"


def pool_not_found(namespace: str, pool_name: str) -> HTTPException:
    return HTTPException(
        404,
        detail={
            "code": SandboxErrorCodes.FSB_POOL_NOT_FOUND,
            "message": f"SandboxPool {pool_name!r} not found in namespace {namespace!r}.",
        },
    )


@dataclass(frozen=True)
class PoolSnapshot:
    """Create-path view of one SandboxPool.

    ``is_resource_aware`` and ``resources`` are the OSEP-0026 pool-mode gate and
    default profile; ``action_handlers`` lists ``spec.actionHandlers[].name`` in
    declaration order; ``runtime`` and ``volumes_enabled`` expose OSEP-0037
    volume capability discovery.
    """

    name: str
    namespace: str
    is_resource_aware: bool
    resources: dict[str, str]
    action_handlers: tuple[str, ...]
    runtime: str = ""
    volumes_enabled: bool = False

    @classmethod
    def from_cr(cls, pool: dict) -> "PoolSnapshot":
        """Project a SandboxPool CR as fast-sandbox's ``ResourceMode()`` sees it."""
        metadata = pool.get("metadata") or {}
        spec = pool.get("spec") or {}
        profile = spec.get("sandboxResources") or {}
        # cpu/memory are int-or-string; pids is omitted exactly as GetPool omits 0.
        resources = {
            key: str(profile[key])
            for key in ("cpu", "memory")
            if profile.get(key) not in _ABSENT
        }
        if profile.get("pids"):
            resources["pids"] = str(profile["pids"])
        return cls(
            name=metadata.get("name") or "",
            namespace=metadata.get("namespace") or "",
            is_resource_aware=(
                profile.get("mode") == _RESOURCE_AWARE_MODE
                and all(
                    profile.get(key) not in _ABSENT
                    for key in ("cpu", "memory", "overcommitRatio")
                )
            ),
            resources=resources,
            action_handlers=tuple(
                handler["name"] for handler in spec.get("actionHandlers") or []
            ),
            runtime=str(spec.get("runtime") or "").strip(),
            volumes_enabled=_fastlet_declares_volume_mount_path(spec),
        )


_VOLUME_MOUNT_PATH_ENV = "FAST_SANDBOX_VOLUME_MOUNT_PATH"


def _fastlet_declares_volume_mount_path(spec: dict) -> bool:
    fastlet_template = spec.get("fastletTemplate")
    if not isinstance(fastlet_template, dict):
        return False
    pod_spec = fastlet_template.get("spec")
    if not isinstance(pod_spec, dict):
        return False
    containers = pod_spec.get("containers")
    if not isinstance(containers, list):
        return False
    for container in containers:
        if not isinstance(container, dict) or container.get("name") != "fastlet":
            continue
        envs = container.get("env")
        if not isinstance(envs, list):
            continue
        for env in envs:
            if not isinstance(env, dict) or env.get("name") != _VOLUME_MOUNT_PATH_ENV:
                continue
            value = env.get("value")
            if (isinstance(value, str) and value.strip()) or env.get("valueFrom"):
                return True
    return False


class PoolCRReader:
    """Serves create-path SandboxPool reads through the service's shared K8sClient.

    ``K8sClient.get_custom_object`` answers from the namespace LIST/WATCH
    informer once it has synced, so steady-state creates make no API call and
    a pool edit reaches the next create with the watch; a cache miss falls
    back to a direct GET.
    """

    def __init__(
        self,
        kubernetes: Callable[[], K8sClient],
        *,
        kubernetes_if_ready: Optional[Callable[[], Optional[K8sClient]]] = None,
    ):
        self._kubernetes = kubernetes
        self._kubernetes_if_ready = kubernetes_if_ready or kubernetes

    def get_cached(self, namespace: str, pool_name: str) -> Optional[PoolSnapshot]:
        """Return a PoolSnapshot from an already-synced informer cache, or None.

        Does not lazily initialize a K8sClient, start an informer, or hit the
        API server, so callers can invoke it directly on an asyncio event loop.
        """
        client = self._kubernetes_if_ready()
        if client is None:
            return None
        cached = client.get_cached_custom_object(
            GROUP, VERSION, namespace, POOL_PLURAL, pool_name
        )
        if cached is None:
            return None
        return PoolSnapshot.from_cr(cached)

    def get(self, namespace: str, pool_name: str) -> PoolSnapshot:
        """Read one pool; 404 when absent, 503 on other read failures.

        A 403 ``ApiException`` is the one failure that escapes: the server
        ClusterRole has not been granted ``sandboxpools`` yet, and the caller
        owns the FastPath fallback for that rolling-upgrade window.
        """
        try:
            pool = self._kubernetes().get_custom_object(
                GROUP, VERSION, namespace, POOL_PLURAL, pool_name
            )
        except ApiException as exc:
            if exc.status == 403:
                raise
            raise self._read_error(exc) from exc
        except Exception as exc:
            raise self._read_error(exc) from exc
        if pool is None:
            raise pool_not_found(namespace, pool_name)
        return PoolSnapshot.from_cr(pool)

    @staticmethod
    def _read_error(exc: Exception) -> HTTPException:
        logger.warning(f"Fsb SandboxPool CR read failed: {exc}")
        return HTTPException(
            503,
            detail={
                "code": SandboxErrorCodes.FSB_API_ERROR,
                "message": "Fsb SandboxPool CRs are unavailable.",
            },
        )


class SandboxCRReader:
    def __init__(
        self,
        config: KubernetesRuntimeConfig,
        client: K8sClient | None = None,
        *,
        kubernetes: Optional[Callable[[], K8sClient]] = None,
        kubernetes_if_ready: Optional[Callable[[], Optional[K8sClient]]] = None,
    ):
        self._config = config
        self._client = client
        self._kubernetes_provider = kubernetes
        self._kubernetes_if_ready = kubernetes_if_ready
        self._lock = Lock()

    def _ready_client(self) -> Optional[K8sClient]:
        if self._client is not None:
            return self._client
        if self._kubernetes_if_ready is not None:
            client = self._kubernetes_if_ready()
            if client is not None:
                self._client = client
            return client
        return None

    def _kubernetes(self) -> K8sClient:
        with self._lock:
            if self._client is None:
                if self._kubernetes_provider is not None:
                    self._client = self._kubernetes_provider()
                else:
                    self._client = K8sClient(self._config)
            return self._client

    def ensure_informer(self, namespace: str) -> None:
        """Start the namespace Sandbox informer when a ready K8sClient exists.

        Does not lazily load kubeconfig on the event loop; once the shared
        K8sClient is initialized, ``ensure_custom_object_informer`` only spawns
        the background watch thread if not already running.
        """
        client = self._ready_client()
        if client is None:
            return
        client.ensure_custom_object_informer(GROUP, VERSION, namespace, PLURAL)

    def get_cached(self, namespace: str, sandbox_id: str) -> Optional[dict]:
        """Return a Sandbox CR from an already-synced informer cache, or None.

        Does not lazily initialize a K8sClient, start an informer, or hit the
        API server, so callers can invoke it directly on an asyncio event loop.
        """
        client = self._ready_client()
        if client is None:
            return None
        return client.get_cached_custom_object(GROUP, VERSION, namespace, PLURAL, sandbox_id)

    def get_cached_immutable(self, namespace: str, sandbox_id: str) -> Optional[dict]:
        """Return a cached Sandbox CR for immutable-field reads across pending status updates.

        Does not lazily initialize a K8sClient, start an informer, or hit the
        API server, so callers can invoke it directly on an asyncio event loop.
        """
        client = self._ready_client()
        if client is None:
            return None
        return client.get_cached_immutable_custom_object(
            GROUP, VERSION, namespace, PLURAL, sandbox_id
        )

    def get(self, namespace: str, sandbox_id: str) -> dict:
        try:
            result = self._kubernetes().get_custom_object(
                GROUP, VERSION, namespace, PLURAL, sandbox_id
            )
        except Exception as exc:
            raise self._read_error(exc) from exc
        if result is None:
            raise HTTPException(
                404,
                detail={
                    "code": SandboxErrorCodes.FSB_SANDBOX_NOT_FOUND,
                    "message": "Sandbox not found.",
                },
            )
        return result

    def list(self, namespace: str) -> list[dict]:
        try:
            client = self._kubernetes()
            objs = client.list_custom_objects(
                GROUP, VERSION, namespace, PLURAL, ignore_not_found=False
            )
        except ApiException as exc:
            # An uninstalled CRD is an empty list, not a read failure; every
            # other error surfaces as 503.
            if exc.status == 404:
                return []
            raise self._read_error(exc) from exc
        except Exception as exc:
            raise self._read_error(exc) from exc
        return [
            obj
            for obj in objs
            if obj.get("metadata", {}).get("name", "").startswith("fsb-")
        ]

    @staticmethod
    def _read_error(exc: Exception) -> HTTPException:
        logger.warning(f"Fsb Sandbox CR read failed: {exc}")
        return HTTPException(
            503,
            detail={
                "code": SandboxErrorCodes.FSB_API_ERROR,
                "message": "Fsb Sandbox CRs are unavailable.",
            },
        )

    def invalidate(self, namespace: str) -> None:
        with self._lock:
            client = self._ready_client()
            if client is not None:
                client.invalidate_custom_objects(GROUP, VERSION, PLURAL, namespace)

    def track_write(self, namespace: str, response: object) -> None:
        with self._lock:
            client = self._ready_client()
            if client is not None:
                client.track_custom_object_write(
                    GROUP, VERSION, PLURAL, namespace, response
                )

    def track_delete(
        self, namespace: str, sandbox_id: str, response: object = None
    ) -> None:
        with self._lock:
            client = self._ready_client()
            if client is not None:
                client.track_custom_object_delete(
                    GROUP, VERSION, PLURAL, namespace, sandbox_id, response
                )

    def track_external_write(
        self,
        namespace: str,
        sandbox_id: str,
        *,
        expected_uid: Optional[str] = None,
        confirm: Optional[Callable[[dict], bool]] = None,
        pre_delete_resource_version: Optional[str] = None,
        preserves_immutable: bool = False,
    ) -> None:
        with self._lock:
            client = self._ready_client()
            if client is not None:
                client.track_custom_object_external_write(
                    GROUP,
                    VERSION,
                    PLURAL,
                    namespace,
                    sandbox_id,
                    expected_uid=expected_uid,
                    confirm=confirm,
                    pre_delete_resource_version=pre_delete_resource_version,
                    preserves_immutable=preserves_immutable,
                )

    def close(self) -> None:
        with self._lock:
            client = self._ready_client()
            if client is not None:
                client.stop_informers()
