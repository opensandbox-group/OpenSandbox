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

from _thread import LockType
from contextlib import contextmanager
from datetime import datetime
import json
import logging
from threading import Lock
from typing import Any, Dict, Optional
from weakref import WeakValueDictionary

from docker.errors import APIError, DockerException, ImageNotFound
from docker.types import DeviceRequest
from fastapi import HTTPException, status

from opensandbox_server.extensions import (
    apply_access_renew_extend_seconds_to_mapping,
    apply_extensions_to_mapping,
)

from opensandbox_server.api.schema import (
    CreateSandboxRequest,
    PlatformSpec,
)
from opensandbox_server.services.constants import (
    EXECD_INIT_AUTH_ENV,
    OPENSANDBOX_LIFECYCLE,
    RESERVED_LABEL_PREFIX,
    SANDBOX_EXPIRES_AT_LABEL,
    SANDBOX_ID_LABEL,
    SANDBOX_METADATA_KEYS_LABEL,
    SANDBOX_MANUAL_CLEANUP_LABEL,
    SANDBOX_PLATFORM_ARCH_LABEL,
    SANDBOX_PLATFORM_OS_LABEL,
    SANDBOX_SNAPSHOT_ID_LABEL,
    SandboxErrorCodes,
)
from opensandbox_server.services.helpers import (
    apply_execd_isolation_config,
    parse_gpu_request,
    parse_memory_limit,
    parse_nano_cpus,
)
from opensandbox_server.services.docker.runtime import (
    BOOTSTRAP_PATH,
)
from opensandbox_server.services.docker.metadata import snapshot_freeze_dir

from opensandbox_server.services.docker.port_allocator import (
    normalize_container_port_spec,
)
from opensandbox_server.services.windows_common import (
    is_windows_platform,
)
from opensandbox_server.services.docker.windows_profile import (
    fetch_execd_install_bat,
    fetch_execd_windows_binary,
    install_windows_oem_scripts,
    normalize_bootstrap_command,
    resolve_docker_platform,
)

logger = logging.getLogger(__name__)
_LIFECYCLE_LOCKS_GUARD = Lock()
_LIFECYCLE_LOCKS: WeakValueDictionary[str, LockType] = WeakValueDictionary()


def sandbox_lifecycle_lock(sandbox_id: str):
    return sandbox_lifecycle_lock_by_key(snapshot_freeze_dir(sandbox_id).name)


@contextmanager
def sandbox_lifecycle_lock_by_key(key: str):
    with _LIFECYCLE_LOCKS_GUARD:
        lock = _LIFECYCLE_LOCKS.get(key)
        if lock is None:
            lock = Lock()
            _LIFECYCLE_LOCKS[key] = lock
    with lock:
        yield


class DockerContainerOpsMixin:


    def _normalize_platform_key(self, platform: Optional[PlatformSpec]) -> str:
        if platform is None:
            return "default"
        return f"{platform.os}/{platform.arch}"

    @staticmethod
    def _normalize_arch(arch: Optional[str]) -> Optional[str]:
        if not isinstance(arch, str):
            return None
        normalized = arch.strip().lower()
        arch_aliases = {
            "x86_64": "amd64",
            "x86-64": "amd64",
            "amd64": "amd64",
            "aarch64": "arm64",
            "arm64/v8": "arm64",
            "arm64v8": "arm64",
            "arm64": "arm64",
        }
        return arch_aliases.get(normalized, normalized)

    @staticmethod
    def _normalize_os(os_value: Optional[str]) -> Optional[str]:
        if not isinstance(os_value, str):
            return None
        normalized = os_value.strip().lower()
        os_aliases = {
            "linux": "linux",
        }
        return os_aliases.get(normalized, normalized)

    def _get_daemon_platform(self) -> Optional[PlatformSpec]:
        if self._daemon_platform is not None:
            return self._daemon_platform
        try:
            info = self.docker_client.info() or {}
        except DockerException as exc:
            logger.debug(f"Failed to inspect Docker daemon platform: {exc}")
            return None
        os_value = info.get("OSType") or info.get("Os") or info.get("os")
        arch_value = info.get("Architecture") or info.get("architecture")
        if not isinstance(os_value, str) or not isinstance(arch_value, str):
            return None
        normalized_os = self._normalize_os(os_value)
        normalized_arch = self._normalize_arch(arch_value)
        if not normalized_os or not normalized_arch:
            return None
        self._daemon_platform = PlatformSpec(os=normalized_os, arch=normalized_arch)
        return self._daemon_platform


    @staticmethod
    def _platform_from_labels(labels: Dict[str, str]) -> Optional[PlatformSpec]:
        os_value = labels.get(SANDBOX_PLATFORM_OS_LABEL)
        arch_value = labels.get(SANDBOX_PLATFORM_ARCH_LABEL)
        if not isinstance(os_value, str) or not isinstance(arch_value, str):
            return None
        if not os_value or not arch_value:
            return None
        normalized_os = DockerContainerOpsMixin._normalize_os(os_value)
        normalized_arch = DockerContainerOpsMixin._normalize_arch(arch_value)
        if not normalized_os or not normalized_arch:
            return None
        return PlatformSpec(os=normalized_os, arch=normalized_arch)

    def _resolve_platform_for_container(
        self,
        container,
        labels: Dict[str, str],
        include_runtime_metadata: bool = False,
    ) -> Optional[PlatformSpec]:
        # API contract: platform is only echoed from explicit constraints.
        # Runtime image metadata is used only for internal runtime preparation.
        if include_runtime_metadata:
            image_attrs = getattr(container.image, "attrs", {}) or {}
            if isinstance(image_attrs, dict):
                os_value = image_attrs.get("Os") or image_attrs.get("os")
                arch_value = image_attrs.get("Architecture") or image_attrs.get("architecture")
            else:
                os_value = None
                arch_value = None
            if isinstance(os_value, str) and isinstance(arch_value, str) and os_value and arch_value:
                normalized_os = self._normalize_os(os_value)
                normalized_arch = self._normalize_arch(arch_value)
                if normalized_os and normalized_arch:
                    return PlatformSpec(os=normalized_os, arch=normalized_arch)
        return self._platform_from_labels(labels)


    def _update_container_labels(self, container, labels: Dict[str, str]) -> None:
        """
        Update container labels, falling back to raw API if docker-py lacks support.
        """
        try:
            container.update(labels=labels)
        except TypeError:
            # Older docker-py versions do not accept labels; call low-level API directly.
            url = self.docker_client.api._url(f"/containers/{container.id}/update")  # noqa: SLF001
            data = {"Labels": labels}
            self.docker_client.api._post_json(url, data=data)  # noqa: SLF001
        container.reload()


    def _pull_image(
        self,
        image_uri: str,
        auth_config: Optional[dict],
        sandbox_id: str,
        platform: Optional[PlatformSpec] = None,
    ) -> None:
        docker_platform = resolve_docker_platform(platform)
        try:
            with self._docker_operation(f"pull image {image_uri}", sandbox_id):
                pull_kwargs: dict[str, Any] = {"auth_config": auth_config}
                if docker_platform is not None:
                    pull_kwargs["platform"] = docker_platform
                self.docker_client.images.pull(image_uri, **pull_kwargs)
        except TypeError as exc:
            if docker_platform is not None:
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_PARAMETER,
                        "message": (
                            "The configured Docker client/daemon does not support "
                            f"platform-aware image pull for '{docker_platform}'."
                        ),
                    },
                ) from exc
            raise
        except DockerException as exc:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.IMAGE_PULL_FAILED,
                    "message": f"Failed to pull image {image_uri}: {str(exc)}",
                },
            ) from exc

    def _ensure_image_available(
        self,
        image_uri: str,
        auth_config: Optional[dict],
        sandbox_id: str,
        platform: Optional[PlatformSpec] = None,
    ) -> None:
        expected_platform = platform
        if expected_platform is not None and is_windows_platform(expected_platform):
            expected_platform = None
        if expected_platform is None:
            expected_platform = self._get_daemon_platform()
        try:
            with self._docker_operation(f"inspect image {image_uri}", sandbox_id):
                image = self.docker_client.images.get(image_uri)
                if expected_platform is None:
                    logger.debug(
                        f"Sandbox {sandbox_id} using cached image {image_uri} "
                        "without platform check (daemon platform unavailable)"
                    )
                    return
                image_attrs = getattr(image, "attrs", {}) or {}
                image_os = (image_attrs.get("Os") or image_attrs.get("os") or "").lower()
                image_arch = (
                    image_attrs.get("Architecture")
                    or image_attrs.get("architecture")
                    or ""
                ).lower()
                image_os = self._normalize_os(image_os) or image_os
                image_arch = self._normalize_arch(image_arch) or image_arch
                requested_os = self._normalize_os(expected_platform.os) or expected_platform.os.lower()
                requested_arch = (
                    self._normalize_arch(expected_platform.arch) or expected_platform.arch.lower()
                )
                if image_os != requested_os or image_arch != requested_arch:
                    logger.info(
                        f"Sandbox {sandbox_id} cached image {image_uri} platform "
                        f"mismatch (cached={image_os or 'unknown'}/{image_arch or 'unknown'}, "
                        f"requested={requested_os}/{requested_arch}); repulling"
                    )
                    self._pull_image(
                        image_uri,
                        auth_config,
                        sandbox_id,
                        expected_platform,
                    )
                    return
                logger.debug(f"Sandbox {sandbox_id} using cached image {image_uri}")
        except ImageNotFound:
            self._pull_image(
                image_uri,
                auth_config,
                sandbox_id,
                platform,
            )
        except DockerException as exc:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.IMAGE_PULL_FAILED,
                    "message": f"Failed to inspect image {image_uri}: {str(exc)}",
                },
            ) from exc


    def _build_labels_and_env(
        self,
        sandbox_id: str,
        request: CreateSandboxRequest,
        expires_at: Optional[datetime],
    ) -> tuple[dict[str, str], list[str]]:
        metadata = request.metadata or {}
        labels = {key: str(value) for key, value in metadata.items()}
        labels[SANDBOX_METADATA_KEYS_LABEL] = json.dumps(sorted(metadata))
        labels[SANDBOX_ID_LABEL] = sandbox_id
        if expires_at is None:
            labels[SANDBOX_MANUAL_CLEANUP_LABEL] = "true"
        else:
            labels[SANDBOX_EXPIRES_AT_LABEL] = expires_at.isoformat()
        if request.platform is not None:
            labels[SANDBOX_PLATFORM_OS_LABEL] = request.platform.os
            labels[SANDBOX_PLATFORM_ARCH_LABEL] = request.platform.arch
        if request.snapshot_id:
            labels[SANDBOX_SNAPSHOT_ID_LABEL] = request.snapshot_id

        apply_access_renew_extend_seconds_to_mapping(
            labels, request.extensions, lifecycle=request.lifecycle
        )
        apply_extensions_to_mapping(labels, request.extensions)

        if (
            request.lifecycle is not None
            and request.lifecycle.has_hooks
            and request.platform is not None
            and request.platform.os.strip().lower() == "windows"
        ):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        "Windows sandbox profile does not support lifecycle.preStart "
                        "or lifecycle.periodic hooks."
                    ),
                },
            )

        if request.env and any(
            k.split("=", 1)[0].upper() == EXECD_INIT_AUTH_ENV for k in request.env
        ):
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
        if request.env and any(
            k.split("=", 1)[0].upper() == OPENSANDBOX_LIFECYCLE for k in request.env
        ):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        f"Environment variable '{OPENSANDBOX_LIFECYCLE}' is reserved. "
                        "Use the lifecycle request field instead."
                    ),
                },
            )
        config = self.app_config
        env_dict = {**(config.docker.sandbox_env or {}), **(request.env or {})}
        for key in list(env_dict):
            if key.split("=", 1)[0].upper() == OPENSANDBOX_LIFECYCLE:
                del env_dict[key]
        apply_execd_isolation_config(env_dict, config.runtime.execd_isolation_config)
        if request.lifecycle is not None and request.lifecycle.has_hooks:
            # Transport hooks only. idlePolicy/renewalPolicy are control-plane
            # state; an empty payload would still overwrite hooks persisted in
            # the image/snapshot, so policy-only lifecycles inject nothing.
            env_dict[OPENSANDBOX_LIFECYCLE] = request.lifecycle.model_dump_json(
                by_alias=True,
                exclude_none=True,
                exclude={"idle_policy", "renewal_policy"},
            )
        environment = []
        for key, value in env_dict.items():
            if value is None:
                continue
            environment.append(f"{key}={value}")
        if config.runtime.execd_run_as_init:
            environment.append("EXECD_INIT=1")
        environment.append(f"OPENSANDBOX_ID={sandbox_id}")
        return labels, environment

    def _mask_inherited_system_labels(
        self,
        image_uri: str,
        labels: dict[str, str],
        sandbox_id: str,
    ) -> dict[str, str]:
        """Blank reserved labels the image would pass on to the container.

        Docker merges image labels into container labels, and a snapshot image
        keeps every label of the sandbox it was committed from (expiration,
        host ports, managed volumes, egress token, ...). Labels can be
        overridden but not removed, so set the ones this sandbox does not
        define itself to an empty value.
        """
        with self._docker_operation(f"inspect image {image_uri} labels", sandbox_id):
            image = self.docker_client.images.get(image_uri)
        image_labels = ((image.attrs or {}).get("Config") or {}).get("Labels") or {}
        masked = dict(labels)
        for key in image_labels:
            if key.startswith(RESERVED_LABEL_PREFIX) and key not in masked:
                masked[key] = ""
        return masked

    def _resolve_image_auth(
        self, request: CreateSandboxRequest, sandbox_id: str
    ) -> tuple[str, Optional[dict]]:
        image_uri = request.image.uri
        auth_config = None
        if request.image.auth:
            auth_config = {
                "username": request.image.auth.username,
                "password": request.image.auth.password,
            }
        self._ensure_image_available(image_uri, auth_config, sandbox_id, request.platform)
        return image_uri, auth_config

    def _resolve_resource_limits(
        self, request: CreateSandboxRequest
    ) -> tuple[Optional[int], Optional[int], Optional[int], Optional[int]]:
        resource_limits = (request.resource_limits.root if request.resource_limits else None) or {}
        # `disk` is the canonical writable-layer quota key; `storage` and
        # `ephemeral-storage` are accepted as aliases with the same precedence the
        # Windows profile resolves them, so callers can move between runtimes
        # without changing keys.
        for alias in ("storage", "ephemeral-storage"):
            if "disk" not in resource_limits and alias in resource_limits:
                resource_limits = {**resource_limits, "disk": resource_limits[alias]}
        resolved: dict[str, Optional[int]] = {}
        for key, parser in (
            ("memory", parse_memory_limit),
            ("cpu", parse_nano_cpus),
            ("gpu", parse_gpu_request),
            ("disk", parse_memory_limit),
        ):
            if key not in resource_limits:
                resolved[key] = None
                continue
            value = resource_limits[key]
            try:
                parsed = parser(value)
            except ValueError:
                parsed = None
            if parsed is None or (parsed <= 0 and not (key == "gpu" and parsed == -1)):
                value_preview = repr(value[:80])
                if len(value) > 80:
                    value_preview += f"... ({len(value)} characters)"
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_PARAMETER,
                        "message": f"Invalid resourceLimits.{key}: {value_preview}; must resolve to a "
                        + ("positive device count or 'all'." if key == "gpu" else "positive resource limit."),
                    },
                )
            resolved[key] = parsed
        return resolved["memory"], resolved["cpu"], resolved["gpu"], resolved["disk"]

    def _profile_security_opts(self) -> list[str]:
        """Return the ``security_opt`` entries for the configured AppArmor/seccomp profiles.

        Shared by every container the server creates (sandbox containers and the execd
        cache container) so that ``[docker] apparmor_profile`` / ``seccomp_profile`` apply
        uniformly.
        """
        docker_cfg = self.app_config.docker
        opts: list[str] = []
        if docker_cfg.apparmor_profile:
            opts.append(f"apparmor={docker_cfg.apparmor_profile}")
        if docker_cfg.seccomp_profile:
            opts.append(f"seccomp={docker_cfg.seccomp_profile}")
        return opts

    def _base_host_config_kwargs(
        self,
        mem_limit: Optional[int],
        nano_cpus: Optional[int],
        network_mode: str,
        gpu_count: Optional[int] = None,
        disk_quota: Optional[int] = None,
    ) -> Dict[str, Any]:
        host_config_kwargs: Dict[str, Any] = {"network_mode": network_mode}
        security_opts: list[str] = []
        docker_cfg = self.app_config.docker
        if docker_cfg.no_new_privileges:
            security_opts.append("no-new-privileges=true")
        security_opts.extend(self._profile_security_opts())
        if security_opts:
            host_config_kwargs["security_opt"] = security_opts
        if docker_cfg.drop_capabilities:
            host_config_kwargs["cap_drop"] = docker_cfg.drop_capabilities
        if docker_cfg.pids_limit is not None:
            host_config_kwargs["pids_limit"] = docker_cfg.pids_limit
        if mem_limit is not None:
            host_config_kwargs["mem_limit"] = mem_limit
        if nano_cpus is not None:
            host_config_kwargs["nano_cpus"] = nano_cpus
        if gpu_count is not None:
            # Honors host toolchains such as nvidia-container-toolkit. The Docker
            # Engine returns a clear error at container create time if the host
            # cannot satisfy the request, so failure is surfaced rather than silent.
            host_config_kwargs["device_requests"] = [
                DeviceRequest(count=gpu_count, capabilities=[["gpu"]])
            ]
        if disk_quota is not None:
            # Bounds the container's writable layer (upper dir) via HostConfig
            # StorageOpt; bind mounts, named volumes, and read-only image layers
            # are not covered. The quota is sent in bytes so the value is
            # storage-driver independent. If the node's storage driver cannot
            # enforce it (for example overlay2 without pquota), the Engine fails
            # the create call and _create_and_start_container maps that to a 400
            # instead of silently ignoring the request.
            host_config_kwargs["storage_opt"] = {"size": str(disk_quota)}
        if self.docker_runtime:
            logger.info(
                f"Using Docker runtime '{self.docker_runtime}' for container creation"
            )
            host_config_kwargs["runtime"] = self.docker_runtime
        return host_config_kwargs

    def _create_and_start_container(
        self,
        sandbox_id: str,
        image_uri: str,
        bootstrap_command: list[str],
        labels: dict[str, str],
        environment: list[str],
        host_config_kwargs: Dict[str, Any],
        exposed_ports: Optional[list[str]],
        platform: Optional[PlatformSpec],
        unconfine_system_paths: bool = False,
    ):
        requested_windows_platform = is_windows_platform(platform)
        bootstrap_command = normalize_bootstrap_command(
            bootstrap_command,
            requested_windows_platform,
        )
        docker_platform = resolve_docker_platform(platform)

        host_config = self.docker_client.api.create_host_config(**host_config_kwargs)
        if unconfine_system_paths:
            host_config["MaskedPaths"] = []
            host_config["ReadonlyPaths"] = []
        container = None
        container_id: Optional[str] = None
        try:
            labels = self._mask_inherited_system_labels(image_uri, labels, sandbox_id)
            with self._docker_operation("create sandbox container", sandbox_id):
                container_kwargs = {
                    "image": image_uri,
                    "command": bootstrap_command,
                    "ports": (
                        [normalize_container_port_spec(p) for p in exposed_ports]
                        if exposed_ports
                        else None
                    ),
                    "name": f"sandbox-{sandbox_id}",
                    "environment": environment,
                    "labels": labels,
                    "host_config": host_config,
                }
                if not requested_windows_platform:
                    container_kwargs["entrypoint"] = [BOOTSTRAP_PATH]
                if docker_platform is not None:
                    container_kwargs["platform"] = docker_platform

                response = self.docker_client.api.create_container(**container_kwargs)
            container_id = response.get("Id")
            if not container_id:
                raise HTTPException(
                    status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                    detail={
                        "code": SandboxErrorCodes.CONTAINER_START_FAILED,
                        "message": "Docker did not return a container ID.",
                    },
                )
            container = self.docker_client.containers.get(container_id)
            runtime_platform = self._resolve_platform_for_container(
                container,
                labels,
                include_runtime_metadata=True,
            )
            if requested_windows_platform:
                install_bat_bytes = fetch_execd_install_bat(
                    docker_client=self.docker_client,
                    execd_image=self.execd_image,
                    cache=self._windows_profile_cache,
                    cache_lock=self._execd_archive_lock,
                    docker_operation=self._docker_operation,
                    logger=logger,
                )
                execd_windows_bin_bytes = fetch_execd_windows_binary(
                    docker_client=self.docker_client,
                    execd_image=self.execd_image,
                    cache=self._windows_profile_cache,
                    cache_lock=self._execd_archive_lock,
                    docker_operation=self._docker_operation,
                    logger=logger,
                )
                install_windows_oem_scripts(
                    container=container,
                    sandbox_id=sandbox_id,
                    install_bat_bytes=install_bat_bytes,
                    execd_windows_bin_bytes=execd_windows_bin_bytes,
                    ensure_directory=self._ensure_directory,
                    docker_operation=self._docker_operation,
                )
                logger.info(
                    f"sandbox={sandbox_id} | skip linux bootstrap/runtime "
                    "injection for windows profile"
                )
            else:
                self._prepare_sandbox_runtime(container, sandbox_id, runtime_platform)
            with self._docker_operation("start sandbox container", sandbox_id):
                container.start()
            return container
        except Exception as exc:
            if container is not None:
                try:
                    with self._docker_operation("cleanup sandbox container", sandbox_id):
                        container.remove(force=True)
                except DockerException as cleanup_exc:
                    logger.warning(
                        f"Failed to cleanup container for sandbox {sandbox_id}: {cleanup_exc}"
                    )
            elif container_id:
                try:
                    with self._docker_operation("cleanup sandbox container (API)", sandbox_id):
                        self.docker_client.api.remove_container(container_id, force=True)
                except DockerException as cleanup_exc:
                    logger.warning(
                        f"Failed to cleanup container for sandbox {sandbox_id}: {cleanup_exc}"
                    )

            if isinstance(exc, HTTPException):
                raise exc
            if isinstance(exc, TypeError) and docker_platform is not None:
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_PARAMETER,
                        "message": (
                            "The configured Docker client/daemon does not support "
                            f"platform-aware container create for '{docker_platform}'."
                        ),
                    },
                ) from exc

            if isinstance(exc, APIError) and "storage-opt" in str(exc):
                # The Engine rejects HostConfig.StorageOpt when the node's storage
                # driver cannot enforce a writable-layer quota (for example
                # overlay2 over ext4, or XFS without pquota). Fail fast with a
                # clear 400 instead of silently dropping resourceLimits.disk.
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_PARAMETER,
                        "message": (
                            "The Docker daemon rejected resourceLimits.disk: "
                            f"{str(exc)}. The node's Docker storage driver must "
                            "support writable-layer quotas (for example overlay2 "
                            "on XFS with pquota, devicemapper, or zfs)."
                        ),
                    },
                ) from exc

            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.CONTAINER_START_FAILED,
                    "message": f"Failed to create or start container: {str(exc)}",
                },
            ) from exc
