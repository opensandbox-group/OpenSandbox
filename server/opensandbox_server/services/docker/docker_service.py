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

import asyncio
import inspect
import json
import logging
import os
import time
from _thread import LockType
from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
from threading import TIMEOUT_MAX, Lock, Thread, Timer
from typing import Any, Dict, Optional
from weakref import WeakValueDictionary

import docker
from docker.errors import APIError, DockerException, NotFound as DockerNotFound
from fastapi import HTTPException, status

from opensandbox_server.extensions import (
    ACCESS_RENEW_EXTEND_SECONDS_METADATA_KEY,
    BOOTSTRAP_EXECD_ISOLATION_KEY,
    ISOLATION_UPPER_MOUNT_PATH,
    extract_extensions_from_mapping,
)
from opensandbox_server.api.schema import (
    CreateSandboxRequest,
    CreateSandboxResponse,
    ImageSpec,
    ListSandboxesRequest,
    ListSandboxesResponse,
    PatchSandboxMetadataRequest,
    RenewSandboxExpirationRequest,
    RenewSandboxExpirationResponse,
    Sandbox,
    SandboxLifecycle,
    SandboxStatus,
    PlatformSpec,
)
from opensandbox_server.config import AppConfig, get_config
from opensandbox_server.services.docker.docker_diagnostics import (
    DockerDiagnosticsMixin,
    _container_lifecycle_state,
)
from opensandbox_server.services.docker.runtime import (
    DockerRuntimeMixin,
)
from opensandbox_server.services.docker.volumes import DockerVolumesMixin
from opensandbox_server.services.docker.networking import (
    EGRESS_SIDECAR_LABEL,
    HOST_NETWORK_MODE,
    DockerNetworkingMixin,
)
from opensandbox_server.services.docker.container_ops import DockerContainerOpsMixin
from opensandbox_server.services.docker.metadata import (
    DockerMetadataStore,
    UnreadableLifecycleConfig,
)
from opensandbox_server.services.docker.port_allocator import (
    MAX_PORT_PUBLISH_ATTEMPTS,
    allocate_port_bindings,
    is_port_publish_error,
    normalize_port_bindings,
    release_port_bindings,
)
from opensandbox_server.services.windows_common import (
    inject_windows_resource_limits_env,
    inject_windows_user_ports,
    is_windows_platform,
    validate_windows_resource_limits,
)
from opensandbox_server.services.docker.windows_profile import (
    apply_windows_runtime_host_config_defaults,
    validate_windows_runtime_prerequisites,
)
from opensandbox_server.services.extension_service import ExtensionService
from opensandbox_server.services.constants import (
    DEFAULT_EXECD_PORT,
    EGRESS_SIGNING_JWK_ANNOTATION,
    EXECD_ACCESS_TOKEN_ENV,
    OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE,
    OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT,
    OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER,
    OPENSANDBOX_RUNTIME_MOUNT_PATH,
    SANDBOX_CREATED_AT_LABEL,
    SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY,
    SANDBOX_EMBEDDING_PROXY_PORT_LABEL,
    SANDBOX_EXPIRES_AT_LABEL,
    SANDBOX_HTTP_PORT_LABEL,
    SANDBOX_ID_LABEL,
    SANDBOX_MANAGED_VOLUMES_LABEL,
    SANDBOX_MANUAL_CLEANUP_LABEL,
    SANDBOX_OSSFS_MOUNTS_LABEL,
    SANDBOX_SNAPSHOT_ID_LABEL,
    SandboxErrorCodes,
)
from opensandbox_server.services.egress_signing import (
    DOCKER_SIGNING_SCOPE,
    parse_recorded_jwk,
)
from opensandbox_server.services.endpoint_auth import (
    generate_egress_token,
)
from opensandbox_server.services.helpers import (
    _is_truthy,
    await_shielded,
    build_list_sandboxes_response,
    is_egress_forward_mode,
    matches_filter,
    parse_timestamp,
    split_egress_env,
    validate_scan_docker_host_config,
    validate_upstream_proxy_request,
)
from opensandbox_server.services.lifecycle_hooks import (
    DEFAULT_HOOK_TIMEOUT_SECONDS,
    HookFailure,
    run_transition_hook,
    startup_wait_budget,
    wait_for_lifecycle_startup,
)
from opensandbox_server.services.docker.ossfs_mixin import OSSFSMixin
from opensandbox_server.services.sandbox_service import SandboxService
from opensandbox_server.services.runtime_resolver import SecureRuntimeResolver
from opensandbox_server.services.snapshot_restore import resolve_sandbox_image_from_request
from opensandbox_server.services.validators import (
    calculate_expiration_or_raise,
    ensure_entrypoint,
    ensure_future_expiration,
    ensure_metadata_labels,
    ensure_platform_valid,
    ensure_timeout_within_limit,
)
logger = logging.getLogger(__name__)

class _TransitionHookAborted(Exception):
    """A transition hook failed under ``failurePolicy: Abort``."""

    def __init__(self, event: str, failure: HookFailure) -> None:
        super().__init__(f"lifecycle.{event} hook {failure.reason}: {failure.detail}")
        self.event = event
        self.failure = failure


class DockerSandboxService(DockerDiagnosticsMixin, DockerRuntimeMixin, DockerVolumesMixin, DockerNetworkingMixin, DockerContainerOpsMixin, OSSFSMixin, SandboxService, ExtensionService):
    def __init__(self, config: Optional[AppConfig] = None):
        """
        Initializes Docker service from environment variables.

        Note: Connection is not verified at initialization time.
        Connection errors will be raised when Docker operations are performed.
        """
        self.app_config = config or get_config()
        runtime_config = self.app_config.runtime
        if runtime_config.type != "docker":
            raise ValueError("DockerSandboxService requires runtime.type = 'docker'.")

        self.execd_image = runtime_config.execd_image
        self.network_mode = (self.app_config.docker.network_mode or HOST_NETWORK_MODE).lower()
        self._execd_archive_cache: Dict[str, bytes] = {}
        self._bootstrap_script_cache: Dict[str, bytes] = {}
        self._bwrap_archive_cache: Dict[str, Optional[bytes]] = {}
        self._session_gate_archive_cache: Dict[str, Optional[bytes]] = {}
        self._launcher_archive_cache: Dict[str, Optional[bytes]] = {}
        self._windows_profile_cache: Dict[str, bytes] = {}
        self._daemon_platform: Optional[PlatformSpec] = None
        self._metadata_store = DockerMetadataStore()
        self._api_timeout = self._resolve_api_timeout()
        try:
            client_kwargs = {}
            try:
                signature = inspect.signature(docker.from_env)
                if "timeout" in signature.parameters:
                    client_kwargs["timeout"] = self._api_timeout
            except (ValueError, TypeError):
                logger.debug(
                    "Unable to introspect docker.from_env signature; using default parameters."
                )
            self.docker_client = docker.from_env(**client_kwargs)
            if not client_kwargs:
                try:
                    self.docker_client.api.timeout = self._api_timeout
                except AttributeError:
                    logger.debug("Docker client API does not expose timeout attribute.")
            logger.info("Docker service initialized from environment")
        except Exception as e:  # noqa: BLE001
            # Common failure mode on macOS/dev machines: Docker daemon not running or socket path wrong.
            hint = ""
            msg = str(e)
            if isinstance(e, FileNotFoundError) or "No such file or directory" in msg:
                docker_host = os.environ.get("DOCKER_HOST", "")
                hint = (
                    " Docker daemon seems unavailable (unix socket not found). "
                    "Make sure Docker Desktop (or Colima/Rancher Desktop) is running. "
                    "If you use Colima on macOS, you may need to set "
                    "DOCKER_HOST=unix://${HOME}/.colima/default/docker.sock before starting the server. "
                    f"(current DOCKER_HOST='{docker_host}')"
                )
            raise HTTPException(
                status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                detail={
                    "code": SandboxErrorCodes.DOCKER_INITIALIZATION_ERROR,
                    "message": f"Failed to initialize Docker service: {str(e)}.{hint}",
                },
            )
        self._expiration_lock = Lock()
        self._closed = False
        self._lifecycle_locks_guard = Lock()
        self._lifecycle_locks: WeakValueDictionary[str, LockType] = WeakValueDictionary()
        self._execd_archive_lock = Lock()
        self._sandbox_expirations: Dict[str, datetime] = {}
        self._expiration_timers: Dict[str, Timer] = {}
        # OSSFS references owned by a pending expiration retry whose lookup failed.
        self._expiration_fallback_mount_keys: Dict[str, list[str]] = {}
        self._ossfs_mount_lock = Lock()
        self._ossfs_mount_ref_counts: Dict[str, int] = {}
        self._ossfs_mount_fingerprints: Dict[str, str] = {}
        self._ossfs_path_locks: WeakValueDictionary[str, LockType] = WeakValueDictionary()
        self._jwks_invalidator: Optional[Any] = None
        try:
            self.resolver = SecureRuntimeResolver(self.app_config)
            self.docker_runtime = self.resolver.get_docker_runtime()
            self._restore_existing_sandboxes()
        except BaseException:
            self.close()
            raise

    def close(self) -> None:
        with self._expiration_lock:
            self._closed = True
            timers = list(self._expiration_timers.values())
            self._expiration_timers.clear()
            self._sandbox_expirations.clear()
        for timer in timers:
            timer.cancel()
        close_fn = getattr(self.docker_client, "close", None)
        if callable(close_fn):
            try:
                close_fn()
            except Exception as exc:  # noqa: BLE001
                logger.debug(f"Failed to close Docker client: {exc}")

    def _resolve_api_timeout(self) -> int:
        """Docker API timeout in seconds: [docker].api_timeout if set, else default 180."""
        cfg = self.app_config.docker.api_timeout
        if cfg is not None and cfg >= 1:
            return cfg
        return 180

    @contextmanager
    def _sandbox_lifecycle_lock(self, sandbox_id: str):
        # Order runtime mutations and transition records within this service
        # instance only, not across service instances or processes. Keep this
        # separate from the metadata store's non-reentrant file-write lock.
        with self._lifecycle_locks_guard:
            lock = self._lifecycle_locks.get(sandbox_id)
            if lock is None:
                lock = Lock()
                self._lifecycle_locks[sandbox_id] = lock
        # Active and waiting calls retain the lock; idle entries disappear.
        with lock:
            yield

    def _persist_transition(self, sandbox_id: str, state: str) -> None:
        try:
            self._metadata_store.set_transition(sandbox_id, state, datetime.now(timezone.utc))
        except OSError as exc:
            logger.warning(f"Failed to persist {state} transition for sandbox {sandbox_id}: {exc}")

    def _persist_lifecycle(self, sandbox_id: str, lifecycle: Optional[SandboxLifecycle]) -> None:
        """Keep the lifecycle config the server reads back to trigger transition hooks.

        Container labels are immutable, so it lives in the metadata store (OSEP-0020 R8).
        Only transition hooks need it: a failed write fails the create, because a hook
        that is not persisted would silently never run.
        """
        if lifecycle is None or not lifecycle.has_transition_hooks:
            return
        try:
            self._metadata_store.set_lifecycle(sandbox_id, lifecycle)
        except OSError as exc:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.INTERNAL_ERROR,
                    "message": f"Failed to persist lifecycle config: {exc}",
                },
            ) from exc

    @contextmanager
    def _docker_operation(self, action: str, sandbox_id: Optional[str] = None):
        op_id = sandbox_id or "shared"
        start = time.perf_counter()
        try:
            yield
        except Exception as exc:
            elapsed_ms = (time.perf_counter() - start) * 1000
            logger.warning(
                f"sandbox={op_id} | action={action} | duration={elapsed_ms:.2f} | error={exc}"
            )
            raise
        else:
            elapsed_ms = (time.perf_counter() - start) * 1000
            logger.info(
                f"sandbox={op_id} | action={action} | duration={elapsed_ms:.2f}"
            )

    def _get_container_by_sandbox_id(self, sandbox_id: str):
        label_selector = f"{SANDBOX_ID_LABEL}={sandbox_id}"
        try:
            try:
                container = self.docker_client.containers.get(f"sandbox-{sandbox_id}")
            except DockerNotFound:
                container = None

            if container is not None:
                labels = container.attrs.get("Config", {}).get("Labels") or {}
                if labels.get(SANDBOX_ID_LABEL) == sandbox_id:
                    return container

            # Preserve lookup for managed containers with a nonstandard name.
            containers = self.docker_client.containers.list(
                all=True, filters={"label": label_selector}
            )
        except DockerNotFound as exc:
            # Container disappeared between list-summary and inspect; treat as
            # not found rather than surfacing a 500.
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail={
                    "code": SandboxErrorCodes.SANDBOX_NOT_FOUND,
                    "message": f"Sandbox {sandbox_id} not found.",
                },
            ) from exc
        except DockerException as exc:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.CONTAINER_QUERY_FAILED,
                    "message": f"Failed to query sandbox containers: {str(exc)}",
                },
            ) from exc

        if not containers:
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail={
                    "code": SandboxErrorCodes.SANDBOX_NOT_FOUND,
                    "message": f"Sandbox {sandbox_id} not found.",
                },
            )

        return containers[0]

    def _get_egress_sidecars(self, sandbox_id: str) -> list[Any]:
        return self.docker_client.containers.list(
            all=True, filters={"label": f"{EGRESS_SIDECAR_LABEL}={sandbox_id}"}
        )

    def _schedule_expiration(
        self,
        sandbox_id: str,
        expires_at: datetime,
        *,
        update_expiration: bool = True,
        persist: bool = False,
        **expire_kwargs,
    ) -> None:
        """Replace a timer while the caller holds this sandbox's lifecycle lock."""
        with self._expiration_lock:
            if self._closed:
                return
        delay = max(0.0, (expires_at - datetime.now(timezone.utc)).total_seconds())
        interval = min(delay, TIMEOUT_MAX)

        def expire_if_current() -> None:
            # cancel() cannot stop a callback already waiting for the lifecycle lock.
            with self._sandbox_lifecycle_lock(sandbox_id):
                with self._expiration_lock:
                    if self._closed or self._expiration_timers.get(sandbox_id) is not timer:
                        return
                    # Ownership of cached references moves to this callback.
                    self._expiration_fallback_mount_keys.pop(sandbox_id, None)
                # A capped wait can end before expiry even when Docker is unavailable.
                if interval < delay and expires_at > datetime.now(timezone.utc):
                    self._schedule_expiration(
                        sandbox_id, expires_at, update_expiration=False, **expire_kwargs
                    )
                    return
                self._expire_sandbox_locked(sandbox_id, **expire_kwargs)

        timer = Timer(interval, expire_if_current)
        timer.daemon = True
        timer.start()
        if persist:
            try:
                self._metadata_store.set_expiration(sandbox_id, expires_at)
            except BaseException:
                timer.cancel()
                raise

        with self._expiration_lock:
            if self._closed:
                timer.cancel()
                return
            existing = self._expiration_timers.pop(sandbox_id, None)
            if existing:
                existing.cancel()
            if update_expiration:
                self._sandbox_expirations[sandbox_id] = expires_at
            self._expiration_timers[sandbox_id] = timer
            fallback_mount_keys = expire_kwargs.get("fallback_mount_keys")
            if fallback_mount_keys:
                self._expiration_fallback_mount_keys[sandbox_id] = list(fallback_mount_keys)
            else:
                self._expiration_fallback_mount_keys.pop(sandbox_id, None)

    def _remove_expiration_tracking(self, sandbox_id: str) -> None:
        with self._expiration_lock:
            timer = self._expiration_timers.pop(sandbox_id, None)
            if timer:
                timer.cancel()
            self._sandbox_expirations.pop(sandbox_id, None)

    @staticmethod
    def _has_manual_cleanup(labels: Dict[str, str]) -> bool:
        return labels.get(SANDBOX_MANUAL_CLEANUP_LABEL, "").lower() == "true"

    def _get_tracked_expiration(
        self,
        sandbox_id: str,
        labels: Dict[str, str],
    ) -> Optional[datetime]:
        with self._expiration_lock:
            tracked = self._sandbox_expirations.get(sandbox_id)
        if tracked:
            return tracked
        persisted = self._metadata_store.get_expiration(sandbox_id)
        if persisted:
            return parse_timestamp(persisted)
        label_value = labels.get(SANDBOX_EXPIRES_AT_LABEL)
        if label_value:
            return parse_timestamp(label_value)
        return None

    def _expire_sandbox(
        self,
        sandbox_id: str,
        fallback_mount_keys: Optional[list[str]] = None,
    ) -> None:
        """Timer callback to terminate expired sandboxes."""
        with self._sandbox_lifecycle_lock(sandbox_id):
            self._expire_sandbox_locked(sandbox_id, fallback_mount_keys)

    def _expire_sandbox_locked(
        self,
        sandbox_id: str,
        fallback_mount_keys: Optional[list[str]] = None,
    ) -> None:
        mount_keys: list[str] = []
        try:
            container = self._get_container_by_sandbox_id(sandbox_id)
        except HTTPException as exc:
            if exc.status_code == status.HTTP_404_NOT_FOUND:
                self._cleanup_egress_sidecar(sandbox_id)
                if self._jwks_invalidator is not None:
                    self._jwks_invalidator(sandbox_id)
                self._remove_expiration_tracking(sandbox_id)
                self._cleanup_windows_oem_volume(sandbox_id, None)
                if fallback_mount_keys:
                    self._release_ossfs_mounts(fallback_mount_keys)
                self._metadata_store.delete(sandbox_id)
            else:
                with self._expiration_lock:
                    current_expires = self._sandbox_expirations.get(sandbox_id)
                now = datetime.now(timezone.utc)
                if current_expires and current_expires > now:
                    logger.info(
                        f"Sandbox {sandbox_id} expiration was renewed; skipping retry."
                    )
                else:
                    logger.warning(
                        f"Failed to fetch sandbox {sandbox_id} for expiration: {exc.detail} — "
                        "scheduling retry in 30s"
                    )
                    retry_at = now + timedelta(seconds=30)
                    self._schedule_expiration(
                        sandbox_id,
                        retry_at,
                        update_expiration=False,
                        fallback_mount_keys=fallback_mount_keys,
                    )
            return

        labels = container.attrs.get("Config", {}).get("Labels") or {}
        current_expires = self._get_tracked_expiration(sandbox_id, labels)
        if current_expires and current_expires > datetime.now(timezone.utc):
            self._schedule_expiration(sandbox_id, current_expires, update_expiration=False)
            logger.info(
                f"Sandbox {sandbox_id} was renewed "
                f"(expires {current_expires}); aborting expiration."
            )
            return

        mount_keys_raw = labels.get(SANDBOX_OSSFS_MOUNTS_LABEL, "[]")
        try:
            parsed_mount_keys = json.loads(mount_keys_raw)
            if isinstance(parsed_mount_keys, list):
                mount_keys = [key for key in parsed_mount_keys if isinstance(key, str) and key]
        except (TypeError, json.JSONDecodeError):
            mount_keys = []

        try:
            state = container.attrs.get("State", {})
            if state.get("Running", False):
                container.kill()
        except DockerException as exc:
            logger.warning(f"Failed to stop expired sandbox {sandbox_id}: {exc}")

        try:
            container.remove(force=True)
        except DockerException as exc:
            logger.warning(f"Failed to remove expired sandbox {sandbox_id}: {exc}")
            # Re-read ownership on retry: a concurrent DELETE may already
            # have released the mount references captured by this callback.
            self._schedule_expiration(
                sandbox_id, datetime.now(timezone.utc) + timedelta(seconds=30),
                update_expiration=False,
            )
            return

        managed_volumes_raw = labels.get(SANDBOX_MANAGED_VOLUMES_LABEL, "[]")
        try:
            managed_volumes: list[str] = json.loads(managed_volumes_raw)
        except (TypeError, json.JSONDecodeError):
            managed_volumes = []

        self._remove_expiration_tracking(sandbox_id)
        self._cleanup_egress_sidecar(sandbox_id)
        if self._jwks_invalidator is not None:
            self._jwks_invalidator(sandbox_id)
        self._cleanup_windows_oem_volume(sandbox_id, labels)
        self._release_ossfs_mounts(mount_keys)
        self._cleanup_managed_volumes(sandbox_id, managed_volumes)
        self._metadata_store.delete(sandbox_id)

    def _restore_existing_sandboxes(self) -> None:
        """Rebuild expiration timers and mount references from Docker list labels.

        Sparse listing avoids inspecting every container on the daemon. Expiry
        and orphan cleanup still look up the sandbox before removing resources.
        A failed list must abort startup rather than leave sandboxes without timers.
        """
        try:
            containers = self.docker_client.containers.list(all=True, sparse=True)
            # Recheck mount owners in one batch. A container removed after the
            # first list would otherwise leave a reference no one can release.
            mount_owners: set[str] = set()
            if any((c.attrs.get("Labels") or {}).get(SANDBOX_OSSFS_MOUNTS_LABEL) for c in containers):
                mount_owners = {
                    c.id
                    for c in self.docker_client.containers.list(
                        all=True, sparse=True, filters={"label": SANDBOX_OSSFS_MOUNTS_LABEL}
                    )
                    if c.id is not None
                }
        except DockerException as exc:
            logger.error(f"Failed to restore existing sandboxes: {exc}")
            raise

        restored = 0
        seen_sidecars: set[str] = set()
        restored_mount_refs: dict[str, int] = {}
        timers: list[tuple[str, datetime]] = []
        expired_entries: list[tuple[str, list[str]]] = []
        now = datetime.now(timezone.utc)

        def _parse_and_accumulate_mount_refs(labels: dict) -> list[str]:
            mount_keys_raw = labels.get(SANDBOX_OSSFS_MOUNTS_LABEL, "[]")
            try:
                parsed = json.loads(mount_keys_raw)
            except (TypeError, json.JSONDecodeError):
                parsed = []
            keys: list[str] = []
            if isinstance(parsed, list):
                for key in parsed:
                    if isinstance(key, str) and key:
                        keys.append(key)
                        restored_mount_refs[key] = restored_mount_refs.get(key, 0) + 1
            return keys

        # Collect all references before even a short-lived timer can release one.
        for container in containers:
            labels = container.attrs.get("Labels") or {}
            sidecar_for = labels.get(EGRESS_SIDECAR_LABEL)
            if sidecar_for:
                seen_sidecars.add(sidecar_for)
                continue

            sandbox_id = labels.get(SANDBOX_ID_LABEL)
            if not sandbox_id:
                continue
            if labels.get(SANDBOX_OSSFS_MOUNTS_LABEL) and container.id not in mount_owners:
                continue

            mount_keys = _parse_and_accumulate_mount_refs(labels)

            expires_at = self._get_tracked_expiration(sandbox_id, labels)
            if expires_at is None:
                if self._has_manual_cleanup(labels):
                    restored += 1
                    continue
                logger.warning(
                    f"Sandbox {sandbox_id} missing expires-at label; "
                    "skipping expiration scheduling."
                )
                continue

            if expires_at <= now:
                logger.info(f"Sandbox {sandbox_id} already expired; terminating now.")
                expired_entries.append((sandbox_id, mount_keys))
                continue

            timers.append((sandbox_id, expires_at))
            restored += 1

        # Populate ref counts before expiring anything so _release_ossfs_mount
        # can properly decrement and unmount.
        with self._ossfs_mount_lock:
            self._ossfs_mount_ref_counts = restored_mount_refs

        for sandbox_id, expires_at in timers:
            with self._sandbox_lifecycle_lock(sandbox_id):
                self._schedule_expiration(sandbox_id, expires_at)

        # Pass 2: expire deferred sandboxes (ref counts are now available).
        # Cached mount keys are passed as fallback so that mounts are still
        # released even if the container vanishes between pass 1 and pass 2.
        for sandbox_id, cached_mount_keys in expired_entries:
            self._expire_sandbox(sandbox_id, fallback_mount_keys=cached_mount_keys)

        # Cleanup orphan sidecars (no matching sandbox container)
        for orphan_id in seen_sidecars:
            try:
                self._get_container_by_sandbox_id(orphan_id)
            except HTTPException as exc:
                if exc.status_code == status.HTTP_404_NOT_FOUND:
                    self._cleanup_egress_sidecar(orphan_id)
                else:
                    logger.warning(
                        f"Failed to check sandbox {orphan_id} for orphan sidecar cleanup: {exc}"
                    )

        if restored:
            logger.info(f"Restored expiration timers for {restored} sandbox(es).")

    def _container_to_sandbox(self, container, sandbox_id: Optional[str] = None) -> Sandbox:
        labels = container.attrs.get("Config", {}).get("Labels") or {}
        resolved_id = sandbox_id or labels.get(SANDBOX_ID_LABEL)
        if not resolved_id:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.SANDBOX_NOT_FOUND,
                    "message": "Container missing sandbox ID label.",
                },
            )

        status_section = container.attrs.get("State", {})
        finished_at = status_section.get("FinishedAt")
        state, reason, message = _container_lifecycle_state(container)

        metadata = self._metadata_store.get(resolved_id, labels)
        entrypoint = container.attrs.get("Config", {}).get("Cmd") or []
        if isinstance(entrypoint, str):
            entrypoint = [entrypoint]
        # The image reference the container was created with. Do not look the
        # image up via container.image: it may have been removed since.
        image_uri = container.attrs.get("Config", {}).get("Image") or ""
        snapshot_id = labels.get(SANDBOX_SNAPSHOT_ID_LABEL) or None
        image_spec = None if (snapshot_id or not image_uri) else ImageSpec(uri=image_uri)

        created_at = parse_timestamp(
            labels.get(SANDBOX_CREATED_AT_LABEL) or container.attrs.get("Created")
        )
        transitioned_at = self._metadata_store.get_transition_time(resolved_id, state)
        last_transition_at = (
            parse_timestamp(finished_at)
            if finished_at and finished_at != "0001-01-01T00:00:00Z"
            else parse_timestamp(transitioned_at) if transitioned_at else created_at
        )
        expires_at = self._get_tracked_expiration(resolved_id, labels)

        status_info = SandboxStatus(
            state=state,
            reason=reason,
            message=message,
            last_transition_at=last_transition_at,
        )
        platform_spec = self._resolve_platform_for_container(container, labels)

        return Sandbox(
            id=resolved_id,
            image=image_spec,
            snapshot_id=snapshot_id,
            platform=platform_spec,
            status=status_info,
            metadata=metadata,
            extensions=extract_extensions_from_mapping(labels),
            entrypoint=entrypoint,
            expires_at=expires_at,
            created_at=created_at,
        )

    def _prepare_creation_context(
        self,
        request: CreateSandboxRequest,
    ) -> tuple[str, datetime, Optional[datetime]]:
        sandbox_id = self.generate_sandbox_id()
        created_at = datetime.now(timezone.utc)
        expires_at = None
        if request.timeout is not None:
            expires_at = calculate_expiration_or_raise(created_at, request.timeout)
        return sandbox_id, created_at, expires_at

    async def create_sandbox(self, request: CreateSandboxRequest) -> CreateSandboxResponse:
        if request.lifecycle is not None and request.lifecycle.idle_policy is not None:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": "lifecycle.idlePolicy is not supported by the Docker provider.",
                },
            )
        if (request.extensions or {}).get("poolRef", "").strip():
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": "SANDBOX::UNSUPPORTED_POOL_REF",
                    "message": "poolRef is not supported by the Docker provider. Use Kubernetes BatchSandbox provider instead.",
                },
            )
        request = await resolve_sandbox_image_from_request(request)
        ensure_entrypoint(request.entrypoint or [])
        ensure_metadata_labels(request.metadata)
        ensure_platform_valid(request.platform)
        if (
            request.lifecycle is not None
            and request.lifecycle.has_hooks
            and is_windows_platform(request.platform)
        ):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": "Windows sandbox profile does not support lifecycle hooks.",
                },
            )
        ensure_timeout_within_limit(
            request.timeout,
            self.app_config.server.max_sandbox_timeout_seconds,
        )
        self._ensure_secure_access_support(request)
        self._ensure_network_policy_support(request)
        resource_limits = self._prepare_resource_limits(request)
        self._validate_volume_definitions(request)
        # Docker API calls block; keep them off the event loop.
        await asyncio.to_thread(self._validate_network_exists)

        try:
            sandbox_env, egress_env = split_egress_env(request.env)
        except ValueError as e:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": str(e),
                },
            ) from e

        sandbox_id, created_at, expires_at = self._prepare_creation_context(request)
        loop = asyncio.get_running_loop()
        future: asyncio.Future[CreateSandboxResponse] = loop.create_future()
        settled: asyncio.Future[None] = loop.create_future()
        state_lock = Lock()
        cancelled = False
        provisioned = False

        def _rollback_cancelled() -> None:
            try:
                self.delete_sandbox(sandbox_id)
            except HTTPException as exc:
                if exc.status_code != 404:
                    logger.warning(f"sandbox={sandbox_id} | failed to roll back cancelled create: {exc.detail}")
            except Exception as exc:  # noqa: BLE001
                logger.warning(f"sandbox={sandbox_id} | failed to roll back cancelled create: {exc}")

        def _run() -> None:
            nonlocal provisioned
            auto_created_volumes: list[str] = []
            should_rollback = False
            try:
                # Volume validation calls the Docker API and may create
                # volumes, so it runs here, off the event loop, where a failed
                # create removes them below.
                pvc_inspect_cache, auto_created_volumes = self._validate_volumes(
                    request, sandbox_id
                )
                # The sandbox is visible to GET and list as soon as its
                # container exists. Hold its lifecycle lock until provisioning
                # ends, so a delete, renew or pause sent meanwhile runs after
                # create instead of racing its remaining steps.
                with self._sandbox_lifecycle_lock(sandbox_id):
                    result = self._provision_sandbox(
                        sandbox_id, request, created_at, expires_at, resource_limits,
                        pvc_inspect_cache, auto_created_volumes,
                        sandbox_env=sandbox_env, egress_env=egress_env,
                    )
                with state_lock:
                    if cancelled:
                        should_rollback = True
                    else:
                        provisioned = True
                        loop.call_soon_threadsafe(
                            lambda: future.set_result(result) if not future.done() else None
                        )
            except BaseException as exc:
                # _provision_sandbox only removes these when it fails inside its
                # main try block. Earlier failures (the image pull, request
                # checks) would leak them, and delete_sandbox never runs for a
                # sandbox that was never created. Removal is idempotent, and a
                # cleanup error must not keep exc from reaching the caller.
                try:
                    self._cleanup_managed_volumes(sandbox_id, auto_created_volumes)
                except Exception as cleanup_exc:  # noqa: BLE001
                    logger.warning(
                        f"sandbox={sandbox_id} | failed to clean up volumes "
                        f"after create failure: {cleanup_exc}"
                    )
                try:
                    loop.call_soon_threadsafe(
                        lambda e=exc: future.set_exception(e) if not future.done() else None
                    )
                except RuntimeError:
                    pass
            finally:
                if should_rollback:
                    _rollback_cancelled()
                try:
                    loop.call_soon_threadsafe(
                        lambda: settled.set_result(None) if not settled.done() else None
                    )
                except RuntimeError:
                    pass

        Thread(target=_run, daemon=True).start()
        try:
            return await future
        except asyncio.CancelledError:
            with state_lock:
                cancelled = True
                already_provisioned = provisioned
            await await_shielded(settled)
            if already_provisioned:
                await await_shielded(loop.run_in_executor(None, _rollback_cancelled))
            raise
        except ValueError as e:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": str(e),
                },
            ) from e

    def _prepare_resource_limits(
        self, request: CreateSandboxRequest
    ) -> tuple[Optional[int], Optional[int], Optional[int], Optional[int]]:
        """Validate platform resource limits and return outer Docker limits."""
        if is_windows_platform(request.platform):
            validate_windows_resource_limits(
                (request.resource_limits.root if request.resource_limits else None) or {}
            )
            # The Windows profile handles resourceLimits.disk as a sandbox
            # environment size hint (windows_common); there is no Docker
            # StorageOpt equivalent to apply on the outer container.
            return None, None, None, None
        return self._resolve_resource_limits(request)

    def _provision_sandbox(
        self,
        sandbox_id: str,
        request: CreateSandboxRequest,
        created_at: datetime,
        expires_at: Optional[datetime],
        resource_limits: tuple[Optional[int], Optional[int], Optional[int], Optional[int]],
        pvc_inspect_cache: Optional[dict[str, dict]] = None,
        auto_created_volumes: Optional[list[str]] = None,
        sandbox_env: Optional[Dict[str, Optional[str]]] = None,
        egress_env: Optional[Dict[str, Optional[str]]] = None,
    ) -> CreateSandboxResponse:
        """Provision a sandbox container, runtime, and initial expiration timer.

        Precondition: the caller must hold ``self._sandbox_lifecycle_lock(sandbox_id)``.
        The lock is non-reentrant, so this method and its helpers must not acquire it again.
        """
        if sandbox_env is None and egress_env is None:
            sandbox_env, egress_env = split_egress_env(request.env)
        patched_request = request.model_copy(update={"env": sandbox_env or None})
        labels, environment = self._build_labels_and_env(sandbox_id, patched_request, expires_at)
        labels[SANDBOX_CREATED_AT_LABEL] = created_at.isoformat()
        if auto_created_volumes:
            labels[SANDBOX_MANAGED_VOLUMES_LABEL] = json.dumps(
                auto_created_volumes, separators=(",", ":"),
            )
        image_uri, auth_config = self._resolve_image_auth(request, sandbox_id)
        mem_limit, nano_cpus, gpu_count, disk_quota = resource_limits
        egress_token: Optional[str] = None
        requested_windows_profile = is_windows_platform(request.platform)

        credential_proxy_enabled = bool(
            request.credential_proxy and request.credential_proxy.enabled
        )

        if credential_proxy_enabled and _is_truthy(
            (egress_env or {}).get(OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE)
        ):
            raise ValueError(
                f"'{OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE}' cannot be set when credential proxy is enabled"
            )
        validate_upstream_proxy_request(
            self.app_config.egress,
            has_network_policy=bool(request.network_policy),
            credential_proxy_enabled=credential_proxy_enabled,
            egress_env=egress_env or {},
        )
        # Forward mode (OSEP-0030) attaches egress to every sandbox, with or
        # without networkPolicy; the request cannot opt out.
        forward_mode = is_egress_forward_mode(self.app_config.egress)
        scan_quarantine = self.app_config.egress is not None and self.app_config.egress.scan_detection.mode == "quarantine"
        if (forward_mode or scan_quarantine) and requested_windows_profile:
            reason = 'egress.mode = "forward"' if forward_mode else "scan quarantine is enabled"
            raise ValueError(
                f"Windows sandbox profile is not supported when {reason}: "
                "it requires NET_ADMIN and NET_RAW"
            )
        attach_egress = bool(request.network_policy) or forward_mode
        if self.app_config.egress is not None and self.app_config.egress.scan_detection.mode != "off" and not attach_egress:
            raise ValueError("sidecar scan detection requires networkPolicy outside forward mode")
        if (
            scan_quarantine
            and attach_egress
            and (request.extensions or {}).get(BOOTSTRAP_EXECD_ISOLATION_KEY) == "enable"
        ):
            raise ValueError(
                "quarantine requires non-privileged workloads without NET_ADMIN, NET_RAW or SYS_ADMIN"
            )

        if egress_env and not attach_egress:
            dropped_keys = sorted(egress_env.keys())
            logger.warning(
                f"Sandbox {sandbox_id} has OPENSANDBOX_EGRESS_ env vars {dropped_keys} "
                "but no networkPolicy; these variables will be ignored because no "
                "egress sidecar is created"
            )
            egress_env = {}

        if requested_windows_profile:
            validate_windows_runtime_prerequisites()

        # Prepare OSSFS mounts first so binds can reference mounted host paths.
        ossfs_mount_keys = self._prepare_ossfs_mounts(request.volumes)
        if ossfs_mount_keys:
            labels[SANDBOX_OSSFS_MOUNTS_LABEL] = json.dumps(
                ossfs_mount_keys,
                separators=(",", ":"),
            )

        sidecar_container = None
        reserved_port_bindings: dict[str, tuple[str, int]] = {}
        runtime_volume_name: Optional[str] = None
        try:
            # For dockur/windows profile, resourceLimits are translated to
            # guest envs (RAM_SIZE/CPU_CORES/DISK_SIZE). Avoid applying
            # container cgroup memory/cpu limits to the outer Linux container,
            # which can OOM-kill QEMU during installation/runtime. GPU
            # passthrough is likewise suppressed: the Windows guest runs inside
            # QEMU and would not see GPUs exposed to the outer container.
            effective_mem_limit = None if requested_windows_profile else mem_limit
            effective_nano_cpus = None if requested_windows_profile else nano_cpus
            effective_gpu_count = None if requested_windows_profile else gpu_count
            effective_disk_quota = None if requested_windows_profile else disk_quota

            # pvc_inspect_cache carries Docker volume inspect data from the
            # validation phase, avoiding a redundant API call.
            volume_binds = self._build_volume_binds(request.volumes, pvc_inspect_cache)

            host_config_kwargs: Dict[str, Any]
            exposed_ports: Optional[list[str]] = ["44772", "8080"]
            if requested_windows_profile:
                # dockur/windows exposes RDP and noVNC/web UI on these ports.
                # https://github.com/dockur/windows/blob/master/Dockerfile
                exposed_ports.extend(["3389/tcp", "3389/udp", "8006/tcp"])
            container_exposed_ports: Optional[list[str]] = exposed_ports

            if attach_egress:
                runtime_volume_name = f"opensandbox-runtime-{sandbox_id}"
                with self._docker_operation(
                    "create egress runtime volume", sandbox_id
                ):
                    self.docker_client.volumes.create(
                        name=runtime_volume_name,
                        labels={SANDBOX_MANAGED_VOLUMES_LABEL: "server"},
                    )
                auto_created_volumes = list(auto_created_volumes or [])
                auto_created_volumes.append(runtime_volume_name)
                labels[SANDBOX_MANAGED_VOLUMES_LABEL] = json.dumps(
                    auto_created_volumes,
                    separators=(",", ":"),
                )
                if credential_proxy_enabled:
                    environment = [
                        entry
                        for entry in environment
                        if not entry.startswith(f"{OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT}=")
                    ]
                    environment.append(f"{OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT}=true")

                egress_token = generate_egress_token()
                labels[SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY] = egress_token
                attempt = 1
                while True:
                    sidecar_port_bindings = allocate_port_bindings(
                        [*exposed_ports, "18080"],
                        min_port=self.app_config.docker.port_range_min,
                        max_port=self.app_config.docker.port_range_max,
                        publish_host=self.app_config.docker.publish_host,
                    )
                    reserved_port_bindings = sidecar_port_bindings
                    host_execd_port = sidecar_port_bindings["44772"][1]
                    host_http_port = sidecar_port_bindings["8080"][1]
                    egress_api_binding = sidecar_port_bindings.get("18080")
                    extra_sidecar_port_bindings = {
                        port: binding
                        for port, binding in sidecar_port_bindings.items()
                        if port not in {"44772", "8080"}
                    }
                    try:
                        sidecar_container = self._start_egress_sidecar(
                            sandbox_id=sandbox_id,
                            network_policy=request.network_policy,
                            egress_token=egress_token,
                            host_execd_port=host_execd_port,
                            host_http_port=host_http_port,
                            extra_port_bindings=extra_sidecar_port_bindings,
                            egress_api_host_port=(
                                egress_api_binding[1] if egress_api_binding is not None else None
                            ),
                            runtime_volume_name=runtime_volume_name,
                            credential_proxy_enabled=credential_proxy_enabled,
                            extra_env=egress_env or None,
                        )
                        break
                    except Exception as exc:
                        if attempt >= MAX_PORT_PUBLISH_ATTEMPTS or not is_port_publish_error(exc):
                            raise
                        logger.warning(
                            f"sandbox {sandbox_id}: egress sidecar start failed on attempt "
                            f"{attempt}/{MAX_PORT_PUBLISH_ATTEMPTS} due to host port conflict: "
                            f"{exc.__cause__ or exc}. Retrying with fresh ports."
                        )
                        release_port_bindings(reserved_port_bindings)
                        reserved_port_bindings = {}
                        attempt += 1
                labels[SANDBOX_EMBEDDING_PROXY_PORT_LABEL] = str(host_execd_port)
                labels[SANDBOX_HTTP_PORT_LABEL] = str(host_http_port)
                host_config_kwargs = self._base_host_config_kwargs(
                    effective_mem_limit, effective_nano_cpus, f"container:{sidecar_container.id}",
                    gpu_count=effective_gpu_count,
                    disk_quota=effective_disk_quota,
                )
                # Container network namespace is shared with sidecar. Docker rejects
                # exposing ports on the main container in "container:<id>" mode.
                container_exposed_ports = None
                # Drop NET_ADMIN for the main container; only the sidecar should keep it
                cap_drop = set(host_config_kwargs.get("cap_drop") or [])
                cap_drop.add("NET_ADMIN")
                if forward_mode or scan_quarantine:
                    # Without NET_RAW too, the workload cannot set the
                    # forwarder's SO_MARK and bypass capture (OSEP-0030 R8).
                    cap_drop.add("NET_RAW")
                if cap_drop:
                    host_config_kwargs["cap_drop"] = list(cap_drop)
            else:
                host_config_kwargs = self._base_host_config_kwargs(
                    effective_mem_limit, effective_nano_cpus, self.network_mode,
                    gpu_count=effective_gpu_count,
                    disk_quota=effective_disk_quota,
                )
                if self.network_mode != HOST_NETWORK_MODE:
                    port_bindings = allocate_port_bindings(
                        exposed_ports,
                        min_port=self.app_config.docker.port_range_min,
                        max_port=self.app_config.docker.port_range_max,
                        publish_host=self.app_config.docker.publish_host,
                    )
                    reserved_port_bindings = port_bindings
                    host_execd_port = port_bindings["44772"][1]
                    host_http_port = port_bindings["8080"][1]
                    host_config_kwargs["port_bindings"] = normalize_port_bindings(port_bindings)
                    labels[SANDBOX_EMBEDDING_PROXY_PORT_LABEL] = str(host_execd_port)
                    labels[SANDBOX_HTTP_PORT_LABEL] = str(host_http_port)
                else:
                    exposed_ports = None

            # A request volume at the runtime path replaces the runtime mount.
            if runtime_volume_name and not self._has_volume_at(
                request, OPENSANDBOX_RUNTIME_MOUNT_PATH
            ):
                volume_binds.append(
                    f"{runtime_volume_name}:{OPENSANDBOX_RUNTIME_MOUNT_PATH}:rw"
                )
            # Config-level binds (docker.sandbox_binds) apply to every sandbox
            # and come first.
            all_binds = list(self.app_config.docker.sandbox_binds or []) + (volume_binds or [])
            if all_binds:
                host_config_kwargs["binds"] = all_binds
            if requested_windows_profile:
                host_config_kwargs = apply_windows_runtime_host_config_defaults(
                    host_config_kwargs,
                    sandbox_id,
                )
                environment = inject_windows_resource_limits_env(
                    environment,
                    (request.resource_limits.root if request.resource_limits else None) or {},
                )
                environment = inject_windows_user_ports(environment, exposed_ports)

            # Inject the container permissions required by bwrap isolation.
            # bwrap needs pivot_root/mount, including a fresh procfs, which are blocked
            # by Docker's default AppArmor, seccomp, and protected-system-path settings.
            isolation_requested = (
                (request.extensions or {}).get(BOOTSTRAP_EXECD_ISOLATION_KEY)
                == "enable"
            )
            if isolation_requested:
                cap_add = set(host_config_kwargs.get("cap_add") or [])
                cap_add.add("SYS_ADMIN")
                host_config_kwargs["cap_add"] = sorted(cap_add)
                security_opt = list(host_config_kwargs.get("security_opt") or [])
                security_opt = [s for s in security_opt if not s.startswith(("apparmor=", "seccomp="))]
                security_opt.append("apparmor=unconfined")
                security_opt.append("seccomp=unconfined")
                host_config_kwargs["security_opt"] = security_opt
                tmpfs = dict(host_config_kwargs.get("tmpfs") or {})
                tmpfs[ISOLATION_UPPER_MOUNT_PATH] = ""
                host_config_kwargs["tmpfs"] = tmpfs
                logger.warning(
                    f"sandbox {sandbox_id}: granting CAP_SYS_ADMIN + "
                    "apparmor/seccomp/system paths unconfined + tmpfs for bwrap isolation "
                    "(bootstrap.execd.isolation=enable)"
                )

            if scan_quarantine and attach_egress:
                validate_scan_docker_host_config(host_config_kwargs)

            entrypoint = request.entrypoint or []
            created_container: Any = None
            if self.network_mode != HOST_NETWORK_MODE and not attach_egress:
                assert exposed_ports is not None
                for attempt in range(MAX_PORT_PUBLISH_ATTEMPTS):
                    try:
                        created_container = self._create_and_start_container(
                            sandbox_id,
                            image_uri,
                            entrypoint,
                            labels,
                            environment,
                            host_config_kwargs,
                            container_exposed_ports,
                            request.platform,
                            unconfine_system_paths=isolation_requested,
                        )
                        break
                    except Exception as exc:
                        if (
                            attempt + 1 < MAX_PORT_PUBLISH_ATTEMPTS
                            and is_port_publish_error(exc)
                        ):
                            logger.warning(
                                f"sandbox {sandbox_id}: container start failed due to "
                                f"host port conflict: {exc}. Retrying with fresh "
                                f"ports (attempt {attempt + 1}/{MAX_PORT_PUBLISH_ATTEMPTS})..."
                            )
                            if reserved_port_bindings:
                                release_port_bindings(reserved_port_bindings)
                                reserved_port_bindings = {}

                            port_bindings = allocate_port_bindings(
                                exposed_ports,
                                min_port=self.app_config.docker.port_range_min,
                                max_port=self.app_config.docker.port_range_max,
                                publish_host=self.app_config.docker.publish_host,
                            )
                            reserved_port_bindings = port_bindings
                            host_execd_port = port_bindings["44772"][1]
                            host_http_port = port_bindings["8080"][1]
                            host_config_kwargs["port_bindings"] = normalize_port_bindings(port_bindings)
                            labels[SANDBOX_EMBEDDING_PROXY_PORT_LABEL] = str(host_execd_port)
                            labels[SANDBOX_HTTP_PORT_LABEL] = str(host_http_port)
                            continue
                        raise
            else:
                created_container = self._create_and_start_container(
                    sandbox_id,
                    image_uri,
                    entrypoint,
                    labels,
                    environment,
                    host_config_kwargs,
                    container_exposed_ports,
                    request.platform,
                    unconfine_system_paths=isolation_requested,
                )
        except Exception:
            if sidecar_container is not None:
                try:
                    sidecar_container.remove(force=True)
                except DockerException as cleanup_exc:
                    logger.warning(
                        f"Failed to cleanup egress sidecar for sandbox {sandbox_id}: {cleanup_exc}"
                    )
                if self._jwks_invalidator is not None:
                    self._jwks_invalidator(sandbox_id)
            if requested_windows_profile:
                self._cleanup_windows_oem_volume(sandbox_id, None)
            self._release_ossfs_mounts(ossfs_mount_keys)
            self._cleanup_managed_volumes(sandbox_id, auto_created_volumes or [])
            raise
        finally:
            if reserved_port_bindings:
                release_port_bindings(reserved_port_bindings)

        try:
            status_info = SandboxStatus(
                state="Running",
                reason="CONTAINER_RUNNING",
                message="Sandbox container started successfully.",
                last_transition_at=created_at,
            )

            if expires_at is not None:
                self._schedule_expiration(sandbox_id, expires_at)
            self._persist_lifecycle(sandbox_id, request.lifecycle)

            effective_platform = self._resolve_platform_for_container(created_container, labels)
            return CreateSandboxResponse(
                id=sandbox_id,
                status=status_info,
                metadata=request.metadata,
                extensions=extract_extensions_from_mapping(labels),
                platform=effective_platform or request.platform,
                expires_at=expires_at,
                created_at=created_at,
                entrypoint=entrypoint,
            )
        except Exception:
            # The worker still holds the lifecycle lock. The client has no sandbox ID yet.
            try:
                self._delete_sandbox_locked(sandbox_id)
            except Exception as cleanup_exc:  # noqa: BLE001
                logger.warning(
                    f"sandbox={sandbox_id} | failed to roll back create "
                    f"after container startup: {cleanup_exc}"
                )
            raise

    def list_sandboxes(self, request: ListSandboxesRequest) -> ListSandboxesResponse:
        """List sandboxes with optional filtering and pagination.

        Discovers container IDs via ``docker_client.api.containers`` and then
        inspects each one via ``containers.get(id)``. This gives an explicit
        per-container failure boundary: if a container is removed between the
        list summary and its inspect, that entry is skipped instead of
        failing the whole listing with 500. The high-level
        ``docker_client.containers.list(filters=...)`` inlines the same
        second-stage inspect but does not expose that boundary.
        """
        try:
            summaries = self.docker_client.api.containers(
                all=True,
                filters={"label": [SANDBOX_ID_LABEL]},
                trunc=False,
            )
        except DockerException as exc:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.CONTAINER_QUERY_FAILED,
                    "message": f"Failed to query sandbox containers: {str(exc)}",
                },
            ) from exc

        sandboxes_by_id: dict[str, Sandbox] = {}
        for summary in summaries:
            container_id = summary.get("Id")
            summary_labels = summary.get("Labels") or {}
            sandbox_id = summary_labels.get(SANDBOX_ID_LABEL)
            if not container_id or not sandbox_id:
                continue
            try:
                container = self.docker_client.containers.get(container_id)
            except DockerNotFound:
                # Removed between list and inspect; skip so concurrent
                # deletions do not fail the whole listing.
                continue
            except DockerException as exc:
                raise HTTPException(
                    status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                    detail={
                        "code": SandboxErrorCodes.CONTAINER_QUERY_FAILED,
                        "message": f"Failed to query sandbox containers: {str(exc)}",
                    },
                ) from exc
            # Filter per container, before deduplicating by sandbox id, so a
            # non-matching container never replaces a matching one.
            sandbox_obj = self._container_to_sandbox(container, sandbox_id)
            if matches_filter(sandbox_obj, request.filter):
                sandboxes_by_id[sandbox_id] = sandbox_obj

        return build_list_sandboxes_response(
            list(sandboxes_by_id.values()),
            request.model_copy(update={"filter": None}),
        )

    def get_sandbox(self, sandbox_id: str) -> Sandbox:
        container = self._get_container_by_sandbox_id(sandbox_id)
        return self._container_to_sandbox(container, sandbox_id)

    def _raise_if_lifecycle_race(
        self, sandbox_id: str, exc: DockerException, operation: str,
    ) -> None:
        """Map known main-container races using the sequential error envelope."""
        if isinstance(exc, DockerNotFound):
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail={
                    "code": SandboxErrorCodes.SANDBOX_NOT_FOUND,
                    "message": f"Sandbox {sandbox_id} not found.",
                },
            ) from exc
        if not isinstance(exc, APIError) or exc.status_code != status.HTTP_409_CONFLICT:
            return

        message = (exc.explanation or "").lower()
        conflicts = {
            "delete": (
                ("removal of container " in message and "already in progress" in message)
                or "already being removed" in message,
                SandboxErrorCodes.SANDBOX_DELETE_FAILED,
                "Sandbox deletion is already in progress.",
            ),
            "pause": (
                "already paused" in message or "is not running" in message,
                SandboxErrorCodes.SANDBOX_NOT_RUNNING,
                "Sandbox is not in a running state.",
            ),
            "resume": (
                "is not paused" in message or "is not running" in message,
                SandboxErrorCodes.SANDBOX_NOT_PAUSED,
                "Sandbox is not in a paused state.",
            ),
        }
        matches, code, conflict_message = conflicts[operation]
        if not matches:
            return
        if operation != "delete":
            # The state error may have raced with removal; use the usual 404
            # if the sandbox has disappeared since the operation failed.
            self._get_container_by_sandbox_id(sandbox_id)
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail={"code": code, "message": conflict_message},
        ) from exc

    def set_jwks_invalidator(self, invalidator: Optional[object]) -> None:
        self._jwks_invalidator = invalidator

    def get_egress_signing_jwk(
        self, scope: str, sandbox_id: str, kid: str
    ) -> Optional[dict]:
        """O(1) Docker sidecar JWK lookup via the deterministic sidecar container name."""
        if scope != DOCKER_SIGNING_SCOPE:
            return None
        try:
            container = self.docker_client.containers.get(f"sandbox-egress-{sandbox_id}")
        except DockerNotFound:
            return None
        labels = container.attrs.get("Config", {}).get("Labels") or {}
        raw = labels.get(EGRESS_SIGNING_JWK_ANNOTATION)
        if not isinstance(raw, str) or not raw:
            return None
        return parse_recorded_jwk(raw, expected_kid=kid)

    def delete_sandbox(self, sandbox_id: str) -> None:
        with self._sandbox_lifecycle_lock(sandbox_id):
            self._delete_sandbox_locked(sandbox_id)

    def _cleanup_deleted_sandbox_resources(
        self,
        sandbox_id: str,
        *,
        labels: Optional[Dict[str, str]] = None,
        mount_keys: Optional[list[str]] = None,
        managed_volumes: Optional[list[str]] = None,
    ) -> None:
        """Release sandbox resources after its container is gone.

        ``mount_keys=None`` means the container was not found, so only OSSFS
        references cached by a pending expiration retry are released; that
        retry is cancelled here and would otherwise never release them.
        """
        with self._expiration_lock:
            fallback_mount_keys = self._expiration_fallback_mount_keys.pop(sandbox_id, None)
        self._remove_expiration_tracking(sandbox_id)
        self._cleanup_egress_sidecar(sandbox_id)
        if self._jwks_invalidator is not None:
            self._jwks_invalidator(sandbox_id)
        self._cleanup_windows_oem_volume(sandbox_id, labels)
        if mount_keys is None:
            mount_keys = fallback_mount_keys or []
        if mount_keys:
            self._release_ossfs_mounts(mount_keys)
        if managed_volumes is not None:
            self._cleanup_managed_volumes(sandbox_id, managed_volumes)
        try:
            self._metadata_store.delete(sandbox_id)
        except ValueError:
            # User-supplied 404 sandbox IDs (e.g. reserved store names) have no metadata files.
            pass

    def _delete_sandbox_locked(self, sandbox_id: str) -> None:
        """Delete a sandbox's container, then run the remaining cleanup.

        `container.kill()` and `container.remove(force=True)` complete before
        this method returns, so on the Docker backend the container itself is
        gone when DELETE returns 204. Expiration tracking, egress-sidecar,
        volume, and metadata cleanup run after container removal in the same
        call; they do not change the fact that the container is gone.
        """
        try:
            container = self._get_container_by_sandbox_id(sandbox_id)
        except HTTPException as exc:
            if exc.status_code == status.HTTP_404_NOT_FOUND:
                self._cleanup_deleted_sandbox_resources(sandbox_id)
            raise
        labels = container.attrs.get("Config", {}).get("Labels") or {}
        mount_keys_raw = labels.get(SANDBOX_OSSFS_MOUNTS_LABEL, "[]")
        try:
            mount_keys: list[str] = json.loads(mount_keys_raw)
        except (TypeError, json.JSONDecodeError):
            mount_keys = []
        managed_volumes_raw = labels.get(SANDBOX_MANAGED_VOLUMES_LABEL, "[]")
        try:
            managed_volumes: list[str] = json.loads(managed_volumes_raw)
        except (TypeError, json.JSONDecodeError):
            managed_volumes = []
        try:
            try:
                with self._docker_operation("kill sandbox container", sandbox_id):
                    container.kill()
            except DockerException as exc:
                # Ignore error if container is already stopped
                if "is not running" not in str(exc).lower():
                    raise
            with self._docker_operation("remove sandbox container", sandbox_id):
                container.remove(force=True)
        except DockerException as exc:
            if isinstance(exc, DockerNotFound):
                # Another owner may already have released this container's OSSFS
                # references (e.g. create rollback, which does not take the
                # lifecycle lock), so keep them: a leaked reference only defers
                # unmount, while a second release can unmount a path another
                # sandbox still uses. The other cleanup steps are idempotent.
                self._cleanup_deleted_sandbox_resources(
                    sandbox_id,
                    labels=labels,
                    mount_keys=[],
                    managed_volumes=managed_volumes,
                )
            self._raise_if_lifecycle_race(sandbox_id, exc, "delete")
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.SANDBOX_DELETE_FAILED,
                    "message": f"Failed to delete sandbox container: {str(exc)}",
                },
            ) from exc
        self._cleanup_deleted_sandbox_resources(
            sandbox_id,
            labels=labels,
            mount_keys=mount_keys,
            managed_volumes=managed_volumes,
        )

    @staticmethod
    def _execd_access_token(container: Any) -> Optional[str]:
        """The access token execd runs with, when the sandbox sets one.

        execd demands it on the lifecycle routes, and a token that arrived through
        the sandbox environment is known nowhere else on the server.
        """
        for entry in container.attrs.get("Config", {}).get("Env") or []:
            name, separator, value = str(entry).partition("=")
            if separator and name.strip() == EXECD_ACCESS_TOKEN_ENV:
                return value
        return None

    def _trigger_transition_hook(self, sandbox_id: str, event: str, access_token: Optional[str]) -> None:
        """Run the persisted ``prePause``/``postResume`` hook of a sandbox (OSEP-0020 R5).

        Does nothing for sandboxes without a hook for ``event``. A hook that fails
        under ``failurePolicy: Continue`` only logs; under ``Abort`` this raises
        ``_TransitionHookAborted`` for the caller to keep or restore the previous state.
        ``postResume`` is skipped, not run, when the lifecycle startup it waits for
        does not succeed. A persisted config that cannot be read aborts the
        transition the same way, because whether a hook was declared is unknown.
        """
        try:
            lifecycle = self._metadata_store.get_lifecycle(sandbox_id)
        except UnreadableLifecycleConfig as exc:
            raise _TransitionHookAborted(event, HookFailure("config_unavailable", str(exc))) from exc
        if lifecycle is None:
            return
        hook = lifecycle.pre_pause if event == "prePause" else lifecycle.post_resume
        if hook is None:
            return

        try:
            # The same reachability rule as the server proxy: where the server cannot
            # route to container IPs, the host-mapped port is the way in.
            resolve_internal = self.app_config.proxy.resolve_internal
            endpoint = self.get_endpoint(
                sandbox_id,
                DEFAULT_EXECD_PORT,
                resolve_internal=resolve_internal,
                use_proxy_host=not resolve_internal,
            )
        except HTTPException as exc:
            # An unresolvable endpoint is one more way for the hook to fail, so
            # failurePolicy decides, as for any other failure.
            reason = exc.detail.get("message") if isinstance(exc.detail, dict) else exc.detail
            failure = HookFailure("unreachable", f"the execd endpoint could not be resolved: {reason}")
        else:
            if access_token:
                endpoint.headers = {
                    **(endpoint.headers or {}),
                    OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER: access_token,
                }
            # /ping already answers while preStart is still running, so postResume
            # waits for the lifecycle startup result (R14).
            failure = None
            if event == "postResume":
                failure = wait_for_lifecycle_startup(endpoint, startup_wait_budget(lifecycle))
            if failure is None:
                failure = run_transition_hook(
                    endpoint, event, hook.timeout_seconds or DEFAULT_HOOK_TIMEOUT_SECONDS
                )
        if failure is None:
            return
        logger.warning(
            f"sandbox={sandbox_id} | action=run {event} hook | reason={failure.reason} "
            f"| detail={failure.detail} | failurePolicy={hook.failure_policy}"
        )
        if hook.failure_policy == "Abort":
            raise _TransitionHookAborted(event, failure)

    @staticmethod
    def _hook_abort_error(aborted: _TransitionHookAborted, remains: str) -> HTTPException:
        codes = {
            "prePause": SandboxErrorCodes.LIFECYCLE_PRE_PAUSE_ABORTED,
            "postResume": SandboxErrorCodes.LIFECYCLE_POST_RESUME_ABORTED,
        }
        failure = aborted.failure
        return HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail={
                "code": codes[aborted.event],
                "message": (
                    f"lifecycle.{aborted.event} hook did not succeed ({failure.reason}): "
                    f"{failure.detail}. Sandbox remains {remains}."
                ),
            },
        )

    def _abort_resume(
        self,
        sandbox_id: str,
        container: Any,
        resumed_sidecars: list[Any],
        aborted: _TransitionHookAborted,
    ) -> None:
        """Put a sandbox back to Paused after its postResume hook aborted the resume.

        Freezes in the order of a regular pause, main first. When that cannot be
        completed the failure is reported as a 500 instead of the hook's 409.
        """
        failure = aborted.failure
        try:
            with self._docker_operation("re-pause sandbox after aborted resume", sandbox_id):
                container.pause()
        except DockerException as exc:
            self._persist_transition(sandbox_id, "Running")
            raise self._resume_rollback_error(failure, [str(exc)]) from exc

        repaused_sidecars: list[Any] = []
        for sidecar in resumed_sidecars:
            try:
                with self._docker_operation("re-pause egress sidecar after aborted resume", sandbox_id):
                    sidecar.pause()
            except DockerException as exc:
                rollback_errors = [str(exc)]
                # A frozen main container behind a running sidecar is not a valid
                # state: fall back to running instead of reporting Paused.
                for repaused_sidecar in reversed(repaused_sidecars):
                    try:
                        repaused_sidecar.unpause()
                    except DockerException as rollback_exc:
                        rollback_errors.append(str(rollback_exc))
                try:
                    container.unpause()
                except DockerException as rollback_exc:
                    rollback_errors.append(str(rollback_exc))
                else:
                    self._persist_transition(sandbox_id, "Running")
                raise self._resume_rollback_error(failure, rollback_errors) from exc
            repaused_sidecars.append(sidecar)

        self._persist_transition(sandbox_id, "Paused")
        raise self._hook_abort_error(aborted, remains="paused")

    @staticmethod
    def _resume_rollback_error(failure: HookFailure, rollback_errors: list[str]) -> HTTPException:
        return HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail={
                "code": SandboxErrorCodes.SANDBOX_RESUME_FAILED,
                "message": (
                    f"lifecycle.postResume hook did not succeed ({failure.reason}): "
                    f"{failure.detail}; rollback to paused failed: {'; '.join(rollback_errors)}"
                ),
            },
        )

    def pause_sandbox(self, sandbox_id: str) -> None:
        with self._sandbox_lifecycle_lock(sandbox_id):
            self._pause_sandbox_locked(sandbox_id)

    def _pause_sandbox_locked(self, sandbox_id: str) -> None:
        container = self._get_container_by_sandbox_id(sandbox_id)
        state = container.attrs.get("State", {})
        if not state.get("Running", False) or state.get("Paused", False):
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={
                    "code": SandboxErrorCodes.SANDBOX_NOT_RUNNING,
                    "message": "Sandbox is not in a running state.",
                },
            )

        # A paused container accepts connections but never answers, so the hook
        # has to finish before anything freezes.
        try:
            self._trigger_transition_hook(sandbox_id, "prePause", self._execd_access_token(container))
        except _TransitionHookAborted as aborted:
            raise self._hook_abort_error(aborted, remains="running") from aborted

        labels = container.attrs.get("Config", {}).get("Labels") or {}
        egress_expected = bool(labels.get(SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY))
        try:
            with self._docker_operation("query egress sidecar", sandbox_id):
                sidecars = self._get_egress_sidecars(sandbox_id)
        except DockerException as exc:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.SANDBOX_PAUSE_FAILED,
                    "message": f"Failed to query egress sidecar: {str(exc)}",
                },
            ) from exc

        try:
            with self._docker_operation("pause sandbox container", sandbox_id):
                container.pause()
        except DockerException as exc:
            self._raise_if_lifecycle_race(sandbox_id, exc, "pause")
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.SANDBOX_PAUSE_FAILED,
                    "message": f"Failed to pause sandbox container: {str(exc)}",
                },
            ) from exc
        self._persist_transition(sandbox_id, "Paused")

        if egress_expected and not sidecars:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.SANDBOX_PAUSE_FAILED,
                    "message": (
                        "Sandbox container was paused, but the expected egress sidecar was not found."
                    ),
                },
            )

        paused_sidecars: list[Any] = []
        try:
            for sidecar in sidecars:
                sidecar_state = sidecar.attrs.get("State", {})
                if sidecar_state.get("Paused", False):
                    continue
                if not sidecar_state.get("Running", False):
                    raise DockerException(
                        f"Egress sidecar {sidecar.id} is not in a running state."
                    )
                with self._docker_operation("pause egress sidecar", sandbox_id):
                    sidecar.pause()
                paused_sidecars.append(sidecar)
        except DockerException as exc:
            rollback_errors: list[str] = []
            for paused_sidecar in reversed(paused_sidecars):
                try:
                    with self._docker_operation("rollback egress sidecar pause", sandbox_id):
                        paused_sidecar.unpause()
                except DockerException as rollback_exc:
                    logger.warning(
                        f"sandbox={sandbox_id} | failed to rollback egress "
                        f"sidecar pause: {rollback_exc}"
                    )
                    rollback_errors.append(str(rollback_exc))
            try:
                with self._docker_operation("rollback sandbox pause", sandbox_id):
                    container.unpause()
            except DockerException as rollback_exc:
                logger.warning(
                    f"sandbox={sandbox_id} | failed to rollback sandbox pause: {rollback_exc}"
                )
                rollback_errors.append(str(rollback_exc))
            else:
                self._persist_transition(sandbox_id, "Running")

            message = f"Failed to pause egress sidecar: {str(exc)}"
            if rollback_errors:
                message += f"; rollback failed: {'; '.join(rollback_errors)}"
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.SANDBOX_PAUSE_FAILED,
                    "message": message,
                },
            ) from exc

    def resume_sandbox(self, sandbox_id: str) -> None:
        with self._sandbox_lifecycle_lock(sandbox_id):
            self._resume_sandbox_locked(sandbox_id)

    def _resume_sandbox_locked(self, sandbox_id: str) -> None:
        container = self._get_container_by_sandbox_id(sandbox_id)
        state = container.attrs.get("State", {})
        if not state.get("Paused", False):
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={
                    "code": SandboxErrorCodes.SANDBOX_NOT_PAUSED,
                    "message": "Sandbox is not in a paused state.",
                },
            )

        labels = container.attrs.get("Config", {}).get("Labels") or {}
        egress_expected = bool(labels.get(SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY))
        try:
            with self._docker_operation("query egress sidecar", sandbox_id):
                sidecars = self._get_egress_sidecars(sandbox_id)
        except DockerException as exc:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.SANDBOX_RESUME_FAILED,
                    "message": f"Failed to query egress sidecar: {str(exc)}",
                },
            ) from exc

        if egress_expected and not sidecars:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.SANDBOX_RESUME_FAILED,
                    "message": "The expected egress sidecar was not found; sandbox remains paused.",
                },
            )

        resumed_sidecars: list[Any] = []
        resuming_main = False
        try:
            for sidecar in sidecars:
                sidecar_state = sidecar.attrs.get("State", {})
                if not sidecar_state.get("Paused", False):
                    if sidecar_state.get("Running", False):
                        continue
                    raise DockerException(
                        f"Egress sidecar {sidecar.id} is not in a paused state."
                    )
                with self._docker_operation("resume egress sidecar", sandbox_id):
                    sidecar.unpause()
                resumed_sidecars.append(sidecar)

            resuming_main = True
            with self._docker_operation("resume sandbox container", sandbox_id):
                container.unpause()
        except DockerException as exc:
            rollback_errors: list[str] = []
            for resumed_sidecar in reversed(resumed_sidecars):
                try:
                    with self._docker_operation("rollback egress sidecar resume", sandbox_id):
                        resumed_sidecar.pause()
                except DockerException as rollback_exc:
                    logger.warning(
                        f"sandbox={sandbox_id} | failed to rollback egress "
                        f"sidecar resume: {rollback_exc}"
                    )
                    rollback_errors.append(str(rollback_exc))

            failed_component = "sandbox container" if resuming_main else "egress sidecar"
            message = f"Failed to resume {failed_component}: {str(exc)}"
            if rollback_errors:
                message += f"; rollback failed: {'; '.join(rollback_errors)}"
            elif resuming_main:
                self._raise_if_lifecycle_race(sandbox_id, exc, "resume")
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.SANDBOX_RESUME_FAILED,
                    "message": message,
                },
            ) from exc
        try:
            self._trigger_transition_hook(sandbox_id, "postResume", self._execd_access_token(container))
        except _TransitionHookAborted as aborted:
            self._abort_resume(sandbox_id, container, resumed_sidecars, aborted)
        self._persist_transition(sandbox_id, "Running")

    def get_access_renew_extend_seconds(self, sandbox_id: str) -> Optional[int]:
        try:
            container = self._get_container_by_sandbox_id(sandbox_id)
        except HTTPException:
            return None
        labels = container.attrs.get("Config", {}).get("Labels") or {}
        raw = labels.get(ACCESS_RENEW_EXTEND_SECONDS_METADATA_KEY)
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
        with self._sandbox_lifecycle_lock(sandbox_id):
            return self._renew_expiration_locked(sandbox_id, request, extend_only=extend_only)

    def _renew_expiration_locked(
        self,
        sandbox_id: str,
        request: RenewSandboxExpirationRequest,
        *,
        extend_only: bool,
    ) -> RenewSandboxExpirationResponse:
        container = self._get_container_by_sandbox_id(sandbox_id)
        new_expiration = ensure_future_expiration(request.expires_at)

        labels = container.attrs.get("Config", {}).get("Labels") or {}
        if self._has_manual_cleanup(labels):
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={
                    "code": SandboxErrorCodes.INVALID_EXPIRATION,
                    "message": f"Sandbox {sandbox_id} does not have automatic expiration enabled.",
                },
            )
        current_expiration = self._get_tracked_expiration(sandbox_id, labels)
        if current_expiration is None:
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={
                    "code": SandboxErrorCodes.INVALID_EXPIRATION,
                    "message": (
                        f"Sandbox {sandbox_id} is missing expiration metadata and cannot be renewed safely."
                    ),
                },
            )

        if extend_only and current_expiration >= new_expiration:
            return RenewSandboxExpirationResponse(expires_at=current_expiration)

        try:
            self._schedule_expiration(sandbox_id, new_expiration, persist=True)
        except (RuntimeError, OSError) as exc:
            logger.exception(f"Failed to renew expiration for sandbox {sandbox_id}")
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.INTERNAL_ERROR,
                    "message": f"Failed to renew expiration for sandbox {sandbox_id}.",
                },
            ) from exc

        return RenewSandboxExpirationResponse(expires_at=new_expiration)

    def patch_sandbox_metadata(self, sandbox_id: str, patch: PatchSandboxMetadataRequest) -> Sandbox:
        """Patch sandbox metadata via JSON Merge Patch (RFC 7396). Docker cannot update labels on running containers, so metadata is persisted to file."""
        self._validate_metadata_patch(patch)
        with self._sandbox_lifecycle_lock(sandbox_id):
            container = self._get_container_by_sandbox_id(sandbox_id)
            labels = dict(container.attrs.get("Config", {}).get("Labels") or {})
            try:
                self._metadata_store.patch(sandbox_id, labels, patch)
            except OSError as exc:
                logger.exception(f"Failed to persist metadata for sandbox {sandbox_id}")
                raise HTTPException(
                    status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                    detail={
                        "code": SandboxErrorCodes.INTERNAL_ERROR,
                        "message": f"Failed to persist metadata for sandbox {sandbox_id}.",
                    },
                ) from exc
            return self._container_to_sandbox(container, sandbox_id)
