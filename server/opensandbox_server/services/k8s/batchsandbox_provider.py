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
BatchSandbox-based workload provider implementation.
"""

import logging
import json
import shlex
from copy import deepcopy
from datetime import datetime, timezone
from typing import TYPE_CHECKING, Callable, Dict, List, Any, Mapping, Optional

from fastapi import HTTPException, status

from kubernetes.client import ApiException
from urllib3.exceptions import HTTPError

from opensandbox_server.config import (
    AppConfig,
    EGRESS_MODE_FORWARD,
    INGRESS_MODE_GATEWAY,
)
from opensandbox_server.extensions.keys import BOOTSTRAP_EXECD_ISOLATION_KEY
from opensandbox_server.services.constants import (
    BATCHSANDBOX_NAME_LABEL,
    EXECD_ACCESS_TOKEN_ENV,
    OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT,
    SANDBOX_MANAGED_PVCS_ANNOTATION,
    SANDBOX_SECURE_ACCESS_ANNOTATION_KEY,
    SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY,
    SandboxErrorCodes,
)
from opensandbox_server.services.helpers import (
    format_ingress_endpoint,
    is_egress_forward_mode,
)
from opensandbox_server.api.schema import (
    AllocationSummary,
    CreateSandboxRequest,
    Endpoint,
    ImageSpec,
    PlatformSpec,
    Volume,
)
from opensandbox_server.services.k8s.image_pull_secret_helper import (
    build_image_pull_secret,
    build_image_pull_secret_name,
    merge_image_pull_secrets,
)
from opensandbox_server.services.k8s.batchsandbox_template import BatchSandboxTemplateManager
from opensandbox_server.services.k8s.client import (
    K8sClient,
    OPENSANDBOX_API_GROUP,
    OPENSANDBOX_API_VERSION,
    POOL_AUTO_ASSIGN_REF,
    POOL_KIND,
    POOL_PLURAL,
)
from opensandbox_server.services.egress_signing import (
    build_egress_signing_secret,
    build_egress_signing_secret_name,
    generate_sidecar_signing_material,
)
from opensandbox_server.services.k8s.egress_helper import (
    apply_egress_to_spec,
    build_egress_signing_rotation_patch,
    current_egress_signing_secret_name,
    reject_quarantine_pause_resume,
    validate_egress_signing_pod_spec,
    validate_forward_mode_pod_spec,
    validate_scan_quarantine_pod_spec,
    validate_scan_sidecar_spec,
    workload_has_egress_signing,
)
from opensandbox_server.services.k8s.workload_mapper import (
    allocated_pod_names,
    extract_confirmed_pool_allocation_from_workload,
)
from opensandbox_server.services.validators import DNS_SUBDOMAIN_RE, ensure_egress_runtime_compatible
from opensandbox_server.services.k8s.runtime_class import (
    RuntimeClassLookupError,
    is_gvisor_handler,
    source_pod_runtime,
)
from opensandbox_server.services.k8s.provider_common import (
    DEFAULT_ENTRYPOINT,
    _build_execd_init_container,
    _build_main_container,
    _container_to_dict,
    _extract_platform_unschedulable_message_from_pod,
    _workload_platform_constraint_scope,
)
from opensandbox_server.services.k8s.status_helpers import (
    IMAGE_PULL_CONDITION_REASONS,
    IMAGE_PULL_FAILING_REASON,
    POOL_CAPACITY_EXHAUSTED_REASON,
)
from opensandbox_server.services.k8s.windows_profile import (
    apply_windows_profile_arch_selector,
    apply_windows_profile_overrides,
    is_windows_profile,
    validate_windows_profile_resource_limits,
)
from opensandbox_server.services.k8s.volume_helper import apply_volumes_to_pod_spec
from opensandbox_server.services.k8s.workload_provider import (
    EgressWorkloadSettings,
    WorkloadProvider,
)
from opensandbox_server.services.runtime_resolver import SecureRuntimeResolver

if TYPE_CHECKING:
    from opensandbox_server.services.k8s.pool_service import PoolService

logger = logging.getLogger(__name__)

POD_NAME_PREFIX_KEY = "kubernetes.podNamePrefix"

# The controller overlays these labels when recreating a dedicated Pod. Keeping
# the overrides in object metadata avoids incrementing spec.generation, which
# is also used to acknowledge pause/resume requests.
POD_LABEL_OVERRIDES_ANNOTATION = "sandbox.opensandbox.io/pod-label-overrides"
# The overrides annotation is rewritten whole, so each write is fenced by the
# resourceVersion it was merged from and retried on a conflict.
POD_LABEL_OVERRIDES_WRITE_ATTEMPTS = 5


_PUBLIC_STATE_BY_PHASE = {
    "Pending": "Pending",
    "Succeed": "Running",
    "Running": "Running",
    "Pausing": "Pausing",
    "Paused": "Paused",
    "Resuming": "Resuming",
    "Failed": "Failed",
    # A workload whose main container exited 0 is terminal; report it with the
    # existing terminal vocabulary instead of a running state.
    "Completed": "Terminated",
}

# The condition the controller turns on when a sandbox enters each phase. False
# conditions are dropped, so its lastTransitionTime marks the phase change.
_TRANSITION_CONDITIONS_BY_PHASE = {
    "Succeed": ["Ready"],
    "Running": ["Ready"],
    "Pausing": ["Progressing"],
    "Paused": ["Paused"],
    "Resuming": ["Progressing"],
    "Failed": ["PodFailed", "ResumeFailed", "PauseFailed"],
}


def _template_readiness_probe(container: Dict[str, Any]) -> Optional[Dict[str, Any]]:
    """Resolve named probe ports before the runtime replaces the template container."""
    probe = deepcopy(container.get("readinessProbe"))
    if not isinstance(probe, dict):
        return None

    for handler in ("httpGet", "tcpSocket"):
        action = probe.get(handler)
        if not isinstance(action, dict) or not isinstance(action.get("port"), str):
            continue
        for port in container.get("ports") or []:
            if not isinstance(port, dict) or port.get("name") != action["port"]:
                continue
            number = port.get("containerPort")
            if isinstance(number, int):
                action["port"] = number
                return probe
    return probe


def _merge_security_context(
    template_sc: Dict[str, Any], runtime_sc: Dict[str, Any]
) -> Dict[str, Any]:
    """Merge the template's container securityContext into the runtime one.

    Nested dicts (capabilities, seccompProfile, ...) merge recursively so a
    template member on one key (e.g. capabilities.add) survives even when the
    runtime populates another key of the same field (e.g. capabilities.drop from
    network-policy wiring). On actual conflicting leaves, the runtime value wins.
    """
    merged = dict(template_sc)
    for key, runtime_value in runtime_sc.items():
        template_value = merged.get(key)
        if isinstance(runtime_value, dict) and isinstance(template_value, dict):
            merged[key] = _merge_security_context(template_value, runtime_value)
        else:
            merged[key] = runtime_value
    return merged


class BatchSandboxProvider(WorkloadProvider):
    expiration_field = "expireTime"

    def __init__(
        self,
        k8s_client: K8sClient,
        app_config: Optional[AppConfig] = None,
    ):
        self.metadata_sync_pods = bool(
            app_config and app_config.kubernetes and app_config.kubernetes.metadata_sync_pods
        )
        self.k8s_client = k8s_client
        self.ingress_config = app_config.ingress if app_config else None
        self.egress_config = app_config.egress if app_config else None

        k8s_config = app_config.kubernetes if app_config else None
        template_file_path = k8s_config.batchsandbox_template_file if k8s_config else None
        if template_file_path:
            logger.info(f"Using BatchSandbox template file: {template_file_path}")
        self.execd_init_resources = k8s_config.execd_init_resources if k8s_config else None
        self.image_pull_policy = k8s_config.image_pull_policy if k8s_config else "IfNotPresent"
        self.execd_run_as_init = bool(app_config and app_config.runtime.execd_run_as_init)
        self._execd_token_manager: Optional[Any] = None

        self.resolver = SecureRuntimeResolver(app_config) if app_config else None
        self.runtime_class = (
            self.resolver.get_k8s_runtime_class() if self.resolver else None
        )

        self.group = "sandbox.opensandbox.io"
        self.version = "v1alpha1"
        self.plural = "batchsandboxes"

        self.template_manager = BatchSandboxTemplateManager(template_file_path)
        self._warn_on_restartable_template_policy()

    def set_execd_token_manager(self, manager: Optional[Any]) -> None:
        self._execd_token_manager = manager

    def sync_pod_metadata_labels(
        self, workload: Dict[str, Any], namespace: str, patch: Dict[str, Optional[str]]
    ) -> None:
        """Update dedicated Pod labels and metadata-only recreation overrides."""
        if not self.metadata_sync_pods or not patch or workload.get("spec", {}).get("poolRef"):
            return
        name = workload["metadata"]["name"]
        self._merge_pod_label_overrides(workload, namespace, patch)
        pods = self.k8s_client.list_pods(namespace, label_selector=f"{BATCHSANDBOX_NAME_LABEL}={name}")
        uid = workload["metadata"]["uid"]
        for pod in pods:
            if not any(ref.controller and ref.uid == uid for ref in pod.metadata.owner_references or []):
                continue
            try:
                self.k8s_client.patch_pod_labels(namespace, pod.metadata.name, patch)
            except ApiException as exc:
                if exc.status != 404:
                    raise
                # The controller applies the durable overlay when it recreates the Pod.
                logger.debug(f"Dedicated Pod {pod.metadata.name} not present; label override persisted")

    def _merge_pod_label_overrides(
        self, workload: Dict[str, Any], namespace: str, patch: Dict[str, Optional[str]]
    ) -> None:
        """Merge ``patch`` into the overrides annotation without losing a concurrent write."""
        # Persist the overlay on the BatchSandbox metadata, not spec.template:
        # a spec generation bump can replay an already-failed pause request.
        name = workload["metadata"]["name"]
        for attempt in range(1, POD_LABEL_OVERRIDES_WRITE_ATTEMPTS + 1):
            metadata = workload["metadata"]
            annotations = metadata.get("annotations") or {}
            overrides = json.loads(annotations.get(POD_LABEL_OVERRIDES_ANNOTATION, "{}"))
            if not isinstance(overrides, dict):
                raise ValueError("invalid Pod label overrides annotation")
            overrides.update(patch)
            try:
                self.k8s_client.patch_custom_object(
                    group=self.group, version=self.version, namespace=namespace,
                    plural=self.plural, name=name,
                    body={"metadata": {
                        "resourceVersion": metadata["resourceVersion"],
                        "annotations": {
                            POD_LABEL_OVERRIDES_ANNOTATION: json.dumps(overrides, sort_keys=True),
                        },
                    }},
                )
                return
            except ApiException as exc:
                if exc.status != 409 or attempt == POD_LABEL_OVERRIDES_WRITE_ATTEMPTS:
                    raise
            # The informer may not have seen the write that caused the conflict.
            current = self.k8s_client.get_custom_object(
                group=self.group, version=self.version, namespace=namespace,
                plural=self.plural, name=name, use_cache=False,
            )
            if current is None:
                raise ApiException(status=404, reason=f"BatchSandbox {name} not found")
            workload = current

    def supports_image_auth(self) -> bool:
        return True

    @staticmethod
    def _validate_execd_isolation_template(
        security_context: Optional[Dict[str, Any]],
    ) -> None:
        capabilities = (security_context or {}).get("capabilities")
        drops = capabilities.get("drop") if isinstance(capabilities, dict) else None
        if isinstance(drops, list) and any(
            isinstance(capability, str)
            and capability.upper().removeprefix("CAP_") == "SYS_ADMIN"
            for capability in drops
        ):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        "execd isolation requires SYS_ADMIN, which the BatchSandbox "
                        "template explicitly drops. Disable execd isolation for this sandbox."
                    ),
                },
            )

    def validate_create_request(
        self, request: CreateSandboxRequest, namespace: str
    ) -> dict[str, Any] | None:
        extensions = request.extensions or {}
        pool_ref = extensions.get("poolRef", "").strip()
        prefix = extensions.get(POD_NAME_PREFIX_KEY)
        if prefix is not None:
            template_spec = self.template_manager.get_base_template().get("spec") or {}
            if extensions.get("poolRef") or template_spec.get("poolRef"):
                raise ValueError(f"{POD_NAME_PREFIX_KEY} cannot be used with a request or template poolRef")
            if len(prefix) > 126 or not DNS_SUBDOMAIN_RE.fullmatch(prefix):
                raise ValueError(f"{POD_NAME_PREFIX_KEY} must be a lowercase DNS subdomain of at most 126 characters")
        if not pool_ref:
            if extensions.get(BOOTSTRAP_EXECD_ISOLATION_KEY) == "enable":
                _, _, security_context, _ = self._extract_template_pod_extras()
                self._validate_execd_isolation_template(security_context)
            return None
        if is_egress_forward_mode(self.egress_config) or (self.egress_config is not None and self.egress_config.scan_detection.mode != "off"):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        'Pool mode (extensions.poolRef) is not supported when egress.mode = "forward" '
                        "because pooled pods are pre-created without per-sandbox egress attachment."
                    ),
                },
            )
        if request.network_policy is not None:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        "networkPolicy cannot be used together with extensions.poolRef "
                        "because pooled pods are pre-created. Remove 'networkPolicy' "
                        "from the request or use template mode."
                    ),
                },
            )
        if request.credential_proxy and request.credential_proxy.enabled:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        "credentialProxy.enabled cannot be used together with "
                        "extensions.poolRef because pooled pods are pre-created. "
                        "Disable credential proxy or use template mode."
                    ),
                },
            )
        if request.secure_access:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        "secureAccess cannot be used together with extensions.poolRef "
                        "because pooled pods are pre-created: execd cannot receive the "
                        "sandbox token at startup, so the pod-IP path would stay open. "
                        "Use template mode."
                    ),
                },
            )
        if request.volumes:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        "Pool mode (extensions.poolRef) does not support volumes. "
                        "Remove 'volumes' from the request or use template mode."
                    ),
                },
            )
        if request.platform is not None:
            raise ValueError(
                "platform is not supported together with extensions.poolRef yet. "
                "Pool-level platform modeling is not available in this iteration."
            )
        if pool_ref != POOL_AUTO_ASSIGN_REF:
            return self._ensure_pool_ref_exists(pool_ref, namespace)
        return None

    def _ensure_pool_ref_exists(self, pool_ref: str, namespace: str) -> dict[str, Any]:
        """Validate that the referenced Pool exists before creating a BatchSandbox."""
        try:
            pool = self.k8s_client.get_custom_object(
                group=OPENSANDBOX_API_GROUP,
                version=OPENSANDBOX_API_VERSION,
                namespace=namespace,
                plural=POOL_PLURAL,
                name=pool_ref,
            )
        except Exception as e:
            logger.exception(f"Failed to validate poolRef {pool_ref}")
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.K8S_POOL_API_ERROR,
                    "message": f"Failed to validate pool '{pool_ref}': {str(e)}",
                },
            ) from e

        if pool is None:
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail={
                    "code": SandboxErrorCodes.K8S_POOL_NOT_FOUND,
                    "message": f"Pool '{pool_ref}' not found.",
                },
            )
        return pool

    def get_allocation(self, workload: Any) -> Optional[AllocationSummary]:
        return extract_confirmed_pool_allocation_from_workload(
            workload, verify_source=self._source_pool_owns_pods
        )

    def _source_pool_owns_pods(self, namespace: str, name: str, pods: list[str]) -> bool:
        try:
            pool = self.k8s_client.get_custom_object(
                group=OPENSANDBOX_API_GROUP,
                version=OPENSANDBOX_API_VERSION,
                namespace=namespace,
                plural=POOL_PLURAL,
                name=name,
                use_cache=False,
            )
            metadata = (pool or {}).get("metadata") or {}
            uid = metadata.get("uid")
            if not uid or metadata.get("deletionTimestamp"):
                return False
            for pod_name in pods:
                pod = self.k8s_client.read_pod(namespace, pod_name)
                if pod is None or pod.metadata.deletion_timestamp:
                    return False
                if not any(
                    ref.controller
                    and ref.api_version == f"{OPENSANDBOX_API_GROUP}/{OPENSANDBOX_API_VERSION}"
                    and ref.kind == POOL_KIND
                    and ref.name == name
                    and ref.uid == uid
                    for ref in pod.metadata.owner_references or []
                ):
                    return False
            return True
        except (ApiException, HTTPError):
            logger.debug("Could not verify source Pool ownership", exc_info=True)
            return False

    def get_allocated_pod_names(self, workload: Any) -> List[str]:
        return allocated_pod_names(workload)

    def create_pool_service(self, namespace: str) -> Optional["PoolService"]:
        from opensandbox_server.services.k8s.pool_service import PoolService

        return PoolService(self.k8s_client, namespace=namespace)

    def create_workload(
        self,
        sandbox_id: str,
        namespace: str,
        image_spec: Optional[ImageSpec],
        entrypoint: Optional[List[str]],
        env: Mapping[str, Optional[str]],
        resource_limits: Dict[str, str],
        labels: Dict[str, str],
        expires_at: Optional[datetime],
        execd_image: str,
        extensions: Optional[Dict[str, str]] = None,
        egress_settings: Optional[EgressWorkloadSettings] = None,
        volumes: Optional[List[Volume]] = None,
        platform: Optional[PlatformSpec] = None,
        annotations: Optional[Dict[str, str]] = None,
        resource_requests: Optional[Dict[str, str]] = None,
        egress_signing_private_pem: Optional[str] = None,
    ) -> Dict[str, Any]:
        """Create a BatchSandbox in template mode or pool mode."""
        extensions = extensions or {}
        windows_profile = is_windows_profile(platform)

        if self.runtime_class:
            logger.info(f"Using Kubernetes RuntimeClass '{self.runtime_class}' for sandbox {sandbox_id}")

        if extensions.get("poolRef"):
            if platform is not None:
                raise ValueError(
                    "platform is not supported together with extensions.poolRef yet. "
                    "Pool-level platform modeling is not available in this iteration."
                )
            if volumes:
                raise ValueError(
                    "Pool mode does not support volumes. "
                    "Remove 'volumes' from request or use template mode."
                )
            if egress_settings is not None:
                if egress_settings.mode == EGRESS_MODE_FORWARD:
                    raise ValueError(
                        'Pool mode (extensions.poolRef) is not supported when egress.mode = "forward".'
                    )
                raise ValueError(
                    "Pool mode does not support networkPolicy. "
                    "Remove 'networkPolicy' from request or use template mode."
                )
            return self._create_workload_from_pool(
                batchsandbox_name=sandbox_id,
                namespace=namespace,
                labels=labels,
                pool_ref=extensions["poolRef"],
                expires_at=expires_at,
                entrypoint=entrypoint,
                env=env,
                annotations=annotations,
            )

        if image_spec is None:
            raise ValueError("image is required when extensions.poolRef is not set.")
        entrypoint = entrypoint or []

        extra_volumes, extra_mounts, extra_security_context, readiness_probe = (
            self._extract_template_pod_extras()
        )
        isolation_enabled = extensions.get(BOOTSTRAP_EXECD_ISOLATION_KEY) == "enable"
        if isolation_enabled:
            self._validate_execd_isolation_template(extra_security_context)

        if windows_profile:
            if self._execd_token_manager is not None:
                raise ValueError(
                    "Windows sandbox profile is not supported when execd.auth_signing_key_file is enabled"
                )
            validate_windows_profile_resource_limits(resource_limits)

        has_egress = egress_settings is not None
        is_forward = egress_settings is not None and egress_settings.mode == EGRESS_MODE_FORWARD
        if (is_forward or (egress_settings is not None and egress_settings.scan_quarantine)) and windows_profile:
            reason = 'egress.mode = "forward"' if is_forward else "scan quarantine is enabled"
            raise ValueError(
                f"Windows sandbox profile is not supported when {reason}: "
                "it requires privileged mode, NET_ADMIN, and NET_RAW"
            )
        disable_ipv6_for_egress = (
            egress_settings.disable_ipv6 if egress_settings is not None else False
        )
        init_container = _build_execd_init_container(
            execd_image,
            self.execd_init_resources,
            disable_ipv6_for_egress=disable_ipv6_for_egress,
        )
        
        main_env: Dict[str, Optional[str]] = dict(env)
        main_env["OPENSANDBOX_ID"] = sandbox_id
        if self._execd_token_manager is not None:
            main_env[EXECD_ACCESS_TOKEN_ENV] = self._execd_token_manager.mint_env_value()
        if self.execd_run_as_init:
            main_env["EXECD_INIT"] = "1"
        if egress_settings is not None and egress_settings.credential_proxy_enabled:
            main_env[OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT] = "true"

        main_container = _build_main_container(
            image_spec=image_spec,
            entrypoint=entrypoint,
            env=main_env,
            resource_limits=resource_limits,
            has_network_policy=has_egress,
            drop_net_raw=is_forward or (egress_settings is not None and egress_settings.scan_quarantine),
            isolation_enabled=isolation_enabled,
            image_pull_policy=self.image_pull_policy,
            resource_requests=resource_requests or None,
        )
        
        containers = [_container_to_dict(main_container)]
        if readiness_probe is not None:
            containers[0].setdefault("readinessProbe", readiness_probe)
        pod_volumes = [
            {
                "name": "opensandbox-bin",
                "emptyDir": {}
            }
        ]
        if (extensions or {}).get(BOOTSTRAP_EXECD_ISOLATION_KEY) == "enable":
            pod_volumes.append({
                "name": "isolation-upper",
                "emptyDir": {}
            })
        pod_spec = {
            "automountServiceAccountToken": False,
            "initContainers": [_container_to_dict(init_container)],
            "containers": containers,
            "volumes": pod_volumes,
            # A kubelet in-place container restart recreates the container from
            # the image: the writable layer and in-memory state are wiped while
            # the sandbox keeps reporting healthy. Restarting is never a
            # meaningful recovery for a sandbox, so default to Never unless the
            # template explicitly opts into a restartable policy.
            "restartPolicy": self._template_restart_policy() or "Never",
        }
        if windows_profile:
            apply_windows_profile_overrides(
                pod_spec=pod_spec,
                entrypoint=entrypoint,
                env=main_env,
                resource_limits=resource_limits,
                disable_ipv6_for_egress=disable_ipv6_for_egress,
                resource_requests=resource_requests or None,
            )
            template = self.template_manager.peek_base_template()
            template_spec = (
                template.get("spec", {})
                .get("template", {})
                .get("spec", {})
            )
            apply_windows_profile_arch_selector(
                pod_spec=pod_spec,
                template_spec=template_spec if isinstance(template_spec, dict) else {},
                platform=platform,
            )
        else:
            self._apply_platform_node_selector(pod_spec, platform)

        containers = pod_spec.get("containers", [])
        if self.runtime_class:
            pod_spec["runtimeClassName"] = self.runtime_class

        apply_egress_to_spec(
            containers=containers,
            egress_settings=egress_settings,
            sandbox_id=sandbox_id,
            pod_volumes=pod_spec["volumes"],
            init_containers=pod_spec["initContainers"],
        )

        if volumes:
            apply_volumes_to_pod_spec(pod_spec, volumes)

        spec: Dict[str, Any] = {
            "replicas": 1,
            "template": {
                "metadata": {
                    "labels": labels,
                    "annotations": {
                        k: v
                        for k, v in (annotations or {}).items()
                        if k
                        not in (
                            SANDBOX_MANAGED_PVCS_ANNOTATION,
                            SANDBOX_SECURE_ACCESS_ANNOTATION_KEY,
                            SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY,
                        )
                    },
                },
                "spec": pod_spec,
            },
        }

        if POD_NAME_PREFIX_KEY in extensions:
            spec["podNamePrefix"] = extensions[POD_NAME_PREFIX_KEY]

        runtime_manifest = {
            "apiVersion": f"{self.group}/{self.version}",
            "kind": "BatchSandbox",
            "metadata": {
                "name": sandbox_id,
                "namespace": namespace,
                "labels": labels,
            },
            "spec": spec,
        }
        if annotations:
            runtime_manifest["metadata"]["annotations"] = annotations

        trusted_scan_init = deepcopy(pod_spec.get("initContainers") or [])
        batchsandbox = self.template_manager.merge_with_runtime_values(runtime_manifest)
        if expires_at is None:
            batchsandbox["spec"].pop("expireTime", None)
        else:
            batchsandbox["spec"]["expireTime"] = expires_at.isoformat()
        self._merge_pod_spec_extras(
            batchsandbox, extra_volumes, extra_mounts, extra_security_context
        )
        merged_spec = batchsandbox.get("spec") or {}
        merged_pod_spec = merged_spec.get("template", {}).get("spec", {})
        if image_spec.auth:
            merged_pod_spec["imagePullSecrets"] = merge_image_pull_secrets(
                merged_pod_spec.get("imagePullSecrets"),
                build_image_pull_secret_name(sandbox_id),
            )
        ensure_egress_runtime_compatible(
            egress_settings.network_policy if egress_settings is not None else None,
            effective_runtime_class=merged_pod_spec.get("runtimeClassName"),
            egress_required=egress_settings is not None,
        )
        if is_forward:
            if merged_spec.get("poolRef"):
                raise ValueError(
                    'BatchSandbox template cannot set spec.poolRef when egress.mode = "forward"'
                )
            if merged_spec.get("shardPatches"):
                raise ValueError(
                    'BatchSandbox template cannot set spec.shardPatches when egress.mode = "forward"'
                )
            validate_forward_mode_pod_spec(merged_pod_spec)
        if egress_settings is not None:
            if egress_settings.signing_key_secret_name:
                validate_egress_signing_pod_spec(merged_pod_spec)
            validate_scan_sidecar_spec(merged_pod_spec, egress_settings)
            if egress_settings.scan_env and (merged_spec.get("poolRef") or merged_spec.get("shardPatches")):
                raise ValueError("scan detection cannot use poolRef or shardPatches")
        if egress_settings is not None and egress_settings.scan_quarantine:
            if merged_spec.get("poolRef") or merged_spec.get("shardPatches"):
                raise ValueError("scan quarantine cannot use poolRef or shardPatches")
            validate_scan_quarantine_pod_spec(merged_pod_spec, trusted_scan_init)
        if platform is not None and not windows_profile:
            WorkloadProvider.ensure_platform_compatible_with_affinity(merged_pod_spec, platform)

        created = self.k8s_client.create_custom_object(
            group=self.group,
            version=self.version,
            namespace=namespace,
            plural=self.plural,
            body=batchsandbox,
        )

        if image_spec.auth:
            secret = build_image_pull_secret(
                sandbox_id=sandbox_id,
                image_uri=image_spec.uri,
                auth=image_spec.auth,
                owner_uid=created["metadata"]["uid"],
                owner_api_version=f"{self.group}/{self.version}",
                owner_kind="BatchSandbox",
            )
            try:
                self.k8s_client.create_secret(namespace=namespace, body=secret)
                logger.info(f"Created imagePullSecret for sandbox {sandbox_id}")
            except Exception:
                logger.warning(f"Failed to create imagePullSecret for sandbox {sandbox_id}, rolling back BatchSandbox")
                try:
                    self.k8s_client.delete_custom_object(
                        group=self.group,
                        version=self.version,
                        namespace=namespace,
                        plural=self.plural,
                        name=sandbox_id,
                        grace_period_seconds=0,
                        propagation_policy=self._deletion_propagation_policy(batchsandbox),
                    )
                except Exception as del_exc:
                    logger.warning(f"Failed to rollback BatchSandbox {sandbox_id}: {del_exc}")
                raise

        if egress_signing_private_pem and egress_settings is not None and egress_settings.signing_kid:
            signing_secret = build_egress_signing_secret(
                sandbox_id=sandbox_id,
                private_pem=egress_signing_private_pem,
                kid=egress_settings.signing_kid,
                owner_uid=created["metadata"]["uid"],
                owner_api_version=f"{self.group}/{self.version}",
                owner_kind="BatchSandbox",
                owner_name=created["metadata"]["name"],
                secret_name=egress_settings.signing_key_secret_name,
            )
            try:
                self.k8s_client.create_secret(namespace=namespace, body=signing_secret)
                logger.info(f"Created egress signing Secret for sandbox {sandbox_id}")
            except Exception:
                logger.warning(
                    f"Failed to create egress signing Secret for sandbox {sandbox_id}, "
                    "rolling back BatchSandbox"
                )
                if image_spec.auth:
                    try:
                        self.k8s_client.delete_secret(
                            namespace=namespace,
                            name=build_image_pull_secret_name(sandbox_id),
                        )
                    except Exception as secret_del_exc:
                        logger.warning(
                            f"Failed to cleanup imagePullSecret for sandbox {sandbox_id}: {secret_del_exc}"
                        )
                try:
                    self.k8s_client.delete_custom_object(
                        group=self.group,
                        version=self.version,
                        namespace=namespace,
                        plural=self.plural,
                        name=sandbox_id,
                        grace_period_seconds=0,
                        propagation_policy=self._deletion_propagation_policy(batchsandbox),
                    )
                except Exception as del_exc:
                    logger.warning(f"Failed to rollback BatchSandbox {sandbox_id}: {del_exc}")
                raise

        return {
            "name": created["metadata"]["name"],
            "uid": created["metadata"]["uid"],
            "apiVersion": f"{self.group}/{self.version}",
            "kind": "BatchSandbox",
        }

    def _apply_platform_node_selector(
        self,
        pod_spec: Dict[str, Any],
        platform: Optional[PlatformSpec],
    ) -> None:
        if platform is None:
            return

        template = self.template_manager.peek_base_template()
        template_spec = (
            template.get("spec", {})
            .get("template", {})
            .get("spec", {})
        )
        WorkloadProvider.apply_platform_node_selector(
            pod_spec=pod_spec,
            template_spec=template_spec if isinstance(template_spec, dict) else {},
            platform=platform,
        )

    def _create_workload_from_pool(
        self,
        batchsandbox_name: str,
        namespace: str,
        labels: Dict[str, str],
        pool_ref: str,
        expires_at: Optional[datetime],
        entrypoint: Optional[List[str]],
        env: Mapping[str, Optional[str]],
        annotations: Optional[Dict[str, str]] = None,
    ) -> Dict[str, Any]:
        """Create an interactive BatchSandbox task in an existing on-demand Pool."""
        entrypoint = entrypoint or DEFAULT_ENTRYPOINT
        spec: Dict[str, Any] = {
            "replicas": 1,
            "poolRef": pool_ref,
            "taskTemplate": self._build_task_template(
                entrypoint,
                env,
                batchsandbox_name,
            ),
        }
        if expires_at is not None:
            spec["expireTime"] = expires_at.isoformat()
        runtime_manifest = {
            "apiVersion": f"{self.group}/{self.version}",
            "kind": "BatchSandbox",
            "metadata": {
                "name": batchsandbox_name,
                "namespace": namespace,
                "labels": labels,
            },
            "spec": spec,
        }
        if annotations:
            runtime_manifest["metadata"]["annotations"] = annotations

        created = self.k8s_client.create_custom_object(
            group=self.group,
            version=self.version,
            namespace=namespace,
            plural=self.plural,
            body=runtime_manifest,
        )
        
        return {
            "name": created["metadata"]["name"],
            "uid": created["metadata"]["uid"],
            "apiVersion": f"{self.group}/{self.version}",
            "kind": "BatchSandbox",
        }

    def _template_restart_policy(self) -> Optional[str]:
        """Explicit restartPolicy from the user's BatchSandbox template, if any.

        Returned as the runtime value so it survives the runtime-wins deep
        merge; None means the template is silent and the Never default applies.
        """
        template = self.template_manager.peek_base_template()
        template_spec = template.get("spec", {}).get("template", {}).get("spec", {})
        if not isinstance(template_spec, dict):
            return None
        policy = template_spec.get("restartPolicy")
        if isinstance(policy, str) and policy:
            return policy
        return None

    def _warn_on_restartable_template_policy(self) -> None:
        """Surface the in-place-restart footgun once at startup, at template load.

        A restartable policy is honored as an explicit opt-out of the Never
        default, but a kubelet container restart recreates the container from
        its image: the writable layer and in-memory state are wiped while the
        sandbox keeps reporting healthy.
        """
        policy = self._template_restart_policy()
        if policy and policy != "Never":
            logger.warning(
                f"BatchSandbox template sets restartPolicy={policy}: in-place container "
                "restarts will silently reset sandbox state (writable layer, "
                "in-memory data) while the sandbox keeps reporting healthy."
            )

    def _extract_template_pod_extras(
        self,
    ) -> tuple[
        list[Dict[str, Any]], list[Dict[str, Any]], Optional[Dict[str, Any]], Optional[Dict[str, Any]]
    ]:
        """Extract template fields that would otherwise be lost when runtime lists replace them."""
        template = self.template_manager.peek_base_template()
        spec = template.get("spec", {}) if isinstance(template, dict) else {}
        template_spec = spec.get("template", {}).get("spec", {})
        extra_volumes = deepcopy(template_spec.get("volumes", []) or [])

        extra_mounts: list[Dict[str, Any]] = []
        extra_security_context: Optional[Dict[str, Any]] = None
        readiness_probe = None
        containers = template_spec.get("containers", []) or []
        if containers:
            target = None
            for container in containers:
                if container.get("name") == "sandbox":
                    target = container
                    # Do not inherit a sidecar's probe through the first-container fallback.
                    readiness_probe = _template_readiness_probe(container)
                    break
            if target is None:
                target = containers[0]
            extra_mounts = deepcopy(target.get("volumeMounts", []) or [])
            security_context = target.get("securityContext")
            if isinstance(security_context, dict):
                extra_security_context = deepcopy(security_context)

        if not isinstance(extra_volumes, list):
            extra_volumes = []
        if not isinstance(extra_mounts, list):
            extra_mounts = []
        return extra_volumes, extra_mounts, extra_security_context, readiness_probe

    def _merge_pod_spec_extras(
        self,
        batchsandbox: Dict[str, Any],
        extra_volumes: list[Dict[str, Any]],
        extra_mounts: list[Dict[str, Any]],
        extra_security_context: Optional[Dict[str, Any]] = None,
    ) -> None:
        try:
            spec = batchsandbox["spec"]["template"]["spec"]
        except KeyError:
            return

        volumes = spec.get("volumes", []) or []
        if isinstance(volumes, list) and extra_volumes:
            existing = {v.get("name") for v in volumes if isinstance(v, dict)}
            for vol in extra_volumes:
                if not isinstance(vol, dict):
                    continue
                name = vol.get("name")
                if not name or name in existing:
                    continue
                volumes.append(vol)
                existing.add(name)
            spec["volumes"] = volumes

        containers = spec.get("containers", []) or []
        if not containers or not isinstance(containers, list):
            return
        main_container = containers[0]
        if extra_security_context and isinstance(main_container, dict):
            # Runtime leaves win and nested dicts merge, except capability drops:
            # preserve administrator restrictions alongside runtime requirements.
            # Fill the whole context when the runtime sets none.
            runtime_security_context = main_container.get("securityContext")
            if isinstance(runtime_security_context, dict):
                merged_security_context = _merge_security_context(
                    extra_security_context, runtime_security_context
                )
                template_capabilities = extra_security_context.get("capabilities")
                runtime_capabilities = runtime_security_context.get("capabilities")
                if isinstance(template_capabilities, dict) and isinstance(runtime_capabilities, dict):
                    template_drop = template_capabilities.get("drop")
                    runtime_drop = runtime_capabilities.get("drop")
                    if isinstance(template_drop, list) and isinstance(runtime_drop, list):
                        merged_security_context["capabilities"]["drop"] = list(
                            dict.fromkeys(template_drop + runtime_drop)
                        )
                main_container["securityContext"] = merged_security_context
            else:
                main_container["securityContext"] = extra_security_context
        mounts = main_container.get("volumeMounts", []) or []
        if isinstance(mounts, list) and extra_mounts:
            # Skip volumes the runtime already mounts, but let the template
            # mount one volume at several paths (e.g. ConfigMap subPaths).
            runtime_names = {m.get("name") for m in mounts if isinstance(m, dict)}
            mount_paths = {m.get("mountPath") for m in mounts if isinstance(m, dict)}
            for mnt in extra_mounts:
                if not isinstance(mnt, dict):
                    continue
                name = mnt.get("name")
                if not name or name in runtime_names or mnt.get("mountPath") in mount_paths:
                    continue
                mounts.append(mnt)
                mount_paths.add(mnt.get("mountPath"))
            main_container["volumeMounts"] = mounts

    def _build_task_template(
        self,
        entrypoint: List[str],
        env: Mapping[str, Optional[str]],
        sandbox_id: str,
    ) -> Dict[str, Any]:
        """Build pool taskTemplate with shell-escaped bootstrap command.

        The task shell always execs bootstrap.sh so task-executor keeps the
        task alive until bootstrap exits during sandbox cleanup. With
        execd_run_as_init enabled, bootstrap execs `execd --init` (the
        EXECD_INIT env is injected below), so execd becomes the root of the
        task process tree. Without it, bootstrap supervises execd and the
        user process directly.
        """
        escaped_entrypoint = ' '.join(shlex.quote(arg) for arg in entrypoint)
        # Keep bootstrap as task-executor's direct child in both process
        # topologies, otherwise its shell writes a successful exit marker
        # before the sandbox has been cleaned up.
        user_process_cmd = f"exec /opt/opensandbox/bootstrap.sh {escaped_entrypoint}"

        wrapped_command = ["/bin/sh", "-c", user_process_cmd]

        merged_env: Dict[str, Optional[str]] = dict(env) if env else {}
        if self.execd_run_as_init:
            merged_env["EXECD_INIT"] = "1"
        merged_env["OPENSANDBOX_ID"] = sandbox_id
        if self._execd_token_manager is not None:
            merged_env[EXECD_ACCESS_TOKEN_ENV] = self._execd_token_manager.mint_env_value()
        env_list = [{"name": k, "value": v} for k, v in merged_env.items() if v is not None]

        return {
            "spec": {
                "process": {
                    "command": wrapped_command,
                    "env": env_list,
                }
            }
        }


    def subscribe_workload(
        self, sandbox_id: str, namespace: str, callback: Callable[[str, Dict[str, Any]], None]
    ) -> Optional[Callable[[], None]]:
        return self.k8s_client.subscribe_custom_objects(
            group=self.group,
            version=self.version,
            namespace=namespace,
            plural=self.plural,
            names=[sandbox_id, self.legacy_resource_name(sandbox_id)],
            callback=callback,
        )

    def get_workload(
        self,
        sandbox_id: str,
        namespace: str,
        *,
        allow_informer_start: bool = True,
    ) -> Optional[Dict[str, Any]]:
        workload = self.k8s_client.get_custom_object(
            group=self.group,
            version=self.version,
            namespace=namespace,
            plural=self.plural,
            name=sandbox_id,
            allow_informer_start=allow_informer_start,
        )
        if workload:
            return workload

        legacy_name = self.legacy_resource_name(sandbox_id)
        if legacy_name != sandbox_id:
            return self.k8s_client.get_custom_object(
                group=self.group,
                version=self.version,
                namespace=namespace,
                plural=self.plural,
                name=legacy_name,
                allow_informer_start=allow_informer_start,
            )

        return None
    
    @staticmethod
    def _deletion_propagation_policy(batchsandbox: Dict[str, Any]) -> str:
        # Keep executor and main containers alive until the task cleanup finalizer
        # stops tasks and hooks, then deletes owned pods and waits for their removal.
        return "Background" if batchsandbox.get("spec", {}).get("taskTemplate") is not None else "Foreground"

    def delete_workload(self, sandbox_id: str, namespace: str) -> Optional[Dict[str, Any]]:
        """Submit deletion of the BatchSandbox custom object and return.

        The Kubernetes delete request is accepted asynchronously: the
        finalizer and deletion propagation run after this method returns, so
        returning does not confirm that the sandbox's runtime execution has
        terminated. A later 404 for the control object is acceptance-level
        only and must not be read as confirmed termination.
        """
        batchsandbox = self.get_workload(sandbox_id, namespace)
        if not batchsandbox:
            raise Exception(f"BatchSandbox for sandbox {sandbox_id} not found")

        self.k8s_client.delete_custom_object(
            group=self.group,
            version=self.version,
            namespace=namespace,
            plural=self.plural,
            name=batchsandbox["metadata"]["name"],
            grace_period_seconds=0,
            propagation_policy=self._deletion_propagation_policy(batchsandbox),
        )
        return batchsandbox

    def list_workloads(self, namespace: str, label_selector: str) -> List[Dict[str, Any]]:
        return self.k8s_client.list_custom_objects(
            group=self.group,
            version=self.version,
            namespace=namespace,
            plural=self.plural,
            label_selector=label_selector,
        )

    def list_workloads_all_namespaces(self, label_selector: str) -> List[Dict[str, Any]]:
        """List BatchSandboxes across all namespaces matching the label selector."""
        return self.k8s_client.list_custom_objects_all_namespaces(
            group=self.group,
            version=self.version,
            plural=self.plural,
            label_selector=label_selector,
        )

    def patch_workload(self, sandbox_id: str, namespace: str, spec_patch: Dict[str, Any]) -> Dict[str, Any]:
        """Patch BatchSandbox spec (e.g., spec.pause for pause/resume)."""
        batchsandbox = self.get_workload(sandbox_id, namespace)
        if not batchsandbox:
            raise ValueError(f"Sandbox '{sandbox_id}' not found")
        try:
            return self.k8s_client.patch_custom_object(
                group=self.group,
                version=self.version,
                namespace=namespace,
                plural=self.plural,
                name=batchsandbox["metadata"]["name"],
                body=spec_patch,
            )
        except ApiException as exc:
            if exc.status == 404:
                raise ValueError(f"Sandbox '{sandbox_id}' not found") from exc
            raise

    @staticmethod
    def _has_true_condition(conditions: List[Dict[str, Any]], condition_type: str) -> bool:
        for cond in conditions:
            if cond.get("type") == condition_type and cond.get("status") == "True":
                return True
        return False

    @staticmethod
    def _first_true_condition_text(
        conditions: List[Dict[str, Any]], condition_types: List[str], field: str
    ) -> Optional[str]:
        for condition_type in condition_types:
            for cond in conditions:
                if cond.get("type") == condition_type and cond.get("status") == "True":
                    value = cond.get(field)
                    if isinstance(value, str) and value.strip():
                        return value
        return None

    @staticmethod
    def _image_pull_progress_message(conditions: List[Dict[str, Any]]) -> Optional[str]:
        """The controller's report that a Pending sandbox cannot pull its image.

        It rides on the Progressing condition, whose reason is the kubelet's
        ErrImagePull or ImagePullBackOff. The sandbox stays Pending: a failed pull
        can recover, so the state is not terminal.
        """
        for cond in conditions:
            if (
                cond.get("type") == "Progressing"
                and cond.get("status") == "True"
                and cond.get("reason") in IMAGE_PULL_CONDITION_REASONS
            ):
                message = cond.get("message")
                if isinstance(message, str) and message.strip():
                    return message
        return None

    @classmethod
    def _phase_transition_time(
        cls, phase: str, conditions: List[Dict[str, Any]]
    ) -> Optional[str]:
        condition_types = _TRANSITION_CONDITIONS_BY_PHASE.get(phase)
        if not condition_types:
            return None
        return cls._first_true_condition_text(conditions, condition_types, "lastTransitionTime")

    @staticmethod
    def _completed_condition(conditions: List[Dict[str, Any]]) -> Optional[Dict[str, Any]]:
        """The Ready condition (reason=Completed) that the controller records when
        the main container exits 0. Its message carries the exit detail (pod,
        container, exit code, finishedAt) and its lastTransitionTime marks the
        completion moment."""
        for cond in conditions or []:
            if cond.get("type") == "Ready" and cond.get("reason") == "Completed":
                return cond
        return None

    def _patch_pause_with_retry_bridge(self, sandbox_id: str, namespace: str, target: Optional[bool]) -> None:
        self.patch_workload(sandbox_id, namespace, {"spec": {"pause": None}})
        try:
            self.patch_workload(sandbox_id, namespace, {"spec": {"pause": target}})
        except ValueError:
            # patch_workload already translated a missing sandbox into a definitive failure.
            raise
        except Exception as exc:
            current = self.get_workload(sandbox_id, namespace)
            if current is None:
                raise ValueError(f"Sandbox '{sandbox_id}' not found") from exc
            current_pause = current.get("spec", {}).get("pause")
            if current_pause == target:
                logger.warning(
                    f"BatchSandbox {sandbox_id} retry bridge target patch raised "
                    f"{type(exc).__name__} but read-back confirmed spec.pause={target}"
                )
                return

            logger.warning(
                f"BatchSandbox {sandbox_id} retry bridge target patch raised "
                f"{type(exc).__name__} and current spec.pause={current_pause}; "
                "retrying target patch once"
            )
            self.patch_workload(sandbox_id, namespace, {"spec": {"pause": target}})

    def pause_sandbox(self, sandbox_id: str, namespace: str) -> None:
        """Pause a BatchSandbox by patching spec.pause=true.

        Validates that the current status.phase allows pause:
        - Succeed: allowed (fresh pause)
        - Succeed + PauseFailed=True: allowed (retry after failure, server internally patches nil->true)
        - Pausing/Resuming: not allowed (operation in progress)
        - Paused: not allowed (already paused)
        - Failed: not allowed (sandbox unavailable)
        - Failed + PauseFailed=True: not allowed (sandbox unavailable)
        - Completed: not allowed (workload finished, terminal)

        A pause commits the rootfs with the same committer as public snapshots,
        so it is refused for a gVisor runtime, and when the runtime cannot be
        verified, before anything is patched.
        """
        batchsandbox = self.get_workload(sandbox_id, namespace)
        if not batchsandbox:
            raise ValueError(f"Sandbox '{sandbox_id}' not found")

        status = batchsandbox.get("status", {})
        phase = status.get("phase", "")
        conditions = status.get("conditions", [])

        pause_failed = self._has_true_condition(conditions, "PauseFailed")

        # GET reports Stopping once deletion starts, while status.phase still
        # says Succeed until the Pod is gone.
        if (batchsandbox.get("metadata") or {}).get("deletionTimestamp"):
            raise ValueError("Cannot pause: sandbox is being deleted")
        if phase == "Succeed":
            pass
        elif phase == "Pausing":
            raise ValueError(f"Cannot pause: operation in progress (phase={phase})")
        elif phase == "Resuming":
            raise ValueError(f"Cannot pause: operation in progress (phase={phase})")
        elif phase == "Paused":
            raise ValueError("Sandbox is already paused")
        elif phase == "Failed":
            if pause_failed:
                raise ValueError("Cannot pause: sandbox is not available (pause caused pod loss)")
            else:
                raise ValueError("Cannot pause: sandbox is not available")
        elif phase == "Pending":
            raise ValueError(f"Cannot pause: sandbox is being created (phase={phase})")
        elif phase == "Completed":
            raise ValueError("Cannot pause: sandbox has completed (phase=Completed)")
        else:
            raise ValueError(f"Cannot pause sandbox in phase {phase}")

        reject_quarantine_pause_resume(batchsandbox, "template")
        self._reject_unsupported_pause_runtime(batchsandbox, sandbox_id, namespace)

        if pause_failed:
            self._patch_pause_with_retry_bridge(sandbox_id, namespace, True)
            logger.info(f"Patched BatchSandbox {sandbox_id} retry bridge spec.pause=nil->true")
        else:
            self.patch_workload(sandbox_id, namespace, {"spec": {"pause": True}})
            logger.info(f"Patched BatchSandbox {sandbox_id} spec.pause=true")

    def _reject_unsupported_pause_runtime(
        self, batchsandbox: Dict[str, Any], sandbox_id: str, namespace: str
    ) -> None:
        try:
            runtime = source_pod_runtime(
                self.k8s_client,
                batchsandbox,
                sandbox_id=batchsandbox["metadata"]["name"],
                namespace=namespace,
            )
        except RuntimeClassLookupError as exc:
            raise ValueError(
                f"Cannot pause: cannot verify the runtime of sandbox {sandbox_id}: {exc}"
            ) from exc
        except (ApiException, HTTPError) as exc:
            raise ValueError(
                f"Cannot pause: cannot verify the runtime of sandbox {sandbox_id}: "
                "the Kubernetes API read failed."
            ) from exc
        if runtime is not None and is_gvisor_handler(runtime.handler):
            raise ValueError(
                f"Cannot pause: gVisor RuntimeClass {runtime.runtime_class_name!r} "
                f"(handler {runtime.handler!r}) does not support the built-in rootfs "
                "snapshot committer."
            )

    def resume_sandbox(self, sandbox_id: str, namespace: str) -> None:
        """Resume a BatchSandbox by patching spec.pause=false.

        Validates that the current status.phase allows resume:
        - Paused: allowed (fresh resume)
        - Paused + ResumeFailed=True: allowed (retry after failure, server internally patches nil->false)
        - Resuming/Pausing: not allowed (operation in progress)
        - Succeed: not allowed (not paused)
        - Failed + ResumeFailed=True: allowed unless a terminal Pod failure was recorded
        - Other Failed: not allowed (sandbox unavailable)
        - Completed: not allowed (workload finished, terminal)
        """
        batchsandbox = self.get_workload(sandbox_id, namespace)
        if not batchsandbox:
            raise ValueError(f"Sandbox '{sandbox_id}' not found")
        if (batchsandbox.get("metadata") or {}).get("deletionTimestamp"):
            raise ValueError("Cannot resume: sandbox is being deleted")

        status = batchsandbox.get("status", {})
        phase = status.get("phase", "")
        conditions = status.get("conditions", [])

        resume_failed = self._has_true_condition(conditions, "ResumeFailed")
        if phase == "Failed" and any(
            condition.get("type") == "PodFailed"
            and condition.get("status") == "True"
            # Match the controller's terminal Pod failure reasons.
            and condition.get("reason") in {"PodFailed", "PodDisrupted", "ContainerFailed", "InitContainerFailed"}
            for condition in conditions
        ):
            raise ValueError("Cannot resume: sandbox is not available after a terminal Pod failure")

        if phase == "Paused" or (phase == "Failed" and resume_failed):
            pass
        elif phase == "Resuming":
            raise ValueError(f"Cannot resume: operation in progress (phase={phase})")
        elif phase == "Pausing":
            raise ValueError(f"Cannot resume: operation in progress (phase={phase})")
        elif phase == "Succeed":
            public_state = _PUBLIC_STATE_BY_PHASE[phase]
            raise ValueError(
                f"Cannot resume sandbox in state {public_state}, expected Paused"
            )
        elif phase == "Failed":
            raise ValueError("Cannot resume: sandbox is not available")
        elif phase == "Pending":
            raise ValueError(f"Cannot resume: sandbox is being created (phase={phase})")
        elif phase == "Completed":
            raise ValueError("Cannot resume: sandbox has completed (phase=Completed)")
        else:
            raise ValueError(f"Cannot resume sandbox in phase {phase}, expected Paused")

        reject_quarantine_pause_resume(batchsandbox, "template")
        rotation_patch: Optional[Dict[str, Any]] = None
        new_secret_name: Optional[str] = None
        old_secret_name: Optional[str] = None
        if workload_has_egress_signing(batchsandbox, "template"):
            old_secret_name = current_egress_signing_secret_name(batchsandbox, "template")
            material = generate_sidecar_signing_material(sandbox_id, scope=namespace)
            metadata = batchsandbox.get("metadata") or {}
            new_secret_name = build_egress_signing_secret_name(
                sandbox_id, incarnation=material.incarnation
            )
            secret = build_egress_signing_secret(
                sandbox_id=sandbox_id,
                private_pem=material.private_pem,
                kid=material.kid,
                owner_uid=metadata["uid"],
                owner_api_version=f"{self.group}/{self.version}",
                owner_kind="BatchSandbox",
                owner_name=metadata["name"],
                secret_name=new_secret_name,
            )
            # Create an immutable per-incarnation Secret so concurrent resumes
            # never overwrite each other's private key in place.
            self.k8s_client.create_secret(namespace=namespace, body=secret)
            rotation_patch = build_egress_signing_rotation_patch(
                batchsandbox,
                "template",
                new_jwk_json=material.jwk_json,
                new_secret_name=new_secret_name,
            )
        rotation_patch_committed = False
        try:
            if resume_failed:
                if rotation_patch is not None:
                    self.patch_workload(sandbox_id, namespace, rotation_patch)
                    rotation_patch_committed = True
                self._patch_pause_with_retry_bridge(sandbox_id, namespace, False)
                logger.info(f"Patched BatchSandbox {sandbox_id} retry bridge spec.pause=nil->false")
            else:
                patch_body: Dict[str, Any] = rotation_patch if rotation_patch is not None else {"spec": {}}
                patch_body.setdefault("spec", {})["pause"] = False
                self.patch_workload(sandbox_id, namespace, patch_body)
                rotation_patch_committed = rotation_patch is not None
                logger.info(f"Patched BatchSandbox {sandbox_id} spec.pause=false")
        except Exception as exc:
            if new_secret_name is not None and not rotation_patch_committed:
                try:
                    self.k8s_client.delete_secret(namespace=namespace, name=new_secret_name)
                except Exception as del_exc:
                    logger.warning(
                        f"Failed to cleanup unused egress signing Secret {new_secret_name}: {del_exc}"
                    )
            elif rotation_patch_committed and old_secret_name and new_secret_name and old_secret_name != new_secret_name:
                try:
                    self.k8s_client.delete_secret(namespace=namespace, name=old_secret_name)
                except Exception as del_exc:
                    logger.warning(
                        f"Failed to delete retired egress signing Secret {old_secret_name}: {del_exc}"
                    )
            if isinstance(exc, ApiException) and exc.status == 409:
                raise ValueError(
                    f"Cannot resume sandbox '{sandbox_id}': concurrent update conflict; retry"
                ) from exc
            raise
        if old_secret_name and new_secret_name and old_secret_name != new_secret_name:
            try:
                self.k8s_client.delete_secret(namespace=namespace, name=old_secret_name)
            except Exception as del_exc:
                logger.warning(
                    f"Failed to delete retired egress signing Secret {old_secret_name}: {del_exc}"
                )

    def get_expiration(self, workload: Dict[str, Any]) -> Optional[datetime]:
        """Parse expiration timestamp from `spec.expireTime`."""
        spec = workload.get("spec", {})
        expire_time_str = spec.get("expireTime")
        
        if not expire_time_str:
            return None
        
        try:
            return datetime.fromisoformat(expire_time_str.replace('Z', '+00:00'))
        except (ValueError, TypeError) as e:
            logger.warning(f"Invalid expireTime format: {expire_time_str}, error: {e}")
            return None

    def _expired_status(self, workload: Dict[str, Any]) -> Optional[Dict[str, Any]]:
        """Running is pod readiness, not TTL: once expireTime passes the sandbox
        must stop being reported as Running.

        last_transition_at is the expireTime itself so wall-clock billing stops
        at the configured timeout instead of creation time or "now".
        """
        expire_time_str = (workload.get("spec") or {}).get("expireTime")
        expires_at = self.get_expiration(workload)
        if not expire_time_str or expires_at is None:
            return None
        if expires_at.tzinfo is None:
            expires_at = expires_at.replace(tzinfo=timezone.utc)
        if expires_at > datetime.now(timezone.utc):
            return None
        return {
            "state": "Terminated",
            "reason": "SANDBOX_EXPIRED",
            "message": "Sandbox expired",
            "last_transition_at": expire_time_str,
        }

    def _parse_pod_ip(self, workload: Dict[str, Any]) -> Optional[str]:
        """Parse first pod IP from endpoints annotation."""
        annotations = workload.get("metadata", {}).get("annotations", {})
        endpoints_str = annotations.get("sandbox.opensandbox.io/endpoints")
        if not endpoints_str:
            return None
        try:
            endpoints = json.loads(endpoints_str)
            if endpoints and len(endpoints) > 0:
                return endpoints[0]
        except (json.JSONDecodeError, IndexError, TypeError):
            pass
        return None

    def get_unschedulable_status(self, workload: Dict[str, Any]) -> Optional[Dict[str, Any]]:
        """Report a Failed status when the requested platform cannot be scheduled."""
        message = self._platform_unschedulable_message(workload)
        if not message:
            return None
        return {
            "state": "Failed",
            "reason": "POD_PLATFORM_UNSCHEDULABLE",
            "message": message,
            "last_transition_at": workload.get("metadata", {}).get("creationTimestamp"),
        }

    def _platform_unschedulable_message(self, workload: Dict[str, Any]) -> Optional[str]:
        workload_has_platform_constraints, workload_has_non_platform_constraints = _workload_platform_constraint_scope(
            workload,
            "template",
            self.analyze_platform_constraints_in_pod_spec,
        )
        if not workload_has_platform_constraints:
            return None
        metadata = workload.get("metadata", {})
        name = metadata.get("name")
        namespace = metadata.get("namespace")
        if not name or not namespace:
            return None
        try:
            pods = self.k8s_client.list_pods(
                namespace=namespace,
                label_selector=f"{BATCHSANDBOX_NAME_LABEL}={name}",
            )
        except Exception as exc:
            logger.warning(f"Failed to list pods of BatchSandbox {namespace}/{name}: {exc}")
            return None

        for pod in pods:
            message = _extract_platform_unschedulable_message_from_pod(
                pod,
                workload_has_platform_constraints,
                workload_has_non_platform_constraints,
                self.is_platform_unschedulable,
            )
            if message:
                return message
        return None

    def get_status(self, workload: Dict[str, Any]) -> Dict[str, Any]:
        """Derive sandbox state from BatchSandbox status and pod readiness."""
        metadata = workload.get("metadata", {})
        deletion_timestamp = metadata.get("deletionTimestamp")
        if deletion_timestamp:
            return {
                "state": "Stopping",
                "reason": "DELETING",
                "message": "Sandbox is being deleted",
                "last_transition_at": deletion_timestamp,
            }

        status = workload.get("status", {})
        creation_timestamp = metadata.get("creationTimestamp")

        # Phase is authoritative when set (Pausing/Paused/Resuming/Failed/Completed)
        phase = status.get("phase", "")
        conditions = status.get("conditions", [])
        if phase == "Failed":
            return {
                "state": "Failed",
                "reason": self._first_true_condition_text(conditions, ["PodFailed"], "reason") or "FAILED",
                "message": self._first_true_condition_text(
                    conditions, ["PodFailed", "ResumeFailed", "PauseFailed"], "message"
                ) or "Operation failed",
                "last_transition_at": (
                    self._phase_transition_time(phase, conditions) or creation_timestamp
                ),
            }
        phase_map = {
            "Pending": ("CREATING", "Sandbox is being created"),
            "Succeed": ("RUNNING", "Sandbox is running"),
            "Running": ("RUNNING", "Sandbox is running"),
            "Pausing": ("PAUSING", "Pausing sandbox"),
            "Paused": ("PAUSED", "Sandbox is paused"),
            "Resuming": ("RESUMING", "Resuming sandbox"),
            "Completed": ("SANDBOX_COMPLETED", "Sandbox workload completed"),
        }
        # A failed task must not be reported as a healthy sandbox. Neither signal below can
        # see it: `ready` counts Ready PODS, and a Pool pod is Ready before any sandbox is
        # dispatched to it (that is what pre-warming means), while the Succeed phase is
        # derived from `Ready > 0` alone. Without this check a sandbox whose entrypoint never
        # ran is indistinguishable from a healthy one over the API.
        #
        # Lifecycle phases stay authoritative: Pausing/Paused/Resuming are driven by an
        # explicit user operation.
        task_failed = int(status.get("taskFailed") or 0)
        if task_failed > 0 and phase not in ("Pausing", "Paused", "Resuming"):
            return {
                "state": "Failed",
                "reason": "TASK_FAILED",
                "message": f"{task_failed} sandbox task(s) failed",
                "last_transition_at": creation_timestamp,
            }

        if phase in ("Succeed", "Running"):
            expired = self._expired_status(workload)
            if expired is not None:
                return expired

        if phase in phase_map and phase != "Pending":
            reason, message = phase_map[phase]
            last_transition_at = (
                self._phase_transition_time(phase, conditions) or creation_timestamp
            )
            if phase == "Completed":
                # Prefer the controller's completion detail (pod, container, exit
                # code, finishedAt) recorded on the Ready condition, and report the
                # completion moment instead of the creation time.
                completed_condition = self._completed_condition(status.get("conditions", []))
                if completed_condition is not None:
                    condition_message = completed_condition.get("message")
                    if isinstance(condition_message, str) and condition_message.strip():
                        message = condition_message
                    last_transition_at = (
                        completed_condition.get("lastTransitionTime") or creation_timestamp
                    )
            return {
                "state": _PUBLIC_STATE_BY_PHASE[phase],
                "reason": reason,
                "message": message,
                "last_transition_at": last_transition_at,
            }

        if self._has_true_condition(conditions, "PoolAllocationPending"):
            pool_capacity_message = self._first_true_condition_text(
                conditions,
                ["PoolAllocationPending"],
                "message",
            ) or "Pool capacity is currently unavailable"
            return {
                "state": "Pending",
                "reason": POOL_CAPACITY_EXHAUSTED_REASON,
                "message": pool_capacity_message,
                "last_transition_at": creation_timestamp,
            }

        if phase == "Pending":
            reason, message = phase_map[phase]
            image_pull_message = self._image_pull_progress_message(conditions)
            if image_pull_message is not None:
                reason, message = IMAGE_PULL_FAILING_REASON, image_pull_message
            return {
                "state": _PUBLIC_STATE_BY_PHASE[phase],
                "reason": reason,
                "message": message,
                "last_transition_at": creation_timestamp,
            }

        # Fallback: derive from pod state
        replicas = status.get("replicas", 0)
        ready = status.get("ready", 0)
        allocated = status.get("allocated", 0)
        pod_ip = self._parse_pod_ip(workload)

        if pod_ip:
            expired = self._expired_status(workload)
            if expired is not None:
                return expired

        if ready == 1 and pod_ip:
            state = "Running"
            reason = "POD_READY_WITH_IP"
            message = f"Pod is ready with IP ({ready}/{replicas} ready)"
        elif pod_ip:
            state = "Allocated"
            reason = "IP_ASSIGNED"
            message = f"Pod has IP assigned but not ready ({allocated}/{replicas} allocated, {ready} ready)"
        else:
            state = "Pending"
            reason = "POD_SCHEDULED" if allocated > 0 else "BATCHSANDBOX_PENDING"
            message = (
                f"Pod is scheduled but waiting for IP ({allocated}/{replicas} allocated, {ready} ready)"
                if allocated > 0
                else "BatchSandbox is pending allocation"
            )

        return {
            "state": state,
            "reason": reason,
            "message": message,
            "last_transition_at": creation_timestamp,
        }
    
    def get_internal_endpoint(
        self, workload: Dict[str, Any], port: int, sandbox_id: str
    ) -> Optional[Endpoint]:
        """Resolve the internal endpoint from the BatchSandbox annotation."""
        pod_ip = self._parse_pod_ip(workload)
        if not pod_ip:
            return None
        host = f"[{pod_ip}]" if ":" in pod_ip else pod_ip
        return Endpoint(endpoint=f"{host}:{port}")

    def get_endpoint_info(self, workload: Dict[str, Any], port: int, sandbox_id: str) -> Optional[Endpoint]:
        """Resolve endpoint using gateway ingress or parsed pod IP."""
        if self.ingress_config and self.ingress_config.mode == INGRESS_MODE_GATEWAY:
            return format_ingress_endpoint(self.ingress_config, sandbox_id, port)

        return self.get_internal_endpoint(workload, port, sandbox_id)
