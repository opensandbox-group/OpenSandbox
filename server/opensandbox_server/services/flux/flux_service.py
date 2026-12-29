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

# Copyright 2026 Alibaba Group Holding Ltd.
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

import asyncio
import logging
import time
from datetime import datetime, timezone
from typing import Any, Dict, Optional
from urllib.parse import urlsplit

from fastapi import HTTPException, status

from opensandbox_server.extensions import (
    apply_access_renew_extend_seconds_to_mapping,
    apply_extensions_to_annotations,
)
from opensandbox_server.extensions.keys import ACCESS_RENEW_EXTEND_SECONDS_METADATA_KEY
from opensandbox_server.api.schema import (
    CreateSandboxRequest,
    CreateSandboxResponse,
    Endpoint,
    ListSandboxesRequest,
    ListSandboxesResponse,
    PatchSandboxMetadataRequest,
    RenewSandboxExpirationRequest,
    RenewSandboxExpirationResponse,
    Sandbox,
    SandboxStatus,
)
from opensandbox_server.config import AppConfig, INGRESS_MODE_GATEWAY, SecureAccessConfig, get_config
from opensandbox_server.services.constants import SANDBOX_ID_LABEL, SandboxErrorCodes
from opensandbox_server.services.endpoint_auth import generate_egress_token, generate_secure_access_token
from opensandbox_server.services.extension_service import ExtensionService
from opensandbox_server.services.helpers import format_ingress_endpoint
from opensandbox_server.services.k8s.create_helpers import _build_create_workload_context
from opensandbox_server.services.k8s.error_helpers import _build_k8s_api_error, _build_sandbox_not_found_error
from opensandbox_server.services.k8s.endpoint_resolver import _attach_egress_auth_headers, _attach_secure_access_headers
from opensandbox_server.services.flux.flux_sandbox_provider import FluxSandboxProvider, _map_flux_phase
from opensandbox_server.services.k8s.list_helpers import _build_list_sandboxes_response
from opensandbox_server.services.k8s.status_helpers import (
    _is_unschedulable_status,
    _normalize_create_status,
)
from opensandbox_server.services.k8s.workload_mapper import (
    _build_sandbox_from_workload,
)
from opensandbox_server.services.signing import (
    build_canonical_bytes,
    compute_signature,
    encode_expires_b36,
)
from opensandbox_server.services.k8s.workload_access import (
    _delete_workload_or_404_async,
)
from opensandbox_server.services.sandbox_service import SandboxService
from opensandbox_server.services.validators import (
    ensure_entrypoint,
    ensure_egress_configured,
    ensure_egress_runtime_compatible,
    ensure_future_expiration,
    ensure_metadata_labels,
    ensure_platform_valid,
    ensure_timeout_within_limit,
)
from opensandbox_server.services.snapshot_restore import resolve_sandbox_image_from_request
from opensandbox_server.extensions.execd import ensure_preinstalled_execd_supported

logger = logging.getLogger(__name__)

# Default namespace for flux-sandbox CRs. The flux controller watches this
# namespace; SandboxGroup/sandbox CRs are created here.
_DEFAULT_FLUX_NAMESPACE = "flux-system"

# Create-wait polling defaults (seconds). Used when app_config.kubernetes is
# absent and we cannot read the K8s-specific timeout/poll settings.
_DEFAULT_CREATE_TIMEOUT_SECONDS = 60
_DEFAULT_CREATE_POLL_INTERVAL_SECONDS = 1.0


def _endpoint_has_port(endpoint: str) -> bool:
    """Whether a host[:port][/path] endpoint already carries a port.

    Handles bracketed IPv6 (``[fd00::1]:5758``) and path-based proxy
    endpoints (``agent:44772/sandboxes/...``); a bare host returns False.
    """
    try:
        return urlsplit(f"//{endpoint}").port is not None
    except ValueError:
        # Unparsable port (e.g. host:not-a-port): keep the conservative
        # "already has a port" answer so the caller never double-appends.
        return ":" in endpoint


def _append_internal_service_port(
    endpoint: Optional[Endpoint], port: int
) -> Optional[Endpoint]:
    """Append the service port for the server-proxy internal route.

    The flux backend can report a bare agent-pod address; internal callers
    need ``host:port``. Endpoints that already carry a port or a path-based
    proxy endpoint are returned unchanged.
    """
    if endpoint is None or not endpoint.endpoint:
        return endpoint
    if _endpoint_has_port(endpoint.endpoint):
        return endpoint
    return Endpoint(
        endpoint=f"{endpoint.endpoint}:{port}",
        headers=endpoint.headers,
    )


class FluxSandboxService(SandboxService, ExtensionService):
    """
    First-class flux-sandbox runtime.

    Selected by ``runtime.type = "flux"``. Delegates sandbox lifecycle to a
    ``FluxSandboxProvider`` (gRPC client to the flux-sandbox controller) and
    reuses the shared K8s helper modules for validation, status normalization,
    workload-to-Sandbox mapping, and list pagination.
    """

    def __init__(self, config: Optional[AppConfig] = None):
        """
        Initialize the flux-sandbox runtime service.

        Args:
            config: Application configuration. Defaults to the global config.

        Raises:
            ValueError: If runtime.type is not "flux" or flux_sandbox config is missing.
            HTTPException: If the gRPC client / K8s client cannot be initialized.
        """
        self.app_config = config or get_config()
        runtime_config = self.app_config.runtime

        if runtime_config.type != "flux":
            raise ValueError("FluxSandboxService requires runtime.type = 'flux'")

        flux_cfg = self.app_config.flux_sandbox
        if flux_cfg is None:
            raise ValueError(
                "flux_sandbox configuration block is required when runtime.type = 'flux'."
            )

        self.ingress_config = self.app_config.ingress
        self.execd_image = runtime_config.execd_image

        # Namespace: prefer kubernetes.namespace if configured (for update_expiration
        # CR patching consistency), otherwise default to the flux-system namespace.
        k8s_cfg = self.app_config.kubernetes
        self.namespace = (k8s_cfg.namespace if k8s_cfg and k8s_cfg.namespace else _DEFAULT_FLUX_NAMESPACE)

        # K8sClient is needed by FluxSandboxProvider.update_expiration (direct CR
        # patch of spec.expireTime). If kubernetes config is absent, renewal is
        # degraded (will raise at call time), but create/get/delete/list still work.
        self.k8s_client = None
        if k8s_cfg is not None:
            try:
                from opensandbox_server.services.k8s.client import K8sClient
                self.k8s_client = K8sClient(k8s_cfg)
                logger.info("K8sClient initialized for flux runtime (used by update_expiration)")
            except Exception as e:
                logger.warning(
                    "K8sClient initialization failed; update_expiration will be unavailable: %s", e
                )

        # Construct the gRPC-backed workload provider directly (no factory).
        self.workload_provider = FluxSandboxProvider(self.k8s_client, app_config=self.app_config)
        logger.info(
            "FluxSandboxService initialized: namespace=%s, execd_image=%s, endpoint=%s",
            self.namespace,
            self.execd_image,
            flux_cfg.endpoint,
        )

    # ------------------------------------------------------------------
    # create-wait polling
    # ------------------------------------------------------------------
    async def _wait_for_sandbox_ready(
        self,
        sandbox_id: str,
        timeout_seconds: int = _DEFAULT_CREATE_TIMEOUT_SECONDS,
        poll_interval_seconds: float = _DEFAULT_CREATE_POLL_INTERVAL_SECONDS,
    ) -> Dict[str, Any]:
        """
        Poll the flux backend until the sandbox reaches Running/Allocated.

        Note: in the current flux runtime, ``create_sandbox`` skips this poll
        loop entirely — the CreateSandbox gRPC returns phase=Running directly.
        This method is retained for compatibility and for potential future use
        where a create-wait loop is needed.

        Raises:
            HTTPException: 400 if unschedulable, 504 on timeout.
        """
        logger.info(
            "Waiting for flux sandbox %s to be ready (timeout: %ss)", sandbox_id, timeout_seconds
        )
        start_time = time.time()
        last_state = None
        last_message = None

        while time.time() - start_time < timeout_seconds:
            try:
                workload = await self.workload_provider.get_workload(
                    sandbox_id=sandbox_id,
                    namespace=self.namespace,
                )
                if not workload:
                    logger.debug("Workload not found yet for sandbox %s", sandbox_id)
                    await asyncio.sleep(poll_interval_seconds)
                    continue

                status_info = _normalize_create_status(
                    self.workload_provider.get_status(workload)
                )
                current_state = status_info["state"]
                current_message = status_info["message"]

                if current_state != last_state or current_message != last_message:
                    logger.info(
                        "Sandbox %s state: %s - %s", sandbox_id, current_state, current_message
                    )
                    last_state = current_state
                    last_message = current_message

                if current_state in ("Running", "Allocated"):
                    return workload
                if _is_unschedulable_status(status_info):
                    raise HTTPException(
                        status_code=status.HTTP_400_BAD_REQUEST,
                        detail={
                            "code": SandboxErrorCodes.INVALID_PARAMETER,
                            "message": (
                                f"Sandbox {sandbox_id} is unschedulable: "
                                f"{current_message or status_info.get('reason') or 'no scheduler details'}"
                            ),
                        },
                    )
            except HTTPException:
                raise
            except Exception as e:
                logger.warning("Error checking sandbox %s status: %s", sandbox_id, e, exc_info=True)

            await asyncio.sleep(poll_interval_seconds)

        elapsed = time.time() - start_time
        raise HTTPException(
            status_code=status.HTTP_504_GATEWAY_TIMEOUT,
            detail={
                "code": SandboxErrorCodes.K8S_POD_READY_TIMEOUT,
                "message": (
                    f"Timeout waiting for sandbox {sandbox_id} to be ready. "
                    f"Elapsed: {elapsed:.1f}s, Last state: {last_state}"
                ),
            },
        )

    # ------------------------------------------------------------------
    # Validation helpers (shared with K8s runtime)
    # ------------------------------------------------------------------
    def _ensure_network_policy_support(self, request: CreateSandboxRequest) -> None:
        ensure_egress_configured(request.network_policy, self.app_config.egress)
        ensure_egress_runtime_compatible(request.network_policy, self.app_config.secure_runtime)

    def _ensure_image_auth_support(self, request: CreateSandboxRequest) -> None:
        if request.image is None or request.image.auth is None:
            return
        if self.workload_provider.supports_image_auth():
            return
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    "image.auth is not supported by the flux-sandbox runtime. "
                    "Use imagePullSecrets via Kubernetes ServiceAccount or pre-pull images."
                ),
            },
        )

    def _ensure_secure_access_support(self, request: CreateSandboxRequest) -> None:
        if not request.secure_access:
            return
        if self.ingress_config and self.ingress_config.mode == INGRESS_MODE_GATEWAY:
            return
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    "secureAccess is currently supported only for sandboxes exposed "
                    "through ingress.mode='gateway'. Configure ingress gateway mode or disable secureAccess."
                ),
            },
        )

    def _create_timeout_settings(self):
        """Resolve create-wait timeout/poll from kubernetes config or defaults."""
        k8s_cfg = self.app_config.kubernetes
        if k8s_cfg is not None:
            timeout = getattr(k8s_cfg, "sandbox_create_timeout_seconds", None) or _DEFAULT_CREATE_TIMEOUT_SECONDS
            poll = getattr(k8s_cfg, "sandbox_create_poll_interval_seconds", None) or _DEFAULT_CREATE_POLL_INTERVAL_SECONDS
            return timeout, poll
        return _DEFAULT_CREATE_TIMEOUT_SECONDS, _DEFAULT_CREATE_POLL_INTERVAL_SECONDS

    # ------------------------------------------------------------------
    # create_sandbox (async)
    # ------------------------------------------------------------------
    async def create_sandbox(self, request: CreateSandboxRequest) -> CreateSandboxResponse:
        """
        Create a sandbox via the flux-sandbox controller gRPC backend.

        Flow: validate → build context (labels/annotations/expires_at) →
        create_workload → poll get_workload+get_status until ready →
        normalize status → assemble CreateSandboxResponse.

        On create_workload failure, the workload is rolled back via
        delete_workload before re-raising.
        """
        # Segment timing: track per-phase cost to isolate the HTTP/gRPC/assemble
        # breakdown. Logged at INFO for every create so perf-test runs can
        # aggregate percentiles from server logs.
        ensure_preinstalled_execd_supported(request, self.app_config)
        t_start = time.perf_counter()

        # --- Validation (shared with K8s runtime) ---
        pool_ref = (request.extensions or {}).get("poolRef", "").strip()
        has_pool_ref = bool(pool_ref)

        if not has_pool_ref:
            request = resolve_sandbox_image_from_request(
                request,
                runtime_type=self.app_config.runtime.type,
                vm_snapshot_restore_enabled=False,
            )
            ensure_entrypoint(request.entrypoint or [])
        ensure_metadata_labels(request.metadata)
        ensure_platform_valid(request.platform)
        ensure_timeout_within_limit(
            request.timeout,
            self.app_config.server.max_sandbox_timeout_seconds,
        )
        self._ensure_secure_access_support(request)
        self._ensure_network_policy_support(request)
        self._ensure_image_auth_support(request)
        t_validate = time.perf_counter()

        sandbox_id = self.generate_sandbox_id()
        created_at = datetime.now(timezone.utc)

        # --- Build context (labels include opensandbox.io/id, annotations, expires_at) ---
        context = _build_create_workload_context(
            app_config=self.app_config,
            request=request,
            sandbox_id=sandbox_id,
            created_at=created_at,
            egress_token_factory=generate_egress_token,
            secure_access_token_factory=generate_secure_access_token,
        )
        apply_access_renew_extend_seconds_to_mapping(context.annotations, request.extensions)
        apply_extensions_to_annotations(context.annotations, request.extensions)
        # Inject team_id from snapshot restore into annotations so the scheduler
        # can pass it as the team_id query param to TemplateManager.ResolveSnapshot.
        team_id = (request.extensions or {}).get("e2b.dev/team-id")
        if team_id:
            context.annotations["e2b.dev/team-id"] = team_id
        t_context = time.perf_counter()

        # --- Create the backend workload via gRPC ---
        try:
            workload_info = await self.workload_provider.create_workload(
                sandbox_id=sandbox_id,
                namespace=self.namespace,
                image_spec=request.image,
                entrypoint=request.entrypoint,
                env=context.sandbox_env,
                resource_limits=context.resource_limits,
                resource_requests=context.resource_requests or None,
                labels=context.labels,
                annotations=context.annotations or None,
                expires_at=context.expires_at,
                execd_image=self.execd_image,
                extensions=request.extensions,
                network_policy=request.network_policy,
                egress_image=context.egress_image,
                egress_auth_token=context.egress_auth_token,
                egress_mode=context.egress_mode,
                credential_proxy_enabled=context.credential_proxy_enabled,
                egress_env=context.egress_env,
                volumes=request.volumes,
                platform=request.platform,
            )
        except ValueError:
            # Provider preflight rejection (e.g. missing sandboxGroup) → 400.
            raise
        except Exception as create_ex:
            # Attempt rollback so the backend doesn't retain a partial workload.
            try:
                await self.workload_provider.delete_workload(
                    sandbox_id,
                    self.namespace,
                )
                logger.info(
                    "Rolled back partial workload for sandbox %s after create_workload failure: %s",
                    sandbox_id, create_ex,
                )
            except Exception as rb_ex:
                logger.error(
                    "s=%s | create_workload raised and rollback delete_workload also failed: %s | create_ex=%s",
                    sandbox_id, rb_ex, create_ex,
                )
            raise
        t_grpc = time.perf_counter()

        logger.info("Created flux sandbox: id=%s, workload=%s", sandbox_id, workload_info.get("name"))

        # --- Assemble response directly (skip create-wait polling) ---
        # flux controller's CreateSandbox gRPC is synchronous — it returns
        # phase=Running only after the agent has created the runtime container.
        # Running maps directly to the Running state, so there is no need to
        # poll get_workload+get_status. Skipping the poll loop halves the gRPC
        # call count (1 create instead of 1 create + N polls), which is
        # critical for high-concurrency performance.
        #
        # The phase and message come directly from the CreateSandbox gRPC
        # response (carried in workload_info), mapped via _map_flux_phase.
        phase = workload_info.get("phase", "Running")
        state, reason, _ = _map_flux_phase(phase)
        status_info = _normalize_create_status({
            "state": state,
            "reason": reason,
            "message": workload_info.get("message", ""),
            "last_transition_at": created_at.strftime("%Y-%m-%dT%H:%M:%SZ"),
        })
        t_assemble = time.perf_counter()

        # Segment timing log: validate/context/grpc/assemble in milliseconds.
        logger.info(
            "flux_create_timing s=%s validate=%.2fms context=%.2fms to_thread_plus_grpc=%.2fms assemble=%.2fms total=%.2fms",
            sandbox_id,
            (t_validate - t_start) * 1000,
            (t_context - t_validate) * 1000,
            (t_grpc - t_context) * 1000,
            (t_assemble - t_grpc) * 1000,
            (t_assemble - t_start) * 1000,
        )

        return CreateSandboxResponse(
            id=sandbox_id,
            status=SandboxStatus(
                state=status_info["state"],
                reason=status_info["reason"],
                message=status_info["message"],
                last_transition_at=status_info["last_transition_at"],
            ),
            created_at=created_at,
            expires_at=context.expires_at,
            metadata=request.metadata,
            extensions=None,
            entrypoint=request.entrypoint,
            platform=request.platform,
        )

    # ------------------------------------------------------------------
    # get_sandbox
    # ------------------------------------------------------------------
    async def get_sandbox(self, sandbox_id: str) -> Sandbox:
        """Query a single sandbox by ID. Raises 404 if not found."""
        try:
            workload = await self.workload_provider.get_workload(
                sandbox_id=sandbox_id, namespace=self.namespace
            )
            if not workload:
                raise _build_sandbox_not_found_error(sandbox_id)
            return _build_sandbox_from_workload(workload, self.workload_provider)
        except HTTPException:
            raise
        except Exception as e:
            logger.error("Error getting sandbox %s: %s", sandbox_id, e)
            raise _build_k8s_api_error("get sandbox", e) from e

    def get_sandbox_sync(self, sandbox_id: str) -> Sandbox:
        """Synchronous version of get_sandbox for use in ThreadPoolExecutor contexts
        (e.g. PersistedSnapshotService.create_snapshot). Uses a synchronous gRPC stub
        instead of the async grpc.aio channel."""
        try:
            workload = self.workload_provider.get_workload_sync(
                sandbox_id=sandbox_id, namespace=self.namespace
            )
            if not workload:
                raise _build_sandbox_not_found_error(sandbox_id)
            return _build_sandbox_from_workload(workload, self.workload_provider)
        except HTTPException:
            raise
        except Exception as e:
            logger.error("Error getting sandbox %s: %s", sandbox_id, e)
            raise _build_k8s_api_error("get sandbox", e) from e

    # ------------------------------------------------------------------
    # list_sandboxes
    # ------------------------------------------------------------------
    async def list_sandboxes(self, request: ListSandboxesRequest) -> ListSandboxesResponse:
        """List sandboxes with filtering and pagination."""
        try:
            workloads = await self.workload_provider.list_workloads(
                namespace=self.namespace,
                label_selector=SANDBOX_ID_LABEL,
            )
            sandboxes = [
                _build_sandbox_from_workload(w, self.workload_provider) for w in workloads
            ]
            return _build_list_sandboxes_response(sandboxes, request)
        except Exception as e:
            logger.error("Error listing sandboxes: %s", e)
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.K8S_API_ERROR,
                    "message": f"Failed to list sandboxes: {e}",
                },
            ) from e

    # ------------------------------------------------------------------
    # delete_sandbox
    # ------------------------------------------------------------------
    async def delete_sandbox(self, sandbox_id: str) -> None:
        """Delete a sandbox by ID. Raises 404 if not found."""
        try:
            await _delete_workload_or_404_async(
                self.workload_provider, self.namespace, sandbox_id
            )
            logger.info("Deleted flux sandbox: %s", sandbox_id)
        except HTTPException:
            raise
        except Exception as e:
            logger.error("Error deleting sandbox %s: %s", sandbox_id, e)
            raise _build_k8s_api_error("delete sandbox", e) from e

    # ------------------------------------------------------------------
    # pause / resume
    # ------------------------------------------------------------------
    async def pause_sandbox(self, sandbox_id: str) -> None:
        try:
            await self.workload_provider.pause_sandbox(sandbox_id, self.namespace)
        except NotImplementedError:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_STATE,
                    "message": "Pause is not supported by the flux-sandbox runtime",
                },
            )
        except ValueError as e:
            msg = str(e)
            if "not found" in msg:
                raise HTTPException(
                    status_code=status.HTTP_404_NOT_FOUND,
                    detail={"code": SandboxErrorCodes.K8S_SANDBOX_NOT_FOUND, "message": msg},
                )
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={"code": SandboxErrorCodes.INVALID_STATE, "message": msg},
            )
        except Exception as e:
            logger.error("Failed to pause sandbox %s: %s", sandbox_id, e)
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={"code": SandboxErrorCodes.K8S_API_ERROR, "message": f"Failed to pause sandbox: {e}"},
            )

    async def resume_sandbox(self, sandbox_id: str) -> None:
        try:
            await self.workload_provider.resume_sandbox(sandbox_id, self.namespace)
        except NotImplementedError:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_STATE,
                    "message": "Resume is not supported by the flux-sandbox runtime",
                },
            )
        except ValueError as e:
            msg = str(e)
            if "not found" in msg:
                raise HTTPException(
                    status_code=status.HTTP_404_NOT_FOUND,
                    detail={"code": SandboxErrorCodes.K8S_SANDBOX_NOT_FOUND, "message": msg},
                )
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={"code": SandboxErrorCodes.INVALID_STATE, "message": msg},
            )
        except Exception as e:
            logger.error("Failed to resume sandbox %s: %s", sandbox_id, e)
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={"code": SandboxErrorCodes.K8S_API_ERROR, "message": f"Failed to resume sandbox: {e}"},
            )

    # ------------------------------------------------------------------
    # get_access_renew_extend_seconds (ExtensionService)
    # ------------------------------------------------------------------
    async def get_access_renew_extend_seconds(self, sandbox_id: str) -> Optional[int]:
        workload = await self.workload_provider.get_workload(
            sandbox_id=sandbox_id, namespace=self.namespace
        )
        if not workload:
            return None
        if isinstance(workload, dict):
            annotations = workload.get("metadata", {}).get("annotations") or {}
        else:
            md = getattr(workload, "metadata", None)
            raw_ann = getattr(md, "annotations", None) if md else None
            annotations = raw_ann if isinstance(raw_ann, dict) else {}
        raw = annotations.get(ACCESS_RENEW_EXTEND_SECONDS_METADATA_KEY)
        if raw is None or not str(raw).strip():
            return None
        try:
            return int(str(raw).strip())
        except ValueError:
            return None

    # ------------------------------------------------------------------
    # renew_expiration
    # ------------------------------------------------------------------
    async def renew_expiration(
        self,
        sandbox_id: str,
        request: RenewSandboxExpirationRequest,
    ) -> RenewSandboxExpirationResponse:
        new_expiration = ensure_future_expiration(request.expires_at)
        try:
            workload = await self.workload_provider.get_workload(
                sandbox_id=sandbox_id, namespace=self.namespace
            )
            if not workload:
                raise _build_sandbox_not_found_error(sandbox_id)
            current_expiration = self.workload_provider.get_expiration(workload)
            if current_expiration is None:
                raise HTTPException(
                    status_code=status.HTTP_409_CONFLICT,
                    detail={
                        "code": SandboxErrorCodes.INVALID_EXPIRATION,
                        "message": f"Sandbox {sandbox_id} does not have automatic expiration enabled.",
                    },
                )
            self.workload_provider.update_expiration(
                sandbox_id=sandbox_id,
                namespace=self.namespace,
                expires_at=new_expiration,
            )
            logger.info("Renewed flux sandbox %s expiration to %s", sandbox_id, new_expiration)
            return RenewSandboxExpirationResponse(expires_at=new_expiration)
        except HTTPException:
            raise
        except Exception as e:
            logger.error("Error renewing expiration for %s: %s", sandbox_id, e)
            raise _build_k8s_api_error("renew expiration", e) from e

    # ------------------------------------------------------------------
    # patch_sandbox_metadata
    # ------------------------------------------------------------------
    async def patch_sandbox_metadata(self, sandbox_id: str, patch: PatchSandboxMetadataRequest) -> Sandbox:
        """Patch sandbox metadata labels via JSON Merge Patch (RFC 7396)."""
        workload = await self.workload_provider.get_workload(
            sandbox_id=sandbox_id, namespace=self.namespace
        )
        if not workload:
            raise _build_sandbox_not_found_error(sandbox_id)

        if isinstance(workload, dict):
            labels = dict(workload.get("metadata", {}).get("labels") or {})
            name = workload["metadata"]["name"]
        else:
            labels = dict(getattr(workload.metadata, "labels", None) or {})
            name = workload.metadata.name

        new_labels = self._apply_metadata_patch(labels, patch)

        # Build merge-patch body: desired labels + null markers for deletions.
        label_patch: Dict[str, Optional[str]] = dict(new_labels)
        for key, value in patch.items():
            if value is None:
                label_patch[key] = None

        try:
            updated = await self.workload_provider.patch_labels(
                name=name, namespace=self.namespace, labels=label_patch
            )
        except Exception as e:
            logger.error("Error patching labels for sandbox %s: %s", sandbox_id, e)
            raise _build_k8s_api_error("patch sandbox labels", e) from e

        return _build_sandbox_from_workload(updated, self.workload_provider)

    # ------------------------------------------------------------------
    # get_endpoint
    # ------------------------------------------------------------------
    async def get_endpoint(
        self,
        sandbox_id: str,
        port: int,
        resolve_internal: bool = False,
        expires: Optional[int] = None,
    ) -> Endpoint:
        """
        Get the access endpoint for a sandbox service port.

        Supports signed ingress endpoints (OSEP-0011) when ``expires`` is set
        and ingress is in gateway mode; otherwise delegates to the provider's
        ``get_endpoint_info``.
        """
        self.validate_port(port)

        if expires is not None:
            if expires < 0:
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_PARAMETER,
                        "message": "expires must be a non-negative Unix timestamp (uint64).",
                    },
                )
            now = int(time.time())
            if expires <= now:
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_PARAMETER,
                        "message": f"expires ({expires}) must be greater than current time ({now}).",
                    },
                )
            if expires > 18446744073709551615:
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_PARAMETER,
                        "message": "expires exceeds uint64 maximum value.",
                    },
                )

        try:
            workload = await self.workload_provider.get_workload(
                sandbox_id=sandbox_id, namespace=self.namespace
            )
            if not workload:
                raise _build_sandbox_not_found_error(sandbox_id)

            if expires is not None:
                endpoint = self._build_signed_endpoint(sandbox_id, port, expires)
            else:
                endpoint = self.workload_provider.get_endpoint_info(workload, port, sandbox_id)
                if resolve_internal:
                    endpoint = _append_internal_service_port(endpoint, port)

            if not endpoint:
                raise HTTPException(
                    status_code=status.HTTP_404_NOT_FOUND,
                    detail={
                        "code": SandboxErrorCodes.K8S_POD_IP_NOT_AVAILABLE,
                        "message": "Endpoint is not yet available. The sandbox may still be starting.",
                    },
                )
            if expires is None:
                _attach_secure_access_headers(endpoint, workload)
            _attach_egress_auth_headers(endpoint, workload, port)
            return endpoint
        except HTTPException:
            raise
        except Exception as e:
            logger.error("Error getting endpoint for %s:%s: %s", sandbox_id, port, e)
            raise _build_k8s_api_error("get endpoint", e) from e

    def _build_signed_endpoint(self, sandbox_id: str, port: int, expires: int) -> Endpoint:
        """Build a signed ingress endpoint per OSEP-0011."""
        secure_cfg = self._get_secure_access_config()
        expires_b36 = encode_expires_b36(expires)
        secret = secure_cfg.get_active_secret_bytes()
        active_key = secure_cfg.active_key
        canonical = build_canonical_bytes(sandbox_id, port, expires_b36)
        signature = compute_signature(secret, active_key, canonical)

        endpoint = format_ingress_endpoint(
            self.ingress_config, sandbox_id, port, expires_b36=expires_b36, signature=signature
        )
        if endpoint is None:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        "Signed routes are only available when ingress is in gateway mode. "
                        "Configure ingress gateway or omit the expires parameter."
                    ),
                },
            )
        return endpoint

    def _get_secure_access_config(self) -> SecureAccessConfig:
        """Return the secure_access config or raise 400 if not configured."""
        if not self.ingress_config or self.ingress_config.mode != INGRESS_MODE_GATEWAY:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        "Signed routes require ingress.mode = 'gateway'. "
                        "Configure ingress gateway or omit the expires parameter."
                    ),
                },
            )
        secure = self.ingress_config.secure_access
        if secure is None:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        "Signed routes require ingress.secure_access to be configured "
                        "with signing keys. Configure secure_access or omit the expires parameter."
                    ),
                },
            )
        return secure

    # ------------------------------------------------------------------
    # Diagnostics (not supported by flux runtime)
    # ------------------------------------------------------------------
    def get_sandbox_logs(
        self, sandbox_id: str, tail: int = 100, since: str | None = None, container: str | None = None
    ) -> str:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": "Logs are not supported by the flux-sandbox runtime.",
            },
        )

    def get_sandbox_inspect(self, sandbox_id: str) -> str:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": "Inspect is not supported by the flux-sandbox runtime.",
            },
        )

    def get_sandbox_events(self, sandbox_id: str, limit: int = 50) -> str:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": "Events are not supported by the flux-sandbox runtime.",
            },
        )
