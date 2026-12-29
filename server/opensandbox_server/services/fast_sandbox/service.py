# pyright: reportAttributeAccessIssue=false
# protobuf-generated modules expose dynamic attributes.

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

"""FastSandboxService: fast-sandbox runtime backend.

FastPath owns mutations and live runtime operations. Kubernetes LIST/WATCH
provides the persisted Sandbox fields and eventually convergent observations.
"""

from __future__ import annotations

import asyncio
from contextvars import copy_context
from datetime import datetime, timezone
from functools import partial
import inspect
import json
import logging
import math
from threading import Lock
import time
from typing import Any, Callable, Optional

from fastapi import HTTPException
from kubernetes.client import ApiException
from starlette import status

from opensandbox_server.api.schema import (
    CreateSandboxRequest,
    CreateSandboxResponse,
    Endpoint,
    ListSandboxesRequest,
    ListSandboxesResponse,
    NetworkRule,
    PatchSandboxMetadataRequest,
    RenewSandboxExpirationRequest,
    RenewSandboxExpirationResponse,
    Sandbox,
    SandboxStatus,
)
from opensandbox_server.config import (
    INGRESS_MODE_GATEWAY,
    AppConfig,
    KubernetesRuntimeConfig,
)
from opensandbox_server.extensions.keys import IDLE_POLICY_ANNOTATION_KEY
from opensandbox_server.integrations.idle_pause.constants import DEFAULT_PROBE_TIMEOUT_SECONDS
from opensandbox_server.integrations.idle_pause.policy import (
    ActivityProbe as IdlePauseActivityProbe,
)
from opensandbox_server.integrations.idle_pause.policy import (
    idle_policy_to_annotation,
    validate_idle_policy,
)
from opensandbox_server.middleware.request_id import get_request_id
from opensandbox_server.services.activity_recorder import ActivityRecorder
from opensandbox_server.services.constants import (
    DEFAULT_EXECD_PORT,
    EXECD_ACCESS_TOKEN_ENV,
    SANDBOX_SECURE_ACCESS_ANNOTATION_KEY,
    SandboxErrorCodes,
)
from opensandbox_server.services.endpoint_auth import (
    build_secure_access_headers,
    merge_endpoint_headers,
)
from opensandbox_server.services.execd_auth import ExecdTokenManager, build_execd_auth_headers
from opensandbox_server.services.diagnostics import (
    DiagnosticContext,
    DiagnosticResult,
    unsupported_scope_error,
)
from opensandbox_server.services.extension_service import ExtensionService
from opensandbox_server.services.helpers import await_shielded, is_egress_forward_mode
from opensandbox_server.services.fast_sandbox.create_mapping import (
    UnsupportedFieldError,
    map_create_request,
    map_template_create_request,
    resolve_pool_ref,
    resolve_runtime_init_enabled,
    validate_metadata_key,
)
from opensandbox_server.services.fast_sandbox.fastpath_client import (
    ERROR_DOMAIN_FASTPATH,
    REASON_VOLUME_CAPACITY_MISMATCH,
    REASON_VOLUME_IN_USE,
    REASON_VOLUME_NOT_FOUND,
    FastPathClient,
    FastPathConflict,
    FastPathError,
    FastPathFailedPrecondition,
    FastPathInvalidArgument,
    FastPathNotFound,
    FastPathResourceExhausted,
    FastPathUnavailable,
)
from opensandbox_server.services.fast_sandbox.endpoint import (
    build_endpoint,
    derive_static_secure_access_token,
    format_secure_access_annotation,
    parse_secure_access_annotation,
)
from opensandbox_server.services.fast_sandbox.cr_reader import (
    GROUP,
    PLURAL,
    VERSION,
    PoolCRReader,
    PoolSnapshot,
    SandboxCRReader,
    pool_not_found,
)
from opensandbox_server.services.fast_sandbox.cr_mapping import sandbox_from_cr
from opensandbox_server.services.fast_sandbox import policy_relay
from opensandbox_server.services.fast_sandbox import vault as vault_relay
from opensandbox_server.services.templates.template_service import FastSandboxTemplateService
from opensandbox_server.services.fast_sandbox.generated import fastpath_pb2 as pb2
from opensandbox_server.services.fast_sandbox.status_mapping import map_reason, map_state
from opensandbox_server.services.sandbox_service import SandboxService
from opensandbox_server.services.k8s.client import K8sClient
from opensandbox_server.services.helpers import build_list_sandboxes_response
from opensandbox_server.services.validators import (
    ensure_future_expiration,
    ensure_timeout_within_limit,
)

_SUPPORTED_EVENT_SCOPES = ("runtime", "all")

# Fixed shard count for the per-process vault PATCH locks (bounded memory;
# see FastSandboxService.__init__).
_VAULT_LOCK_SHARDS = 64

# Same-shard-count locks for the policy PATCH/rule-delete composition
# (relay GET -> merge -> relay PUT); the revision precondition inside the
# merged PUT is the cross-replica backstop.
_POLICY_LOCK_SHARDS = 64

logger = logging.getLogger(__name__)

_POST_READY_RUNTIME_STATES = frozenset(
    ("Paused", "Publishing", "Pausing", "Resuming", "Stopping", "Stopped", "Failed", "Unavailable")
)
_POST_PAUSE_RUNTIME_STATES = frozenset(
    ("Paused", "Publishing", "Resuming", "Stopping", "Stopped", "Failed", "Unavailable")
)
_PAUSE_PROGRESS_RUNTIME_STATES = frozenset(("Pausing",)) | _POST_PAUSE_RUNTIME_STATES
_POST_RESUME_RUNTIME_STATES = frozenset(
    ("Pending", "Creating", "Resuming", "Ready", "Stopping", "Stopped", "Failed", "Unavailable")
)
_RESUME_REJECTION_REASONS = frozenset(
    ("ActionBindingInvalid", "InvalidVolumes", "VolumesUnsupported")
)


def _positive_int(value: Any) -> int:
    if isinstance(value, int) and not isinstance(value, bool) and value > 0:
        return value
    return 0


def _confirm_cr_generation(
    uid: Any, min_generation: Any
) -> Optional[Callable[[dict], bool]]:
    target_gen = _positive_int(min_generation)
    if not isinstance(uid, str) or not uid or target_gen <= 0:
        return None

    def _matches(cr: dict) -> bool:
        metadata = cr.get("metadata")
        if not isinstance(metadata, dict) or metadata.get("uid") != uid:
            return False
        generation = _positive_int(metadata.get("generation"))
        return generation >= target_gen

    return _matches


def _confirm_cr_delete(uid: str) -> Optional[Callable[[dict], bool]]:
    if not uid:
        return None

    def _matches(cr: dict) -> bool:
        # The CR remains visible as Stopping until its finalizers finish.
        metadata = cr.get("metadata") or {}
        return metadata.get("uid") == uid and bool(metadata.get("deletionTimestamp"))

    return _matches


def _sandbox_uid(info: Any) -> Optional[str]:
    identity = getattr(info, "identity", None)
    return getattr(identity, "uid", None)


def _confirm_cr_create(
    info: Any, min_generation: Any
) -> Optional[Callable[[dict], bool]]:
    uid = _sandbox_uid(info)
    target_gen = _positive_int(min_generation)
    if not isinstance(uid, str) or not uid or target_gen <= 0:
        return None
    require_observed = bool(getattr(info, "ready", False))

    def _matches(cr: dict) -> bool:
        metadata = cr.get("metadata")
        if not isinstance(metadata, dict) or metadata.get("uid") != uid:
            return False
        generation = _positive_int(metadata.get("generation"))
        if generation < target_gen:
            return False
        # Deletion supersedes outstanding status updates while finalizers run.
        if metadata.get("deletionTimestamp") or not require_observed or generation > target_gen:
            return True
        status_obj = cr.get("status")
        if not isinstance(status_obj, dict):
            return False
        if _positive_int(status_obj.get("observedGeneration")) < target_gen:
            return False
        runtime_state = ((status_obj.get("runtime") or {}).get("state") or "")
        if runtime_state in _POST_READY_RUNTIME_STATES:
            return True
        data_plane_state = ((status_obj.get("dataPlane") or {}).get("state") or "")
        if runtime_state == "Ready" and data_plane_state == "Ready":
            conditions = status_obj.get("conditions") or []
            return any(
                isinstance(c, dict)
                and c.get("type") == "Ready"
                and c.get("status") == "True"
                and _positive_int(c.get("observedGeneration")) >= target_gen
                for c in conditions
            )
        return False

    return _matches


def _confirm_cr_pause(response: Any) -> Optional[Callable[[dict], bool]]:
    sandbox = getattr(response, "sandbox", None)
    uid = _sandbox_uid(sandbox)
    target_gen = _positive_int(getattr(response, "generation", 0))
    matches_generation = _confirm_cr_generation(uid, target_gen)
    if matches_generation is None:
        return None
    runtime = getattr(sandbox, "runtime", None)
    require_paused = getattr(runtime, "state", 0) in (
        pb2.RUNTIME_STATE_PAUSED,
        pb2.RUNTIME_STATE_PUBLISHING,
    )
    accepted_states = (
        _POST_PAUSE_RUNTIME_STATES if require_paused else _PAUSE_PROGRESS_RUNTIME_STATES
    )

    def _matches(cr: dict) -> bool:
        if not matches_generation(cr):
            return False
        if cr["metadata"].get("deletionTimestamp"):
            return True
        # FastPath commits spec.state=Paused before the controller patches /status.
        status_obj = cr.get("status")
        if not isinstance(status_obj, dict):
            return False
        observed = _positive_int(status_obj.get("observedGeneration"))
        if observed < target_gen:
            return False
        runtime_state = ((status_obj.get("runtime") or {}).get("state") or "")
        if observed > target_gen or runtime_state in accepted_states:
            return True
        # A rejected or delayed pause can update conditions without changing runtime.state.
        return not require_paused and any(
            isinstance(c, dict)
            and c.get("type") in ("Suspended", "Ready")
            and c.get("status") == "False"
            and _positive_int(c.get("observedGeneration")) >= target_gen
            for c in status_obj.get("conditions") or []
        )

    return _matches


def _confirm_cr_resume(uid: str, generation: int) -> Optional[Callable[[dict], bool]]:
    matches_generation = _confirm_cr_generation(uid, generation)
    if matches_generation is None:
        return None

    def _matches(cr: dict) -> bool:
        if not matches_generation(cr):
            return False
        if cr["metadata"].get("deletionTimestamp"):
            return True
        # FastPath commits spec before status. The spec event can still say Paused.
        status_obj = cr.get("status") or {}
        observed = _positive_int(status_obj.get("observedGeneration"))
        if observed < generation:
            return False
        runtime_state = (status_obj.get("runtime") or {}).get("state")
        if observed > generation or runtime_state in _POST_RESUME_RUNTIME_STATES:
            return True
        # Binding and volume rejections can leave the previous runtime state intact.
        return any(
            isinstance(c, dict)
            and c.get("type") == "Ready"
            and c.get("status") == "False"
            and c.get("reason") in _RESUME_REJECTION_REASONS
            and _positive_int(c.get("observedGeneration")) == generation
            for c in status_obj.get("conditions") or []
        )

    return _matches


class FastSandboxService(SandboxService, ExtensionService):
    """fast-sandbox runtime backed by the fast-sandbox FastPath v2 API."""

    def __init__(
        self,
        config: AppConfig,
        fastpath_client: Optional[FastPathClient] = None,
        k8s_client: Optional[K8sClient] = None,
        template_service: Optional[FastSandboxTemplateService] = None,
    ):
        self._app_config = config
        self._execd_token_manager = (
            ExecdTokenManager(config.execd)
            if config.execd and config.execd.auth_signing_key_file
            else None
        )
        # The fast-sandbox backend shares the [kubernetes] block: CR reads and the
        # fast-sandbox (FastPath) settings live side by side there.
        self._k8s = config.kubernetes or KubernetesRuntimeConfig()
        from opensandbox_server.services.fast_sandbox.auth import TokenSource

        self._fastpath = fastpath_client or FastPathClient(
            endpoint=self._k8s.fastpath_endpoint,
            timeout_seconds=self._k8s.fastpath_timeout_seconds,
            checkpoint_timeout_seconds=self._k8s.fastpath_checkpoint_timeout_seconds,
            auth_enabled=self._k8s.fastpath_auth_enabled,
            token_source=(
                TokenSource(
                    lambda: self._kubernetes_client().get_core_v1_api(),
                    service_account=self._k8s.fastpath_caller_service_account,
                    in_cluster=not bool(self._k8s.kubeconfig_path),
                )
                if self._k8s.fastpath_auth_enabled
                else None
            ),
            tls_ca_file=self._k8s.fastpath_tls_ca_file,
            tls_server_name=self._k8s.fastpath_tls_server_name,
        )
        self._tenant_provider = None  # type: ignore[assignment]
        self._k8s_client = k8s_client
        self._k8s_client_lock = Lock()
        self._cr_reader = SandboxCRReader(self._k8s, k8s_client)
        # Shares the service K8sClient: one Kubernetes configuration and
        # informer lifecycle for the pool watch and the idle-policy write.
        self._pool_reader = PoolCRReader(
            self._kubernetes_client,
            kubernetes_if_ready=lambda: self._k8s_client,
        )
        self._pool_rbac_gap_warned = False
        self._template_service = template_service
        self._template_service_lock = Lock()
        self._activity_recorder: Optional[ActivityRecorder] = None
        # Fixed-size shard locks serialize the server-side vault PATCH
        # (relay GET -> merge -> relay PUT) within this process. A fixed map
        # keeps memory bounded: fast-sandbox sandboxes mostly expire through FastPath
        # instead of going through delete_sandbox, so per-sandbox entries
        # would leak for the process lifetime. Shard collisions only widen
        # the serialization scope; the revision precondition inside the
        # merged PUT stays the cross-replica backstop either way.
        self._vault_locks = [Lock() for _ in range(_VAULT_LOCK_SHARDS)]
        self._policy_locks = [Lock() for _ in range(_POLICY_LOCK_SHARDS)]

    def vault_lock(self, sandbox_id: str) -> Lock:
        """Return the process-local PATCH shard lock for one sandbox."""
        return self._vault_locks[hash(sandbox_id) % _VAULT_LOCK_SHARDS]

    def policy_lock(self, sandbox_id: str) -> Lock:
        """Return the process-local policy PATCH shard lock for one sandbox."""
        return self._policy_locks[hash(sandbox_id) % _POLICY_LOCK_SHARDS]

    @property
    def cr_reader(self) -> SandboxCRReader:
        """Informer-cached Sandbox CR reader, for background integrations."""
        return self._cr_reader

    @property
    def fastpath_client(self) -> FastPathClient:
        """Shared FastPath gRPC client, for background integrations."""
        return self._fastpath

    def set_activity_recorder(self, recorder: Optional[ActivityRecorder]) -> None:
        """Inject the OSEP-0024 activity recorder (None disables the writes)."""
        self._activity_recorder = recorder

    def _record_activity(self, sandbox_id: str) -> None:
        """Restart the idle clock after a lifecycle transition (fire-and-forget)."""
        if self._activity_recorder is not None:
            self._activity_recorder.record(sandbox_id)

    def _validated_idle_policy_annotation(
        self, request: CreateSandboxRequest
    ) -> Optional[str]:
        """Validate the declared policy (deployment bounds included) and
        return the annotation value, or None. Raises 400 before any create
        side effect; the TTL bound needs config, so it lives here."""
        lifecycle = request.lifecycle
        if lifecycle is None or lifecycle.idle_policy is None:
            return None
        policy = lifecycle.idle_policy
        probe = policy.active_probe
        try:
            validated = validate_idle_policy(
                idle_timeout_seconds=policy.idle_timeout_seconds,
                on_idle=policy.on_idle,
                wake_on_access=policy.wake_on_access,
                active_probe=(
                    None
                    if probe is None
                    else IdlePauseActivityProbe(
                        port=probe.port,
                        path=probe.path,
                        timeout_seconds=(
                            probe.timeout_seconds
                            if probe.timeout_seconds is not None
                            else DEFAULT_PROBE_TIMEOUT_SECONDS
                        ),
                    )
                ),
                activity_ttl_seconds=self._app_config.automation.idle_pause.activity_ttl_seconds,
            )
        except ValueError as exc:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": str(exc),
                },
            ) from exc
        return idle_policy_to_annotation(validated)

    def _persist_idle_policy_annotation(
        self, namespace: str, sandbox_id: str, annotation: str
    ) -> None:
        """Best-effort CR annotation write: a failed write leaves the sandbox
        unpolicied (never auto-paused or auto-woken), so the create itself
        must not fail after its side effects exist."""
        try:
            patched = self._kubernetes_client().patch_custom_object(
                GROUP,
                VERSION,
                namespace,
                PLURAL,
                sandbox_id,
                body={"metadata": {"annotations": {IDLE_POLICY_ANNOTATION_KEY: annotation}}},
            )
        except ApiException as exc:
            logger.warning(
                f"idle_pause policy annotation write failed sandbox_id={sandbox_id} "
                f"namespace={namespace} status={exc.status}; sandbox stays unpolicied"
            )
        except Exception as exc:
            logger.warning(
                f"idle_pause policy annotation write failed sandbox_id={sandbox_id} "
                f"namespace={namespace} error={exc}; sandbox stays unpolicied"
            )
        else:
            metadata = patched.get("metadata") if isinstance(patched, dict) else None
            if (
                isinstance(metadata, dict)
                and metadata.get("name")
                and metadata.get("resourceVersion")
            ):
                self._cr_reader.track_write(namespace, patched)
            else:
                self._cr_reader.track_external_write(namespace, sandbox_id)

    def _kubernetes_client(self) -> K8sClient:
        # create_sandbox runs in worker threads; lazy init must not race
        # (K8sClient._load_config mutates process-global config).
        with self._k8s_client_lock:
            if self._k8s_client is None:
                self._k8s_client = K8sClient(self._k8s)
            return self._k8s_client

    def close(self) -> None:
        self._cr_reader.close()
        # The pool informers live on the service client, which may be its own
        # when none was injected (SandboxCRReader then owns a separate one).
        if self._k8s_client is not None:
            self._k8s_client.stop_informers()
        if self._template_service is not None:
            self._template_service.close()
        self._fastpath.close()

    async def aclose(self) -> None:
        aclose = getattr(self._fastpath, "aclose", None)
        if inspect.iscoroutinefunction(aclose):
            await aclose()
        self.close()

    def resolve_template_service(self) -> FastSandboxTemplateService:
        with self._template_service_lock:
            if self._template_service is None:
                self._template_service = FastSandboxTemplateService(
                    self._app_config,
                    k8s_client=self._kubernetes_client(),
                )
                # Keep template rows converged even without /templates traffic
                # (template-mode create resolves against the watch-converged row).
                self._template_service.start_background_sync()
            return self._template_service

    @staticmethod
    def generate_sandbox_id() -> str:
        return f"fsb-{SandboxService.generate_sandbox_id()}"

    def set_tenant_provider(self, provider: object) -> None:
        """Inject the tenant provider (tenant -> fast-sandbox namespace mapping)."""
        self._tenant_provider = provider  # type: ignore[assignment]

    # -- namespace resolution ----------------------------------------------

    def _resolve_namespace(self) -> str:
        """Resolve the fast-sandbox namespace for the current tenant context."""
        from opensandbox_server.tenants.context import get_current_tenant

        tenant = get_current_tenant()
        if tenant is not None:
            return tenant.namespace
        return self._k8s.namespace or "default"

    def _resolve_sandbox_for_lookup(self, sandbox_id: str) -> tuple[str, Optional[Any]]:
        from opensandbox_server.tenants.context import get_current_tenant

        tenant = get_current_tenant()
        if tenant is not None:
            return tenant.namespace, None

        default_namespace = self._k8s.namespace or "default"
        if self._tenant_provider is None:
            return default_namespace, None

        namespaces = [default_namespace]
        namespaces.extend(
            entry.namespace
            for entry in self._tenant_provider.list_tenants()
            if entry.namespace != default_namespace
        )
        for namespace in namespaces:
            try:
                found = self._fastpath.get_sandbox(namespace, sandbox_id)
            except FastPathNotFound:
                continue
            except FastPathError as exc:
                raise self._fastpath_http_error(exc) from exc
            return namespace, found

        return default_namespace, None

    def _resolve_namespace_for_lookup(self, sandbox_id: str) -> str:
        """Resolve namespace with a cross-namespace fallback for background work.

        Background renew workers have no request tenant in the ContextVar;
        scan the tenant provider's namespaces to find the sandbox before
        falling back to the global namespace.
        """
        from opensandbox_server.tenants.context import is_admin_context

        namespace, found = self._resolve_sandbox_for_lookup(sandbox_id)
        if (
            found is None
            and is_admin_context()
            and self._tenant_provider is not None
            and not getattr(self._tenant_provider, "supports_enumeration", True)
        ):
            cr = self._find_cr_cluster_wide(sandbox_id)
            if cr is not None:
                found_ns = cr.get("metadata", {}).get("namespace")
                if found_ns:
                    return found_ns
        return namespace

    def _find_cr_cluster_wide(self, sandbox_id: str) -> Optional[dict]:
        """Locate a Fast Sandbox CR across all namespaces for non-enumerable providers."""
        cr_reader = getattr(self, "_cr_reader", None)
        if cr_reader is None:
            return None
        try:
            items = cr_reader.list_all_namespaces()
        except ApiException as exc:
            if exc.status == 403:
                logger.warning(
                    "Cluster-wide admin fast-sandbox lookup denied (HTTP 403); "
                    "cannot discover uncached tenant namespaces."
                )
                return None
            raise cr_reader._read_error(exc) from exc
        for cr in items:
            if cr.get("metadata", {}).get("name") == sandbox_id:
                return cr
        return None

    @staticmethod
    def _pool_is_resource_aware(pool: pb2.PoolInfo) -> bool:
        """Only an explicitly reported ResourceAware profile passes; legacy,
        unspecified, and unreported (older FastPath) fail safe to False."""
        profile = pool.sandbox_resource_profile
        return (
            profile is not None
            and profile.mode == pb2.SANDBOX_RESOURCE_MODE_RESOURCE_AWARE
        )

    @staticmethod
    def _pool_resources_from_info(pool: pb2.PoolInfo) -> dict:
        resources: dict = {}
        if pool.sandbox_cpu:
            resources["cpu"] = pool.sandbox_cpu
        if pool.sandbox_memory:
            resources["memory"] = pool.sandbox_memory
        if pool.sandbox_pids:
            resources["pids"] = str(pool.sandbox_pids)
        return resources

    async def _pool_info_async(self, namespace: str, pool_ref: str) -> pb2.PoolInfo:
        """Fetch the selected SandboxPool via FastPath GetPool (RBAC-lag fallback)."""
        try:
            get_pool_async = getattr(self._fastpath, "get_pool_async", None)
            if inspect.iscoroutinefunction(get_pool_async):
                return await get_pool_async(namespace, pool_ref)
            return await asyncio.to_thread(self._fastpath.get_pool, namespace, pool_ref)
        except FastPathNotFound as exc:
            raise pool_not_found(namespace, pool_ref) from exc
        except FastPathError as exc:
            raise self._fastpath_http_error(exc) from exc

    async def _pool_snapshot_async(self, namespace: str, pool_ref: str) -> PoolSnapshot:
        """Read the target SandboxPool without blocking the event loop.

        In steady state the shared informer cache answers in memory without a
        thread hop; cold/uncached reads run in a worker thread, and a 403 RBAC
        gap falls back to async FastPath GetPool.
        """
        get_cached = getattr(self._pool_reader, "get_cached", None)
        if callable(get_cached):
            cached = get_cached(namespace, pool_ref)
            if isinstance(cached, PoolSnapshot):
                self._pool_rbac_gap_warned = False
                return cached
        try:
            pool = await asyncio.to_thread(self._pool_reader.get, namespace, pool_ref)
        except ApiException as exc:
            if not self._pool_rbac_gap_warned:
                self._pool_rbac_gap_warned = True
                logger.warning(
                    "fsb SandboxPool read forbidden; falling back to FastPath GetPool "
                    "until the server ClusterRole grants get/list/watch on "
                    "sandboxpools.sandbox.fast.io "
                    f"namespace={namespace} pool={pool_ref} status={exc.status}"
                )
            info = await self._pool_info_async(namespace, pool_ref)
            return PoolSnapshot(
                name=info.name or pool_ref,
                namespace=info.namespace or namespace,
                is_resource_aware=self._pool_is_resource_aware(info),
                resources=self._pool_resources_from_info(info),
                action_handlers=(),
                runtime=str(info.runtime or "").strip(),
                volumes_enabled=False,
            )
        self._pool_rbac_gap_warned = False
        return pool

    def _resolve_secure_access_key_id(self, request: CreateSandboxRequest) -> Optional[str]:
        if not request.secure_access:
            return None
        ingress = self._app_config.ingress
        if (
            ingress is None
            or ingress.mode != INGRESS_MODE_GATEWAY
            or ingress.gateway is None
            or ingress.secure_access is None
        ):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        "secureAccess on fast-sandbox requires ingress.mode='gateway' "
                        "with [ingress.secure_access] signing keys configured."
                    ),
                },
            )
        return ingress.secure_access.active_key

    # -- lifecycle ---------------------------------------------------------

    async def create_sandbox(self, request: CreateSandboxRequest) -> CreateSandboxResponse:
        """Create a sandbox through FastPath v2 over grpc.aio; returns accepted
        Pending when durable intent exists but the data plane is not ready yet.
        """
        ensure_timeout_within_limit(
            request.timeout,
            self._app_config.server.max_sandbox_timeout_seconds,
        )
        if self._app_config.egress and self._app_config.egress.scan_detection.mode != "off":
            raise HTTPException(status_code=400, detail={"code": SandboxErrorCodes.INVALID_PARAMETER, "message": "sidecar scan detection is not yet supported for fast sandboxes"})
        if is_egress_forward_mode(self._app_config.egress):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        'egress.mode = "forward" is not yet supported for fast sandboxes.'
                    ),
                },
            )
        if request.network_policy is not None:
            self._reject_network_policy_with_upstream_proxy()
        # Validate the opt-in before any side effect.
        secure_access_key_id = self._resolve_secure_access_key_id(request)
        idle_policy_annotation = self._validated_idle_policy_annotation(request)
        # Expiry is anchored here: the pool read below can wait on a live
        # API-server GET, and that wait must not extend the sandbox's life.
        created_at = datetime.now(timezone.utc)
        namespace = self._resolve_namespace()
        pool_ref = resolve_pool_ref(request, self._k8s.fastpath_resource_pool)
        # Template mode: the resolved artifact reference becomes
        # the FastPath image; workload shape comes from the golden image.
        template_entrypoint: Optional[list[str]] = None
        audit_shape = None
        template_id = (request.template_id or "").strip()
        pool_is_resource_aware = False
        from opensandbox_server.services.lifecycle_history import (
            lifecycle_history_enabled,
            publish_lifecycle_history_shape,
            shape_from_template_spec,
        )

        if template_id:
            template_pci_enabled: Optional[bool] = None
            history_enabled = lifecycle_history_enabled()
            if history_enabled or request.volumes:
                resolved = await asyncio.to_thread(
                    lambda: self.resolve_template_service().resolve_template_for_create(
                        template_id
                    )
                )
                image_ref = resolved.image_ref
                template_entrypoint = resolved.entrypoint
                template_machine = resolved.machine
                template_pci_enabled = resolved.pci_enabled
                if history_enabled:
                    audit_shape = shape_from_template_spec(
                        resolved.source_image,
                        resolved.machine,
                        artifact_refs={
                            "resolved_image": image_ref,
                            "template_id": template_id,
                        },
                    )
            else:
                image_ref, template_entrypoint, template_machine = await asyncio.to_thread(
                    lambda: self.resolve_template_service().resolve_template_artifact(
                        template_id
                    )
                )
            # OSEP-0026: pool mode is the forwarding gate for the template's
            # recorded machine shape.
            pool = await self._pool_snapshot_async(namespace, pool_ref)
            pool_is_resource_aware = pool.is_resource_aware
            try:
                runtime_init_enabled = resolve_runtime_init_enabled(request)
                if runtime_init_enabled and "runtime-init" not in pool.action_handlers:
                    raise UnsupportedFieldError(
                        "templateId",
                        f"template runtime initialization requires a 'runtime-init' "
                        f"action handler on SandboxPool {pool_ref!r}",
                    )
                create_request = map_template_create_request(
                    request,
                    sandbox_id=self.generate_sandbox_id(),
                    namespace=namespace,
                    now=created_at,
                    image_ref=image_ref,
                    entrypoint=template_entrypoint,
                    fastpath_resource_pool=self._k8s.fastpath_resource_pool,
                    template_machine=template_machine,
                    pool_is_resource_aware=pool_is_resource_aware,
                    execd_access_token_verifier=(
                        self._execd_token_manager.mint_env_value()
                        if runtime_init_enabled and self._execd_token_manager is not None
                        else None
                    ),
                    secure_access_key_id=secure_access_key_id,
                    pool_runtime=pool.runtime,
                    pool_volumes_enabled=pool.volumes_enabled,
                    volume_default_size=self._app_config.storage.volume_default_size,
                    template_pci_enabled=template_pci_enabled,
                )
            except UnsupportedFieldError as exc:
                raise HTTPException(
                    status_code=exc.status_code,
                    detail={
                        "code": exc.code,
                        "message": str(exc),
                    },
                ) from exc
        else:
            pool = await self._pool_snapshot_async(namespace, pool_ref)
            pool_is_resource_aware = pool.is_resource_aware
            try:
                runtime_init_enabled = resolve_runtime_init_enabled(request)
                if (
                    request.snapshot_id
                    and runtime_init_enabled
                    and request._resolved_snapshot_execd_auth_enabled
                    and self._execd_token_manager is None
                ):
                    raise HTTPException(
                        status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                        detail={
                            "code": SandboxErrorCodes.FSB_API_ERROR,
                            "message": "Execd signing keys are required to restore an authenticated snapshot.",
                        },
                    )
                if (
                    request.snapshot_id
                    and runtime_init_enabled
                    and "runtime-init" not in pool.action_handlers
                ):
                    raise UnsupportedFieldError(
                        "snapshotId",
                        f"snapshot runtime initialization requires a 'runtime-init' "
                        f"action handler on SandboxPool {pool_ref!r}",
                    )
                create_request = map_create_request(
                    request,
                    sandbox_id=self.generate_sandbox_id(),
                    namespace=namespace,
                    now=created_at,
                    fastpath_resource_pool=self._k8s.fastpath_resource_pool,
                    # A snapshot restore fixes cpu/memory to the recorded
                    # source limits; pids stays pool-owned (validated against
                    # the same profile as a plain create).
                    pool_resources=pool.resources,
                    snapshot_limits=request.resolved_snapshot_limits,
                    pool_is_resource_aware=pool_is_resource_aware,
                    execd_access_token_verifier=(
                        self._execd_token_manager.mint_env_value()
                        if self._execd_token_manager is not None
                        and (
                            (request.snapshot_id and runtime_init_enabled)
                            or (not request.snapshot_id and request.secure_access)
                        )
                        else None
                    ),
                    secure_access_key_id=secure_access_key_id,
                    pool_runtime=pool.runtime,
                    pool_volumes_enabled=pool.volumes_enabled,
                    volume_default_size=self._app_config.storage.volume_default_size,
                )
            except UnsupportedFieldError as exc:
                raise HTTPException(
                    status_code=exc.status_code,
                    detail={
                        "code": exc.code,
                        "message": str(exc),
                    },
                ) from exc
            if lifecycle_history_enabled():
                observed_limits = request.resolved_snapshot_limits or pool.resources
                pooled_limits = {
                    key: str(value)
                    for key, value in observed_limits.items()
                    if key in {"cpu", "memory"} and value
                }
                if pooled_limits:
                    from opensandbox_server.api.schema import ResourceLimits
                    from opensandbox_server.services.lifecycle_history import LifecycleHistoryShape

                    image = request.image.uri if request.image is not None else None
                    audit_shape = LifecycleHistoryShape(
                        image_uri=str(image) if image else None,
                        resource_limits=ResourceLimits(root=pooled_limits),
                    )

        rootfs_request = None
        # OSEP-0028: CreateRootfsSandbox is only accepted by FastPath on
        # ResourceAware Firecracker pools; LegacySlot pools restore RootfsOnly
        # snapshots through standard CreateSandbox with pool-fixed resources.
        if request._resolved_rootfs_only and pool_is_resource_aware:
            if not request.snapshot_id:
                raise HTTPException(
                    status_code=400,
                    detail={
                        "code": SandboxErrorCodes.INVALID_PARAMETER,
                        "message": "Missing RootfsOnly snapshot ID",
                    },
                )
            limits = request.resource_limits.root if request.resource_limits is not None else None
            allowed = {"cpu", "memory", "pids"}
            if limits is not None and (not limits or set(limits) - allowed or any(not v.strip() for v in limits.values())):
                raise HTTPException(status_code=400, detail={"code": SandboxErrorCodes.INVALID_PARAMETER, "message": "Invalid RootfsOnly resource limits"})
            create_request.ClearField("resources")
            if limits:
                create_request.resources.limits.cpu = limits.get("cpu", "")
                create_request.resources.limits.memory = limits.get("memory", "")
            rootfs_request = pb2.CreateRootfsSandboxRequest(create=create_request)
            manifest_ref = (request.resolved_snapshot_manifest_ref or "").strip()
            artifact_digest = (request.resolved_snapshot_artifact_digest or "").strip()
            if manifest_ref and artifact_digest:
                rootfs_request.artifact.manifest_ref = manifest_ref
                rootfs_request.artifact.artifact_digest = artifact_digest
            else:
                from opensandbox_server.services.k8s.snapshot_runtime import (
                    build_public_snapshot_name,
                )

                rootfs_request.snapshot_name = build_public_snapshot_name(
                    request.snapshot_id
                )
            defaults = request.resolved_snapshot_limits or {}
            rootfs_request.source_limits.cpu = defaults.get("cpu", "")
            rootfs_request.source_limits.memory = defaults.get("memory", "")
            if lifecycle_history_enabled() and limits:
                caller_limits = {
                    key: str(value)
                    for key, value in limits.items()
                    if key in {"cpu", "memory"} and str(value).strip()
                }
                if caller_limits:
                    from opensandbox_server.api.schema import ResourceLimits
                    from opensandbox_server.services.lifecycle_history import (
                        LifecycleHistoryShape,
                    )

                    image = request.image.uri if request.image is not None else None
                    audit_shape = LifecycleHistoryShape(
                        image_uri=str(image) if image else None,
                        resource_limits=ResourceLimits(root=caller_limits),
                    )

        sandbox_id = create_request.request_id
        sync_started = time.perf_counter()
        rpc_ms = -1

        from opensandbox_server.services.snapshot_restore import (
            snapshot_restore_inflight,
        )

        try:
            with snapshot_restore_inflight(
                request.snapshot_id, template_id=template_id
            ):
                rpc_started = time.perf_counter()
                timeout_ms = int(self._k8s.fastpath_wait_ready_seconds * 1000)
                if rootfs_request is not None:
                    create_rootfs_async = getattr(
                        self._fastpath, "create_rootfs_sandbox_async", None
                    )

                    async def _invoke_create_rootfs(req: pb2.CreateRootfsSandboxRequest):
                        if inspect.iscoroutinefunction(create_rootfs_async):
                            return await create_rootfs_async(
                                req, wait_timeout_millis=timeout_ms
                            )
                        return await asyncio.to_thread(
                            self._fastpath.create_rootfs_sandbox,
                            req,
                            wait_timeout_millis=timeout_ms,
                        )

                    try:
                        response = await _invoke_create_rootfs(rootfs_request)
                    except FastPathInvalidArgument as exc:
                        if (
                            rootfs_request.WhichOneof("source") == "artifact"
                            and request.snapshot_id
                            and "snapshot_name or template_name required" in exc.message
                        ):
                            from opensandbox_server.services.k8s.snapshot_runtime import (
                                build_public_snapshot_name,
                            )

                            fallback_req = pb2.CreateRootfsSandboxRequest()
                            fallback_req.CopyFrom(rootfs_request)
                            fallback_req.snapshot_name = build_public_snapshot_name(
                                request.snapshot_id
                            )
                            response = await _invoke_create_rootfs(fallback_req)
                        else:
                            raise
                else:
                    create_async = getattr(self._fastpath, "create_sandbox_async", None)
                    if inspect.iscoroutinefunction(create_async):
                        response = await create_async(
                            create_request, wait_timeout_millis=timeout_ms
                        )
                    else:
                        response = await asyncio.to_thread(
                            self._fastpath.create_sandbox,
                            create_request,
                            wait_timeout_millis=timeout_ms,
                        )
                rpc_ms = int((time.perf_counter() - rpc_started) * 1000)
        except (
            FastPathInvalidArgument,
            FastPathConflict,
            FastPathNotFound,
            FastPathFailedPrecondition,
        ) as exc:
            raise self._fastpath_http_error(exc) from exc
        except FastPathError as exc:
            if isinstance(exc, FastPathFailedPrecondition) and any(
                binding.handler == "runtime-init" for binding in create_request.action_bindings
            ):
                raise self._fastpath_http_error(exc) from exc
            # An unknown RPC cannot have persisted an intent.
            if rootfs_request is not None and exc.code == "UNIMPLEMENTED":
                raise HTTPException(
                    status_code=503,
                    detail={"code": SandboxErrorCodes.FSB_API_ERROR, "message": "FastPath does not support RootfsOnly creates; upgrade fast-sandbox."},
                ) from exc
            # If durable intent exists for the same namespaced id, return it as
            # Pending and let reconciliation continue.
            try:
                get_async = getattr(self._fastpath, "get_sandbox_async", None)
                if inspect.iscoroutinefunction(get_async):
                    response = await get_async(namespace, sandbox_id)
                else:
                    response = await asyncio.to_thread(
                        self._fastpath.get_sandbox, namespace, sandbox_id
                    )
            except asyncio.CancelledError:
                await self._rollback_create_intent(namespace, sandbox_id)
                raise
            except FastPathNotFound:
                raise self._fastpath_http_error(exc) from exc
            except FastPathError:
                self._cr_reader.track_external_write(namespace, sandbox_id)
                raise self._fastpath_http_error(exc) from exc
        except asyncio.CancelledError:
            await self._rollback_create_intent(namespace, sandbox_id)
            raise
        finally:
            total_ms = int((time.perf_counter() - sync_started) * 1000)
            logger.info(
                f"fsb create served: sandbox={sandbox_id} total={total_ms}ms fastpath_rpc={rpc_ms}ms"
            )

        info = response.sandbox
        self._cr_reader.track_external_write(
            namespace,
            sandbox_id,
            expected_uid=_sandbox_uid(info),
            confirm=_confirm_cr_create(info, getattr(response, "generation", 0)),
        )

        if request.secure_access:
            expected_annotation = format_secure_access_annotation(secure_access_key_id or "")
            if info.annotations.get(SANDBOX_SECURE_ACCESS_ANNOTATION_KEY) != expected_annotation:
                await self._rollback_create_intent(
                    namespace, sandbox_id, expected_uid=info.identity.uid or ""
                )
                raise HTTPException(
                    status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                    detail={
                        "code": SandboxErrorCodes.FSB_API_ERROR,
                        "message": (
                            "FastPath did not persist the secure-access annotation; "
                            "upgrade fast-sandbox before enabling secureAccess."
                        ),
                    },
                )

        if idle_policy_annotation is not None:
            patch_fut = asyncio.get_running_loop().run_in_executor(
                None,
                copy_context().run,
                partial(self._persist_idle_policy_annotation, namespace, sandbox_id, idle_policy_annotation),
            )
            try:
                await asyncio.shield(patch_fut)
            except asyncio.CancelledError:
                try:
                    await await_shielded(patch_fut)
                except Exception:
                    pass
                await self._rollback_create_intent(namespace, sandbox_id)
                raise

        # Durable intent exists (accepted or recovery-confirmed): restart the
        # idle clock from this transition (OSEP-0024).
        self._record_activity(sandbox_id)

        create_response = self._build_create_response(
            request,
            info,
            sandbox_id=sandbox_id,
            created_at=created_at,
            expires_at=datetime.fromtimestamp(
                create_request.expires_at_unix_seconds, tz=timezone.utc
            ),
            entrypoint=template_entrypoint,
        )
        if audit_shape is not None and lifecycle_history_enabled():
            publish_lifecycle_history_shape(
                image_uri=audit_shape.image_uri,
                resource_limits=audit_shape.resource_limits,
                artifact_refs=audit_shape.artifact_refs,
            )
        return create_response

    def _build_create_response(
        self,
        request: CreateSandboxRequest,
        info: pb2.SandboxInfo,
        *,
        sandbox_id: str,
        created_at: datetime,
        expires_at: datetime,
        entrypoint: Optional[list[str]] = None,
    ) -> CreateSandboxResponse:
        return CreateSandboxResponse(
            id=sandbox_id,
            status=SandboxStatus(
                state=map_state(info),
                reason=map_reason(info),
                message=None,
                last_transition_at=None,
            ),
            metadata=request.metadata,
            extensions=request.extensions,
            platform=None,
            expires_at=expires_at,
            created_at=created_at,
            entrypoint=entrypoint if entrypoint is not None else (request.entrypoint or []),
        )

    def get_sandbox(self, sandbox_id: str) -> Sandbox:
        return sandbox_from_cr(self._get_cr(sandbox_id))

    def _get_cr(self, sandbox_id: str) -> dict:
        from opensandbox_server.tenants.context import get_current_tenant, is_admin_context

        namespace = self._resolve_namespace()
        if get_current_tenant() is not None or self._tenant_provider is None:
            return self._cr_reader.get(namespace, sandbox_id)
        namespaces = dict.fromkeys(
            [namespace] + [entry.namespace for entry in self._tenant_provider.list_tenants()]
        )
        admin = is_admin_context()
        for candidate in namespaces:
            try:
                if admin:
                    return self._cr_reader.get(candidate, sandbox_id, ignore_forbidden=True)
                return self._cr_reader.get(candidate, sandbox_id)
            except HTTPException as exc:
                if exc.status_code != 404:
                    raise
        if (
            admin
            and not getattr(self._tenant_provider, "supports_enumeration", True)
        ):
            cr = self._find_cr_cluster_wide(sandbox_id)
            if cr is not None:
                return cr
        raise self._fastpath_http_error(FastPathNotFound("NOT_FOUND", "Sandbox not found."))

    @staticmethod
    def _sandbox_objects_from_crs(crs: list[dict]) -> list[Sandbox]:
        sandboxes: list[Sandbox] = []
        for cr in crs:
            try:
                sandboxes.append(sandbox_from_cr(cr))
            except (KeyError, TypeError, ValueError) as exc:
                cr_name = (
                    ((cr.get("metadata") or {}).get("name") if isinstance(cr, dict) else None)
                    or "<unknown>"
                )
                logger.warning(f"Skipping malformed fast-sandbox CR {cr_name}: {exc}")
        return sandboxes

    def list_sandbox_objects(self) -> list[Sandbox]:
        from opensandbox_server.tenants.context import is_admin_context

        if is_admin_context() and self._tenant_provider is not None:
            if not getattr(self._tenant_provider, "supports_enumeration", True):
                try:
                    return self._sandbox_objects_from_crs(
                        self._cr_reader.list_all_namespaces()
                    )
                except ApiException as exc:
                    if exc.status != 403:
                        raise self._cr_reader._read_error(exc) from exc
                    logger.warning(
                        "Cluster-wide admin fast-sandbox list denied (HTTP 403); falling back to "
                        "known tenant namespaces only."
                    )
            default_namespace = self._resolve_namespace()
            namespaces = dict.fromkeys(
                [default_namespace]
                + [entry.namespace for entry in self._tenant_provider.list_tenants()]
            )
            crs: list[dict] = []
            for ns in namespaces:
                crs.extend(self._cr_reader.list(ns, ignore_forbidden=True))
            return self._sandbox_objects_from_crs(crs)
        return self._sandbox_objects_from_crs(self._cr_reader.list(self._resolve_namespace()))

    def list_sandboxes(self, request: ListSandboxesRequest) -> ListSandboxesResponse:
        return build_list_sandboxes_response(self.list_sandbox_objects(), request)

    async def _rollback_create_intent(
        self, namespace: str, sandbox_id: str, *, expected_uid: str = ""
    ) -> None:
        """Best-effort shielded deletion of an unacknowledged Sandbox create intent."""
        delete_async = getattr(self._fastpath, "delete_sandbox_async", None)
        if inspect.iscoroutinefunction(delete_async):
            fut: asyncio.Future[Any] = asyncio.ensure_future(
                delete_async(namespace, sandbox_id, expected_uid=expected_uid)
            )
        else:
            fut = asyncio.get_running_loop().run_in_executor(
                None,
                copy_context().run,
                partial(
                    self._fastpath.delete_sandbox,
                    namespace,
                    sandbox_id,
                    expected_uid=expected_uid,
                ),
            )
        already_absent = False
        confirm = None
        try:
            await await_shielded(fut)
            confirm = _confirm_cr_delete(expected_uid)
        except FastPathNotFound:
            already_absent = True
        except Exception as exc:
            logger.warning(
                f"fsb create rollback failed: namespace={namespace} sandbox={sandbox_id} error={exc}"
            )
        finally:
            if already_absent and not expected_uid:
                self._cr_reader.track_delete(namespace, sandbox_id)
            else:
                # Cancellation before the create response still needs a live read.
                self._cr_reader.track_external_write(
                    namespace, sandbox_id, expected_uid=expected_uid or None, confirm=confirm
                )

    def delete_sandbox(self, sandbox_id: str) -> None:
        # Runtime observations can disappear before the CR during finalization.
        # Deletion needs durable identity, not a live Fastlet Get observation.
        metadata = self._get_cr(sandbox_id)["metadata"]
        namespace = metadata["namespace"]
        uid = metadata["uid"]
        confirm: Optional[Callable[[dict], bool]] = None
        pre_delete_resource_version: Optional[str] = None
        try:
            self._fastpath.delete_sandbox(
                namespace,
                sandbox_id,
                expected_uid=uid,
            )
            confirm = _confirm_cr_delete(uid)
            pre_delete_resource_version = metadata.get("resourceVersion")
        except FastPathError as exc:
            raise self._fastpath_http_error(exc) from exc
        finally:
            self._cr_reader.track_external_write(
                namespace,
                sandbox_id,
                expected_uid=uid,
                confirm=confirm,
                pre_delete_resource_version=pre_delete_resource_version,
            )

    def pause_sandbox(self, sandbox_id: str) -> None:
        """Persist the pause intent; PAUSING -> PAUSED completes asynchronously."""
        metadata = self._get_cr(sandbox_id)["metadata"]
        namespace = metadata["namespace"]
        confirm: Optional[Callable[[dict], bool]] = None
        try:
            response = self._fastpath.pause_sandbox(
                namespace,
                sandbox_id,
                expected_uid=metadata["uid"],
                request_id=get_request_id() or "",
            )
            confirm = _confirm_cr_pause(response)
        except FastPathError as exc:
            raise self._fastpath_http_error(exc) from exc
        finally:
            self._cr_reader.track_external_write(
                namespace, sandbox_id, expected_uid=metadata["uid"], confirm=confirm
            )

    def resume_sandbox(self, sandbox_id: str) -> None:
        self._resume_sandbox(sandbox_id, None)

    def resume_sandbox_with_timeout(self, sandbox_id: str, timeout: int) -> None:
        self._resume_sandbox(sandbox_id, timeout)

    def _resume_sandbox(self, sandbox_id: str, timeout: int | None) -> None:
        """Persist the resume intent; fast-sandbox restores the checkpoint
        (possibly on another Fastlet) and routes must be re-resolved."""
        metadata = self._get_cr(sandbox_id)["metadata"]
        namespace = metadata["namespace"]
        deadline = None
        if timeout is not None:
            # Round up to whole seconds so a one-second lifetime stays in the future.
            deadline = math.ceil(time.time()) + timeout
            if deadline > 253_402_300_799:  # Last representable RFC 3339 second.
                raise HTTPException(
                    status_code=400,
                    detail={"code": SandboxErrorCodes.INVALID_PARAMETER, "message": "Resume timeout is too large."},
                )
        confirm: Optional[Callable[[dict], bool]] = None
        try:
            response = self._fastpath.resume_sandbox(
                namespace,
                sandbox_id,
                expires_at_unix_seconds=deadline,
                expected_uid=metadata["uid"],
                request_id=get_request_id() or "",
            )
            confirm = _confirm_cr_resume(
                metadata["uid"], getattr(response, "generation", 0)
            )
        except FastPathError as exc:
            raise self._fastpath_http_error(exc) from exc
        else:
            # The idle clock restarts from the resume transition (OSEP-0024):
            # a stale key or aged tombstone must not cause an immediate pause.
            self._record_activity(sandbox_id)
        finally:
            self._cr_reader.track_external_write(
                namespace, sandbox_id, expected_uid=metadata["uid"], confirm=confirm
            )

    def renew_expiration(
        self,
        sandbox_id: str,
        request: RenewSandboxExpirationRequest,
        *,
        extend_only: bool = False,
    ) -> RenewSandboxExpirationResponse:
        """Persist the absolute expiry on the Sandbox CRD."""
        if extend_only:
            raise NotImplementedError("Fast Sandbox does not support renew-on-access")
        namespace, prefetched = self._resolve_sandbox_for_lookup(sandbox_id)
        normalized = ensure_future_expiration(request.expires_at)
        # The CRD stores whole seconds; report that value, as create does.
        expires_at_unix_seconds = int(normalized.timestamp())
        confirm: Optional[Callable[[dict], bool]] = None
        uid = None
        try:
            current = (
                prefetched
                if prefetched is not None
                else self._fastpath.get_sandbox(namespace, sandbox_id)
            )
            uid = current.sandbox.identity.uid
            response = self._fastpath.update_expiration(
                namespace,
                sandbox_id,
                expires_at_unix_seconds,
                expected_uid=uid,
                expected_generation=current.generation,
            )
            confirm = _confirm_cr_generation(
                uid,
                getattr(response, "committed_generation", 0),
            )
        except FastPathError as exc:
            raise self._fastpath_http_error(exc) from exc
        finally:
            self._cr_reader.track_external_write(
                namespace, sandbox_id, expected_uid=uid, confirm=confirm
            )
        return RenewSandboxExpirationResponse(
            expires_at=datetime.fromtimestamp(expires_at_unix_seconds, tz=timezone.utc)
        )

    def patch_sandbox_metadata(
        self,
        sandbox_id: str,
        patch: PatchSandboxMetadataRequest,
    ) -> Sandbox:
        current = self._get_cr(sandbox_id)
        if not patch:
            return sandbox_from_cr(current)
        self._validate_metadata_patch(patch)
        upsert = {key: value for key, value in patch.items() if value is not None}
        try:
            for key in upsert:
                validate_metadata_key(key)
        except UnsupportedFieldError as exc:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_METADATA_LABEL,
                    "message": exc.reason,
                },
            ) from exc
        metadata = current["metadata"]
        namespace = metadata["namespace"]
        try:
            self._fastpath.update_metadata(
                namespace,
                sandbox_id,
                upsert=upsert,
                delete_keys=[key for key, value in patch.items() if value is None],
                expected_uid=metadata["uid"],
                expected_generation=metadata["generation"],
            )
        except FastPathError as exc:
            raise self._fastpath_http_error(exc) from exc
        finally:
            self._cr_reader.track_external_write(
                namespace, sandbox_id, expected_uid=metadata["uid"]
            )
        return sandbox_from_cr(self._cr_reader.get(namespace, sandbox_id))

    # -- diagnostics -------------------------------------------------------

    def get_sandbox_diagnostic_context(self, sandbox_id: str) -> DiagnosticContext:
        sandbox = self.get_sandbox(sandbox_id)
        return DiagnosticContext(
            sandbox_id=sandbox_id,
            state=sandbox.status.state,
            backend_type="fast-sandbox",
            backend_identifiers={},
        )

    def get_sandbox_log_diagnostics(self, sandbox_id: str, scope: str) -> DiagnosticResult:
        raise self._unsupported("sandbox logs", status.HTTP_501_NOT_IMPLEMENTED)

    def get_sandbox_event_diagnostics(self, sandbox_id: str, scope: str) -> DiagnosticResult:
        normalized_scope = scope.strip().lower()
        if normalized_scope not in _SUPPORTED_EVENT_SCOPES:
            raise unsupported_scope_error("events", scope, _SUPPORTED_EVENT_SCOPES)
        result = self._lifecycle_diagnostics(sandbox_id, "events", normalized_scope)
        if normalized_scope == "all":
            return DiagnosticResult(
                sandbox_id=result.sandbox_id,
                kind=result.kind,
                scope=result.scope,
                content=result.content,
                truncated=result.truncated,
                warnings=("The current backend only contributes runtime events to the all scope.",),
            )
        return result

    def get_sandbox_logs(
        self,
        sandbox_id: str,
        tail: int = 100,
    ) -> str:
        # FastPath diagnostics carry lifecycle events only; process output
        # flows through execd, which has no sandbox-log endpoint.
        raise self._unsupported("sandbox logs", status.HTTP_501_NOT_IMPLEMENTED)

    def get_sandbox_events(self, sandbox_id: str, limit: int = 50) -> str:
        return self._lifecycle_diagnostics(sandbox_id, "events", "events", limit).content

    def _lifecycle_diagnostics(
        self, sandbox_id: str, kind: str, scope: str, limit: int = 50
    ) -> DiagnosticResult:
        namespace = self._resolve_namespace_for_lookup(sandbox_id)
        try:
            response = self._fastpath.get_sandbox_diagnostics(namespace, sandbox_id, limit)
        except FastPathError as exc:
            raise self._fastpath_http_error(exc) from exc
        lines = [
            f"[{event.timestamp_unix_nano}] {event.level} {event.source}/{event.phase}: {event.message}"
            for event in response.events
        ]
        content = json.dumps(
            {
                "sandbox_id": sandbox_id,
                "runtime_state": _enum_name(pb2.RuntimeState, response.sandbox.runtime.state),
                "data_plane_state": _enum_name(
                    pb2.DataPlaneState, response.sandbox.data_plane.state
                ),
                "assignment_state": response.assignment_state,
                "events": lines,
            },
            indent=2,
        )
        return DiagnosticResult(
            sandbox_id=sandbox_id,
            kind=kind,  # type: ignore[arg-type]
            scope=scope,
            content=content,
        )

    # -- credential vault (relay; OSEP-0022) -------------------------------

    def create_credential_vault(self, sandbox_id: str, request) -> dict:
        """Relay POST create-only; the relay response is the sync ack."""
        return vault_relay.relay_create(self, sandbox_id, request)

    def get_credential_vault(self, sandbox_id: str) -> dict:
        """Sanitized vault state — values never leave the server."""
        return vault_relay.relay_get(self, sandbox_id)

    def patch_credential_vault(self, sandbox_id: str, request) -> dict:
        """Server-side merge commit: relay GET → merge → relay PUT."""
        return vault_relay.relay_patch(self, sandbox_id, request)

    def delete_credential_vault(self, sandbox_id: str) -> None:
        """Relay DELETE; the policy is kept."""
        vault_relay.relay_delete(self, sandbox_id)

    def list_credential_vault_credentials(self, sandbox_id: str) -> dict:
        return vault_relay.relay_list_credentials(self, sandbox_id)

    def get_credential_vault_credential(self, sandbox_id: str, name: str) -> dict:
        return vault_relay.relay_get_credential(self, sandbox_id, name)

    def list_credential_vault_bindings(self, sandbox_id: str) -> dict:
        return vault_relay.relay_list_bindings(self, sandbox_id)

    def get_credential_vault_binding(self, sandbox_id: str, name: str) -> dict:
        return vault_relay.relay_get_binding(self, sandbox_id, name)

    # -- endpoints ---------------------------------------------------------

    def get_network_policy(self, sandbox_id: str) -> dict:
        """Read recorded user policy; egress applies operator overlays separately."""
        return policy_relay.relay_get(self, sandbox_id)

    def patch_network_policy(self, sandbox_id: str, rules: list[NetworkRule]) -> dict:
        """Merge rules into the recorded policy (sidecar PATCH semantics)."""
        self._reject_network_policy_with_upstream_proxy()
        return policy_relay.relay_patch(self, sandbox_id, rules)

    def delete_network_policy_rules(self, sandbox_id: str, targets: list[str]) -> dict:
        """Remove rules by target from the recorded policy (idempotent)."""
        return policy_relay.relay_delete_rules(self, sandbox_id, targets)

    def get_endpoint(
        self,
        sandbox_id: str,
        port: int,
        resolve_internal: bool = False,
        expires: Optional[int] = None,
        use_proxy_host: bool = False,
    ) -> Endpoint:
        namespace = self._resolve_namespace()
        endpoint = build_endpoint(
            self._app_config.ingress, namespace, sandbox_id, port, expires
        )
        cr = self._cr_reader.get(namespace, sandbox_id)
        return self._attach_endpoint_headers(endpoint, cr, namespace, sandbox_id, port, expires)

    def get_cached_endpoint(
        self, sandbox_id: str, port: int, expires: Optional[int] = None
    ) -> Optional[Endpoint]:
        """``get_endpoint`` without the API server, or None when it takes a read from there.

        Callers can invoke it directly on an asyncio event loop: apart from memory, it only
        reads the local file with the signing keys when that is due for a reload.
        ``resolve_internal`` and ``use_proxy_host`` are left out because ``get_endpoint``
        ignores them.
        """
        namespace = self._resolve_namespace()
        cr = self._cr_reader.get_cached(namespace, sandbox_id)
        if cr is None:
            return None
        endpoint = build_endpoint(
            self._app_config.ingress, namespace, sandbox_id, port, expires
        )
        return self._attach_endpoint_headers(endpoint, cr, namespace, sandbox_id, port, expires)

    def _attach_endpoint_headers(
        self,
        endpoint: Endpoint,
        cr: dict,
        namespace: str,
        sandbox_id: str,
        port: int,
        expires: Optional[int],
    ) -> Endpoint:
        if expires is None:
            self._attach_secure_access_header(endpoint, cr, namespace, sandbox_id)
        if port == DEFAULT_EXECD_PORT:
            self._attach_execd_access_header(endpoint, cr)
        return endpoint

    def _attach_secure_access_header(
        self,
        endpoint: Endpoint,
        cr: dict,
        namespace: str,
        sandbox_id: str,
    ) -> None:
        annotations = (cr.get("metadata") or {}).get("annotations") or {}
        raw_annotation = annotations.get(SANDBOX_SECURE_ACCESS_ANNOTATION_KEY)
        if not isinstance(raw_annotation, str) or not raw_annotation.strip():
            return
        ingress = self._app_config.ingress
        signing = ingress.secure_access if ingress is not None else None
        sandbox_uid = (cr.get("metadata") or {}).get("uid")
        if signing is None or not isinstance(sandbox_uid, str) or not sandbox_uid:
            raise HTTPException(
                status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                detail={
                    "code": SandboxErrorCodes.FSB_API_ERROR,
                    "message": "Cannot resolve secure access credentials for this fast-sandbox.",
                },
            )
        try:
            key_id = parse_secure_access_annotation(raw_annotation)
            token = derive_static_secure_access_token(
                signing, key_id, namespace, sandbox_id, sandbox_uid
            )
        except ValueError as exc:
            raise HTTPException(
                status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                detail={
                    "code": SandboxErrorCodes.FSB_API_ERROR,
                    "message": "Cannot resolve secure access credentials for this fast-sandbox.",
                },
            ) from exc
        endpoint.headers = merge_endpoint_headers(
            endpoint.headers, build_secure_access_headers(token)
        )

    def _attach_execd_access_header(self, endpoint: Endpoint, cr: dict) -> None:
        spec = cr.get("spec") or {}
        for action in spec.get("actionBindings") or []:
            if action.get("handler") != "runtime-init":
                continue
            try:
                payload = json.loads(action["input"])
                if not isinstance(payload, dict):
                    raise ValueError("Runtime init input must be an object")
                if "accessTokenVerifier" not in payload and "accessTokenHash" not in payload:
                    return
                verifier = payload.get("accessTokenVerifier")
                if not isinstance(verifier, str) or not verifier.startswith("sha256:"):
                    raise ValueError("Missing execd token verifier")
                if payload.get("accessTokenHash") != "sha256:" + verifier.rsplit(":", 1)[-1]:
                    raise ValueError("Inconsistent execd token verifier")
                if self._execd_token_manager is None:
                    raise ValueError("Execd signing keys are not configured")
                token = self._execd_token_manager.resolve_raw_token(verifier)
            except (ValueError, KeyError, TypeError) as exc:
                raise HTTPException(
                    status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                    detail={
                        "code": SandboxErrorCodes.FSB_API_ERROR,
                        "message": "Cannot resolve execd credentials from the sandbox runtime-init binding.",
                    },
                ) from exc
            endpoint.headers = merge_endpoint_headers(
                endpoint.headers, build_execd_auth_headers(token)
            )
            return

        # Ordinary image creates inject EXECD_ACCESS_TOKEN directly in spec.envs.
        env_value = _extract_fsb_env(spec.get("envs"), EXECD_ACCESS_TOKEN_ENV)
        if not env_value:
            return
        try:
            if env_value.strip().startswith("sha256:"):
                if self._execd_token_manager is None:
                    raise ValueError("Execd signing keys are not configured")
                token = self._execd_token_manager.resolve_raw_token(env_value)
            else:
                token = env_value
        except ValueError as exc:
            raise HTTPException(
                status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                detail={
                    "code": SandboxErrorCodes.FSB_API_ERROR,
                    "message": "Cannot resolve execd credentials from the sandbox environment.",
                },
            ) from exc
        endpoint.headers = merge_endpoint_headers(
            endpoint.headers, build_execd_auth_headers(token)
        )

    # -- ExtensionService --------------------------------------------------

    def get_access_renew_extend_seconds(self, sandbox_id: str) -> Optional[int]:
        return None

    # -- helpers -----------------------------------------------------------

    def _reject_network_policy_with_upstream_proxy(self) -> None:
        """The shared-Fastlet egress cannot chain through an upstream proxy, so
        networkPolicy create/patch is refused while it is configured.
        Deleting rules stays available so operators can still tear down a
        policy on existing sandboxes."""
        egress = self._app_config.egress
        if egress is None or egress.upstream_proxy is None:
            return
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    "networkPolicy is not supported for fast sandboxes while "
                    "egress.upstream_proxy is configured: the shared-Fastlet "
                    "egress cannot chain through the upstream proxy"
                ),
            },
        )

    def _unsupported(
        self, feature: str, status_code: int = status.HTTP_400_BAD_REQUEST
    ) -> HTTPException:
        return HTTPException(
            status_code=status_code,
            detail={
                "code": SandboxErrorCodes.FSB_UNSUPPORTED,
                "message": f"{feature} is not supported on fsb.",
            },
        )

    def _fastpath_http_error(self, exc: FastPathError) -> HTTPException:
        """Map a typed FastPath error to the public HTTP contract."""
        if exc.error_domain == ERROR_DOMAIN_FASTPATH:
            if exc.error_reason == REASON_VOLUME_IN_USE:
                return HTTPException(
                    status_code=status.HTTP_409_CONFLICT,
                    detail={
                        "code": SandboxErrorCodes.VOLUME_IN_USE,
                        "message": exc.message or "Volume is currently in use.",
                    },
                )
            if exc.error_reason == REASON_VOLUME_CAPACITY_MISMATCH:
                return HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.VOLUME_CAPACITY_MISMATCH,
                        "message": exc.message or "Volume capacity mismatch.",
                    },
                )
            if exc.error_reason == REASON_VOLUME_NOT_FOUND:
                return HTTPException(
                    status_code=status.HTTP_404_NOT_FOUND,
                    detail={
                        "code": SandboxErrorCodes.PVC_VOLUME_NOT_FOUND,
                        "message": exc.message or "Volume not found.",
                    },
                )
        if isinstance(
            exc,
            (
                FastPathResourceExhausted,
                FastPathFailedPrecondition,
                FastPathInvalidArgument,
            ),
        ) and _is_volume_boot_incompatible_error(exc.message):
            message = (
                "Template was built without VirtIO-PCI support "
                "(sandbox.fast.io/pci-enabled=true); rebuild the template with "
                "kubernetes.template_pci_enabled=true to attach persistent volumes."
                if "virtio-pci" in exc.message.lower()
                else exc.message
            )
            return HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.FSB_UNSUPPORTED,
                    "message": message,
                },
            )
        if isinstance(exc, FastPathResourceExhausted):
            # Upstream may classify runtime admission/create failures (e.g.
            # Firecracker snapshot/KVM errors) as RESOURCE_EXHAUSTED; keep the
            # underlying message visible so it is not mistaken for pool
            # exhaustion (see opensandbox-group/OpenSandbox#2000).
            logger.warning(
                "FastPath resource exhausted: code=%s message=%s", exc.code, exc.message
            )
            return HTTPException(
                status_code=status.HTTP_429_TOO_MANY_REQUESTS,
                headers={"Retry-After": "1"},
                detail={
                    "code": SandboxErrorCodes.FSB_API_ERROR,
                    "message": exc.message,
                    "cause": "FastPath pool capacity is temporarily unavailable.",
                },
            )
        if isinstance(exc, FastPathNotFound):
            return HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail={
                    "code": SandboxErrorCodes.FSB_SANDBOX_NOT_FOUND,
                    "message": "Sandbox not found.",
                },
            )
        if isinstance(exc, FastPathInvalidArgument):
            return HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": exc.message,
                },
            )
        if isinstance(exc, FastPathFailedPrecondition):
            return HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={
                    "code": SandboxErrorCodes.FSB_API_ERROR,
                    "message": exc.message,
                },
            )
        if isinstance(exc, FastPathConflict):
            return HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={
                    "code": SandboxErrorCodes.FSB_API_ERROR,
                    "message": exc.message,
                },
            )
        if isinstance(exc, FastPathUnavailable):
            logger.warning(
                "FastPath backend unavailable: code=%s message=%s", exc.code, exc.message
            )
            detail: dict[str, str] = {
                "code": SandboxErrorCodes.FSB_API_ERROR,
                "message": "FastPath backend unavailable.",
            }
            if exc.expose_message and exc.message:
                detail["message"] = exc.message
                detail["cause"] = "FastPath backend unavailable."
            return HTTPException(
                status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                detail=detail,
            )
        return HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail={
                "code": SandboxErrorCodes.FSB_API_ERROR,
                "message": exc.message,
            },
        )


_VOLUME_BOOT_INCOMPATIBLE_MARKERS = (
    "volume attachments require a virtio-pci enabled template",
    "volume attachments are not supported on full snapshot restore",
)


def _is_volume_boot_incompatible_error(message: str) -> bool:
    """Detect Fastlet ValidateVolumeBoot ErrIncompatibleArtifact rejections."""
    lowered = (message or "").lower()
    return any(marker in lowered for marker in _VOLUME_BOOT_INCOMPATIBLE_MARKERS)


def _extract_fsb_env(envs: Any, name: str) -> Optional[str]:
    if not isinstance(envs, list):
        return None
    for item in envs:
        if isinstance(item, dict) and item.get("name") == name:
            value = item.get("value")
            return value if isinstance(value, str) and value else None
    return None


def _enum_name(enum_type, value: int) -> str:
    """Return a stable diagnostic value across FastPath enum version skew."""
    try:
        return enum_type.Name(value)
    except ValueError:
        return str(value)


__all__ = ["FastSandboxService"]
