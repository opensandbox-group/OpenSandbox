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

import logging
import os
import posixpath
from hashlib import sha256
from typing import TYPE_CHECKING, Optional
from uuid import uuid4

from docker.errors import DockerException, NotFound as DockerNotFound
from docker.models.containers import Container
from docker.types import Mount
from fastapi import HTTPException, status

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
from opensandbox_server.services.docker.metadata import LegacyVolumeReference, VolumeIdentity
from opensandbox_server.services.docker.networking import EGRESS_SIDECAR_LABEL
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

_MANAGED_VOLUME_ID_LABEL = "opensandbox.io/volume-instance-id"
_LEGACY_VOLUME_REFERENCE_FOR_LABEL = "opensandbox.io/legacy-volume-reference-for"


def _managed_volume_labels() -> dict[str, str]:
    return {SANDBOX_MANAGED_VOLUMES_LABEL: "server", _MANAGED_VOLUME_ID_LABEL: uuid4().hex}


def _legacy_volume_reference_name(sandbox_id: str, volume_name: str) -> str:
    digest = sha256(volume_name.encode()).hexdigest()[:16]
    return f"opensandbox-expiration-{sandbox_id}-{digest}"


def _legacy_volume_is_attached(volume_name: str, volume: dict, mounts: list[dict]) -> bool:
    mountpoint = volume.get("Mountpoint") or ""
    root = posixpath.normpath(mountpoint) if posixpath.isabs(mountpoint) else None
    for mount in mounts:
        if mount.get("Type") == "volume" and mount.get("Name") == volume_name:
            return True
        source = mount.get("Source") or ""
        if mount.get("Type") == "bind" and root and posixpath.isabs(source):
            if posixpath.commonpath([posixpath.normpath(source), root]) == root:
                return True
    return False


def _clean_mount_path(path: str) -> str:
    # Docker cleans container paths, including repeated leading slashes.
    return posixpath.normpath("/" + path.lstrip("/"))


class DockerVolumesMixin:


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
            # host_path:container_path[:mode]
            parts = bind.split(":")
            if len(parts) > 1:
                paths.add(_clean_mount_path(parts[1]))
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
        self, request
    ) -> tuple[dict[str, dict], list[str]]:
        """
        Validate volume backends for Docker runtime. Request definitions must
        already have passed ``_validate_volume_definitions``.

        Returns the PVC claimName → ``docker volume inspect`` cache (reused by
        ``_build_volume_binds`` to avoid a second API call) and the names of
        Docker named volumes auto-created during validation.
        """
        if not request.volumes:
            return {}, []

        allowed_prefixes = self.app_config.storage.allowed_host_paths
        pvc_inspect_cache: dict[str, dict] = {}
        auto_created_volumes: list[str] = []
        try:
            for volume in request.volumes:
                if volume.host is not None:
                    self._validate_host_volume(volume, allowed_prefixes)
                elif volume.pvc is not None:
                    vol_info, was_created = self._validate_pvc_volume(volume)
                    pvc_inspect_cache[volume.pvc.claim_name] = vol_info
                    if was_created and volume.pvc.delete_on_sandbox_termination:
                        auto_created_volumes.append(volume.pvc.claim_name)
                elif volume.ossfs is not None:
                    self._validate_ossfs_volume(volume)
        except Exception:
            # If any subsequent volume validation fails, remove volumes we
            # already auto-created so they don't leak — delete_sandbox will
            # never run for a sandbox that was never provisioned.
            self._cleanup_managed_volumes("<pre-sandbox>", auto_created_volumes)
            raise

        return pvc_inspect_cache, auto_created_volumes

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

    def _validate_pvc_volume(self, volume) -> tuple[dict, bool]:
        """
        Docker-specific validation for the PVC (named volume) backend.

        In Docker runtime, the ``pvc`` backend maps to a Docker named volume;
        ``pvc.claimName`` is used as the Docker volume name.  The volume must
        already exist unless ``createIfNotExists`` auto-creates it.

        When ``subPath`` is specified, the volume must use the ``local`` driver
        so that the host-side ``Mountpoint`` is a real filesystem path.  The
        resolved path (``Mountpoint + subPath``) is validated for path-traversal
        safety but *not* for existence, because the Mountpoint directory is
        typically owned by root and may not be stat-able by the server process.

        Returns the ``docker volume inspect`` result dict and whether the
        volume was auto-created by this call.  Raises ``HTTPException`` when
        the named volume does not exist, inspection fails, or subPath
        constraints are violated.
        """
        volume_name = volume.pvc.claim_name
        auto_created = False
        try:
            vol_info = self.docker_client.api.inspect_volume(volume_name)
        except DockerNotFound:
            if volume.pvc.create_if_not_exists:
                try:
                    self.docker_client.api.create_volume(
                        name=volume_name,
                        labels=_managed_volume_labels(),
                    )
                    logger.info(f"Auto-created Docker named volume '{volume_name}'")
                    vol_info = self.docker_client.api.inspect_volume(volume_name)
                    auto_created = True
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

            mountpoint = vol_info.get("Mountpoint", "")
            if not mountpoint:
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.PVC_SUBPATH_UNSUPPORTED_DRIVER,
                        "message": (
                            f"Volume '{volume.name}': cannot resolve subPath because "
                            f"Docker named volume '{volume_name}' has no Mountpoint."
                        ),
                    },
                )

            resolved_path = posixpath.normpath(
                posixpath.join(mountpoint, volume.sub_path)
            )

            # Require a POSIX path boundary so _data2 cannot match _data.
            mountpoint_prefix = (
                mountpoint if mountpoint.endswith("/") else mountpoint + "/"
            )
            if resolved_path != mountpoint and not resolved_path.startswith(
                mountpoint_prefix
            ):
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_SUB_PATH,
                        "message": (
                            f"Volume '{volume.name}': resolved subPath escapes the "
                            f"volume mountpoint."
                        ),
                    },
                )

            # strict=True prevents inaccessible mountpoints from silently bypassing symlink resolution.
            try:
                canonical_mountpoint = os.path.realpath(
                    mountpoint, strict=True
                )
                canonical_resolved = os.path.realpath(
                    resolved_path, strict=True
                )
                # os.path.realpath returns OS-native separators, so use
                # os.sep here (unlike the lexical check above which operates
                # on POSIX-normalised Docker Mountpoint strings).
                canonical_prefix = (
                    canonical_mountpoint
                    if canonical_mountpoint.endswith(os.sep)
                    else canonical_mountpoint + os.sep
                )
                if (
                    canonical_resolved != canonical_mountpoint
                    and not canonical_resolved.startswith(canonical_prefix)
                ):
                    raise HTTPException(
                        status_code=status.HTTP_400_BAD_REQUEST,
                        detail={
                            "code": SandboxErrorCodes.INVALID_SUB_PATH,
                            "message": (
                                f"Volume '{volume.name}': resolved subPath escapes "
                                f"the volume mountpoint after symlink resolution."
                            ),
                        },
                    )
            except OSError:
                # Cannot access volume paths (expected for non-root server).
                # Lexical validation above is still enforced; the symlink
                # check is skipped because we cannot resolve the real paths.
                pass

            # NOTE: We intentionally do NOT check os.path.exists(resolved_path)
            # here.  Docker volume Mountpoint directories (e.g.,
            # /var/lib/docker/volumes/…/_data) are typically owned by root and
            # not readable by the server process.  os.path.exists() returns
            # False when the process lacks permission to stat the path, causing
            # false-negative rejections.  If the subPath does not actually
            # exist, Docker will report the error at container creation time.

        return vol_info, auto_created

    def _build_volume_binds(
        self,
        volumes: Optional[list],
        pvc_inspect_cache: Optional[dict[str, dict]] = None,
    ) -> list[str]:
        """
        Convert Volume definitions into Docker bind/volume mount specs.

        Formats:
        - ``host``: ``/host/path[/subPath]:/container/path:ro|rw`` bind mount.
        - ``pvc`` (no subPath): ``claimName:/container/path:ro|rw`` — Docker
          treats a non-absolute source as a named volume reference.
        - ``pvc`` (with subPath): bind of the volume's host Mountpoint plus
          subPath, resolved from ``pvc_inspect_cache`` (populated by
          ``_validate_volumes``, avoiding a redundant API call and the
          validation-to-bind race window).
        - ``ossfs``: bind of the runtime-mounted OSSFS host path.
        """
        if not volumes:
            return []

        cache = pvc_inspect_cache or {}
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
                if volume.sub_path:
                    # Validation already ensured the driver is "local" and the
                    # resolved path is safe.
                    vol_info = cache.get(volume.pvc.claim_name, {})
                    mountpoint = vol_info.get("Mountpoint", "")
                    resolved = posixpath.normpath(
                        posixpath.join(mountpoint, volume.sub_path)
                    )
                    binds.append(f"{resolved}:{container_path}:{mode}")
                else:
                    binds.append(
                        f"{volume.pvc.claim_name}:{container_path}:{mode}"
                    )
            elif volume.ossfs is not None:
                _, host_path = self._resolve_ossfs_paths(volume)
                binds.append(f"{host_path}:{container_path}:{mode}")

        return binds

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
        except DockerException as exc:
            logger.warning(
                f"sandbox={sandbox_id} | failed to remove windows OEM "
                f"volume {volume_name}: {exc}"
            )

    def _get_expiration_volume_ids(
        self, sandbox_id: str, volume_names: list[str], container: Container,
    ) -> dict[str, VolumeIdentity]:
        volume_ids: dict[str, VolumeIdentity] = {}
        for name in volume_names:
            try:
                volume = self.docker_client.api.inspect_volume(name)
            except DockerNotFound:
                continue
            labels = volume.get("Labels") or {}
            if labels.get(SANDBOX_MANAGED_VOLUMES_LABEL) != "server":
                continue
            instance_id = labels.get(_MANAGED_VOLUME_ID_LABEL)
            if isinstance(instance_id, str) and instance_id:
                volume_ids[name] = instance_id
                continue
            mounts = container.attrs.get("Mounts") or []
            if volume.get("Driver") != "local" or not _legacy_volume_is_attached(name, volume, mounts):
                raise DockerException(f"Cannot verify attachment of legacy volume '{name}'")
            volume_ids[name] = self._hold_legacy_volume(sandbox_id, name)
        return volume_ids

    def _hold_legacy_volume(self, sandbox_id: str, name: str) -> LegacyVolumeReference:
        reference_name = _legacy_volume_reference_name(sandbox_id, name)
        try:
            holder = self.docker_client.containers.get(reference_name)
        except DockerNotFound:
            holder = self.docker_client.containers.create(
                "",
                name=reference_name,
                entrypoint=["/opensandbox-volume-reference"],
                network_mode="none",
                labels={
                    _LEGACY_VOLUME_REFERENCE_FOR_LABEL: sandbox_id,
                    SANDBOX_ID_LABEL: "",
                    EGRESS_SIDECAR_LABEL: "",
                },
                mounts=[Mount("/volume", name, type="volume", read_only=True, no_copy=True)],
            )
        self._verify_legacy_volume_reference(holder, sandbox_id, name)
        return {"container_id": holder.id}

    @staticmethod
    def _verify_legacy_volume_reference(holder: Container, sandbox_id: str, name: str) -> None:
        labels = holder.attrs.get("Config", {}).get("Labels") or {}
        if (
            labels.get(_LEGACY_VOLUME_REFERENCE_FOR_LABEL) != sandbox_id
            or holder.attrs.get("State", {}).get("Running")
            or not any(
                mount.get("Type") == "volume" and mount.get("Name") == name
                for mount in holder.attrs.get("Mounts") or []
            )
        ):
            raise DockerException(f"Invalid cleanup reference for legacy volume '{name}'")

    def _release_legacy_volume(
        self, sandbox_id: str, name: str, reference: LegacyVolumeReference | None,
    ) -> bool:
        identifier = (
            reference["container_id"] if reference else _legacy_volume_reference_name(sandbox_id, name)
        )
        try:
            holder = self.docker_client.containers.get(identifier)
            found = holder.id if reference else holder.name
            if found != identifier:
                return False
            self._verify_legacy_volume_reference(holder, sandbox_id, name)
            holder.remove(v=True)
        except DockerNotFound:
            return False
        return True

    def _cleanup_managed_volumes(
        self, sandbox_id: str, volume_names: list[str], *,
        expected_volume_ids: dict[str, VolumeIdentity] | None = None,
    ) -> bool:
        """
        Remove Docker named volumes that were auto-created for this sandbox.

        Only volumes whose ``opensandbox.io/volume-managed-by`` label equals
        ``"server"`` are removed.  Pre-existing volumes are never touched.
        Return false when a recorded legacy volume requires reconciliation.
        """
        complete = True
        for name in volume_names:
            if expected_volume_ids is not None and name not in expected_volume_ids:
                continue
            identity = expected_volume_ids[name] if expected_volume_ids is not None else None
            try:
                vol_info = self.docker_client.api.inspect_volume(name)
                vol_labels = vol_info.get("Labels") or {}
                if vol_labels.get(SANDBOX_MANAGED_VOLUMES_LABEL) != "server":
                    logger.debug(
                        f"sandbox={sandbox_id} | volume '{name}' not managed "
                        "by server, skipping removal"
                    )
                    continue
                instance_id = vol_labels.get(_MANAGED_VOLUME_ID_LABEL)
                if isinstance(identity, str) and instance_id != identity:
                    logger.warning(
                        f"sandbox={sandbox_id} | volume '{name}' was replaced, skipping cleanup"
                    )
                    continue
                if isinstance(identity, dict):
                    if instance_id:
                        continue
                    if not self._release_legacy_volume(sandbox_id, name, identity):
                        logger.warning(
                            f"sandbox={sandbox_id} | retaining cleanup record for legacy volume "
                            f"'{name}': original reference is missing"
                        )
                        complete = False
                        continue
                elif identity is None and not instance_id:
                    self._release_legacy_volume(sandbox_id, name, None)
                self.docker_client.api.remove_volume(name)
                logger.info(f"sandbox={sandbox_id} | removed managed volume '{name}'")
            except DockerNotFound:
                logger.debug(
                    f"sandbox={sandbox_id} | managed volume '{name}' already removed"
                )
            except DockerException as exc:
                if isinstance(identity, dict):
                    complete = False
                logger.warning(
                    f"sandbox={sandbox_id} | failed to remove managed volume '{name}': {exc}"
                )
        return complete
