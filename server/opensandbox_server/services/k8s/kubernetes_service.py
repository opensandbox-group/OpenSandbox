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

"""Kubernetes-based implementation of SandboxService."""

import asyncio
import logging
import math
import time
from contextvars import copy_context
from datetime import datetime, timezone
from functools import partial
from typing import Any, Callable, Dict, Literal, Optional, ParamSpec, TypeVar, overload

import anyio
from fastapi import HTTPException, status
from kubernetes.client import ApiException

from opensandbox_server.extensions import (
    apply_access_renew_extend_seconds_to_mapping,
    apply_extensions_to_mapping,
    extract_extensions_from_mapping,
)
from opensandbox_server.extensions.keys import ACCESS_RENEW_EXTEND_SECONDS_METADATA_KEY
from opensandbox_server.api.schema import (
    CreateSandboxRequest,
    CreateSandboxResponse,
    Endpoint,
    ListSandboxesRequest,
    ListSandboxesResponse,
    NetworkPolicy,
    NetworkRule,
    PatchSandboxMetadataRequest,
    RenewSandboxExpirationRequest,
    RenewSandboxExpirationResponse,
    Sandbox,
    SandboxStatus,
)
from opensandbox_server.config import AppConfig, INGRESS_MODE_GATEWAY, SecureAccessConfig, get_config
from opensandbox_server.services.constants import (
    EGRESS_SIGNING_JWK_ANNOTATION,
    EXECD_ACCESS_TOKEN_ENV,
    EXECD_INIT_AUTH_ENV,
    SANDBOX_ID_LABEL,
    SANDBOX_MANAGED_PVCS_ANNOTATION,
    SANDBOX_MANAGED_VOLUMES_LABEL,
    SANDBOX_TENANT_LABEL,
    SandboxErrorCodes,
)
from opensandbox_server.services.egress_signing import parse_recorded_jwk
from opensandbox_server.services.jwks import JWKSBackendError
from opensandbox_server.services.endpoint_auth import (
    generate_egress_token,
    generate_execd_access_token,
)
from opensandbox_server.services.execd_auth import ExecdTokenManager
from opensandbox_server.services.extension_service import ExtensionService
from opensandbox_server.services.helpers import (
    build_list_sandboxes_response,
    format_ingress_endpoint,
    is_egress_forward_mode,
)
from opensandbox_server.services.k8s.agent_sandbox_provider import AgentSandboxProvider
from opensandbox_server.services.k8s.create_helpers import _build_create_workload_context
from opensandbox_server.services.k8s.error_helpers import (
    _build_k8s_api_error,
    _build_quota_exceeded_error,
    _build_sandbox_not_found_error,
    _is_not_found_error,
    _is_retryable_api_error,
    _quota_rejection_message,
)
from opensandbox_server.services.k8s.k8s_diagnostics import (
    K8sDiagnosticsMixin,
    K8sStartupDiagnosticsMixin,
)
from opensandbox_server.services.k8s.endpoint_resolver import (
    _attach_egress_auth_headers,
    _attach_execd_auth_headers,
    _attach_secure_access_headers,
)
from opensandbox_server.services.k8s.list_helpers import build_sandbox_label_selector
from opensandbox_server.services.k8s.pvc_inventory import (
    ManagedPvc,
    encode_managed_pvcs,
    managed_pvcs_from_workload,
)
from opensandbox_server.services.k8s.status_helpers import (
    _is_pool_capacity_exhausted_status,
    _is_quota_exhausted_status,
    _is_unschedulable_status,
    _normalize_create_status,
)
from opensandbox_server.services.k8s.workload_mapper import (
    _build_sandbox_from_workload,
    _extract_platform_from_workload,
)
from opensandbox_server.services.signing import (
    build_canonical_bytes,
    compute_signature,
    encode_expires_b36,
)
from opensandbox_server.services.k8s.workload_access import (
    _delete_workload_or_404,
    _enforce_tenant_ownership,
    _get_owned_workload_or_404,
    _workload_labels,
)
from opensandbox_server.services.sandbox_service import SandboxService
from opensandbox_server.services.validators import (
    ensure_credential_proxy_configured,
    ensure_entrypoint,
    ensure_egress_configured,
    ensure_egress_runtime_compatible,
    ensure_future_expiration,
    ensure_metadata_labels,
    ensure_platform_valid,
    ensure_timeout_within_limit,
    ensure_volumes_valid,
)
from opensandbox_server.services.k8s.client import K8sClient
from opensandbox_server.services.k8s.provider_factory import create_workload_provider
from opensandbox_server.services.snapshot_restore import resolve_sandbox_image_from_request
from opensandbox_server.tenants.context import (
    get_current_tenant,
    get_observed_namespace,
    get_resolved_sandbox_ns,
    remember_resolved_sandbox_ns,
)
from opensandbox_server.tenants.provider import TenantProvider

logger = logging.getLogger(__name__)

# A 403 on the cluster-wide LIST means the service account lacks RBAC list
# permission; that is a deployment property no retry fixes within a window
# this short, so back off flat (not exponential) and say so once per window.
_CLUSTER_LOOKUP_FORBIDDEN_BACKOFF_SECONDS = 600.0

# How often the create wait loop asks the provider whether a Pending sandbox
# can never be scheduled; the check may list pods. The first check waits one
# interval too, since the controller has usually not created a pod yet.
_UNSCHEDULABLE_PROBE_INTERVAL_SECONDS = 5.0


#: Upper bound on the extra time a create timeout spends reading Pod details.
_STARTUP_DETAILS_TIMEOUT_SECONDS = 5.0

# Waits between attempts of one API call during managed-PVC cleanup.
_PVC_CLEANUP_RETRY_DELAYS_SECONDS = (0.5, 1.0)


def _is_namespace_not_found(exc: Exception) -> bool:
    """True when a K8s ApiException indicates the target namespace does not exist."""
    try:
        if not isinstance(exc, ApiException):
            return False
        return exc.status == 404 and "namespace" in str(exc).lower()
    except Exception:
        return False


_PvcResult = TypeVar("_PvcResult")


def _call_pvc_cleanup_api(
    action: str, call: Callable[..., _PvcResult], *args: Any, **kwargs: Any
) -> _PvcResult:
    """Call the Kubernetes API, retrying transient errors.

    After a failed create the caller has no sandbox ID to repeat the cleanup
    with, so one failed request would leave the claim behind. The waits are
    short because the caller blocks on them: they cover a brief error,
    not an API server outage.
    """
    for delay in _PVC_CLEANUP_RETRY_DELAYS_SECONDS:
        try:
            return call(*args, **kwargs)
        except ApiException as exc:
            if not _is_retryable_api_error(exc):
                raise
            logger.info(f"Failed to {action} (HTTP {exc.status}), retrying in {delay}s")
        time.sleep(delay)
    return call(*args, **kwargs)


def _pvc_uid(pvc: Any) -> Optional[str]:
    uid = getattr(getattr(pvc, "metadata", None), "uid", None)
    return uid if isinstance(uid, str) and uid else None


def _deleted_before_ready_error(sandbox_id: str, detail: Optional[str] = None) -> HTTPException:
    return HTTPException(
        status_code=status.HTTP_409_CONFLICT,
        detail={
            "code": SandboxErrorCodes.INVALID_PARAMETER,
            "message": (
                f"Sandbox {sandbox_id} was deleted before it was ready"
                + (f" ({detail})" if detail else "")
            ),
        },
    )


_WriteParams = ParamSpec("_WriteParams")
_WriteResult = TypeVar("_WriteResult")


async def _finish_kubernetes_write(
    write: Callable[_WriteParams, _WriteResult],
    /,
    *args: _WriteParams.args,
    **kwargs: _WriteParams.kwargs,
) -> _WriteResult:
    # Track the executor future directly. Server shutdown can cancel every
    # asyncio task, but the Kubernetes write in the worker thread keeps running.
    loop = asyncio.get_running_loop()
    write_future = loop.run_in_executor(None, copy_context().run, partial(write, *args, **kwargs))
    try:
        return await asyncio.shield(write_future)
    except asyncio.CancelledError:
        # AnyIO cancels every subsequent await in the request scope. Shield
        # that scope while settling the write, alongside direct task cancels.
        with anyio.CancelScope(shield=True):
            while not write_future.done():
                try:
                    await asyncio.shield(write_future)
                except asyncio.CancelledError:
                    continue
                except Exception:
                    break
        if not write_future.cancelled() and (error := write_future.exception()) is not None:
            logger.warning("Kubernetes write failed during sandbox cancellation", exc_info=error)
        raise


class KubernetesSandboxService(
    K8sDiagnosticsMixin, K8sStartupDiagnosticsMixin, SandboxService, ExtensionService
):
    def __init__(self, config: Optional[AppConfig] = None):
        self.app_config = config or get_config()
        runtime_config = self.app_config.runtime
        
        if runtime_config.type != "kubernetes":
            raise ValueError("KubernetesSandboxService requires runtime.type = 'kubernetes'")
        
        if not self.app_config.kubernetes:
            raise ValueError("Kubernetes configuration is required")

        self.ingress_config = self.app_config.ingress

        self.namespace = self.app_config.kubernetes.namespace or "default"
        self.execd_image = runtime_config.execd_image
        self._execd_token_manager: Optional[ExecdTokenManager] = None
        execd_cfg = self.app_config.execd
        if execd_cfg and execd_cfg.auth_signing_key_file:
            self._execd_token_manager = ExecdTokenManager(execd_cfg)
            logger.info(
                f"Initialized execd HMAC token manager from {execd_cfg.auth_signing_key_file}"
            )
        self._tenant_provider: Optional[TenantProvider] = None
        self._jwks_invalidator: Optional[Any] = None
        # Monotonic timestamp of the last RBAC-forbidden cluster-wide lookup;
        # lookups are skipped until the backoff window elapses. Thread-race
        # tolerant: a stale read costs at most one extra denied LIST.
        self._cluster_lookup_forbidden_monotonic: Optional[float] = None

        try:
            self.k8s_client = K8sClient(self.app_config.kubernetes)
            logger.info("Kubernetes client initialized successfully")
        except Exception as e:
            logger.error(f"Failed to initialize Kubernetes client: {e}")
            raise HTTPException(
                status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                detail={
                    "code": SandboxErrorCodes.K8S_INITIALIZATION_ERROR,
                    "message": f"Failed to initialize Kubernetes client: {str(e)}",
                },
            ) from e

        provider_type = self.app_config.kubernetes.workload_provider
        try:
            self.workload_provider = create_workload_provider(
                provider_type=provider_type,
                k8s_client=self.k8s_client,
                app_config=self.app_config,
            )
            self.workload_provider.set_execd_token_manager(self._execd_token_manager)
            logger.info(
                f"Initialized workload provider: {self.workload_provider.__class__.__name__}"
            )
        except ValueError as e:
            logger.error(f"Failed to create workload provider: {e}")
            raise HTTPException(
                status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                detail={
                    "code": SandboxErrorCodes.K8S_INITIALIZATION_ERROR,
                    "message": f"Invalid workload provider configuration: {str(e)}",
                },
            ) from e

        logger.info(
            f"KubernetesSandboxService initialized: "
            f"namespace={self.namespace}, execd_image={self.execd_image}"
        )

    def set_tenant_provider(self, provider: object) -> None:
        self._tenant_provider = provider  # type: ignore[assignment]

    def close(self) -> None:
        self.k8s_client.stop_informers()

    def _ensure_execd_auth_env_allowed(self, request: CreateSandboxRequest) -> None:
        if request.env:
            app_cfg = getattr(self, "app_config", None)
            has_operator_isolation_cfg = (
                app_cfg is not None
                and app_cfg.runtime.execd_isolation_config is not None
            )
            for key, value in request.env.items():
                if (
                    has_operator_isolation_cfg
                    and isinstance(key, str)
                    and key.startswith("EXECD_ISOLATION_CONFIG=")
                    and "\x00" not in key
                ):
                    continue
                if not isinstance(key, str) or not key or "=" in key or "\x00" in key:
                    raise HTTPException(
                        status_code=status.HTTP_400_BAD_REQUEST,
                        detail={
                            "code": SandboxErrorCodes.INVALID_PARAMETER,
                            "message": (
                                f"Invalid environment variable name {key!r}: "
                                "must be a non-empty string without '=' or NUL characters."
                            ),
                        },
                    )
                if isinstance(value, str) and "\x00" in value:
                    raise HTTPException(
                        status_code=status.HTTP_400_BAD_REQUEST,
                        detail={
                            "code": SandboxErrorCodes.INVALID_PARAMETER,
                            "message": (
                                f"Invalid environment variable '{key}': "
                                "value must not contain NUL characters."
                            ),
                        },
                    )
        if request.env and any(k.strip().upper() == EXECD_INIT_AUTH_ENV for k in request.env):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        f"Environment variable '{EXECD_INIT_AUTH_ENV}' cannot be set in "
                        "create request; execd init authentication is controlled by the platform."
                    ),
                },
            )
        if self._execd_token_manager is None:
            return
        if request.env and any(k.strip() == EXECD_ACCESS_TOKEN_ENV for k in request.env):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        f"Environment variable '{EXECD_ACCESS_TOKEN_ENV}' cannot be set in "
                        "create request when execd.auth_signing_key_file is enabled; "
                        "execd access tokens are managed by the server."
                    ),
                },
            )

    def _resolve_namespace(self) -> str:
        tenant = get_current_tenant()
        return tenant.namespace if tenant else self.namespace

    def _find_sandbox_namespace(self, sandbox_id: str) -> Optional[str]:
        """Try to locate a sandbox across all known namespaces.

        Used as fallback when ContextVar has no tenant context (background
        renew workers, proxy path). Returns the namespace or None.
        """
        workload = self.workload_provider.get_workload(
            sandbox_id=sandbox_id, namespace=self.namespace
        )
        if workload:
            return self.namespace

        if self._tenant_provider is not None:
            # Namespace observed by ingress at observed_at (renew-intent
            # payload). First-hand but possibly stale by processing time:
            # try it before the tenant scan, and only trust it when a
            # workload actually exists there — otherwise fall through.
            observed_ns = get_observed_namespace()
            if observed_ns and observed_ns != self.namespace:
                try:
                    workload = self.workload_provider.get_workload(
                        sandbox_id=sandbox_id, namespace=observed_ns
                    )
                    if workload:
                        return observed_ns
                except Exception:
                    pass
            for entry in self._tenant_provider.list_tenants():
                if entry.namespace == self.namespace:
                    continue
                try:
                    workload = self.workload_provider.get_workload(
                        sandbox_id=sandbox_id, namespace=entry.namespace
                    )
                    if workload:
                        return entry.namespace
                except Exception:
                    continue
            return self._find_sandbox_namespace_cluster_wide(sandbox_id)

        # No tenant provider (single-tenant mode): the server owns exactly
        # its configured namespace. Resolving beyond it could reach sandboxes
        # of other servers in the cluster, and single-tenant proxy routes
        # are unauthenticated, so the lookup stays namespace-scoped.
        return None

    def _find_sandbox_namespace_cluster_wide(self, sandbox_id: str) -> Optional[str]:
        """Locate a sandbox by its id label across all namespaces.

        Heals the window after a restart when no tenant information is
        cached (multi-tenant mode only). Requires cluster-wide list
        permission; a 403 opens a backoff window during which lookups
        degrade to "not found" (skipped, with one warning per window).
        """
        last_forbidden = self._cluster_lookup_forbidden_monotonic
        if (
            last_forbidden is not None
            and time.monotonic() - last_forbidden
            < _CLUSTER_LOOKUP_FORBIDDEN_BACKOFF_SECONDS
        ):
            return None
        try:
            selector = f"{SANDBOX_ID_LABEL}={sandbox_id}"
            workloads = self.workload_provider.list_workloads_all_namespaces(selector)
            namespaces = {
                ns
                for workload in workloads
                if isinstance((ns := (workload.get("metadata") or {}).get("namespace")), str) and ns
            }
            if len(namespaces) == 1:
                return namespaces.pop()
            if namespaces:
                # Duplicate sandbox-id labels across namespaces: resolving by
                # picking one arbitrarily could act on the wrong sandbox.
                joined_namespaces = ", ".join(sorted(namespaces))
                logger.warning(
                    f"cluster-wide lookup for sandbox {sandbox_id} matched {len(namespaces)} "
                    f"namespaces ({joined_namespaces}); treating as unresolved "
                    "(duplicate sandbox labels?)"
                )
        except ApiException as exc:
            if exc.status == 403:
                # Cluster-wide list permission is a deployment property;
                # re-asking per intent only re-denies.
                self._cluster_lookup_forbidden_monotonic = time.monotonic()
                logger.warning(
                    "cluster-wide sandbox lookup denied (missing RBAC list "
                    "permission for the service account?); backing off "
                    f"{_CLUSTER_LOOKUP_FORBIDDEN_BACKOFF_SECONDS:.0f}s; "
                    f"renew intents for sandboxes outside namespace {self.namespace} "
                    "will be skipped until access is granted"
                )
            else:
                logger.debug(
                    f"cluster-wide sandbox lookup failed for {sandbox_id}",
                    exc_info=True,
                )
            return None
        except Exception:
            logger.debug(
                f"cluster-wide sandbox lookup failed for {sandbox_id}",
                exc_info=True,
            )
            return None
        return None

    def _resolve_namespace_for_lookup(self, sandbox_id: str) -> str:
        """Resolve namespace with cross-namespace fallback for background tasks.

        When ContextVar has no tenant (renew workers, proxy path), try to
        locate the sandbox across all known namespaces. A namespace resolved
        earlier in the same execution flow (e.g. the earlier steps of one
        renew attempt) is memoized so each step pays for the lookup once.
        """
        tenant = get_current_tenant()
        if tenant:
            return tenant.namespace
        memo = get_resolved_sandbox_ns(sandbox_id)
        if memo:
            return memo
        found = self._find_sandbox_namespace(sandbox_id)
        if found:
            remember_resolved_sandbox_ns(sandbox_id, found)
            return found
        return self.namespace

    @overload
    async def _wait_for_sandbox_ready(
        self,
        sandbox_id: str,
        timeout_seconds: float = 60,
        poll_interval_seconds: float = 1.0,
        pool_acquisition_timeout_seconds: float | None = None,
        workload_created: bool = False,
        *,
        include_status: Literal[False] = False,
    ) -> Dict[str, Any]: ...

    @overload
    async def _wait_for_sandbox_ready(
        self,
        sandbox_id: str,
        timeout_seconds: float = 60,
        poll_interval_seconds: float = 1.0,
        pool_acquisition_timeout_seconds: float | None = None,
        workload_created: bool = False,
        *,
        include_status: Literal[True],
    ) -> tuple[Dict[str, Any], Dict[str, Any]]: ...

    async def _wait_for_sandbox_ready(
        self,
        sandbox_id: str,
        timeout_seconds: float = 60,
        poll_interval_seconds: float = 1.0,
        pool_acquisition_timeout_seconds: float | None = None,
        workload_created: bool = False,
        *,
        include_status: bool = False,
    ) -> Dict[str, Any] | tuple[Dict[str, Any], Dict[str, Any]]:
        """
        Wait until the workload reports Running (or pool-Allocated), raising
        early on terminal failure states.

        Args:
            pool_acquisition_timeout_seconds: Maximum cumulative time to wait
                while the controller reports exhausted Pool capacity
            workload_created: The workload is known to exist already, so a
                not-found read means it was deleted, not that it is not
                visible yet

        Raises:
            HTTPException: If timeout or Pod fails
        """
        logger.info(
            f"Waiting for sandbox {sandbox_id} to be Running with IP (timeout: {timeout_seconds}s)"
        )
        
        start_time = time.monotonic()
        last_state = None
        last_message = None
        next_unschedulable_probe_at = start_time + _UNSCHEDULABLE_PROBE_INTERVAL_SECONDS
        pool_capacity_started_at: float | None = None
        pool_capacity_blocked_seconds = 0.0
        if pool_acquisition_timeout_seconds is None:
            pool_acquisition_timeout_seconds = float(timeout_seconds)
        effective_pool_acquisition_timeout_seconds = min(
            pool_acquisition_timeout_seconds,
            float(timeout_seconds),
        )
        
        loop = asyncio.get_running_loop()
        changed = asyncio.Event()
        active = True

        pending_workload: Dict[str, Any] | None = None
        last_workload: Any = None
        workload_seen = workload_created
        reading_workload = True
        workload_identity: tuple[str, str] | None = None

        def accept_event(event_type: str, obj: Dict[str, Any], during_read: bool) -> None:
            nonlocal pending_workload
            if not active:
                return
            metadata = obj.get("metadata") or {}
            # Never let an event overlapping a GET replace that GET's result.
            # Deleted/replaced objects must also be resolved by a normal read.
            pending_workload = (
                obj
                if not during_read and not reading_workload
                and event_type in ("ADDED", "MODIFIED", "SYNC")
                and metadata.get("resourceVersion")
                and not metadata.get("deletionTimestamp")
                and workload_identity is not None
                and (metadata.get("name"), metadata.get("uid")) == workload_identity
                else None
            )
            changed.set()

        def notify(event_type: str, obj: Dict[str, Any]) -> None:
            if active:
                loop.call_soon_threadsafe(accept_event, event_type, obj, reading_workload)

        unsubscribe = None
        try:
            unsubscribe = self.workload_provider.subscribe_workload(
                sandbox_id, self._resolve_namespace(), notify
            )
        except Exception as exc:
            logger.warning(f"Cannot subscribe to sandbox {sandbox_id}; using polling: {exc}")

        async def wait_for_change() -> None:
            now = time.monotonic()
            remaining = timeout_seconds - (now - start_time)
            if pool_capacity_started_at is not None:
                remaining = min(
                    remaining,
                    effective_pool_acquisition_timeout_seconds
                    - pool_capacity_blocked_seconds
                    - (now - pool_capacity_started_at),
                )
            delay = max(0.0, min(poll_interval_seconds, remaining))
            if unsubscribe is None:
                await asyncio.sleep(delay)
            else:
                try:
                    await asyncio.wait_for(changed.wait(), timeout=delay)
                except asyncio.TimeoutError:
                    pass

        try:
            while time.monotonic() - start_time < timeout_seconds:
                if (
                    pool_capacity_started_at is not None
                    and pool_capacity_blocked_seconds
                    + time.monotonic() - pool_capacity_started_at
                    >= effective_pool_acquisition_timeout_seconds
                ):
                    raise self._pool_capacity_exhausted_error(pool_acquisition_timeout_seconds)
                # Clear before reading so changes during the read remain observable.
                changed.clear()
                try:
                    workload = pending_workload
                    pending_workload = None
                    # A delete can complete before the ready event arrives or
                    # while it is queued. Check cache visibility at consumption.
                    if workload is None or not self.workload_provider.is_current_workload_event(
                        self._resolve_namespace(), workload
                    ):
                        reading_workload = True
                        try:
                            workload = await asyncio.to_thread(
                                self.workload_provider.get_workload,
                                sandbox_id=sandbox_id,
                                namespace=self._resolve_namespace(),
                            )
                        finally:
                            reading_workload = False
                        metadata = workload.get("metadata") if isinstance(workload, dict) else None
                        workload_identity = (
                            (metadata["name"], metadata["uid"])
                            if isinstance(metadata, dict) and metadata.get("name") and metadata.get("uid") else None
                        )

                    if not workload:
                        if workload_seen:
                            # It existed and is gone: deleted while we waited.
                            raise _deleted_before_ready_error(sandbox_id)
                        logger.debug(f"Workload not found yet for sandbox {sandbox_id}")
                        await wait_for_change()
                        continue
                    if isinstance(self.workload_provider, AgentSandboxProvider) and last_workload:
                        # A delayed LIST can follow a newer direct GET. The older
                        # object's Ready condition may match its own generation.
                        # LIST preserves the UID. A name can be reused, so only
                        # compare generations when both UIDs identify the same object.
                        previous = last_workload.get("metadata") or {}
                        current = workload.get("metadata") or {}
                        previous_generation = previous.get("generation")
                        generation = current.get("generation")
                        if (
                            current.get("uid")
                            and current["uid"] == previous.get("uid")
                            and not current.get("deletionTimestamp")
                            and previous_generation is not None
                            and generation is not None
                            and generation < previous_generation
                        ):
                            await wait_for_change()
                            continue
                    last_workload = workload
                    workload_seen = True

                    # Some providers list pods to report a status.
                    status_info = _normalize_create_status(
                        await asyncio.to_thread(self.workload_provider.get_status, workload)
                    )
                    if (
                        status_info["state"] == "Pending"
                        and time.monotonic() >= next_unschedulable_probe_at
                    ):
                        next_unschedulable_probe_at = (
                            time.monotonic() + _UNSCHEDULABLE_PROBE_INTERVAL_SECONDS
                        )
                        unschedulable_status = await asyncio.to_thread(
                            self.workload_provider.get_unschedulable_status, workload
                        )
                        if unschedulable_status is not None:
                            status_info = _normalize_create_status(unschedulable_status)
                    current_state = status_info["state"]
                    current_reason = status_info["reason"]
                    current_message = status_info["message"]

                    if current_state != last_state or current_message != last_message:
                        logger.info(
                            f"Sandbox {sandbox_id} state: {current_state} - {current_message}"
                        )
                        last_state = current_state
                        last_message = current_message

                    if current_state in ("Running", "Allocated"):
                        if include_status:
                            return workload, status_info
                        return workload
                    if _is_unschedulable_status(status_info):
                        raise HTTPException(
                            status_code=status.HTTP_400_BAD_REQUEST,
                            detail={
                                "code": SandboxErrorCodes.INVALID_PARAMETER,
                                "message": (
                                    f"Sandbox {sandbox_id} is unschedulable: "
                                    f"{current_message or current_reason or 'no scheduler details'}"
                                ),
                            },
                        )
                    if current_state == "Failed":
                        error_code = SandboxErrorCodes.K8S_POD_FAILED
                        if (
                            isinstance(self.workload_provider, AgentSandboxProvider)
                            and current_reason == AgentSandboxProvider.INVALID_CONFIGURATION_REASON
                        ):
                            error_code = SandboxErrorCodes.K8S_INVALID_CONFIGURATION
                        raise HTTPException(
                            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                            detail={
                                "code": error_code,
                                "message": (
                                    f"Sandbox {sandbox_id} failed: "
                                    f"{current_message or current_reason or 'no failure details'}"
                                ),
                            },
                        )
                    if current_state == "Stopping":
                        # A delete (user or TTL) arrived first; the workload
                        # will not become Running.
                        raise _deleted_before_ready_error(sandbox_id, current_message)
                    if current_state == "Terminated":
                        # expireTime can pass while the CR is still readable.
                        # That is already final; do not poll until POD_READY_TIMEOUT.
                        raise HTTPException(
                            status_code=status.HTTP_409_CONFLICT,
                            detail={
                                "code": SandboxErrorCodes.INVALID_PARAMETER,
                                "message": (
                                    f"Sandbox {sandbox_id} reached a terminal state "
                                    f"before it was ready: "
                                    f"{current_reason or current_state}"
                                    + (f" ({current_message})" if current_message else "")
                                ),
                            },
                        )
                    if _is_quota_exhausted_status(status_info):
                        # Quota admission rejection is terminal (controller cannot
                        # create the Pod until quota is raised) — fail fast instead
                        # of blind-waiting until POD_READY_TIMEOUT.
                        raise _build_quota_exceeded_error(
                            current_message or current_reason or "no quota details"
                        )

                    now = time.monotonic()
                    pool_capacity_exhausted = _is_pool_capacity_exhausted_status(
                        status_info
                    )
                    if pool_capacity_exhausted:
                        if pool_capacity_started_at is None:
                            pool_capacity_started_at = now
                    elif pool_capacity_started_at is not None:
                        pool_capacity_blocked_seconds += now - pool_capacity_started_at
                        pool_capacity_started_at = None

                    current_pool_capacity_blocked_seconds = pool_capacity_blocked_seconds
                    if pool_capacity_started_at is not None:
                        current_pool_capacity_blocked_seconds += (
                            now - pool_capacity_started_at
                        )
                    if (
                        current_pool_capacity_blocked_seconds
                        >= effective_pool_acquisition_timeout_seconds
                    ):
                        raise self._pool_capacity_exhausted_error(
                            pool_acquisition_timeout_seconds
                        )

                except HTTPException:
                    raise
                except Exception as e:
                    logger.warning(
                        f"Error checking sandbox {sandbox_id} status: {e}",
                        exc_info=True
                    )

                await wait_for_change()

            end_time = time.monotonic()
            elapsed = end_time - start_time
            if pool_capacity_started_at is not None:
                pool_capacity_blocked_seconds += end_time - pool_capacity_started_at
            if (
                pool_capacity_blocked_seconds
                >= effective_pool_acquisition_timeout_seconds
            ):
                raise self._pool_capacity_exhausted_error(
                    pool_acquisition_timeout_seconds
                )
            message = (
                f"Timeout waiting for sandbox {sandbox_id} to be Running with IP. "
                f"Elapsed: {elapsed:.1f}s, Last state: {last_state}"
            )
            # The caller deletes the workload after this error, which removes
            # the Pod and with it the only place users could see why it never
            # started. Capture that reason now so it reaches the caller.
            startup_details = await self._startup_failure_details(
                sandbox_id, last_workload
            )
            if startup_details:
                message += f". Pod startup details: {startup_details}"
            raise HTTPException(
                status_code=status.HTTP_504_GATEWAY_TIMEOUT,
                detail={
                    "code": SandboxErrorCodes.K8S_POD_READY_TIMEOUT,
                    "message": message,
                },
            )

        finally:
            active = False
            if unsubscribe is not None:
                unsubscribe()

    async def _startup_failure_details(
        self, sandbox_id: str, workload: Any
    ) -> Optional[str]:
        """Best-effort Pod failure reason for a create timeout.

        Never raises, and is bounded by ``_STARTUP_DETAILS_TIMEOUT_SECONDS``:
        a failed or slow lookup must not change the timeout error or hold up
        the rollback that follows it.
        """
        try:
            return await asyncio.wait_for(
                asyncio.to_thread(
                    self.collect_startup_failure_details,
                    sandbox_id,
                    self._resolve_namespace(),
                    workload,
                ),
                timeout=_STARTUP_DETAILS_TIMEOUT_SECONDS,
            )
        except Exception as exc:
            logger.warning(
                f"Could not collect startup details for sandbox {sandbox_id}: {exc}"
            )
            return None

    @staticmethod
    def _pool_capacity_exhausted_error(
        pool_acquisition_timeout_seconds: float,
    ) -> HTTPException:
        retry_after_seconds = max(1, math.ceil(pool_acquisition_timeout_seconds))
        return HTTPException(
            status_code=status.HTTP_429_TOO_MANY_REQUESTS,
            detail={
                "code": SandboxErrorCodes.K8S_POOL_CAPACITY_EXHAUSTED,
                "message": "No Pool capacity became available before the acquisition timeout.",
            },
            headers={"Retry-After": str(retry_after_seconds)},
        )

    def _provider_manages_network_policy(self) -> bool:
        return self.workload_provider.manages_network_policy() is True

    def _ensure_network_policy_support(self, request: CreateSandboxRequest) -> None:
        """
        Validate that network policy can be honored under the current runtime config.

        When the workload provider manages network policies natively, sidecar-only
        checks (egress.image, iptables nat table) are skipped, while sidecar-only
        modes (credentialProxy, forward mode) are rejected cleanly.
        """
        if self._provider_manages_network_policy():
            if request.credential_proxy and request.credential_proxy.enabled:
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_PARAMETER,
                        "message": (
                            "credentialProxy.enabled is not supported when the workload "
                            "provider manages network policies without an egress sidecar."
                        ),
                    },
                )
            if is_egress_forward_mode(self.app_config.egress):
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_PARAMETER,
                        "message": (
                            'egress.mode = "forward" is not supported when the workload '
                            "provider manages network policies without an egress sidecar."
                        ),
                    },
                )
            return

        ensure_egress_configured(request.network_policy, self.app_config.egress)
        ensure_credential_proxy_configured(
            request.credential_proxy, request.network_policy, self.app_config.egress
        )
        ensure_egress_runtime_compatible(
            request.network_policy,
            self.app_config.secure_runtime,
            egress_required=is_egress_forward_mode(self.app_config.egress),
        )

    def _ensure_image_auth_support(self, request: CreateSandboxRequest) -> None:
        """
        Validate image auth support for the current workload provider.

        Raises HTTP 400 if the provider does not support per-request image auth.
        """
        if request.image is None or request.image.auth is None:
            return
        if self.workload_provider.supports_image_auth():
            return
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    "image.auth is not supported by the current workload provider. "
                    "Use imagePullSecrets via Kubernetes ServiceAccount or sandbox template."
                ),
            },
        )

    def _ensure_secure_access_support(self, request: CreateSandboxRequest) -> Optional[str]:
        """Validate that secure access can be enforced and return the active signing key ID."""
        if not request.secure_access:
            return None
        if (
            self.ingress_config
            and self.ingress_config.mode == INGRESS_MODE_GATEWAY
            and getattr(self.workload_provider, "ingress_enabled", True)
            and self.ingress_config.secure_access is not None
        ):
            return self.ingress_config.secure_access.active_key
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    "secureAccess is currently supported only for Kubernetes sandboxes exposed "
                    "through ingress.mode='gateway' with workload ingress routing enabled and "
                    "[ingress.secure_access] signing keys configured. "
                    "Configure ingress gateway mode with [ingress.secure_access] keys "
                    "(and agent_sandbox.ingress_enabled=true when using agent-sandbox) "
                    "or disable secureAccess."
                ),
            },
        )

    def _ensure_idle_policy_support(self, request: CreateSandboxRequest) -> None:
        """Refuse the OSEP-0024 idle policy on pod sandboxes (fsb backend only)."""
        if request.lifecycle is not None and request.lifecycle.idle_policy is not None:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        "lifecycle.idlePolicy is only supported by the fast-sandbox "
                        "backend; pod sandboxes are never auto-paused or auto-woken."
                    ),
                },
            )

    def _publish_pool_history_shape(self, pool_manifest: dict[str, Any] | None) -> None:
        """Audit the Pool template. BatchSandbox ignores request image and limits."""
        if not pool_manifest:
            return
        from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider
        from opensandbox_server.services.lifecycle_history import (
            publish_lifecycle_history_shape,
            shape_from_pool_manifest,
        )

        if not isinstance(self.workload_provider, BatchSandboxProvider):
            return
        shape = shape_from_pool_manifest(pool_manifest)
        publish_lifecycle_history_shape(
            image_uri=shape.image_uri,
            resource_limits=shape.resource_limits,
        )

    def _ensure_pvc_volumes(self, volumes: list, sandbox_id: str) -> list[ManagedPvc]:
        """
        Ensure that PVC volumes exist before creating the workload.

        For each volume with a ``pvc`` backend, check whether the
        PersistentVolumeClaim already exists in the target namespace.
        If not, create it using the provisioning hints from the PVC model.
        Auto-created PVCs are labeled with ``opensandbox.io/volume-managed-by=server``
        and ``opensandbox.io/id=<sandbox_id>`` only when the caller opts into
        cleanup via ``deleteOnSandboxTermination=true`` — that label pair drives
        deletion in ``_cleanup_managed_pvcs``. Pre-existing PVCs and PVCs auto-
        created without the opt-in are never deleted by the server.

        Returns the claims, with their UIDs, that were freshly created with the
        managed-by labels in this call. The caller records this inventory on
        the workload CR so ``delete_sandbox`` can skip label discovery, and
        attaches ``ownerReferences`` so controller-driven CR deletion (TTL
        expiry, cascade delete) also garbage-collects the PVC. PVCs that were
        already present, opt-out PVCs, and PVCs we failed to create are
        excluded from the list.

        Fails closed when the service account cannot read PVCs (403 on
        ``get``): the ownership pre-pass cannot run, and silently mounting a
        PVC labeled as managed by another sandbox would expose this sandbox
        to the owner's cleanup. Grant ``get`` on ``persistentvolumeclaims``
        — the stock Helm chart does so by default. A 403 on ``create`` for
        an opted-in PVC still degrades to a warning (the kubelet will fail
        scheduling if the PVC truly doesn't exist).
        """
        from kubernetes.client import V1PersistentVolumeClaim, V1ObjectMeta

        default_size = self.app_config.storage.volume_default_size

        # Multiple Volume entries may legitimately mount the same PVC at
        # different paths, but their provisioning flags must agree —
        # otherwise the first wins and a later opt-in leaks or a later
        # opt-out is unexpectedly deleted. Reject 400 up front before any
        # side effects.
        flags_by_claim: dict[str, tuple[bool, bool]] = {}
        for vol in volumes:
            if vol.pvc is None:
                continue
            key = (bool(vol.pvc.create_if_not_exists), bool(vol.pvc.delete_on_sandbox_termination))
            prior = flags_by_claim.setdefault(vol.pvc.claim_name, key)
            if prior != key:
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_PARAMETER,
                        "message": (
                            f"Conflicting provisioning flags for PVC '{vol.pvc.claim_name}': "
                            f"createIfNotExists/deleteOnSandboxTermination must match across all "
                            f"mounts of the same claim."
                        ),
                    },
                )

        # Pre-pass: check ownership on *every* PVC mount (not just the
        # create-if-not-exists subset). A request with
        # ``createIfNotExists=false`` that points at a PVC already labeled by
        # another sandbox would otherwise bypass the guard and risk having its
        # storage yanked when the owner's cleanup or ownerReference GC fires.
        # We cache the get_pvc result so the create loop below doesn't refetch.
        existing_cache: dict[str, Any] = {}
        for vol in volumes:
            if vol.pvc is None:
                continue
            claim_name = vol.pvc.claim_name
            if claim_name in existing_cache:
                continue
            try:
                existing = self.k8s_client.get_pvc(self._resolve_namespace(), claim_name)
            except ApiException as e:
                if e.status == 403:
                    # Fail closed: without read access the ownership pre-pass
                    # cannot run, and silently mounting a PVC labeled as
                    # managed by another sandbox would expose this sandbox to
                    # the owner's cleanup or ownerReference GC. Refuse rather
                    # than degrade.
                    logger.error(
                        f"No RBAC permission to read PVC '{claim_name}'; "
                        f"cannot verify ownership and refusing to mount. "
                        f"Grant 'get' on 'persistentvolumeclaims' to enable."
                    )
                    raise HTTPException(
                        status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                        detail={
                            "code": SandboxErrorCodes.K8S_API_ERROR,
                            "message": (
                                f"Cannot verify ownership of PVC '{claim_name}': "
                                f"server lacks 'get' on persistentvolumeclaims. "
                                f"Operator must grant the missing RBAC."
                            ),
                        },
                    ) from e
                raise
            existing_cache[claim_name] = existing
            if existing is not None:
                self._reject_pvc_owned_by_other_sandbox(existing, claim_name, sandbox_id)

        managed_pvcs: list[ManagedPvc] = []
        seen_claims: set[str] = set()
        for vol in volumes:
            if vol.pvc is None or not vol.pvc.create_if_not_exists:
                continue
            claim_name = vol.pvc.claim_name
            if claim_name in seen_claims:
                continue
            seen_claims.add(claim_name)

            existing = existing_cache.get(claim_name)
            if existing is not None:
                # Ownership already validated by the pre-pass above.
                logger.debug(f"PVC '{claim_name}' already exists in namespace '{self._resolve_namespace()}'")
                continue

            storage = vol.pvc.storage or default_size
            access_modes = vol.pvc.access_modes or ["ReadWriteOnce"]
            storage_class = vol.pvc.storage_class  # None = cluster default

            is_managed = bool(vol.pvc.delete_on_sandbox_termination)
            pvc_labels: dict[str, str] = {}
            if is_managed:
                pvc_labels[SANDBOX_MANAGED_VOLUMES_LABEL] = "server"
                pvc_labels[SANDBOX_ID_LABEL] = sandbox_id

            pvc_spec: Dict[str, Any] = {
                "accessModes": access_modes,
                "resources": {"requests": {"storage": storage}},
            }
            if storage_class is not None:
                pvc_spec["storageClassName"] = storage_class
            pvc_body = V1PersistentVolumeClaim(
                metadata=V1ObjectMeta(
                    name=claim_name,
                    namespace=self._resolve_namespace(),
                    labels=pvc_labels or None,
                ),
                spec=pvc_spec,
            )

            try:
                created = self.k8s_client.create_pvc(self._resolve_namespace(), pvc_body)
                logger.info(
                    f"Auto-created PVC '{claim_name}' (size={storage}, class={storage_class or '<default>'}) "
                    f"in namespace '{self._resolve_namespace()}'"
                )
                if is_managed:
                    managed_pvcs.append(ManagedPvc(name=claim_name, uid=_pvc_uid(created)))
            except ApiException as e:
                if e.status == 409:
                    # Race: another request created the PVC between our
                    # pre-pass and our create. The winner may have labeled it
                    # for a *different* sandbox; re-fetch and re-run the
                    # ownership guard before proceeding, otherwise we'd mount
                    # storage that another sandbox's cleanup can delete.
                    # Fail closed when the re-fetch itself fails — we cannot
                    # confirm ownership and silently proceeding risks the
                    # exact live-data-loss case the guard exists for.
                    try:
                        racer = self.k8s_client.get_pvc(self._resolve_namespace(), claim_name)
                    except Exception as fetch_ex:
                        logger.error(
                            f"PVC '{claim_name}' lost create race and the "
                            f"post-race ownership re-check failed: {fetch_ex}"
                        )
                        raise HTTPException(
                            status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                            detail={
                                "code": SandboxErrorCodes.K8S_API_ERROR,
                                "message": (
                                    f"Could not verify ownership of concurrently-created PVC "
                                    f"'{claim_name}'; refusing to proceed. Retry the request."
                                ),
                            },
                        ) from fetch_ex
                    if racer is None:
                        # The race winner created the PVC and then deleted it
                        # again before our re-fetch (e.g. they hit their own
                        # provisioning failure and rolled back). Proceeding
                        # would let our workload reference a non-existent
                        # claim and fail readiness. Fail closed so the caller
                        # can retry; their retry's pre-pass will see the
                        # absent PVC and create it cleanly.
                        raise HTTPException(
                            status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                            detail={
                                "code": SandboxErrorCodes.K8S_API_ERROR,
                                "message": (
                                    f"PVC '{claim_name}' was created concurrently and "
                                    f"then removed before we could verify it; refusing "
                                    f"to mount a missing claim. Retry the request."
                                ),
                            },
                        )
                    self._reject_pvc_owned_by_other_sandbox(racer, claim_name, sandbox_id)
                    # Don't add to managed_pvcs — whoever created it owns it.
                    # Sandbox ids are generated per request, so the racer is
                    # either unlabeled or labeled for another sandbox (rejected
                    # above); a same-id racer is not reachable.
                    logger.info(f"PVC '{claim_name}' was created concurrently, proceeding")
                elif e.status == 403:
                    logger.warning(
                        f"No RBAC permission to create PVC '{claim_name}', skipping. "
                        "The PVC must be pre-created or RBAC must be updated."
                    )
                elif e.status in (400, 422):
                    # Invalid PVC spec from user-provided hints
                    # (e.g. accessModes, storage). These are client errors,
                    # not retryable server faults.
                    raise HTTPException(
                        status_code=status.HTTP_400_BAD_REQUEST,
                        detail={
                            "code": SandboxErrorCodes.INVALID_PARAMETER,
                            "message": f"Invalid PVC spec for '{claim_name}': {e.reason}",
                        },
                    ) from e
                else:
                    logger.error(f"Failed to create PVC '{claim_name}': {e}")
                    raise HTTPException(
                        status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                        detail={
                            "code": SandboxErrorCodes.INTERNAL_ERROR,
                            "message": f"Failed to auto-create PVC '{claim_name}': {e.reason}",
                        },
                    ) from e
        return managed_pvcs

    def _reject_pvc_owned_by_other_sandbox(
        self,
        pvc: Any,
        claim_name: str,
        sandbox_id: str,
    ) -> None:
        """Raise 409 if ``pvc`` is labeled as managed by a *different* sandbox.

        Letting a new sandbox mount a PVC owned by another would expose the
        new sandbox to the owner's cleanup (label sweep on delete, or
        ownerReference GC on TTL/cascade) yanking the storage out mid-run.
        Unlabeled user-managed PVCs are allowed. A matching id is also
        allowed, but ids are generated per request, so that branch is
        defensive rather than reachable.
        """
        meta = getattr(pvc, "metadata", None)
        existing_labels = getattr(meta, "labels", None) or {}
        managed_by = existing_labels.get(SANDBOX_MANAGED_VOLUMES_LABEL)
        owner_id = existing_labels.get(SANDBOX_ID_LABEL)
        if managed_by == "server" and owner_id and owner_id != sandbox_id:
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        f"PVC '{claim_name}' is already managed by sandbox "
                        f"'{owner_id}' and cannot be auto-attached to a new "
                        f"sandbox; its owner's cleanup would delete the volume. "
                        f"Pre-create a user-managed PVC if you need to share storage."
                    ),
                },
            )

    def _attach_pvc_owner_references(
        self,
        claims: list[ManagedPvc],
        workload_info: dict,
    ) -> None:
        """
        Patch each PVC to set ``ownerReferences`` pointing at the just-created
        workload CR. K8s garbage collection then deletes the PVC whenever the
        CR is deleted — by ``delete_sandbox``, by TTL expiry handled in the
        controller, or by any other cascade.

        Best-effort: failures are logged but never propagate. The label-based
        ``_cleanup_managed_pvcs`` path remains as a fallback for the
        ``delete_sandbox`` API.
        """
        if not claims:
            return
        owner_uid = workload_info.get("uid")
        owner_name = workload_info.get("name")
        owner_api_version = workload_info.get("apiVersion")
        owner_kind = workload_info.get("kind")
        if not (owner_uid and owner_name and owner_api_version and owner_kind):
            logger.warning(
                "Workload provider did not return full owner reference info "
                "(name/uid/apiVersion/kind); skipping PVC ownerReference patch. "
                "PVC cleanup on controller-driven CR deletion may not run."
            )
            return

        owner_ref = {
            "apiVersion": owner_api_version,
            "kind": owner_kind,
            "name": owner_name,
            "uid": owner_uid,
            # blockOwnerDeletion=False so PVC delete failures don't stall the
            # CR delete; controller is the source of truth.
            "blockOwnerDeletion": False,
            # controller=False — we don't claim ownership semantics beyond GC.
            "controller": False,
        }
        for claim in claims:
            name = claim.name
            patch_metadata: dict[str, Any] = {"ownerReferences": [owner_ref]}
            if claim.uid:
                # uid is immutable, so a claim replaced since creation rejects
                # the patch instead of inheriting this sandbox's GC owner.
                patch_metadata["uid"] = claim.uid
            try:
                self.k8s_client.patch_pvc(self._resolve_namespace(), name, {"metadata": patch_metadata})
                logger.debug(
                    f"sandbox={owner_name} | attached ownerReference {owner_kind}/{owner_name} to PVC '{name}'"
                )
            except Exception as e:
                logger.warning(
                    f"sandbox={owner_name} | failed to attach ownerReference to PVC '{name}': {e}. "
                    f"Label-based cleanup on delete_sandbox will still run; "
                    f"controller-driven (TTL) cleanup may not."
                )

    async def create_sandbox(self, request: CreateSandboxRequest) -> CreateSandboxResponse:
        """
        Create a new sandbox workload via the workload provider and wait for
        it to report Running (or pool-Allocated) before returning.
        """
        has_pool_ref = bool((request.extensions or {}).get("poolRef", "").strip())
        if has_pool_ref and is_egress_forward_mode(self.app_config.egress):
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

        if not has_pool_ref:
            request = await resolve_sandbox_image_from_request(request)
            ensure_entrypoint(request.entrypoint or [])
        ensure_metadata_labels(request.metadata)
        ensure_platform_valid(request.platform)
        ensure_timeout_within_limit(
            request.timeout,
            self.app_config.server.max_sandbox_timeout_seconds,
        )
        secure_access_key_id = self._ensure_secure_access_support(request)
        self._ensure_image_auth_support(request)
        self._ensure_idle_policy_support(request)
        self._ensure_execd_auth_env_allowed(request)

        sandbox_id = self.generate_sandbox_id()

        created_at = datetime.now(timezone.utc)

        # Mark PVC side effects before _ensure_pvc_volumes so partial creation failures still trigger cleanup.
        managed_pvcs_may_exist = False
        # Keep PVCs if workload creation succeeds or rollback deletion fails.
        # Accepted deletion allows cleanup; PVC protection retains in-use claims
        # until pod teardown.
        workload_left_alive = False
        rollback_attempted = False
        created_managed_pvcs: list[ManagedPvc] = []
        # None until provisioning returns: a partial failure leaves the inventory unknown.
        known_managed_pvcs: Optional[list[ManagedPvc]] = None

        def rollback_workload() -> None:
            nonlocal workload_left_alive, rollback_attempted
            if rollback_attempted:
                return
            rollback_attempted = True
            try:
                self.workload_provider.delete_workload(sandbox_id, self._resolve_namespace())
            except Exception as exc:
                workload_absent = _is_not_found_error(exc)
                if not workload_absent:
                    logger.error(f"Failed to roll back sandbox {sandbox_id}", exc_info=exc)
                    return
                logger.info(
                    f"Cleanup found no workload for sandbox {sandbox_id} "
                    "(already gone); treating as deleted"
                )
            workload_left_alive = False

        try:
            ensure_volumes_valid(
                request.volumes,
                self.app_config.storage.allowed_host_paths,
            )
            # Delegate provider/pool preflight checks (e.g. poolRef existence and
            # pool-mode field compatibility) before any PVC or CR side effects.
            validated_pool = await asyncio.to_thread(
                self.workload_provider.validate_create_request,
                request,
                self._resolve_namespace(),
            )
            pool_manifest = validated_pool if isinstance(validated_pool, dict) else None
            self._ensure_network_policy_support(request)
            provider_manages_policy = self._provider_manages_network_policy()

            tenant = get_current_tenant()
            resolved_ns = self._resolve_namespace()
            context = await asyncio.to_thread(
                _build_create_workload_context,
                app_config=self.app_config,
                request=request,
                sandbox_id=sandbox_id,
                created_at=created_at,
                egress_token_factory=generate_egress_token,
                secure_access_key_id=secure_access_key_id,
                execd_token_factory=generate_execd_access_token,
                sandbox_namespace=resolved_ns,
                tenant_name=tenant.name if tenant is not None else None,
                provider_manages_network_policy=provider_manages_policy,
            )
            if tenant is not None:
                context.labels[SANDBOX_TENANT_LABEL] = tenant.name
            apply_access_renew_extend_seconds_to_mapping(
                context.annotations, request.extensions, lifecycle=request.lifecycle
            )
            apply_extensions_to_mapping(context.annotations, request.extensions)

            if request.volumes:
                managed_pvcs_may_exist = True
                created_managed_pvcs = await _finish_kubernetes_write(
                    self._ensure_pvc_volumes, request.volumes, sandbox_id
                )
            encoded_pvcs = encode_managed_pvcs(created_managed_pvcs)
            if encoded_pvcs is not None:
                context.annotations[SANDBOX_MANAGED_PVCS_ANNOTATION] = encoded_pvcs
                known_managed_pvcs = created_managed_pvcs

            # ValueError means preflight rejected without creating a CR; other failures need rollback before PVC cleanup.
            workload_left_alive = True
            try:
                create_kwargs: Dict[str, Any] = {
                    "sandbox_id": sandbox_id,
                    "namespace": self._resolve_namespace(),
                    "image_spec": request.image,
                    "entrypoint": request.entrypoint,
                    "env": context.sandbox_env,
                    "resource_limits": context.resource_limits,
                    "resource_requests": context.resource_requests or None,
                    "labels": context.labels,
                    "annotations": context.annotations or None,
                    "expires_at": context.expires_at,
                    "execd_image": self.execd_image,
                    "extensions": request.extensions,
                    "egress_settings": context.egress_settings,
                    "volumes": request.volumes,
                    "platform": request.platform,
                    "egress_signing_private_pem": context.egress_signing_private_pem,
                }
                if provider_manages_policy:
                    create_kwargs["network_policy"] = request.network_policy
                workload_info = await _finish_kubernetes_write(
                    self.workload_provider.create_workload,
                    **create_kwargs,
                )
                context.egress_signing_private_pem = None
            except ValueError:
                # Preflight failed; no CR. PVCs are safe to sweep.
                workload_left_alive = False
                raise
            except Exception as create_ex:
                quota_error_message = _quota_rejection_message(create_ex)
                await _finish_kubernetes_write(rollback_workload)
                if quota_error_message:
                    raise _build_quota_exceeded_error(quota_error_message)
                raise

            logger.info(
                f"Created sandbox: id={sandbox_id}, workload={workload_info.get('name')}"
            )

            try:
                # Attach ownerReferences so K8s GC removes PVCs whenever the CR is
                # deleted — including TTL expiry handled by the controller, which
                # never invokes our delete_sandbox API and so bypasses
                # _cleanup_managed_pvcs.
                await _finish_kubernetes_write(
                    self._attach_pvc_owner_references,
                    created_managed_pvcs,
                    workload_info,
                )

                kubernetes_config = self.app_config.kubernetes
                assert kubernetes_config is not None
                ready_result = await self._wait_for_sandbox_ready(
                    sandbox_id=sandbox_id,
                    timeout_seconds=kubernetes_config.sandbox_create_timeout_seconds,
                    poll_interval_seconds=kubernetes_config.sandbox_create_poll_interval_seconds,
                    pool_acquisition_timeout_seconds=kubernetes_config.pool_acquisition_timeout_seconds,
                    workload_created=True,
                    include_status=True,
                )

                if isinstance(ready_result, tuple):
                    # The final poll only returns Running/Allocated, so skip a duplicate lookup.
                    workload, status_info = ready_result
                else:
                    # Overrides and mocks may still return just the workload.
                    workload = ready_result
                    raw_status = await asyncio.to_thread(
                        self.workload_provider.get_status, workload
                    )
                    status_info = _normalize_create_status(raw_status)
                effective_platform = _extract_platform_from_workload(workload)
                if isinstance(workload, dict):
                    annotations = workload.get("metadata", {}).get("annotations") or {}
                else:
                    md = getattr(workload, "metadata", None)
                    raw_ann = getattr(md, "annotations", None) if md else None
                    annotations = raw_ann if isinstance(raw_ann, dict) else {}

                response = CreateSandboxResponse(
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
                    extensions=extract_extensions_from_mapping(annotations),
                    entrypoint=request.entrypoint or [],
                    platform=effective_platform or request.platform,
                )
                # Reached success — the caller now owns the sandbox lifecycle
                # and any PVCs we created. delete_sandbox is responsible for
                # the eventual cleanup.
                managed_pvcs_may_exist = False
                workload_left_alive = False
                from opensandbox_server.services.lifecycle_history import (
                    lifecycle_history_enabled,
                )

                if lifecycle_history_enabled():
                    self._publish_pool_history_shape(pool_manifest)
                return response

            except BaseException as e:
                if workload_left_alive:
                    logger.error(f"Creation failed, cleaning up sandbox {sandbox_id}: {e}")
                    await _finish_kubernetes_write(rollback_workload)
                raise

        except asyncio.CancelledError:
            if workload_left_alive:
                await _finish_kubernetes_write(rollback_workload)
            raise
        except HTTPException:
            raise
        except ValueError as e:
            logger.error(f"Invalid parameters for sandbox creation: {e}")
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": str(e),
                },
            ) from e
        except Exception as e:
            if _is_namespace_not_found(e):
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_PARAMETER,
                        "message": f"Namespace not found: {e}",
                    },
                ) from e
            logger.error(f"Error creating sandbox: {e}")
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.K8S_API_ERROR,
                    "message": f"Failed to create sandbox: {str(e)}",
                },
            ) from e
        finally:
            if managed_pvcs_may_exist:
                if workload_left_alive:
                    # The CR may still be in the cluster, possibly with pods
                    # that need the PVCs. Skip the sweep so we don't yank
                    # storage from a live workload. The user's subsequent
                    # ``delete_sandbox`` is the recovery path: if it succeeds
                    # or 404s, the label-sweep there reclaims the PVCs. We
                    # cannot assume ownerReference GC will help — when this
                    # path is hit on a ``create_workload`` failure the
                    # ownerReferences were never attached.
                    logger.warning(
                        f"sandbox={sandbox_id} | skipping managed-PVC cleanup: "
                        f"workload rollback did not confirm deletion; "
                        f"PVCs will be reclaimed by the next delete_sandbox call"
                    )
                else:
                    # Best-effort: the caller can't sweep these because the create
                    # API returned no sandbox id. _cleanup_managed_pvcs is scoped
                    # to PVCs labeled with this sandbox_id, so it can't touch
                    # anything else. Offload — the sync list+delete loop would
                    # otherwise stall the event loop when the API server is
                    # slow or several PVCs need sweeping.
                    await _finish_kubernetes_write(
                        self._cleanup_managed_pvcs, sandbox_id, known_managed_pvcs
                    )

    def get_sandbox(self, sandbox_id: str) -> Sandbox:
        try:
            ns = self._resolve_namespace_for_lookup(sandbox_id)
            workload = _get_owned_workload_or_404(
                self.workload_provider,
                ns,
                sandbox_id,
            )
            return _build_sandbox_from_workload(workload, self.workload_provider)

        except HTTPException:
            raise
        except Exception as e:
            logger.error(f"Error getting sandbox {sandbox_id}: {e}")
            raise _build_k8s_api_error("get sandbox", e) from e

    def list_sandbox_objects(
        self,
        metadata: Optional[Dict[str, str]] = None,
        label_selector: Optional[str] = None,
    ) -> list[Sandbox]:
        if label_selector is None:
            label_selector = build_sandbox_label_selector(metadata)
        workloads = self.workload_provider.list_workloads(
            namespace=self._resolve_namespace(),
            label_selector=label_selector,
        )
        tenant = get_current_tenant()
        sandboxes = []
        for workload in workloads:
            if tenant is not None:
                owner = _workload_labels(workload).get(SANDBOX_TENANT_LABEL)
                if owner is not None and owner != tenant.name:
                    continue
            sandboxes.append(_build_sandbox_from_workload(workload, self.workload_provider))
        return sandboxes

    def list_sandboxes(self, request: ListSandboxesRequest) -> ListSandboxesResponse:
        try:
            metadata = request.filter.metadata if request.filter else None
            return build_list_sandboxes_response(
                self.list_sandbox_objects(metadata=metadata),
                request,
            )
            
        except Exception as e:
            logger.error(f"Error listing sandboxes: {e}")
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.K8S_API_ERROR,
                    "message": f"Failed to list sandboxes: {str(e)}",
                },
            ) from e
    
    def delete_sandbox(self, sandbox_id: str) -> None:
        ns = self._resolve_namespace()
        if get_current_tenant() is not None:
            # Ownership 404 must not enter the handler below: that path treats
            # 404 as "workload gone" and sweeps still-live managed PVCs.
            _get_owned_workload_or_404(self.workload_provider, ns, sandbox_id)
        try:
            workload = _delete_workload_or_404(
                self.workload_provider,
                ns,
                sandbox_id,
            )
            logger.info(f"Deleted sandbox: {sandbox_id}")
        except HTTPException as e:
            # Workload not found (404) still triggers managed-PVC cleanup so a
            # retry can sweep orphans; other errors leave the workload in place,
            # so we must not delete its PVCs. The inventory annotation went
            # away with the workload, so fall back to label discovery.
            if e.status_code == status.HTTP_404_NOT_FOUND:
                if self._jwks_invalidator is not None:
                    self._jwks_invalidator(sandbox_id)
                self._cleanup_managed_pvcs(sandbox_id)
            raise
        except Exception as e:
            logger.error(f"Error deleting sandbox {sandbox_id}: {e}")
            raise _build_k8s_api_error("delete sandbox", e) from e

        if self._jwks_invalidator is not None:
            self._jwks_invalidator(sandbox_id)
        self._cleanup_managed_pvcs(sandbox_id, managed_pvcs_from_workload(workload))

    def _cleanup_managed_pvcs(
        self,
        sandbox_id: str,
        known_pvcs: Optional[list[ManagedPvc]] = None,
    ) -> None:
        """
        Delete PVCs that were auto-created for this sandbox.

        Only PVCs labeled with ``opensandbox.io/volume-managed-by=server`` and
        ``opensandbox.io/id=<sandbox_id>`` are removed; user-managed PVCs are
        never touched. Errors are logged but never propagate — workload
        deletion has already succeeded and PVC cleanup is best-effort.

        ``known_pvcs`` is the inventory recorded at creation. When it is set,
        only those claims are read by name, and an empty inventory sends no
        PVC requests. When it is None (legacy workload, workload already
        gone, or partial provisioning), PVCs are discovered by label.

        Runs after workload deletion is accepted. Kubernetes keeps in-use
        claims in ``Terminating`` through the ``kubernetes.io/pvc-protection``
        finalizer until pod teardown completes.
        """
        if known_pvcs is not None:
            self._delete_known_managed_pvcs(sandbox_id, known_pvcs)
            return

        selector = (
            f"{SANDBOX_MANAGED_VOLUMES_LABEL}=server,"
            f"{SANDBOX_ID_LABEL}={sandbox_id}"
        )
        try:
            pvcs = _call_pvc_cleanup_api(
                f"list managed PVCs for sandbox {sandbox_id}",
                self.k8s_client.list_pvcs,
                self._resolve_namespace(),
                label_selector=selector,
            )
        except ApiException as e:
            if e.status == 403:
                logger.debug(
                    f"No RBAC permission to list PVCs, skipping managed-PVC cleanup for sandbox {sandbox_id}"
                )
                return
            logger.warning(
                f"Failed to list managed PVCs for sandbox {sandbox_id}: {e}"
            )
            return
        except Exception as e:
            logger.warning(
                f"Failed to list managed PVCs for sandbox {sandbox_id}: {e}"
            )
            return

        for pvc in pvcs:
            metadata = getattr(pvc, "metadata", None)
            name = getattr(metadata, "name", None) if metadata is not None else None
            if not name:
                continue
            if not self._delete_managed_pvc(sandbox_id, name, _pvc_uid(pvc)):
                return

    def _delete_known_managed_pvcs(self, sandbox_id: str, known_pvcs: list[ManagedPvc]) -> None:
        """Delete recorded claims by name after an identity check, without a LIST."""
        namespace = self._resolve_namespace()
        for known in known_pvcs:
            try:
                pvc = _call_pvc_cleanup_api(
                    f"read managed PVC '{known.name}'", self.k8s_client.get_pvc, namespace, known.name
                )
            except ApiException as e:
                if e.status == 403:
                    logger.warning(
                        f"sandbox={sandbox_id} | no RBAC permission to read PVC '{known.name}', "
                        f"skipping managed-PVC cleanup"
                    )
                    return
                logger.warning(f"sandbox={sandbox_id} | failed to read managed PVC '{known.name}': {e}")
                continue
            except Exception as e:
                logger.warning(f"sandbox={sandbox_id} | failed to read managed PVC '{known.name}': {e}")
                continue
            if pvc is None:
                continue
            metadata = getattr(pvc, "metadata", None)
            labels = getattr(metadata, "labels", None) or {}
            # A claim with another UID or without our labels is not the one we
            # created; deleting it could remove user data.
            if (
                _pvc_uid(pvc) != known.uid
                or labels.get(SANDBOX_MANAGED_VOLUMES_LABEL) != "server"
                or labels.get(SANDBOX_ID_LABEL) != sandbox_id
            ):
                logger.info(
                    f"sandbox={sandbox_id} | PVC '{known.name}' no longer matches the recorded "
                    f"managed claim, skipping"
                )
                continue
            if getattr(metadata, "deletion_timestamp", None):
                continue
            if not self._delete_managed_pvc(sandbox_id, known.name, known.uid):
                return

    def _delete_managed_pvc(self, sandbox_id: str, name: str, uid: Optional[str]) -> bool:
        """Delete one managed claim. Return False when the remaining claims must be skipped."""
        namespace = self._resolve_namespace()
        try:
            deleted = _call_pvc_cleanup_api(
                f"delete managed PVC '{name}'", self.k8s_client.delete_pvc, namespace, name, uid=uid
            )
            if deleted:
                logger.info(
                    f"sandbox={sandbox_id} | deleted managed PVC '{name}' in namespace '{namespace}'"
                )
            else:
                logger.info(f"sandbox={sandbox_id} | managed PVC '{name}' already gone")
        except ApiException as e:
            if e.status == 403:
                logger.warning(
                    f"sandbox={sandbox_id} | no RBAC permission to delete PVC '{name}', skipping"
                )
                return False  # Same SA — no point trying the rest
            if e.status == 409:
                logger.info(
                    f"sandbox={sandbox_id} | PVC '{name}' was replaced after it was read, skipping"
                )
                return True
            logger.warning(
                f"sandbox={sandbox_id} | failed to delete managed PVC '{name}': {e}"
            )
        except Exception as e:
            logger.warning(
                f"sandbox={sandbox_id} | failed to delete managed PVC '{name}': {e}"
            )
        return True
    
    def pause_sandbox(self, sandbox_id: str) -> None:
        try:
            ns = self._resolve_namespace()
            if get_current_tenant() is not None:
                _get_owned_workload_or_404(self.workload_provider, ns, sandbox_id)
            self.workload_provider.pause_sandbox(sandbox_id, ns)
        except HTTPException:
            raise
        except NotImplementedError:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_STATE,
                    "message": "Pause is not supported for this sandbox type",
                },
            )
        except ValueError as e:
            msg = str(e)
            if "not found" in msg:
                raise HTTPException(
                    status_code=status.HTTP_404_NOT_FOUND,
                    detail={
                        "code": SandboxErrorCodes.K8S_SANDBOX_NOT_FOUND,
                        "message": msg,
                    },
                )
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={
                    "code": SandboxErrorCodes.INVALID_STATE,
                    "message": msg,
                },
            )
        except Exception as e:
            logger.error(f"Failed to pause sandbox {sandbox_id}: {e}")
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.K8S_API_ERROR,
                    "message": f"Failed to pause sandbox: {e}",
                },
            )

    def resume_sandbox(self, sandbox_id: str) -> None:
        try:
            ns = self._resolve_namespace()
            if get_current_tenant() is not None:
                _get_owned_workload_or_404(self.workload_provider, ns, sandbox_id)
            self.workload_provider.resume_sandbox(sandbox_id, ns)
            if self._jwks_invalidator is not None:
                self._jwks_invalidator(sandbox_id)
        except HTTPException:
            raise
        except NotImplementedError:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_STATE,
                    "message": "Resume is not supported for this sandbox type",
                },
            )
        except ValueError as e:
            msg = str(e)
            if "not found" in msg:
                raise HTTPException(
                    status_code=status.HTTP_404_NOT_FOUND,
                    detail={
                        "code": SandboxErrorCodes.K8S_SANDBOX_NOT_FOUND,
                        "message": msg,
                    },
                )
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={
                    "code": SandboxErrorCodes.INVALID_STATE,
                    "message": msg,
                },
            )
        except Exception as e:
            logger.error(f"Failed to resume sandbox {sandbox_id}: {e}")
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.K8S_API_ERROR,
                    "message": f"Failed to resume sandbox: {e}",
                },
            )

    def set_jwks_invalidator(self, invalidator: Optional[object]) -> None:
        self._jwks_invalidator = invalidator

    _RESERVED_JWKS_NAMESPACES = frozenset({"kube-system", "kube-public", "kube-node-lease"})

    def _allowed_jwks_namespaces(self) -> Optional[set[str]]:
        """Return allowed namespaces for sidecar JWKS lookup, or None when provider cannot enumerate."""
        default_ns = self.namespace or "default"
        if self._tenant_provider is None:
            return {default_ns}
        if not getattr(self._tenant_provider, "supports_enumeration", True):
            # Non-enumerable providers (e.g. HTTPTenantProvider) only cache tenants
            # seen by this replica; gating on list_tenants() would false-404 cold replicas.
            return None
        try:
            tenants = self._tenant_provider.list_tenants()
        except Exception as exc:
            logger.warning(f"jwks: failed to enumerate tenant namespaces: {exc}")
            raise JWKSBackendError(
                f"failed to enumerate tenant namespaces: {exc}"
            ) from exc
        allowed = {default_ns}
        for entry in tenants:
            if entry.namespace:
                allowed.add(entry.namespace)
        return allowed

    def get_egress_signing_jwk(
        self, scope: str, sandbox_id: str, kid: str
    ) -> Optional[dict]:
        """O(1) scoped sidecar JWK lookup via namespace (never cluster-wide list)."""
        default_ns = self.namespace or "default"
        allowed = self._allowed_jwks_namespaces()
        if allowed is not None:
            if scope not in allowed:
                return None
        elif scope != default_ns and scope in self._RESERVED_JWKS_NAMESPACES:
            return None
        # Never lazily spawn a namespace WorkloadInformer from unauthenticated
        # JWKS lookups: consult an already-running informer if present, else fall
        # back to a single direct GET.
        workload = self.workload_provider.get_workload(
            sandbox_id=sandbox_id,
            namespace=scope,
            allow_informer_start=False,
        )
        if not workload:
            return None
        if allowed is None and scope != default_ns:
            if not _workload_labels(workload).get(SANDBOX_TENANT_LABEL):
                return None
        if isinstance(workload, dict):
            annotations = workload.get("metadata", {}).get("annotations") or {}
        else:
            md = getattr(workload, "metadata", None)
            raw_ann = getattr(md, "annotations", None) if md else None
            annotations = raw_ann if isinstance(raw_ann, dict) else {}
        raw = annotations.get(EGRESS_SIGNING_JWK_ANNOTATION)
        if not isinstance(raw, str) or not raw:
            return None
        return parse_recorded_jwk(raw, expected_kid=kid)

    def get_access_renew_extend_seconds(self, sandbox_id: str) -> Optional[int]:
        ns = self._resolve_namespace_for_lookup(sandbox_id)
        workload = self.workload_provider.get_workload(
            sandbox_id=sandbox_id,
            namespace=ns,
        )
        if not workload:
            return None
        _enforce_tenant_ownership(workload, sandbox_id)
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

    def renew_expiration(
        self,
        sandbox_id: str,
        request: RenewSandboxExpirationRequest,
        *,
        extend_only: bool = False,
    ) -> RenewSandboxExpirationResponse:
        """
        Renew sandbox expiration time.

        Persists the new expiration via the workload provider
        (BatchSandbox spec.expireTime or Sandbox spec.shutdownTime).
        """
        new_expiration = ensure_future_expiration(request.expires_at)

        try:
            ns = self._resolve_namespace_for_lookup(sandbox_id)
            workload = _get_owned_workload_or_404(
                self.workload_provider,
                ns,
                sandbox_id,
            )

            metadata = workload.get("metadata") if isinstance(workload, dict) else None
            if (metadata or {}).get("deletionTimestamp"):
                raise HTTPException(
                    status_code=status.HTTP_409_CONFLICT,
                    detail={
                        "code": SandboxErrorCodes.INVALID_STATE,
                        "message": f"Sandbox {sandbox_id} is being deleted.",
                    },
                )

            current_expiration = self.workload_provider.get_expiration(workload)
            if current_expiration is None:
                raise HTTPException(
                    status_code=status.HTTP_409_CONFLICT,
                    detail={
                        "code": SandboxErrorCodes.INVALID_EXPIRATION,
                        "message": f"Sandbox {sandbox_id} does not have automatic expiration enabled.",
                    },
                )

            if extend_only:
                new_expiration = self.workload_provider.extend_expiration(
                    sandbox_id, ns, workload, new_expiration
                )
            else:
                self.workload_provider.update_expiration(
                    sandbox_id=sandbox_id,
                    namespace=ns,
                    expires_at=new_expiration,
                )
            
            logger.info(
                f"Renewed sandbox {sandbox_id} expiration to {new_expiration}"
            )
            
            return RenewSandboxExpirationResponse(
                expires_at=new_expiration
            )
            
        except HTTPException:
            raise
        except Exception as e:
            if _is_not_found_error(e):
                raise _build_sandbox_not_found_error(sandbox_id) from e
            if isinstance(e, ApiException) and e.status == 409:
                raise HTTPException(
                    status_code=status.HTTP_409_CONFLICT,
                    detail={
                        "code": SandboxErrorCodes.INVALID_STATE,
                        "message": f"Concurrent update conflict renewing sandbox '{sandbox_id}'; retry.",
                    },
                ) from e
            logger.error(f"Error renewing expiration for {sandbox_id}: {e}")
            raise _build_k8s_api_error("renew expiration", e) from e

    def patch_sandbox_metadata(self, sandbox_id: str, patch: PatchSandboxMetadataRequest) -> Sandbox:
        """Patch sandbox metadata via JSON Merge Patch (RFC 7396). Does not restart the sandbox."""
        workload = _get_owned_workload_or_404(
            self.workload_provider,
            self._resolve_namespace(),
            sandbox_id,
        )

        if isinstance(workload, dict):
            labels = dict(workload.get("metadata", {}).get("labels") or {})
            name = workload["metadata"]["name"]
        else:
            labels = dict(getattr(workload.metadata, "labels", None) or {})
            name = workload.metadata.name

        new_labels = self._apply_metadata_patch(labels, patch)

        # JSON merge patch (RFC 7396) on metadata.labels treats keys absent
        # from the body as kept. To delete a label we must send the key with
        # an explicit null. Build the merge body from the desired final labels
        # plus null markers for keys removed by this patch.
        label_patch: Dict[str, Optional[str]] = dict(new_labels)
        for key, value in patch.items():
            if value is None:
                label_patch[key] = None

        try:
            updated = self.workload_provider.patch_labels(
                name=name,
                namespace=self._resolve_namespace(),
                labels=label_patch,
            )
        except Exception as e:
            if _is_not_found_error(e):
                raise _build_sandbox_not_found_error(sandbox_id) from e
            if isinstance(e, ApiException) and e.status == 409:
                raise HTTPException(
                    status_code=status.HTTP_409_CONFLICT,
                    detail={
                        "code": SandboxErrorCodes.INVALID_STATE,
                        "message": f"Concurrent update conflict patching sandbox '{sandbox_id}'; retry.",
                    },
                ) from e
            logger.error(f"Error patching labels for sandbox {sandbox_id}: {e}")
            raise _build_k8s_api_error("patch sandbox labels", e) from e

        try:
            self.workload_provider.sync_pod_metadata_labels(
                updated, self._resolve_namespace(), patch,
            )
        except Exception as e:
            logger.error(f"Error patching labels for sandbox {sandbox_id}: {e}")
            raise _build_k8s_api_error("patch sandbox labels", e) from e

        return _build_sandbox_from_workload(updated, self.workload_provider)

    def get_endpoint(
        self,
        sandbox_id: str,
        port: int,
        resolve_internal: bool = False,
        expires: Optional[int] = None,
        use_proxy_host: bool = False,
    ) -> Endpoint:
        """
        Get sandbox access endpoint.

        Args:
            resolve_internal: If True, bypass ingress and return the provider's
                internal workload endpoint for use by the server-side proxy.
            expires: Unix epoch seconds for a signed route token.
                Requires ingress gateway mode with secure_access keys configured.
            use_proxy_host: Accepted for interface consistency with the Docker
                runtime. The Kubernetes runtime currently ignores it.

        Raises:
            HTTPException: If endpoint not available or signed routes unsupported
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
            ns = self._resolve_namespace_for_lookup(sandbox_id)
            workload = _get_owned_workload_or_404(
                self.workload_provider,
                ns,
                sandbox_id,
            )

            if expires is not None:
                endpoint = self._build_signed_endpoint(sandbox_id, port, expires)
            elif resolve_internal:
                endpoint = self.workload_provider.get_internal_endpoint(
                    workload, port, sandbox_id
                )
            else:
                endpoint = self.workload_provider.get_endpoint_info(workload, port, sandbox_id)

            if not endpoint:
                raise HTTPException(
                    status_code=status.HTTP_404_NOT_FOUND,
                    detail={
                        "code": SandboxErrorCodes.K8S_POD_IP_NOT_AVAILABLE,
                        "message": "Pod IP is not yet available. The Pod may still be starting.",
                    },
                )
            if expires is None:
                secure_cfg = self.ingress_config.secure_access if self.ingress_config else None
                _attach_secure_access_headers(endpoint, workload, secure_cfg)
            _attach_egress_auth_headers(endpoint, workload, port)
            _attach_execd_auth_headers(endpoint, workload, port, self._execd_token_manager)
            return endpoint

        except HTTPException:
            raise
        except Exception as e:
            logger.error(f"Error getting endpoint for {sandbox_id}:{port}: {e}")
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
            self.ingress_config, sandbox_id, port,
            expires_b36=expires_b36, signature=signature,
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
        if (
            not self.ingress_config
            or self.ingress_config.mode != INGRESS_MODE_GATEWAY
            or not getattr(self.workload_provider, "ingress_enabled", True)
        ):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        "Signed routes require ingress.mode = 'gateway' with workload ingress routing "
                        "enabled. Configure ingress gateway or omit the expires parameter."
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

    def uses_control_plane_egress_routing(self, sandbox_id: str) -> bool:
        return self._provider_manages_network_policy()

    def _run_provider_network_policy_op(
        self,
        action: str,
        sandbox_id: str,
        fn,
        *args: Any,
    ) -> dict:
        try:
            ns = self._resolve_namespace_for_lookup(sandbox_id)
            _get_owned_workload_or_404(self.workload_provider, ns, sandbox_id)
            return fn(sandbox_id, ns, *args)
        except HTTPException:
            raise
        except NotImplementedError as exc:
            raise HTTPException(
                status_code=status.HTTP_501_NOT_IMPLEMENTED,
                detail={
                    "code": SandboxErrorCodes.API_NOT_SUPPORTED,
                    "message": str(exc),
                },
            ) from exc
        except ValueError as exc:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": str(exc),
                },
            ) from exc
        except Exception as exc:
            logger.error(f"Error during {action} for {sandbox_id}: {exc}")
            raise _build_k8s_api_error(action, exc) from exc

    def get_network_policy(self, sandbox_id: str) -> dict:
        return self._run_provider_network_policy_op(
            "get network policy",
            sandbox_id,
            self.workload_provider.get_network_policy,
        )

    def replace_network_policy(self, sandbox_id: str, policy: NetworkPolicy) -> dict:
        return self._run_provider_network_policy_op(
            "replace network policy",
            sandbox_id,
            self.workload_provider.replace_network_policy,
            policy,
        )

    def patch_network_policy(self, sandbox_id: str, rules: list[NetworkRule]) -> dict:
        return self._run_provider_network_policy_op(
            "patch network policy",
            sandbox_id,
            self.workload_provider.patch_network_policy,
            rules,
        )

    def delete_network_policy_rules(self, sandbox_id: str, targets: list[str]) -> dict:
        return self._run_provider_network_policy_op(
            "delete network policy rules",
            sandbox_id,
            self.workload_provider.delete_network_policy_rules,
            targets,
        )
