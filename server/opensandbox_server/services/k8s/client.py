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
Kubernetes client wrapper that provides a unified interface for all K8s resource
operations. All API access goes through this class.
"""

import logging
import threading
from functools import cached_property, partial
from typing import Callable, Any, Dict, List, Optional, Tuple

from kubernetes import client, config
from kubernetes.client import ApiException, CoreV1Api, CustomObjectsApi, NodeV1Api

from opensandbox_server.config import KubernetesRuntimeConfig
from opensandbox_server.services.k8s.informer import WorkloadInformer
from opensandbox_server.services.k8s.label_selector import matches, parse_selector
from opensandbox_server.services.k8s.rate_limiter import TokenBucketRateLimiter

logger = logging.getLogger(__name__)

OPENSANDBOX_API_GROUP = "sandbox.opensandbox.io"
OPENSANDBOX_API_VERSION = "v1alpha1"
POOL_KIND = "Pool"
POOL_PLURAL = "pools"
POOL_AUTO_ASSIGN_REF = "*"

_InformerKey = Tuple[str, str, str, str]  # (group, version, plural, namespace)


class K8sClient:
    """
    Unified Kubernetes API client.

    Encapsulates all cluster resource operations (CustomObject, Secret, PVC,
    Pod, RuntimeClass). Callers never hold raw API handles directly.
    """

    def __init__(self, k8s_config: KubernetesRuntimeConfig):
        self.config = k8s_config
        self._load_config()
        self._core_v1_api: Optional[CoreV1Api] = None
        self._custom_objects_api: Optional[CustomObjectsApi] = None
        self._node_v1_api: Optional[NodeV1Api] = None
        self._informers: Dict[_InformerKey, WorkloadInformer] = {}
        self._informers_lock = threading.Lock()
        self._read_limiter: Optional[TokenBucketRateLimiter] = (
            TokenBucketRateLimiter(qps=k8s_config.read_qps, burst=k8s_config.read_burst)
            if k8s_config.read_qps > 0
            else None
        )
        self._write_limiter: Optional[TokenBucketRateLimiter] = (
            TokenBucketRateLimiter(qps=k8s_config.write_qps, burst=k8s_config.write_burst)
            if k8s_config.write_qps > 0
            else None
        )

    def _load_config(self) -> None:
        """Load kubeconfig from file path or in-cluster service account."""
        try:
            if self.config.kubeconfig_path:
                config.load_kube_config(config_file=self.config.kubeconfig_path)
            else:
                config.load_incluster_config()
            if self.config.insecure_skip_tls_verify:
                logger.warning(
                    "kubernetes.insecure_skip_tls_verify is enabled; TLS certificate "
                    "verification for the Kubernetes API server is disabled"
                )
                cfg = client.Configuration.get_default_copy()
                cfg.verify_ssl = False
                client.Configuration.set_default(cfg)
        except Exception as e:
            raise Exception(f"Failed to load Kubernetes configuration: {e}") from e

    def get_core_v1_api(self) -> CoreV1Api:
        if self._core_v1_api is None:
            self._core_v1_api = client.CoreV1Api()
        return self._core_v1_api

    def get_custom_objects_api(self) -> CustomObjectsApi:
        if self._custom_objects_api is None:
            self._custom_objects_api = client.CustomObjectsApi()
        return self._custom_objects_api

    @cached_property
    def _custom_objects_api_without_retries(self) -> CustomObjectsApi:
        # The Kubernetes client configures retries per connection pool.
        cfg = client.Configuration.get_default_copy()
        cfg.retries = 0  # pyright: ignore[reportAttributeAccessIssue]  # SDK infers None.
        return client.CustomObjectsApi(client.ApiClient(cfg))

    def get_node_v1_api(self) -> NodeV1Api:
        if self._node_v1_api is None:
            self._node_v1_api = client.NodeV1Api()
        return self._node_v1_api


    def _lookup_informer(self, group: str, version: str, plural: str, namespace: str) -> Optional[WorkloadInformer]:
        """Return an existing informer without starting one. Used by write paths
        to invalidate cache entries; never auto-create on writes since list paths
        own the lazy-start contract."""
        key: _InformerKey = (group, version, plural, namespace)
        with self._informers_lock:
            return self._informers.get(key)

    def get_cached_custom_object(
        self,
        group: str,
        version: str,
        namespace: str,
        plural: str,
        name: str,
    ) -> Optional[Dict[str, Any]]:
        """Return a cached custom resource from an already-synced informer, or None.

        Never starts an informer or performs a network call, so it is safe to
        invoke directly on an asyncio event loop.
        """
        informer = self._lookup_informer(group, version, plural, namespace)
        if informer is None:
            return None
        return informer.get_if_synced(name)

    def get_cached_immutable_custom_object(
        self,
        group: str,
        version: str,
        namespace: str,
        plural: str,
        name: str,
    ) -> Optional[Dict[str, Any]]:
        """Return a cached custom resource for immutable-field reads across pending status updates.

        Never starts an informer or performs a network call, so it is safe to
        invoke directly on an asyncio event loop.
        """
        informer = self._lookup_informer(group, version, plural, namespace)
        if informer is None:
            return None
        return informer.get_immutable_if_synced(name)

    def ensure_custom_object_informer(
        self,
        group: str,
        version: str,
        namespace: str,
        plural: str,
    ) -> None:
        """Start the informer for ``resource+namespace`` if not already running."""
        self._get_informer(group, version, plural, namespace)

    def _get_informer(
        self,
        group: str,
        version: str,
        plural: str,
        namespace: str,
        event_handler=None,
    ) -> Optional[WorkloadInformer]:
        """Return the informer for this resource+namespace, starting it lazily."""
        key: _InformerKey = (group, version, plural, namespace)
        with self._informers_lock:
            informer = self._informers.get(key)
            if informer is None:
                list_fn = partial(
                    self.get_custom_objects_api().list_namespaced_custom_object,
                    group=group,
                    version=version,
                    namespace=namespace,
                    plural=plural,
                )
                informer = WorkloadInformer(
                    list_fn=list_fn,
                    resync_period_seconds=self.config.informer_resync_seconds,
                    watch_timeout_seconds=self.config.informer_watch_timeout_seconds,
                    thread_name=f"workload-informer-{plural}.{group}-{namespace}",
                    event_handler=event_handler,
                )
                self._informers[key] = informer
                try:
                    informer.start()
                except Exception as exc:  # pragma: no cover - defensive
                    logger.warning(f"Failed to start informer for {plural}/{namespace}: {exc}")
                    self._informers.pop(key, None)
                    return None
            elif event_handler is not None:
                # The informer was started lazily by a handler-less read path;
                # late watch consumers still need their events delivered.
                informer.add_event_handler(event_handler)
        return informer

    def watch_custom_objects(
        self,
        group: str,
        version: str,
        namespace: str,
        plural: str,
        event_handler,
    ) -> Optional[WorkloadInformer]:
        """Start (or reuse) a LIST/WATCH informer that feeds ``event_handler``.

        The handler fires for every watch event and for every item of an
        initial or reconnecting LIST snapshot, turning the informer into an
        event reactor. Returns None when the informer cannot be started. The
        watch stops with ``stop_informers``.
        """
        return self._get_informer(group, version, plural, namespace, event_handler)


    def subscribe_custom_objects(
        self,
        group: str,
        version: str,
        namespace: str,
        plural: str,
        names: List[str],
        callback: Callable[[str, Dict[str, Any]], None],
    ) -> Optional[Callable[[], None]]:
        """Reuse the shared informer to notify a waiter about named resources."""
        informer = self._get_informer(group, version, plural, namespace)
        if informer is None:
            return None
        return informer.subscribe(names, callback)

    def create_custom_object(
        self,
        group: str,
        version: str,
        namespace: str,
        plural: str,
        body: Dict[str, Any],
        *,
        retry: bool = True,
    ) -> Dict[str, Any]:
        """Create a namespaced custom resource."""
        if self._write_limiter:
            self._write_limiter.acquire()
        api = self.get_custom_objects_api() if retry else self._custom_objects_api_without_retries
        before = self._lookup_informer(group, version, plural, namespace)
        start_sequence = before.write_sequence if before else None
        obj = api.create_namespaced_custom_object(
            group=group,
            version=version,
            namespace=namespace,
            plural=plural,
            body=body,
        )
        informer = self._lookup_informer(group, version, plural, namespace)
        if informer:
            informer.track_write(obj, start_sequence=start_sequence if informer is before else None)
        return obj

    def get_custom_object(
        self,
        group: str,
        version: str,
        namespace: str,
        plural: str,
        name: str,
        *,
        use_cache: bool = True,
        allow_informer_start: bool = True,
    ) -> Optional[Dict[str, Any]]:
        """Get a namespaced custom resource by name.

        Tries the informer cache first when available and synced, unless
        ``use_cache`` is False. When ``allow_informer_start`` is False, only an
        already-running informer is consulted so unauthenticated paths (such as
        JWKS lookups) never lazily spawn background informer threads/watches.
        Returns None on 404.
        """
        informer = (
            self._get_informer(group, version, plural, namespace)
            if use_cache and allow_informer_start
            else self._lookup_informer(group, version, plural, namespace)
        )
        if use_cache and informer:
            cached = informer.get_if_synced(name)
            if cached is not None:
                return cached

        read_write_sequence = informer.write_sequence if informer else 0
        if self._read_limiter:
            self._read_limiter.acquire()
        try:
            obj = self.get_custom_objects_api().get_namespaced_custom_object(
                group=group,
                version=version,
                namespace=namespace,
                plural=plural,
                name=name,
            )
            if not isinstance(obj, dict):
                raise TypeError("Custom object GET returned a non-dict response")
            if informer:
                informer.observe_live_get(name, obj, read_write_sequence)
            return obj
        except ApiException as e:
            if e.status == 404:
                if informer:
                    informer.observe_live_get(name, None, read_write_sequence)
                return None
            raise

    def list_custom_objects(
        self,
        group: str,
        version: str,
        namespace: str,
        plural: str,
        label_selector: str = "",
        ignore_not_found: bool = True,
    ) -> List[Dict[str, Any]]:
        """List namespaced custom resources, returning the items list.

        Tries the informer cache first when available, synced, and the label
        selector falls within the supported in-memory grammar. Falls back to
        a direct API call (with rate limiting) otherwise.
        """
        informer = self._get_informer(group, version, plural, namespace)
        if informer:
            terms = parse_selector(label_selector)
            if terms is not None:
                cached = informer.list_if_synced()
                if cached is not None:
                    if not terms:
                        return cached
                    return [
                        obj
                        for obj in cached
                        if matches(obj.get("metadata", {}).get("labels") or {}, terms)
                    ]

        read_write_sequence = informer.write_sequence if informer else 0
        if self._read_limiter:
            self._read_limiter.acquire()
        try:
            resp = self.get_custom_objects_api().list_namespaced_custom_object(
                group=group,
                version=version,
                namespace=namespace,
                plural=plural,
                label_selector=label_selector,
            )
            items = resp.get("items", [])
            if informer:
                informer.observe_live_list(
                    items, read_write_sequence, complete=(not label_selector)
                )
            return items
        except ApiException as e:
            if e.status == 404 and ignore_not_found:
                return []
            raise

    def invalidate_custom_objects(
        self, group: str, version: str, plural: str, namespace: str
    ) -> None:
        """Invalidate reads after a mutation performed by an external control plane."""
        informer = self._lookup_informer(group, version, plural, namespace)
        if informer:
            informer.invalidate()

    def track_custom_object_write(
        self, group: str, version: str, plural: str, namespace: str, response: Any
    ) -> None:
        """Track a direct K8s write response on an existing informer without invalidating other objects."""
        informer = self._lookup_informer(group, version, plural, namespace)
        if informer:
            informer.track_write(response)

    def track_custom_object_delete(
        self,
        group: str,
        version: str,
        plural: str,
        namespace: str,
        name: str,
        response: Any = None,
    ) -> None:
        """Track deletion of one object on an existing informer without invalidating other objects."""
        informer = self._lookup_informer(group, version, plural, namespace)
        if informer:
            informer.track_delete(name, response)

    def track_custom_object_external_write(
        self,
        group: str,
        version: str,
        plural: str,
        namespace: str,
        name: str,
        *,
        expected_uid: Optional[str] = None,
        confirm: Optional[Callable[[Dict[str, Any]], bool]] = None,
        pre_delete_resource_version: Optional[str] = None,
        preserves_immutable: bool = False,
    ) -> None:
        """Track an external control-plane write to one object without invalidating other objects."""
        informer = self._lookup_informer(group, version, plural, namespace)
        if informer:
            informer.track_external_write(
                name,
                expected_uid=expected_uid,
                confirm=confirm,
                pre_delete_resource_version=pre_delete_resource_version,
                preserves_immutable=preserves_immutable,
            )

    def stop_informers(self) -> None:
        with self._informers_lock:
            for informer in self._informers.values():
                informer.stop()
            self._informers.clear()

    def list_custom_objects_all_namespaces(
        self,
        group: str,
        version: str,
        plural: str,
        label_selector: str = "",
    ) -> List[Dict[str, Any]]:
        """List custom resources across all namespaces, returning the items list.

        Direct API call only (cluster-scoped informers are not maintained).
        Used as a fallback to locate a sandbox when no namespace is known.
        """
        if self._read_limiter:
            self._read_limiter.acquire()
        try:
            resp = self.get_custom_objects_api().list_cluster_custom_object(
                group=group,
                version=version,
                plural=plural,
                label_selector=label_selector,
                _request_timeout=(10, 30),
            )
            return resp.get("items", [])
        except ApiException as e:
            if e.status == 404:
                return []
            raise

    def delete_custom_object(
        self,
        group: str,
        version: str,
        namespace: str,
        plural: str,
        name: str,
        grace_period_seconds: int = 0,
        propagation_policy: Optional[str] = None,
    ) -> None:
        """Delete a namespaced custom resource."""
        if self._write_limiter:
            self._write_limiter.acquire()
        response = self.get_custom_objects_api().delete_namespaced_custom_object(
            group=group,
            version=version,
            namespace=namespace,
            plural=plural,
            name=name,
            grace_period_seconds=grace_period_seconds,
            propagation_policy=propagation_policy,
        )
        informer = self._lookup_informer(group, version, plural, namespace)
        if informer:
            informer.track_delete(name, response)

    def patch_custom_object(
        self,
        group: str,
        version: str,
        namespace: str,
        plural: str,
        name: str,
        body: Dict[str, Any],
    ) -> Dict[str, Any]:
        """Patch a namespaced custom resource."""
        if self._write_limiter:
            self._write_limiter.acquire()
        obj = self.get_custom_objects_api().patch_namespaced_custom_object(
            group=group,
            version=version,
            namespace=namespace,
            plural=plural,
            name=name,
            body=body,
        )
        informer = self._lookup_informer(group, version, plural, namespace)
        if informer:
            informer.track_write(obj)
        return obj


    def get_pvc(
        self,
        namespace: str,
        name: str,
    ) -> Optional[Any]:
        """Read a PersistentVolumeClaim by name. Returns None on 404."""
        if self._read_limiter:
            self._read_limiter.acquire()
        try:
            return self.get_core_v1_api().read_namespaced_persistent_volume_claim(
                name=name,
                namespace=namespace,
            )
        except ApiException as e:
            if e.status == 404:
                return None
            raise

    def create_pvc(
        self,
        namespace: str,
        body: Any,
    ) -> Any:
        """Create a PersistentVolumeClaim."""
        if self._write_limiter:
            self._write_limiter.acquire()
        return self.get_core_v1_api().create_namespaced_persistent_volume_claim(
            namespace=namespace,
            body=body,
        )

    def list_pvcs(
        self,
        namespace: str,
        label_selector: str = "",
    ) -> List[Any]:
        """List PersistentVolumeClaims in a namespace, returning the items list."""
        if self._read_limiter:
            self._read_limiter.acquire()
        result = self.get_core_v1_api().list_namespaced_persistent_volume_claim(
            namespace=namespace,
            label_selector=label_selector,
        )
        return list(getattr(result, "items", []) or [])

    def delete_pvc(
        self,
        namespace: str,
        name: str,
        uid: Optional[str] = None,
    ) -> bool:
        """Delete a PersistentVolumeClaim by name.

        Return True when the delete was accepted and False when the claim was
        already gone (404). If ``uid`` is set, the API server rejects the
        delete with 409 when the claim has a different UID.
        """
        if self._write_limiter:
            self._write_limiter.acquire()
        kwargs: Dict[str, Any] = {}
        if uid:
            kwargs["body"] = client.V1DeleteOptions(preconditions=client.V1Preconditions(uid=uid))
        try:
            self.get_core_v1_api().delete_namespaced_persistent_volume_claim(
                name=name,
                namespace=namespace,
                **kwargs,
            )
            return True
        except ApiException as e:
            if e.status == 404:
                return False
            raise

    def patch_pvc(
        self,
        namespace: str,
        name: str,
        body: Any,
    ) -> Any:
        """Patch a PersistentVolumeClaim using strategic merge semantics.

        The pinned kubernetes-client picks ``application/json-patch+json`` by
        default (first entry in the generated content-type list) which would
        reject our merge-shaped body. Its generated high-level method does not
        accept a content-type override, so use the underlying ``ApiClient`` to
        preserve strategic-merge semantics for list fields like
        ``ownerReferences``.
        """
        if self._write_limiter:
            self._write_limiter.acquire()
        api_client = self.get_core_v1_api().api_client
        return api_client.call_api(
            "/api/v1/namespaces/{namespace}/persistentvolumeclaims/{name}",
            "PATCH",
            path_params={"namespace": namespace, "name": name},
            query_params=[],
            header_params={
                "Accept": "application/json",
                "Content-Type": "application/strategic-merge-patch+json",
            },
            body=body,
            post_params=[],
            files={},
            response_type="V1PersistentVolumeClaim",
            auth_settings=["BearerToken"],
            _return_http_data_only=True,
            collection_formats={},
        )


    def create_secret(self, namespace: str, body: Any) -> Any:
        """Create a namespaced Secret."""
        if self._write_limiter:
            self._write_limiter.acquire()
        return self.get_core_v1_api().create_namespaced_secret(
            namespace=namespace,
            body=body,
        )

    def delete_secret(self, namespace: str, name: str) -> None:
        """Delete a namespaced Secret, ignoring 404."""
        if self._write_limiter:
            self._write_limiter.acquire()
        try:
            self.get_core_v1_api().delete_namespaced_secret(
                name=name,
                namespace=namespace,
            )
        except ApiException as exc:
            if exc.status == 404:
                return
            raise


    def patch_pod_labels(
        self, namespace: str, name: str, labels: Dict[str, Optional[str]]
    ) -> Any:
        """Merge Pod labels, preserving null deletions and unrelated labels."""
        if self._write_limiter:
            self._write_limiter.acquire()
        # Explicitly select merge patch: the generated Pod API defaults to JSON patch.
        return self.get_core_v1_api().api_client.call_api(
            "/api/v1/namespaces/{namespace}/pods/{name}",
            "PATCH",
            path_params={"namespace": namespace, "name": name},
            query_params=[],
            header_params={
                "Accept": "application/json",
                "Content-Type": "application/merge-patch+json",
            },
            body={"metadata": {"labels": labels}},
            post_params=[],
            files={},
            response_type="V1Pod",
            auth_settings=["BearerToken"],
            _return_http_data_only=True,
            collection_formats={},
        )

    def list_pods(
        self,
        namespace: str,
        label_selector: str = "",
    ) -> List[Any]:
        """List pods in a namespace, returning the items list."""
        if self._read_limiter:
            self._read_limiter.acquire()
        resp = self.get_core_v1_api().list_namespaced_pod(
            namespace=namespace,
            label_selector=label_selector,
        )
        return resp.items

    def read_pod(self, namespace: str, name: str) -> Any | None:
        """Read a Pod by name, returning None when it no longer exists."""
        if self._read_limiter:
            self._read_limiter.acquire()
        try:
            return self.get_core_v1_api().read_namespaced_pod(
                namespace=namespace,
                name=name,
            )
        except ApiException as exc:
            if exc.status == 404:
                return None
            raise

    def read_runtime_class(self, name: str) -> Any:
        """Read a RuntimeClass from the cluster."""
        if self._read_limiter:
            self._read_limiter.acquire()
        return self.get_node_v1_api().read_runtime_class(name)
