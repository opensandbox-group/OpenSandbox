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

from contextlib import AbstractContextManager
import logging
import os
import posixpath
from typing import TYPE_CHECKING, Any, Optional

from docker.errors import DockerException, NotFound as DockerNotFound
from fastapi import HTTPException, status
from requests.exceptions import RequestException

from opensandbox_server.extensions.keys import (
    BOOTSTRAP_EXECD_ISOLATION_KEY,
    ISOLATION_UPPER_MOUNT_PATH,
)
from opensandbox_server.services.constants import (
    SANDBOX_ID_LABEL,
    SANDBOX_MANAGED_VOLUMES_LABEL,
    SANDBOX_PLATFORM_OS_LABEL,
    SandboxErrorCodes,
)
from opensandbox_server.services.docker.windows_profile import (
    WINDOWS_OEM_MOUNT_PATH,
    WINDOWS_OEM_VOLUME_PREFIX,
)
from opensandbox_server.services.validators import (
    ensure_valid_host_path,
    ensure_volumes_valid,
)
from opensandbox_server.services.windows_common import is_windows_platform

if TYPE_CHECKING:
    from opensandbox_server.api.schema import CreateSandboxRequest

logger = logging.getLogger(__name__)

# Older daemons ignore ``VolumeOptions.Subpath`` and mount the whole volume.
VOLUME_SUBPATH_MIN_API_VERSION = (1, 45)


def _clean_mount_path(path: str) -> str:
    # Docker cleans container paths, including repeated leading slashes.
    return posixpath.normpath("/" + path.lstrip("/"))


def _parse_bind_container_path(bind: str) -> Optional[str]:
    """Extract container destination from ``host_path:container_path[:mode]``."""
    if len(bind) >= 3 and bind[0].isalpha() and bind[1] == ":" and bind[2] in ("/", "\\"):
        parts = bind[2:].split(":")
        return parts[1] if len(parts) > 1 and parts[1] else None
    parts = bind.split(":")
    return parts[1] if len(parts) > 1 and parts[1] else None


class DockerVolumesMixin:
    if TYPE_CHECKING:
        from opensandbox_server.config import AppConfig

        app_config: AppConfig
        docker_client: Any

        def _validate_ossfs_volume(self, *args: Any, **kwargs: Any) -> None: ...
        def _resolve_ossfs_paths(self, *args: Any, **kwargs: Any) -> tuple[str, str]: ...
        def _docker_operation(
            self, action: str, sandbox_id: Optional[str] = None
        ) -> AbstractContextManager[object]: ...


    def _validate_volume_definitions(self, request: CreateSandboxRequest) -> None:
        """Validate request volumes before filesystem changes or Docker API calls."""
        if not request.volumes:
            return

        allowed_prefixes = self.app_config.storage.allowed_host_paths
        ensure_volumes_valid(request.volumes, allowed_host_prefixes=allowed_prefixes)

        seen_mount_paths = self._server_mount_paths(request)
        for volume in request.volumes:
            if ":" in volume.mount_path:
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_MOUNT_PATH,
                        "message": (
                            f"Volume '{volume.name}': mount path '{volume.mount_path}' "
                            "contains ':', which is not supported by the Docker runtime."
                        ),
                    },
                )
            mount_path = _clean_mount_path(volume.mount_path)
            # Docker's root check also reads a backslash as "/"; its duplicate check does not.
            root_path = posixpath.normpath("/" + volume.mount_path.replace("\\", "/").lstrip("/"))
            if root_path == "/":
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_MOUNT_PATH,
                        "message": (
                            f"Volume '{volume.name}': mount path '{volume.mount_path}' "
                            "resolves to '/', which is not supported by the Docker runtime."
                        ),
                    },
                )
            if mount_path in seen_mount_paths:
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_MOUNT_PATH,
                        "message": (
                            f"Duplicate mount path '{mount_path}'. Each volume must have "
                            "a unique mount destination in the Docker runtime, including "
                            "paths the server mounts itself."
                        ),
                    },
                )
            seen_mount_paths.add(mount_path)

    def _server_mount_paths(self, request: CreateSandboxRequest) -> set[str]:
        """Container paths the server mounts itself for this request."""
        paths: set[str] = set()
        for bind in self.app_config.docker.sandbox_binds or []:
            container_path = _parse_bind_container_path(bind)
            if container_path:
                paths.add(_clean_mount_path(container_path))
        if (request.extensions or {}).get(BOOTSTRAP_EXECD_ISOLATION_KEY) == "enable":
            paths.add(ISOLATION_UPPER_MOUNT_PATH)
        if is_windows_platform(request.platform):
            paths.add(WINDOWS_OEM_MOUNT_PATH)
        return paths

    @staticmethod
    def _has_volume_at(request: CreateSandboxRequest, path: str) -> bool:
        """Whether a request volume mounts at ``path`` once Docker cleans it."""
        return any(
            _clean_mount_path(volume.mount_path) == path
            for volume in request.volumes or []
        )

    def _validate_volumes(
        self, request, sandbox_id: str, rollback_volumes: Optional[list[str]] = None
    ) -> list[str]:
        """
        Validate volume backends for Docker runtime. Request definitions must
        already have passed ``_validate_volume_definitions``.

        Record all newly owned volumes for mount rollback. Return only the
        names of volumes to delete on sandbox termination.
        """
        if not request.volumes:
            return []

        allowed_prefixes = self.app_config.storage.allowed_host_paths
        if rollback_volumes is None:
            rollback_volumes = []
        delete_on_termination: list[str] = []
        try:
            for volume in request.volumes:
                if volume.host is not None:
                    self._validate_host_volume(volume, allowed_prefixes)
                elif volume.pvc is not None:
                    _, was_created = self._validate_pvc_volume(
                        volume, sandbox_id, rollback_volumes=rollback_volumes
                    )
                    if was_created and volume.pvc.delete_on_sandbox_termination:
                        delete_on_termination.append(volume.pvc.claim_name)
                elif volume.ossfs is not None:
                    self._validate_ossfs_volume(volume)
        except Exception:
            # No sandbox was provisioned, so the termination policy does not apply.
            self._cleanup_managed_volumes(sandbox_id, rollback_volumes)
            raise

        return delete_on_termination

    @staticmethod
    def _validate_host_volume(volume, allowed_prefixes: Optional[list[str]]) -> None:
        """
        Docker-specific validation for host bind mount volumes.

        Validates that the resolved host path (host.path + optional subPath)
        remains within allowed prefixes — including symlink resolution — then
        ensures the directory exists on the filesystem, creating it automatically
        if it does not.

        Raises:
            HTTPException: When the resolved path is invalid or cannot be created.
        """
        resolved_path = volume.host.path
        if volume.sub_path:
            resolved_path = os.path.normpath(os.path.join(resolved_path, volume.sub_path))

        # Defense in depth: re-validate the resolved path against the
        # allowlist.  Even though sub_path traversal (../) is blocked by
        # ensure_valid_sub_path(), normalizing and re-checking prevents
        # any edge-case bypass.
        if allowed_prefixes and resolved_path != volume.host.path:
            ensure_valid_host_path(resolved_path, allowed_prefixes)

        # ── Symlink-aware allowlist check ──
        # os.path.normpath and ensure_valid_host_path only perform lexical
        # checks.  A symlink within a whitelisted directory (e.g.
        # /data/opensandbox/link -> /) would pass lexical validation but
        # Docker resolves the symlink when creating the bind mount, escaping
        # the allowed prefix.  Resolve both the host path and the allowed
        # prefixes with realpath to detect this.
        if allowed_prefixes:
            canonical = os.path.realpath(resolved_path)
            canonical_prefixes = [os.path.realpath(p) for p in allowed_prefixes]
            if canonical != resolved_path or canonical_prefixes != allowed_prefixes:
                ensure_valid_host_path(canonical, canonical_prefixes)

        # Allow existing host files (for example ISO binds to /boot.iso)
        # without attempting directory creation.
        if os.path.isfile(resolved_path):
            return

        try:
            os.makedirs(resolved_path, exist_ok=True)
        except OSError as e:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.HOST_PATH_CREATE_FAILED,
                    "message": (
                        f"Volume '{volume.name}': could not ensure host path "
                        f"directory exists at '{resolved_path}': {type(e).__name__}"
                    ),
                },
            )

    def _validate_pvc_volume(
        self, volume, sandbox_id: str, *, rollback_volumes: list[str]
    ) -> tuple[dict, bool]:
        """
        Docker-specific validation for the PVC (named volume) backend.

        In Docker runtime, the ``pvc`` backend maps to a Docker named volume;
        ``pvc.claimName`` is used as the Docker volume name.  The volume must
        already exist unless ``createIfNotExists`` auto-creates it.

        When ``subPath`` is specified, the volume must use the ``local`` driver
        and the Docker API must support volume subpath mounts, so that the
        daemon resolves the path inside the volume.

        Returns the Docker volume details and whether the volume was
        auto-created by this call.  Raises ``HTTPException`` when
        the named volume does not exist, inspection fails, or subPath
        constraints are violated.
        """
        # Checked before createIfNotExists so a rejected request leaves no volume behind.
        if volume.sub_path:
            self._ensure_volume_subpath_supported(volume)

        volume_name = volume.pvc.claim_name
        auto_created = False
        try:
            vol_info = self.docker_client.api.inspect_volume(volume_name)
        except DockerNotFound:
            if volume.pvc.create_if_not_exists:
                try:
                    vol_info = self.docker_client.api.create_volume(
                        name=volume_name,
                        labels={
                            SANDBOX_MANAGED_VOLUMES_LABEL: "server",
                            SANDBOX_ID_LABEL: sandbox_id,
                        },
                    )
                    # Docker returns the existing volume if another request created it first.
                    vol_labels = vol_info.get("Labels") or {}
                    auto_created = vol_labels.get(SANDBOX_ID_LABEL) == sandbox_id
                    if auto_created:
                        # The subPath driver check can still reject this volume.
                        rollback_volumes.append(volume_name)
                        logger.info(f"Auto-created Docker named volume '{volume_name}'")
                except DockerException as create_exc:
                    raise HTTPException(
                        status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                        detail={
                            "code": SandboxErrorCodes.PVC_VOLUME_INSPECT_FAILED,
                            "message": (
                                f"Volume '{volume.name}': failed to auto-create Docker "
                                f"named volume '{volume_name}': {create_exc}"
                            ),
                        },
                    ) from create_exc
            else:
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.PVC_VOLUME_NOT_FOUND,
                        "message": (
                            f"Volume '{volume.name}': Docker named volume '{volume_name}' "
                            "does not exist. Named volumes must be created before sandbox "
                            "creation (e.g., 'docker volume create <name>')."
                        ),
                    },
                )
        except DockerException as exc:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.PVC_VOLUME_INSPECT_FAILED,
                    "message": (
                        f"Volume '{volume.name}': failed to inspect Docker named volume "
                        f"'{volume_name}': {exc}"
                    ),
                },
            ) from exc

        if volume.sub_path:
            driver = vol_info.get("Driver", "")
            if driver != "local":
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.PVC_SUBPATH_UNSUPPORTED_DRIVER,
                        "message": (
                            f"Volume '{volume.name}': subPath is only supported for "
                            f"Docker named volumes using the 'local' driver, but "
                            f"volume '{volume_name}' uses driver '{driver}'."
                        ),
                    },
                )

        return vol_info, auto_created

    def _ensure_volume_subpath_supported(self, volume) -> None:
        """Reject ``subPath`` unless the Docker API in use resolves it in the daemon."""
        version = getattr(self.docker_client.api, "api_version", None)
        parts = version.split(".") if isinstance(version, str) else []
        try:
            supported = (int(parts[0]), int(parts[1])) >= VOLUME_SUBPATH_MIN_API_VERSION
        except (IndexError, ValueError):
            supported = False
        if not supported:
            required = ".".join(str(part) for part in VOLUME_SUBPATH_MIN_API_VERSION)
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.VOLUME_SUBPATH_UNSUPPORTED,
                    "message": (
                        f"Volume '{volume.name}': subPath requires Docker Engine API "
                        f"{required} or newer (Docker Engine 26.0+)."
                    ),
                },
            )

    def _build_volume_binds(self, volumes: Optional[list]) -> list[str]:
        """
        Convert Volume definitions into Docker bind/volume mount specs.

        Formats:
        - ``host``: ``/host/path[/subPath]:/container/path:ro|rw`` bind mount.
        - ``pvc`` (no subPath): ``claimName:/container/path:ro|rw`` — Docker
          treats a non-absolute source as a named volume reference.
        - ``pvc`` (with subPath): none; see ``_build_volume_mounts``.
        - ``ossfs``: bind of the runtime-mounted OSSFS host path.
        """
        if not volumes:
            return []

        binds: list[str] = []
        for volume in volumes:
            container_path = volume.mount_path
            mode = "ro" if volume.read_only else "rw"

            if volume.host is not None:
                host_path = volume.host.path
                if volume.sub_path:
                    host_path = os.path.normpath(
                        os.path.join(host_path, volume.sub_path)
                    )
                binds.append(f"{host_path}:{container_path}:{mode}")

            elif volume.pvc is not None:
                if not volume.sub_path:
                    binds.append(
                        f"{volume.pvc.claim_name}:{container_path}:{mode}"
                    )
            elif volume.ossfs is not None:
                _, host_path = self._resolve_ossfs_paths(volume)
                binds.append(f"{host_path}:{container_path}:{mode}")

        return binds

    @staticmethod
    def _build_volume_mounts(volumes: Optional[list]) -> list[dict]:
        """
        Build Docker mount specs for named volumes mounted with a ``subPath``.

        ``NoCopy`` keeps image content out of the volume, as the bind mount
        this replaces did.
        """
        mounts: list[dict] = []
        for volume in volumes or []:
            if volume.pvc is not None and volume.sub_path:
                mounts.append(
                    {
                        "Type": "volume",
                        "Source": volume.pvc.claim_name,
                        "Target": volume.mount_path,
                        "ReadOnly": bool(volume.read_only),
                        "VolumeOptions": {"NoCopy": True, "Subpath": volume.sub_path},
                    }
                )
        return mounts

    def _cleanup_windows_oem_volume(
        self,
        sandbox_id: str,
        labels: Optional[dict[str, str]],
    ) -> None:
        """Best-effort cleanup for windows profile OEM named volume."""
        if labels is not None and labels.get(SANDBOX_PLATFORM_OS_LABEL) != "windows":
            return

        volume_name = f"{WINDOWS_OEM_VOLUME_PREFIX}-{sandbox_id}"
        try:
            with self._docker_operation("remove windows oem volume", sandbox_id):
                self.docker_client.api.remove_volume(volume_name)
        except DockerNotFound:
            return
        except (DockerException, RequestException) as exc:
            logger.warning(
                f"sandbox={sandbox_id} | failed to remove windows OEM "
                f"volume {volume_name}: {exc}"
            )

    def _cleanup_managed_volumes(self, sandbox_id: str, volume_names: list[str]) -> None:
        """
        Remove Docker named volumes that were auto-created for this sandbox.

        Only volumes whose ``opensandbox.io/volume-managed-by`` label equals
        ``"server"`` are removed.  Pre-existing volumes are never touched.
        Errors are logged but do not propagate — volume cleanup is best-effort.
        """
        for name in volume_names:
            try:
                vol_info = self.docker_client.api.inspect_volume(name)
                vol_labels = vol_info.get("Labels") or {}
                # Legacy and runtime volumes have no sandbox ID label.
                if (
                    vol_labels.get(SANDBOX_MANAGED_VOLUMES_LABEL) != "server"
                    or vol_labels.get(SANDBOX_ID_LABEL, sandbox_id) != sandbox_id
                ):
                    logger.debug(
                        f"sandbox={sandbox_id} | volume '{name}' not managed "
                        "by this sandbox, skipping removal"
                    )
                    continue
                self.docker_client.api.remove_volume(name)
                logger.info(f"sandbox={sandbox_id} | removed managed volume '{name}'")
            except DockerNotFound:
                logger.debug(
                    f"sandbox={sandbox_id} | managed volume '{name}' already removed"
                )
            except (DockerException, RequestException) as exc:
                logger.warning(
                    f"sandbox={sandbox_id} | failed to remove managed volume '{name}': {exc}"
                )
