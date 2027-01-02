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
Agent-sandbox workload provider implementation.
"""

import hashlib
import logging
import re
from copy import deepcopy
from datetime import datetime
from typing import Callable, Dict, List, Any, Mapping, Optional

from kubernetes.client import ApiException

from opensandbox_server.config import AppConfig, EGRESS_MODE_FORWARD
from opensandbox_server.extensions.keys import BOOTSTRAP_EXECD_ISOLATION_KEY
from opensandbox_server.services.constants import (
    EXECD_ACCESS_TOKEN_ENV,
    OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT,
)
from opensandbox_server.services.helpers import format_ingress_endpoint
from opensandbox_server.api.schema import Endpoint, ImageSpec, PlatformSpec, Volume
from opensandbox_server.services.k8s.agent_sandbox_template import AgentSandboxTemplateManager
from opensandbox_server.services.validators import ensure_egress_runtime_compatible
from opensandbox_server.services.k8s.client import K8sClient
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
from opensandbox_server.services.k8s.image_pull_secret_helper import (
    build_image_pull_secret,
    build_image_pull_secret_name,
    merge_image_pull_secrets,
)
from opensandbox_server.services.k8s.provider_common import (
    _build_execd_init_container,
    _build_main_container,
    _container_to_dict,
    _extract_platform_unschedulable_message_from_pod,
    _workload_platform_constraint_scope,
)
from opensandbox_server.services.k8s.volume_helper import apply_volumes_to_pod_spec
from opensandbox_server.services.k8s.workload_provider import (
    EgressWorkloadSettings,
    WorkloadProvider,
)
from opensandbox_server.services.k8s.windows_profile import is_windows_profile
from opensandbox_server.services.runtime_resolver import SecureRuntimeResolver

logger = logging.getLogger(__name__)

DNS1035_LABEL_MAX_LENGTH = 63
DNS1035_INVALID_CHARS = re.compile(r"[^a-z0-9-]+")
DNS1035_DUPLICATE_HYPHENS = re.compile(r"-+")


def _to_dns1035_label(value: str, prefix: str = "sandbox") -> str:
    normalized = DNS1035_INVALID_CHARS.sub("-", value.strip().lower())
    normalized = DNS1035_DUPLICATE_HYPHENS.sub("-", normalized).strip("-")

    hash_suffix = hashlib.sha256(value.encode("utf-8")).hexdigest()[:8]

    if not normalized:
        normalized = f"{prefix}-{hash_suffix}"
    elif not normalized[0].isalpha():
        normalized = f"{prefix}-{normalized}"

    if len(normalized) > DNS1035_LABEL_MAX_LENGTH:
        max_base = DNS1035_LABEL_MAX_LENGTH - len(hash_suffix) - 1
        base = normalized[:max_base].rstrip("-")
        if not base or not base[0].isalpha():
            base = prefix
        normalized = f"{base}-{hash_suffix}"

    return normalized.strip("-")


def _find_condition(
    conditions: List[Dict[str, Any]], condition_type: str
) -> Optional[Dict[str, Any]]:
    for condition in conditions:
        if condition.get("type") == condition_type:
            return condition
    return None


class AgentSandboxProvider(WorkloadProvider):
    """Workload provider for agent-sandbox Sandbox CRDs."""

    expiration_field = "shutdownTime"
    INVALID_CONFIGURATION_REASON = "InvalidConfiguration"

    def __init__(
        self,
        k8s_client: K8sClient,
        app_config: Optional[AppConfig] = None,
    ):
        self.k8s_client = k8s_client

        self.group = "agents.x-k8s.io"
        self.version = "v1beta1"
        self.plural = "sandboxes"

        k8s_config = app_config.kubernetes if app_config else None
        agent_config = app_config.agent_sandbox if app_config else None

        self.shutdown_policy = agent_config.shutdown_policy if agent_config else "Delete"
        self.ingress_enabled = agent_config.ingress_enabled if agent_config else True
        self.template_manager = AgentSandboxTemplateManager(
            agent_config.template_file if agent_config else None
        )
        self._warn_on_restartable_template_policy()
        self.ingress_config = app_config.ingress if app_config else None
        self.execd_init_resources = k8s_config.execd_init_resources if k8s_config else None
        self.image_pull_policy = k8s_config.image_pull_policy if k8s_config else None
        self.execd_run_as_init = bool(app_config and app_config.runtime.execd_run_as_init)
        self._execd_token_manager: Optional[Any] = None

        self.resolver = SecureRuntimeResolver(app_config) if app_config else None
        self.runtime_class = (
            self.resolver.get_k8s_runtime_class() if self.resolver else None
        )

    def set_execd_token_manager(self, manager: Optional[Any]) -> None:
        self._execd_token_manager = manager

    def _resource_name(self, sandbox_id: str) -> str:
        return _to_dns1035_label(sandbox_id, prefix="sandbox")

    def _resource_name_candidates(self, sandbox_id: str) -> List[str]:
        candidates = []
        primary = self._resource_name(sandbox_id)
        candidates.append(primary)
        if sandbox_id not in candidates:
            candidates.append(sandbox_id)
        legacy = self.legacy_resource_name(sandbox_id)
        if legacy not in candidates:
            candidates.append(legacy)
        return candidates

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
        """Create an agent-sandbox Sandbox CRD workload."""
        if (extensions or {}).get("poolRef", "").strip():
            raise ValueError("poolRef is not supported by agent-sandbox.")
        if image_spec is None:
            raise ValueError("image is required for agent-sandbox workloads.")
        entrypoint = entrypoint or []

        if is_windows_profile(platform):
            raise ValueError("agent-sandbox does not support platform.os=windows.")

        if self.runtime_class:
            logger.info(f"Using Kubernetes RuntimeClass '{self.runtime_class}' for sandbox {sandbox_id}")

        pod_spec = self._build_pod_spec(
            image_spec=image_spec,
            entrypoint=entrypoint,
            env=env,
            resource_limits=resource_limits,
            execd_image=execd_image,
            egress_settings=egress_settings,
            resource_requests=resource_requests,
            extensions=extensions,
            sandbox_id=sandbox_id,
        )

        if volumes:
            apply_volumes_to_pod_spec(pod_spec, volumes)

        self._apply_platform_node_selector(pod_spec, platform)

        resource_name = self._resource_name(sandbox_id)
        spec = {
            "operatingMode": "Running",
            "service": True,
            "shutdownPolicy": self.shutdown_policy,
            "podTemplate": {
                "metadata": {
                    "labels": labels,
                },
                "spec": pod_spec,
            },
        }
        runtime_manifest = {
            "apiVersion": f"{self.group}/{self.version}",
            "kind": "Sandbox",
            "metadata": {
                "name": resource_name,
                "namespace": namespace,
                "labels": labels,
            },
            "spec": spec,
        }
        if annotations:
            runtime_manifest["metadata"]["annotations"] = annotations

        trusted_scan_init = deepcopy(pod_spec.get("initContainers") or [])
        sandbox = self.template_manager.merge_with_runtime_values(runtime_manifest)
        if expires_at is None:
            sandbox["spec"].pop("shutdownTime", None)
        else:
            sandbox["spec"]["shutdownTime"] = expires_at.isoformat()
        merged_pod_spec = sandbox.get("spec", {}).get("podTemplate", {}).get("spec", {})
        if image_spec.auth:
            # Inject after the template merge: assigning before it would let
            # the runtime override replace template-provided imagePullSecrets.
            merged_pod_spec["imagePullSecrets"] = merge_image_pull_secrets(
                merged_pod_spec.get("imagePullSecrets"),
                build_image_pull_secret_name(sandbox_id),
            )
        ensure_egress_runtime_compatible(
            egress_settings.network_policy if egress_settings is not None else None,
            effective_runtime_class=merged_pod_spec.get("runtimeClassName"),
            egress_required=egress_settings is not None,
        )
        if egress_settings is not None and egress_settings.mode == EGRESS_MODE_FORWARD:
            validate_forward_mode_pod_spec(merged_pod_spec)
        if egress_settings is not None:
            if egress_settings.signing_key_secret_name:
                validate_egress_signing_pod_spec(merged_pod_spec)
            validate_scan_sidecar_spec(merged_pod_spec, egress_settings)
        if egress_settings is not None and egress_settings.scan_quarantine:
            validate_scan_quarantine_pod_spec(merged_pod_spec, trusted_scan_init)
        if platform is not None:
            WorkloadProvider.ensure_platform_compatible_with_affinity(merged_pod_spec, platform)

        created = self.k8s_client.create_custom_object(
            group=self.group,
            version=self.version,
            namespace=namespace,
            plural=self.plural,
            body=sandbox,
        )

        if image_spec.auth:
            secret = build_image_pull_secret(
                sandbox_id=sandbox_id,
                image_uri=image_spec.uri,
                auth=image_spec.auth,
                owner_uid=created["metadata"]["uid"],
                owner_name=created["metadata"]["name"],
                owner_api_version=f"{self.group}/{self.version}",
                owner_kind="Sandbox",
            )
            try:
                self.k8s_client.create_secret(namespace=namespace, body=secret)
                logger.info(f"Created imagePullSecret for sandbox {sandbox_id}")
            except Exception:
                logger.warning(
                    f"Failed to create imagePullSecret for sandbox {sandbox_id}, "
                    "rolling back Sandbox CR"
                )
                try:
                    self.k8s_client.delete_custom_object(
                        group=self.group,
                        version=self.version,
                        namespace=namespace,
                        plural=self.plural,
                        name=created["metadata"]["name"],
                        grace_period_seconds=0,
                    )
                except Exception as del_exc:
                    logger.warning(f"Failed to rollback Sandbox {sandbox_id}: {del_exc}")
                raise

        if egress_signing_private_pem and egress_settings is not None and egress_settings.signing_kid:
            signing_secret = build_egress_signing_secret(
                sandbox_id=sandbox_id,
                private_pem=egress_signing_private_pem,
                kid=egress_settings.signing_kid,
                owner_uid=created["metadata"]["uid"],
                owner_name=created["metadata"]["name"],
                owner_api_version=f"{self.group}/{self.version}",
                owner_kind="Sandbox",
                secret_name=egress_settings.signing_key_secret_name,
            )
            try:
                self.k8s_client.create_secret(namespace=namespace, body=signing_secret)
                logger.info(f"Created egress signing Secret for sandbox {sandbox_id}")
            except Exception:
                logger.warning(
                    f"Failed to create egress signing Secret for sandbox {sandbox_id}, "
                    "rolling back Sandbox CR"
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
                        name=created["metadata"]["name"],
                        grace_period_seconds=0,
                    )
                except Exception as del_exc:
                    logger.warning(f"Failed to rollback Sandbox {sandbox_id}: {del_exc}")
                raise

        return {
            "name": created["metadata"]["name"],
            "uid": created["metadata"]["uid"],
            "apiVersion": f"{self.group}/{self.version}",
            "kind": "Sandbox",
        }

    def supports_image_auth(self) -> bool:
        """agent-sandbox supports per-request image pull authentication."""
        return True

    def _template_restart_policy(self) -> Optional[str]:
        """Explicit restartPolicy from the user's Agent-sandbox template, if any."""
        template = self.template_manager.peek_base_template()
        template_spec = (
            template.get("spec", {})
            .get("podTemplate", {})
            .get("spec", {})
        )
        if not isinstance(template_spec, dict):
            return None
        policy = template_spec.get("restartPolicy")
        if isinstance(policy, str) and policy:
            return policy
        return None

    def _warn_on_restartable_template_policy(self) -> None:
        """Surface the in-place-restart footgun once at startup, at template load."""
        policy = self._template_restart_policy()
        if policy and policy != "Never":
            logger.warning(
                f"Agent-sandbox template sets restartPolicy={policy}: in-place container "
                "restarts will silently reset sandbox state (writable layer, "
                "in-memory data) while the sandbox keeps reporting healthy."
            )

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
            .get("podTemplate", {})
            .get("spec", {})
        )
        WorkloadProvider.apply_platform_node_selector(
            pod_spec=pod_spec,
            template_spec=template_spec if isinstance(template_spec, dict) else {},
            platform=platform,
        )

    def _build_pod_spec(
        self,
        image_spec: ImageSpec,
        entrypoint: List[str],
        env: Mapping[str, Optional[str]],
        resource_limits: Dict[str, str],
        execd_image: str,
        egress_settings: Optional[EgressWorkloadSettings] = None,
        resource_requests: Optional[Dict[str, str]] = None,
        extensions: Optional[Dict[str, str]] = None,
        sandbox_id: Optional[str] = None,
    ) -> Dict[str, Any]:
        has_egress = egress_settings is not None
        is_forward = egress_settings is not None and egress_settings.mode == EGRESS_MODE_FORWARD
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
            isolation_enabled=(extensions or {}).get(BOOTSTRAP_EXECD_ISOLATION_KEY) == "enable",
            image_pull_policy=self.image_pull_policy,
            resource_requests=resource_requests,
        )
        
        containers = [_container_to_dict(main_container)]
        readiness_probe = self.template_manager.get_readiness_probe()
        if readiness_probe is not None:
            containers[0].setdefault("readinessProbe", readiness_probe)
        volumes: list[Dict[str, Any]] = [
            {
                "name": "opensandbox-bin",
                "emptyDir": {},
            }
        ]
        if (extensions or {}).get(BOOTSTRAP_EXECD_ISOLATION_KEY) == "enable":
            volumes.append({
                "name": "isolation-upper",
                "emptyDir": {},
            })
        pod_spec: Dict[str, Any] = {
            "automountServiceAccountToken": False,
            "initContainers": [_container_to_dict(init_container)],
            "containers": containers,
            "volumes": volumes,
            "restartPolicy": self._template_restart_policy() or "Never",
        }

        if self.runtime_class:
            pod_spec["runtimeClassName"] = self.runtime_class

        apply_egress_to_spec(
            containers=containers,
            egress_settings=egress_settings,
            sandbox_id=sandbox_id,
            pod_volumes=pod_spec["volumes"],
            init_containers=pod_spec["initContainers"],
        )

        return pod_spec

    def subscribe_workload(
        self, sandbox_id: str, namespace: str, callback: Callable[[str, Dict[str, Any]], None]
    ) -> Optional[Callable[[], None]]:
        return self.k8s_client.subscribe_custom_objects(
            group=self.group,
            version=self.version,
            namespace=namespace,
            plural=self.plural,
            names=self._resource_name_candidates(sandbox_id),
            callback=callback,
        )

    def get_workload(
        self,
        sandbox_id: str,
        namespace: str,
        *,
        allow_informer_start: bool = True,
    ) -> Optional[Dict[str, Any]]:
        """Get Sandbox CRD by sandbox ID, trying all candidate resource names."""
        candidates = self._resource_name_candidates(sandbox_id)

        for name in candidates:
            workload = self.k8s_client.get_custom_object(
                group=self.group,
                version=self.version,
                namespace=namespace,
                plural=self.plural,
                name=name,
                allow_informer_start=allow_informer_start,
            )
            if workload:
                return workload

        return None

    def delete_workload(self, sandbox_id: str, namespace: str) -> Optional[Dict[str, Any]]:
        """Delete the Sandbox CRD for the given sandbox ID."""
        sandbox = self.get_workload(sandbox_id, namespace)
        if not sandbox:
            raise Exception(f"Sandbox for sandbox {sandbox_id} not found")

        self.k8s_client.delete_custom_object(
            group=self.group,
            version=self.version,
            namespace=namespace,
            plural=self.plural,
            name=sandbox["metadata"]["name"],
            grace_period_seconds=0,
        )
        return sandbox

    def list_workloads(self, namespace: str, label_selector: str) -> List[Dict[str, Any]]:
        """List Sandbox CRDs matching the given label selector."""
        return self.k8s_client.list_custom_objects(
            group=self.group,
            version=self.version,
            namespace=namespace,
            plural=self.plural,
            label_selector=label_selector,
        )

    def list_workloads_all_namespaces(self, label_selector: str) -> List[Dict[str, Any]]:
        """List Sandbox CRDs across all namespaces matching the label selector."""
        return self.k8s_client.list_custom_objects_all_namespaces(
            group=self.group,
            version=self.version,
            plural=self.plural,
            label_selector=label_selector,
        )

    def get_expiration(self, workload: Dict[str, Any]) -> Optional[datetime]:
        """Parse shutdownTime from Sandbox CRD spec."""
        spec = workload.get("spec", {})
        shutdown_time_str = spec.get("shutdownTime")

        if not shutdown_time_str:
            return None

        try:
            return datetime.fromisoformat(shutdown_time_str.replace("Z", "+00:00"))
        except (ValueError, TypeError) as e:
            logger.warning(f"Invalid shutdownTime format: {shutdown_time_str}, error: {e}")
            return None

    def pause_sandbox(self, sandbox_id: str, namespace: str) -> None:
        """Pause a sandbox by patching spec.operatingMode=Suspended.

        Validates the public state derived from the CR status conditions:
        - Running: allowed (Ready condition True)
        - Paused: not allowed (already paused)
        - Pausing: not allowed (suspend operation in progress)
        - Pending/Failed/Terminated/...: not allowed (state name in the error)
        """
        sandbox = self.get_workload(sandbox_id, namespace)
        if not sandbox:
            raise ValueError(f"Sandbox '{sandbox_id}' not found")
        if (sandbox.get("metadata") or {}).get("deletionTimestamp"):
            raise ValueError("Cannot pause: sandbox is being deleted")

        state = self.get_status(sandbox)["state"]

        if state == "Paused":
            raise ValueError("Sandbox is already paused")
        if state == "Pausing":
            raise ValueError(f"Cannot pause: operation in progress (state={state})")
        if state != "Running":
            raise ValueError(f"Cannot pause sandbox in state {state}, expected Running")

        self._patch_operating_mode(sandbox, namespace, sandbox_id, "Suspended")
        logger.info(f"Patched Sandbox {sandbox_id} spec.operatingMode=Suspended")

    def resume_sandbox(self, sandbox_id: str, namespace: str) -> None:
        """Resume a sandbox by patching spec.operatingMode=Running.

        Validates the public state derived from the CR status conditions:
        - Paused: allowed (Suspended condition True)
        - Pausing: not allowed (suspend operation in progress)
        - Running/Pending/...: not allowed (state name in the error)
        """
        sandbox = self.get_workload(sandbox_id, namespace)
        if not sandbox:
            raise ValueError(f"Sandbox '{sandbox_id}' not found")
        if (sandbox.get("metadata") or {}).get("deletionTimestamp"):
            raise ValueError("Cannot resume: sandbox is being deleted")

        state = self.get_status(sandbox)["state"]

        if state == "Pausing":
            raise ValueError(f"Cannot resume: operation in progress (state={state})")
        if state != "Paused":
            raise ValueError(f"Cannot resume sandbox in state {state}, expected Paused")

        reject_quarantine_pause_resume(sandbox, "podTemplate")
        rotation_patch: Optional[Dict[str, Any]] = None
        new_secret_name: Optional[str] = None
        old_secret_name: Optional[str] = None
        if workload_has_egress_signing(sandbox, "podTemplate"):
            old_secret_name = current_egress_signing_secret_name(sandbox, "podTemplate")
            material = generate_sidecar_signing_material(sandbox_id, scope=namespace)
            metadata = sandbox.get("metadata") or {}
            new_secret_name = build_egress_signing_secret_name(
                sandbox_id, incarnation=material.incarnation
            )
            secret = build_egress_signing_secret(
                sandbox_id=sandbox_id,
                private_pem=material.private_pem,
                kid=material.kid,
                owner_uid=metadata["uid"],
                owner_name=metadata["name"],
                owner_api_version=f"{self.group}/{self.version}",
                owner_kind="Sandbox",
                secret_name=new_secret_name,
            )
            self.k8s_client.create_secret(namespace=namespace, body=secret)
            rotation_patch = build_egress_signing_rotation_patch(
                sandbox,
                "podTemplate",
                new_jwk_json=material.jwk_json,
                new_secret_name=new_secret_name,
            )

        try:
            self._patch_operating_mode(
                sandbox,
                namespace,
                sandbox_id,
                "Running",
                extra_patch=rotation_patch,
            )
        except Exception as exc:
            if new_secret_name is not None:
                try:
                    self.k8s_client.delete_secret(namespace=namespace, name=new_secret_name)
                except Exception as del_exc:
                    logger.warning(
                        f"Failed to cleanup unused egress signing Secret {new_secret_name}: {del_exc}"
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
        logger.info(f"Patched Sandbox {sandbox_id} spec.operatingMode=Running")

    def _patch_operating_mode(
        self,
        sandbox: Dict[str, Any],
        namespace: str,
        sandbox_id: str,
        operating_mode: str,
        *,
        extra_patch: Optional[Dict[str, Any]] = None,
    ) -> None:
        """Patch spec.operatingMode (atomically combined with any extra_patch).

        A patch-time 404 (CR deleted between the read and the patch) maps
        to the public not-found error.
        """
        reject_quarantine_pause_resume(sandbox, "podTemplate")
        body: Dict[str, Any] = extra_patch if extra_patch is not None else {"spec": {}}
        body.setdefault("spec", {})["operatingMode"] = operating_mode
        try:
            self.k8s_client.patch_custom_object(
                group=self.group,
                version=self.version,
                namespace=namespace,
                plural=self.plural,
                name=sandbox["metadata"]["name"],
                body=body,
            )
        except ApiException as e:
            if e.status == 404:
                raise ValueError(f"Sandbox '{sandbox_id}' not found") from e
            raise

    def get_status(self, workload: Dict[str, Any]) -> Dict[str, Any]:
        """Derive sandbox state from the Sandbox CRD status conditions."""
        metadata = workload.get("metadata") or {}
        deletion_timestamp = metadata.get("deletionTimestamp")
        if deletion_timestamp:
            return {
                "state": "Stopping",
                "reason": "DELETING",
                "message": "Sandbox is being deleted",
                "last_transition_at": deletion_timestamp,
            }
        status = workload.get("status") or {}
        conditions = status.get("conditions") or []
        spec = workload.get("spec") or {}

        suspended_condition = _find_condition(conditions, "Suspended")
        ready_condition = _find_condition(conditions, "Ready")

        creation_timestamp = metadata.get("creationTimestamp")

        # Expiry outranks suspension: with shutdownPolicy=Retain the controller
        # keeps the expired CR with Suspended=True still set and ignores
        # further operatingMode patches, so it must report Terminated.
        if ready_condition and ready_condition.get("reason") == "SandboxExpired":
            return {
                "state": "Terminated",
                "reason": ready_condition.get("reason"),
                "message": ready_condition.get("message"),
                "last_transition_at": ready_condition.get("lastTransitionTime")
                or creation_timestamp,
            }

        # Suspension is evaluated before readiness: a suspended sandbox has no
        # running Pod, so Ready alone cannot distinguish Paused/Pausing.
        if suspended_condition and suspended_condition.get("status") == "True":
            if spec.get("operatingMode") == "Running":
                return {
                    "state": "Resuming",
                    "reason": None,
                    "message": "Sandbox is resuming",
                    "last_transition_at": suspended_condition.get("lastTransitionTime")
                    or creation_timestamp,
                }
            return {
                "state": "Paused",
                "reason": suspended_condition.get("reason"),
                "message": suspended_condition.get("message") or "Sandbox is paused",
                "last_transition_at": suspended_condition.get("lastTransitionTime")
                or creation_timestamp,
            }

        if spec.get("operatingMode") == "Suspended":
            return {
                "state": "Pausing",
                "reason": suspended_condition.get("reason") if suspended_condition else None,
                "message": (suspended_condition or {}).get("message") or "Pausing sandbox",
                "last_transition_at": (suspended_condition or {}).get("lastTransitionTime")
                or creation_timestamp,
            }

        if not ready_condition:
            pod_state = self._pod_state_from_selector(workload)
            if pod_state:
                state, reason, message = pod_state
                return {
                    "state": state,
                    "reason": reason,
                    "message": message,
                    "last_transition_at": creation_timestamp,
                }
            return {
                "state": "Pending",
                "reason": "SANDBOX_PENDING",
                "message": "Sandbox is pending scheduling",
                "last_transition_at": creation_timestamp,
            }

        cond_status = ready_condition.get("status")
        reason = ready_condition.get("reason")
        message = ready_condition.get("message")
        last_transition_at = ready_condition.get("lastTransitionTime") or creation_timestamp
        has_platform_constraints, has_non_platform_constraints = _workload_platform_constraint_scope(
            workload,
            "podTemplate",
            self.analyze_platform_constraints_in_pod_spec,
        )

        if cond_status == "True":
            state = "Running"
        elif reason == "PodSucceeded":
            state = "Terminated"
            message = message or "Sandbox pod completed successfully."
        elif reason == "PodFailed":
            state = "Failed"
            message = message or "Sandbox pod failed."
        elif (
            cond_status == "False"
            and reason == self.INVALID_CONFIGURATION_REASON
            and metadata.get("generation") is not None
            and ready_condition.get("observedGeneration") == metadata["generation"]
        ):
            # The controller won't retry an invalid child resource. A previous
            # generation's rejection must not abort a corrected configuration.
            state = "Failed"
            message = (
                "Kubernetes rejected the sandbox configuration. Check resource requests "
                "and limits or ask the operator to check the workload template before retrying."
            )
        elif cond_status == "False" and self.is_platform_unschedulable(
            reason,
            message,
            has_platform_constraints,
            has_non_platform_constraints,
        ):
            state = "Failed"
            reason = "POD_PLATFORM_UNSCHEDULABLE"
            message = message or "Pod scheduling constraints cannot be satisfied."
        elif cond_status == "False":
            state = "Pending"
        else:
            state = "Pending"

        return {
            "state": state,
            "reason": reason,
            "message": message,
            "last_transition_at": last_transition_at,
        }

    @staticmethod
    def _extract_pod_status_fields(
        pod: Any,
    ) -> tuple[Optional[str], Optional[str], Optional[str], Optional[str]]:
        pod_status = pod.get("status") if isinstance(pod, dict) else getattr(pod, "status", None)
        if not pod_status:
            return None, None, None, None
        if isinstance(pod_status, dict):
            return (
                pod_status.get("phase"),
                pod_status.get("podIP"),
                pod_status.get("reason"),
                pod_status.get("message"),
            )
        return (
            getattr(pod_status, "phase", None),
            getattr(pod_status, "pod_ip", None),
            getattr(pod_status, "reason", None),
            getattr(pod_status, "message", None),
        )

    def _pod_state_from_selector(self, workload: Dict[str, Any]) -> Optional[tuple[str, str, str]]:
        """Resolve running/allocated/pending/terminal state from selected pods."""
        status = workload.get("status") or {}
        metadata = workload.get("metadata") or {}
        selector = status.get("selector")
        namespace = metadata.get("namespace")
        if not selector or not namespace:
            return None

        try:
            pods = self.k8s_client.list_pods(
                namespace=namespace,
                label_selector=selector,
            )
        except Exception:
            return None

        has_platform_constraints, has_non_platform_constraints = _workload_platform_constraint_scope(
            workload,
            "podTemplate",
            self.analyze_platform_constraints_in_pod_spec,
        )
        unschedulable_state: Optional[tuple[str, str, str]] = None
        allocated_state: Optional[tuple[str, str, str]] = None
        pending_state: Optional[tuple[str, str, str]] = None
        failed_state: Optional[tuple[str, str, str]] = None
        terminated_state: Optional[tuple[str, str, str]] = None

        for pod in pods:
            unschedulable_message = _extract_platform_unschedulable_message_from_pod(
                pod,
                has_platform_constraints,
                has_non_platform_constraints,
                self.is_platform_unschedulable,
            )
            if unschedulable_message:
                if unschedulable_state is None:
                    unschedulable_state = (
                        "Failed",
                        "POD_PLATFORM_UNSCHEDULABLE",
                        unschedulable_message,
                    )
                continue

            pod_phase, pod_ip, pod_reason, pod_message = self._extract_pod_status_fields(pod)
            if pod_phase is None and pod_ip is None:
                continue

            if pod_phase == "Failed":
                if failed_state is None:
                    failed_state = (
                        "Failed",
                        pod_reason or "PodFailed",
                        pod_message or "Sandbox pod failed.",
                    )
                continue

            if pod_phase == "Succeeded":
                if terminated_state is None:
                    terminated_state = (
                        "Terminated",
                        "PodSucceeded",
                        pod_message or "Sandbox pod completed successfully.",
                    )
                continue

            if pod_ip and pod_phase == "Running":
                return (
                    "Running",
                    "POD_READY",
                    "Pod is running with IP assigned",
                )
            if pod_ip and pod_phase != "Unknown":
                if allocated_state is None:
                    allocated_state = (
                        "Allocated",
                        "IP_ASSIGNED",
                        "Pod has IP assigned but not running yet",
                    )
                continue
            if pending_state is None:
                pending_state = (
                    "Pending",
                    "POD_SCHEDULED",
                    "Pod is scheduled but waiting for IP assignment",
                )

        for candidate in (
            unschedulable_state,
            allocated_state,
            pending_state,
            failed_state,
            terminated_state,
        ):
            if candidate is not None:
                return candidate

        if pods:
            return ("Pending", "POD_PENDING", "Pod is pending")

        return None

    def get_internal_endpoint(
        self, workload: Dict[str, Any], port: int, sandbox_id: str
    ) -> Optional[Endpoint]:
        """Resolve the internal endpoint from the Sandbox CR status."""
        workload_status = workload.get("status")
        if not isinstance(workload_status, dict):
            return None

        pod_ips = workload_status.get("podIPs")
        if not isinstance(pod_ips, list) or not pod_ips:
            return None

        for pod_ip in pod_ips:
            if isinstance(pod_ip, str) and pod_ip:
                host = f"[{pod_ip}]" if ":" in pod_ip else pod_ip
                return Endpoint(endpoint=f"{host}:{port}")
        return None

    def get_endpoint_info(self, workload: Dict[str, Any], port: int, sandbox_id: str) -> Optional[Endpoint]:
        if self.ingress_enabled:
            ingress_endpoint = format_ingress_endpoint(self.ingress_config, sandbox_id, port)
            if ingress_endpoint:
                return ingress_endpoint

        internal_endpoint = self.get_internal_endpoint(workload, port, sandbox_id)
        if internal_endpoint is not None:
            return internal_endpoint

        status = workload.get("status") or {}
        metadata = workload.get("metadata") or {}
        selector = status.get("selector")
        namespace = metadata.get("namespace")
        if selector and namespace:
            try:
                pods = self.k8s_client.list_pods(
                    namespace=namespace,
                    label_selector=selector,
                )
                for pod in pods:
                    pod_status = (
                        pod.get("status")
                        if isinstance(pod, dict)
                        else getattr(pod, "status", None)
                    )
                    if not pod_status:
                        continue
                    pod_ip = (
                        pod_status.get("podIP")
                        if isinstance(pod_status, dict)
                        else getattr(pod_status, "pod_ip", None)
                    )
                    pod_phase = (
                        pod_status.get("phase")
                        if isinstance(pod_status, dict)
                        else getattr(pod_status, "phase", None)
                    )
                    if pod_ip and pod_phase == "Running":
                        host = f"[{pod_ip}]" if ":" in pod_ip else pod_ip
                        return Endpoint(endpoint=f"{host}:{port}")
            except Exception as e:
                logger.warning(f"Failed to resolve pod endpoint: {e}")

        service_fqdn = status.get("serviceFQDN")
        if service_fqdn:
            return Endpoint(endpoint=f"{service_fqdn}:{port}")

        return None
