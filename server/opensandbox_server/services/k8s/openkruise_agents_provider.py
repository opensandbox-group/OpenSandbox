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

from datetime import datetime, timezone
from typing import Any, Callable, Mapping, Optional

from fastapi import HTTPException

from opensandbox_server.api.schema import (
    CreateSandboxRequest,
    Endpoint,
    ImageSpec,
    PlatformSpec,
    Volume,
)
from opensandbox_server.config import AppConfig
from opensandbox_server.extensions.keys import BOOTSTRAP_EXECD_ISOLATION_KEY
from opensandbox_server.services.constants import (
    DEFAULT_EXECD_PORT,
    EXECD_ACCESS_TOKEN_ENV,
    EXECD_INIT_AUTH_ENV,
    SANDBOX_ID_LABEL,
    SandboxErrorCodes,
)
from opensandbox_server.services.execd_auth import ExecdTokenManager
from opensandbox_server.services.helpers import format_ingress_endpoint
from opensandbox_server.services.k8s.client import K8sClient
from opensandbox_server.services.k8s.image_pull_secret_helper import (
    build_image_pull_secret,
    build_image_pull_secret_name,
)
from opensandbox_server.services.k8s.provider_common import (
    _build_execd_init_container,
    _build_main_container,
    _container_to_dict,
    _extract_platform_unschedulable_message_from_pod,
    _workload_platform_constraint_scope,
)
from opensandbox_server.services.k8s.volume_helper import apply_volumes_to_pod_spec
from opensandbox_server.services.k8s.workload_access import _get_workload_or_404
from opensandbox_server.services.k8s.workload_provider import (
    EgressWorkloadSettings,
    WorkloadProvider,
)
from opensandbox_server.services.runtime_resolver import SecureRuntimeResolver


class OpenKruiseAgentsProvider(WorkloadProvider):
    """Manage native OpenKruise Agents Sandbox resources."""

    group = "agents.kruise.io"
    controller_label_prefix = f"{group}/"
    version = "v1alpha1"
    plural = "sandboxes"
    expiration_field = "shutdownTime"

    def __init__(self, k8s_client: K8sClient, app_config: AppConfig):
        self.k8s_client = k8s_client
        assert app_config.kubernetes is not None
        self.execd_init_resources = app_config.kubernetes.execd_init_resources
        self.image_pull_policy = app_config.kubernetes.image_pull_policy
        self.execd_run_as_init = app_config.runtime.execd_run_as_init
        self.runtime_class = SecureRuntimeResolver(app_config).get_k8s_runtime_class()
        self.ingress_config = app_config.ingress
        self._execd_token_manager: ExecdTokenManager | None = None

    def set_execd_token_manager(self, manager: ExecdTokenManager | None) -> None:
        self._execd_token_manager = manager

    @classmethod
    def validate_metadata(cls, metadata: Mapping[str, str | None]) -> None:
        if any(key.startswith(cls.controller_label_prefix) for key in metadata):
            raise HTTPException(
                400,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": "agents.kruise.io metadata is reserved for the Sandbox controller.",
                },
            )

    def validate_create_request(self, request: CreateSandboxRequest, namespace: str) -> None:
        super().validate_create_request(request, namespace)
        self.validate_metadata(request.metadata or {})
        if request.platform and request.platform.os == "windows":
            raise ValueError("openkruise-agents supports Linux sandboxes only.")
        if (request.extensions or {}).get(BOOTSTRAP_EXECD_ISOLATION_KEY) == "enable":
            raise ValueError("openkruise-agents does not support bootstrap.execd.isolation=enable.")
        if request.snapshot_id:
            raise ValueError("openkruise-agents does not support snapshot restore.")
        if request.network_policy is not None:
            raise ValueError("openkruise-agents does not support networkPolicy.")
        if request.credential_proxy and request.credential_proxy.enabled:
            raise ValueError("openkruise-agents does not support credentialProxy.")

    def supports_image_auth(self) -> bool:
        return True

    def create_workload(
        self,
        sandbox_id: str,
        namespace: str,
        image_spec: Optional[ImageSpec],
        entrypoint: Optional[list[str]],
        env: dict[str, str],
        resource_limits: dict[str, str],
        labels: dict[str, str],
        expires_at: Optional[datetime],
        execd_image: str,
        extensions: Optional[dict[str, str]] = None,
        egress_settings: Optional[EgressWorkloadSettings] = None,
        volumes: Optional[list[Volume]] = None,
        platform: Optional[PlatformSpec] = None,
        annotations: Optional[dict[str, str]] = None,
        resource_requests: Optional[dict[str, str]] = None,
        egress_signing_private_pem: Optional[str] = None,
    ) -> dict[str, Any]:
        if egress_settings is not None:
            raise ValueError("openkruise-agents does not support an egress sidecar.")
        assert image_spec is not None and entrypoint is not None
        # Kruise injects agent-runtime. OpenSandbox starts execd with the application.
        init = _build_execd_init_container(execd_image, self.execd_init_resources)
        main_env = {**env, "OPENSANDBOX_ID": sandbox_id}
        if self._execd_token_manager:
            main_env[EXECD_ACCESS_TOKEN_ENV] = self._execd_token_manager.mint_env_value()
        if main_env.get(EXECD_ACCESS_TOKEN_ENV):
            main_env[EXECD_INIT_AUTH_ENV] = "1"
        if self.execd_run_as_init:
            main_env["EXECD_INIT"] = "1"
        main = _container_to_dict(
            _build_main_container(
                image_spec=image_spec,
                image_pull_policy=self.image_pull_policy,
                entrypoint=entrypoint,
                env=main_env,
                resource_limits=resource_limits,
                resource_requests=resource_requests,
            )
        )
        # execd listens before lifecycle.preStart completes.
        main["readinessProbe"] = {
            "httpGet": {"path": "/ready", "port": DEFAULT_EXECD_PORT},
            "periodSeconds": 1,
        }
        pod_spec: dict[str, Any] = {
            "restartPolicy": "Never",
            "automountServiceAccountToken": False,
            "initContainers": [_container_to_dict(init)],
            "containers": [main],
            "volumes": [{"name": "opensandbox-bin", "emptyDir": {}}],
        }
        if self.runtime_class:
            pod_spec["runtimeClassName"] = self.runtime_class
        if platform:
            self.apply_platform_node_selector(pod_spec, {}, platform)
        if volumes:
            apply_volumes_to_pod_spec(pod_spec, volumes)
        if image_spec.auth:
            pod_spec["imagePullSecrets"] = [{"name": build_image_pull_secret_name(sandbox_id)}]
        spec: dict[str, Any] = {
            "runtimes": [{"name": "agent-runtime"}],
            "template": {"metadata": {"labels": labels}, "spec": pod_spec},
        }
        if expires_at:
            spec[self.expiration_field] = expires_at.isoformat()
        api_version = f"{self.group}/{self.version}"
        manifest = {
            "apiVersion": api_version,
            "kind": "Sandbox",
            "metadata": {
                "name": sandbox_id,
                "namespace": namespace,
                "labels": labels,
                "annotations": annotations or {},
            },
            "spec": spec,
        }
        created = self.k8s_client.create_custom_object(
            self.group, self.version, namespace, self.plural, manifest
        )
        uid = created["metadata"]["uid"]
        if image_spec.auth:
            secret = build_image_pull_secret(
                sandbox_id=sandbox_id,
                image_uri=image_spec.uri,
                auth=image_spec.auth,
                owner_uid=uid,
                owner_name=sandbox_id,
                owner_api_version=api_version,
                owner_kind="Sandbox",
            )
            self.k8s_client.create_secret(namespace=namespace, body=secret)
        return {"name": sandbox_id, "uid": uid, "apiVersion": api_version, "kind": "Sandbox"}

    def subscribe_workload(
        self, sandbox_id: str, namespace: str, callback: Callable[[str, dict[str, Any]], None]
    ) -> Optional[Callable[[], None]]:
        return self.k8s_client.subscribe_custom_objects(
            group=self.group,
            version=self.version,
            namespace=namespace,
            plural=self.plural,
            names=[sandbox_id],
            callback=callback,
        )

    @classmethod
    def _without_controller_labels(cls, sandbox: dict) -> dict:
        # Omit controller labels from responses and merge patches without mutating the cache.
        metadata = sandbox["metadata"]
        labels = {
            key: value
            for key, value in metadata.get("labels", {}).items()
            if not key.startswith(cls.controller_label_prefix)
        }
        return {**sandbox, "metadata": {**metadata, "labels": labels}}

    def get_workload(
        self, sandbox_id: str, namespace: str, *, allow_informer_start: bool = True
    ) -> Optional[dict]:
        sandbox = self.k8s_client.get_custom_object(
            self.group,
            self.version,
            namespace,
            self.plural,
            sandbox_id,
            allow_informer_start=allow_informer_start,
        )
        if sandbox and sandbox["metadata"].get("labels", {}).get(SANDBOX_ID_LABEL) == sandbox_id:
            return self._without_controller_labels(sandbox)
        return None

    def delete_workload(self, sandbox_id: str, namespace: str) -> None:
        _get_workload_or_404(self, namespace, sandbox_id)
        self.k8s_client.delete_custom_object(
            self.group, self.version, namespace, self.plural, sandbox_id
        )

    def list_workloads(self, namespace: str, label_selector: str) -> list[dict]:
        sandboxes = self.k8s_client.list_custom_objects(
            self.group, self.version, namespace, self.plural, label_selector
        )
        return [self._without_controller_labels(sandbox) for sandbox in sandboxes]

    def list_workloads_all_namespaces(self, label_selector: str) -> list[dict]:
        sandboxes = self.k8s_client.list_custom_objects_all_namespaces(
            self.group, self.version, self.plural, label_selector
        )
        return [self._without_controller_labels(sandbox) for sandbox in sandboxes]

    def patch_labels(self, name: str, namespace: str, labels: dict[str, Optional[str]]) -> dict:
        self.validate_metadata(labels)
        updated = super().patch_labels(name, namespace, labels)
        return self._without_controller_labels(updated)

    def get_expiration(self, workload: dict) -> Optional[datetime]:
        value = workload["spec"].get(self.expiration_field)
        return datetime.fromisoformat(value.replace("Z", "+00:00")) if value else None

    def get_unschedulable_status(self, workload: dict) -> Optional[dict]:
        # The scheduler can reject the Pod before Kruise publishes a Ready condition.
        if any(c["type"] == "Ready" for c in workload.get("status", {}).get("conditions", [])):
            return None
        has_platform, has_other = _workload_platform_constraint_scope(
            workload, "template", self.analyze_platform_constraints_in_pod_spec
        )
        if not has_platform:
            return None
        metadata = workload["metadata"]
        pod = self.k8s_client.read_pod(metadata["namespace"], metadata["name"])
        message = _extract_platform_unschedulable_message_from_pod(
            pod, has_platform, has_other, self.is_platform_unschedulable
        )
        if not message:
            return None
        return {
            "state": "Failed",
            "reason": "POD_PLATFORM_UNSCHEDULABLE",
            "message": message,
            "last_transition_at": None,
        }

    def get_status(self, workload: dict) -> dict:
        metadata = workload["metadata"]
        if metadata.get("deletionTimestamp"):
            return {
                "state": "Stopping",
                "reason": "DELETING",
                "message": "Sandbox is being deleted",
                "last_transition_at": metadata["deletionTimestamp"],
            }

        status = workload.get("status", {})
        phase = status.get("phase")
        if phase in ("Failed", "Succeeded"):
            # Kruise updates the phase on Pod exit without updating the Ready condition.
            return {
                "state": "Failed" if phase == "Failed" else "Terminated",
                "reason": phase,
                "message": status.get("message") or "",
                "last_transition_at": None,
            }

        expires_at = self.get_expiration(workload)
        if expires_at and expires_at <= datetime.now(timezone.utc):
            return {
                "state": "Terminated",
                "reason": "SANDBOX_EXPIRED",
                "message": "Sandbox expired",
                "last_transition_at": workload["spec"][self.expiration_field],
            }

        ready = next((c for c in status.get("conditions", []) if c["type"] == "Ready"), {})
        info = status.get("podInfo", {})
        state = reason = "Pending"
        message = status.get("message") or ""
        if ready.get("status") == "False":
            reason = ready.get("reason") or state
            message = ready.get("message") or message
            constraints = _workload_platform_constraint_scope(
                workload, "template", self.analyze_platform_constraints_in_pod_spec
            )
            if reason == "StartContainerFailed":
                state = "Failed"
            elif self.is_platform_unschedulable(reason, message, *constraints):
                state = "Failed"
                reason = "POD_PLATFORM_UNSCHEDULABLE"
        elif (
            phase == "Running"
            and ready.get("status") == "True"
            and not workload["spec"].get("paused")
            and info.get("podUID")
            and info.get("podIP")
        ):
            state = reason = "Running"
        return {
            "state": state,
            "reason": reason,
            "message": message,
            "last_transition_at": ready.get("lastTransitionTime")
            or metadata.get("creationTimestamp"),
        }

    def get_endpoint_info(self, workload: dict, port: int, sandbox_id: str) -> Optional[Endpoint]:
        ingress = format_ingress_endpoint(self.ingress_config, sandbox_id, port)
        if ingress:
            return ingress
        return self.get_internal_endpoint(workload, port, sandbox_id)

    def get_internal_endpoint(
        self, workload: dict, port: int, sandbox_id: str
    ) -> Optional[Endpoint]:
        if self.get_status(workload)["state"] != "Running":
            return None
        info = workload["status"]["podInfo"]
        metadata = workload["metadata"]
        pod = self.k8s_client.read_pod(metadata["namespace"], metadata["name"])
        if not pod or pod.metadata.deletion_timestamp or pod.metadata.uid != info["podUID"]:
            return None
        if not any(
            ref.controller and ref.uid == metadata["uid"]
            for ref in pod.metadata.owner_references or []
        ):
            return None
        if pod.status.pod_ip != info["podIP"] or not any(
            c.type == "Ready" and c.status == "True" for c in pod.status.conditions or []
        ):
            return None
        ip = info["podIP"]
        host = f"[{ip}]" if ":" in ip else ip
        return Endpoint(endpoint=f"{host}:{port}")
