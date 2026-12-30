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

import io
import logging
import posixpath
import tarfile
import time
from contextlib import AbstractContextManager, ExitStack, suppress
from threading import Lock
from typing import TYPE_CHECKING, Any, Optional
from uuid import uuid4

from docker.errors import DockerException, NotFound as DockerNotFound
from fastapi import HTTPException, status

from opensandbox_server.api.schema import PlatformSpec
from opensandbox_server.services.constants import SandboxErrorCodes

logger = logging.getLogger(__name__)

OPENSANDBOX_DIR = "/opt/opensandbox"
# Use posixpath for container-internal paths so they always use forward slashes,
# even when the server runs on Windows.
EXECED_INSTALL_PATH = posixpath.join(OPENSANDBOX_DIR, "execd")
BOOTSTRAP_PATH = posixpath.join(OPENSANDBOX_DIR, "bootstrap.sh")
# Default EXECD_ENVS file, see bootstrap.sh.
ENV_FILE_PATH = posixpath.join(OPENSANDBOX_DIR, ".env")
# The caller chooses the image, and /etc/passwd can be anything there, even a link to
# the root directory, so only this much of it is read.
PASSWD_MAX_BYTES = 1024 * 1024
SESSION_GATE_SOURCE_PATH = "/usr/local/libexec/opensandbox-session-gate"
SESSION_GATE_INSTALL_PATH = posixpath.join(OPENSANDBOX_DIR, "opensandbox-session-gate")
LAUNCHER_SOURCE_PATH = "/usr/local/libexec/opensandbox-launcher"
LAUNCHER_INSTALL_PATH = posixpath.join(OPENSANDBOX_DIR, "opensandbox-launcher")


class DockerRuntimeMixin:
    if TYPE_CHECKING:
        docker_client: Any
        docker_runtime: Optional[str]
        execd_image: str
        network_mode: str
        _execd_archive_lock: Lock
        _execd_archive_cache: dict[str, bytes]
        _bootstrap_script_cache: dict[str, bytes]
        _bwrap_archive_cache: dict[str, Optional[bytes]]
        _session_gate_archive_cache: dict[str, Optional[bytes]]
        _launcher_archive_cache: dict[str, Optional[bytes]]

        def _normalize_platform_key(self, platform: Optional[PlatformSpec]) -> str: ...
        def _ensure_image_available(self, *args: Any, **kwargs: Any) -> None: ...
        def _docker_operation(
            self, action: str, sandbox_id: Optional[str] = None
        ) -> AbstractContextManager[object]: ...
        def _profile_security_opts(self) -> list[str]: ...


    def _fetch_execd_archive(self, platform: Optional[PlatformSpec] = None) -> bytes:
        """Fetch (and memoize) the execd archive by effective target platform."""
        cache_key = self._normalize_platform_key(platform)
        if cache_key in self._execd_archive_cache:
            return self._execd_archive_cache[cache_key]

        with self._execd_archive_lock, ExitStack() as cleanup:
            # Double-check locking to ensure only one thread initializes the cache
            if cache_key in self._execd_archive_cache:
                return self._execd_archive_cache[cache_key]

            docker_platform = None
            if platform is not None:
                docker_platform = f"{platform.os}/{platform.arch}"
            try:
                self._ensure_image_available(
                    self.execd_image,
                    auth_config=None,
                    sandbox_id=f"execd-cache:{cache_key}",
                    platform=platform,
                )

                with self._docker_operation("execd cache create container", "execd-cache"):
                    create_kwargs: dict[str, Any] = {
                        "image": self.execd_image,
                        "command": ["tail", "-f", "/dev/null"],
                        "name": f"sandbox-execd-{uuid4()}",
                        "detach": True,
                        "auto_remove": False,
                        # Pass the configured network mode explicitly. Without it the Docker
                        # API falls back to `bridge`, which fails on hosts where netavark
                        # cannot apply its ruleset (e.g. rootless podman in WSL2) even when
                        # the sandbox itself is configured for a working mode like `pasta`.
                        "network_mode": self.network_mode,
                    }
                    # Honor the same [docker] security profiles and [secure_runtime] OCI
                    # runtime as sandbox containers. Without this, a host whose default
                    # seccomp/AppArmor profile blocks the execd image can not be fixed
                    # through configuration: this container is created first, fails to
                    # start, and no sandbox can ever be created.
                    security_opt = self._profile_security_opts()
                    if security_opt:
                        create_kwargs["security_opt"] = security_opt
                    if self.docker_runtime:
                        create_kwargs["runtime"] = self.docker_runtime
                    if docker_platform is not None:
                        create_kwargs["platform"] = docker_platform
                    container = self.docker_client.containers.create(**create_kwargs)
                    cleanup.callback(self._remove_execd_cache_container, container)
                with self._docker_operation("execd cache start container", "execd-cache"):
                    container.start()
                    container.reload()
                    logger.info(
                        f"Created sandbox execd archive for container {container.id}"
                    )
            except TypeError as exc:
                if docker_platform is not None:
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
                raise
            except DockerException as exc:
                raise HTTPException(
                    status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                    detail={
                        "code": SandboxErrorCodes.EXECD_START_FAILED,
                        "message": f"Failed to start execd container: {str(exc)}",
                    },
                ) from exc

            try:
                with self._docker_operation("execd cache read archive", "execd-cache"):
                    stream, _ = container.get_archive("/execd")
                    data = b"".join(stream)
                # Also cache the full bootstrap.sh while the container is running.
                if cache_key not in self._bootstrap_script_cache:
                    with self._docker_operation("execd cache read bootstrap", "execd-cache"):
                        bs_stream, _ = container.get_archive("/bootstrap.sh")
                        self._bootstrap_script_cache[cache_key] = b"".join(bs_stream)
                # Cache bwrap binary (best-effort — may not exist in older images).
                if cache_key not in self._bwrap_archive_cache:
                    try:
                        with self._docker_operation("execd cache read bwrap", "execd-cache"):
                            bwrap_stream, _ = container.get_archive("/usr/local/bin/bwrap")
                            self._bwrap_archive_cache[cache_key] = b"".join(bwrap_stream)
                    except DockerNotFound:
                        logger.warning("bwrap not found in execd image — isolation will be unavailable, upgrade execd image to v1.1.0+")
                # Cache the native workload gate independently so older execd
                # images remain usable for legacy, non-lifecycle isolation.
                if cache_key not in self._session_gate_archive_cache:
                    try:
                        with self._docker_operation(
                            "execd cache read session gate", "execd-cache"
                        ):
                            gate_stream, _ = container.get_archive(
                                SESSION_GATE_SOURCE_PATH
                            )
                            self._session_gate_archive_cache[cache_key] = b"".join(
                                gate_stream
                            )
                    except DockerNotFound:
                        logger.warning(
                            "session workload gate not found in execd image — "
                            "gated isolated-session lifecycle will be unavailable"
                        )
                # Cache the hardening launcher (best-effort; older images do
                # not contain it, which degrades [hardening] to unavailable).
                if cache_key not in self._launcher_archive_cache:
                    try:
                        with self._docker_operation(
                            "execd cache read launcher", "execd-cache"
                        ):
                            launcher_stream, _ = container.get_archive(
                                LAUNCHER_SOURCE_PATH
                            )
                            self._launcher_archive_cache[cache_key] = b"".join(
                                launcher_stream
                            )
                    except DockerNotFound:
                        logger.warning(
                            "hardening launcher not found in execd image — "
                            "[hardening] will degrade to unavailable"
                        )
            except DockerException as exc:
                raise HTTPException(
                    status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                    detail={
                        "code": SandboxErrorCodes.EXECD_DISTRIBUTION_FAILED,
                        "message": f"Failed to read execd artifacts: {str(exc)}",
                    },
                ) from exc

            self._execd_archive_cache[cache_key] = data
            logger.info(f"Dumped execd archive to memory for platform key {cache_key}")
            return data

    def _remove_execd_cache_container(self, container) -> None:
        try:
            with self._docker_operation("execd cache cleanup container", "execd-cache"):
                container.remove(force=True)
        except DockerException as exc:
            logger.warning(f"Failed to remove temporary execd container: {exc}")

    def _ensure_directory(self, container, path: str, sandbox_id: Optional[str] = None) -> None:
        if not path or path == "/":
            return
        normalized_path = path.rstrip("/")
        if not normalized_path:
            return
        tar_stream = io.BytesIO()
        with tarfile.open(fileobj=tar_stream, mode="w") as tar:
            dir_info = tarfile.TarInfo(name=normalized_path.lstrip("/"))
            dir_info.type = tarfile.DIRTYPE
            dir_info.mode = 0o755
            dir_info.mtime = int(time.time())
            tar.addfile(dir_info)
        tar_stream.seek(0)
        try:
            with self._docker_operation(f"ensure directory {normalized_path}", sandbox_id):
                container.put_archive(path="/", data=tar_stream.getvalue())
        except DockerException as exc:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.EXECD_DISTRIBUTION_FAILED,
                    "message": f"Failed to create directory {path} in sandbox: {str(exc)}",
                },
            ) from exc

    def _copy_execd_to_container(
        self,
        container,
        sandbox_id: str,
        platform: Optional[PlatformSpec] = None,
    ) -> None:
        archive = self._fetch_execd_archive(platform)
        target_parent = posixpath.dirname(EXECED_INSTALL_PATH.rstrip("/")) or "/"
        self._ensure_directory(container, target_parent, sandbox_id)
        try:
            with self._docker_operation("copy execd archive to sandbox", sandbox_id):
                container.put_archive(path=target_parent, data=archive)
        except DockerException as exc:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.EXECD_DISTRIBUTION_FAILED,
                    "message": f"Failed to copy execd into sandbox: {str(exc)}",
                },
            ) from exc

    def _install_bootstrap_script(
        self,
        container,
        sandbox_id: str,
        platform: Optional[PlatformSpec] = None,
    ) -> None:
        """Install the full bootstrap.sh from the execd image into the sandbox.

        Uses the same execd container that _copy_execd_to_container already
        created, so there is no extra container lifecycle overhead.
        """
        cache_key = self._normalize_platform_key(platform)
        # _copy_execd_to_container is called first and ensures both the execd
        # archive and the bootstrap script are already in the caches.
        archive = self._bootstrap_script_cache.get(cache_key)
        if archive is None:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.BOOTSTRAP_INSTALL_FAILED,
                    "message": "bootstrap.sh not found in execd image cache",
                },
            )

        script_dir = posixpath.dirname(BOOTSTRAP_PATH)
        self._ensure_directory(container, script_dir, sandbox_id)

        try:
            with self._docker_operation("install bootstrap script", sandbox_id):
                container.put_archive(path=script_dir, data=archive)
        except DockerException as exc:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.BOOTSTRAP_INSTALL_FAILED,
                    "message": f"Failed to install bootstrap launcher: {str(exc)}",
                },
            ) from exc

    def _copy_bwrap_to_container(
        self,
        container,
        sandbox_id: str,
        platform: Optional[PlatformSpec] = None,
    ) -> None:
        """Copy bwrap binary into /opt/opensandbox/bin/ (best-effort).

        Bwrap may not exist in older execd images, so failure is non-fatal —
        isolation will simply be unavailable at runtime.
        """
        cache_key = self._normalize_platform_key(platform)
        archive = self._bwrap_archive_cache.get(cache_key)
        if archive is None:
            logger.warning(
                f"bwrap archive not cached for {cache_key} — isolation will be "
                "unavailable, upgrade execd image to v1.1.0+"
            )
            return

        try:
            with self._docker_operation("copy bwrap to sandbox", sandbox_id):
                container.put_archive(path=OPENSANDBOX_DIR, data=archive)
        except DockerException as exc:
            logger.warning(
                f"Failed to copy bwrap into sandbox {sandbox_id}: {exc} "
                "(isolation will be unavailable)"
            )

    def _copy_session_gate_to_container(
        self,
        container,
        sandbox_id: str,
        platform: Optional[PlatformSpec] = None,
    ) -> None:
        """Copy the native workload gate into its managed runtime path.

        Older execd images do not contain this helper, so distribution remains
        best-effort for backward compatibility. WrapWithLifecycle still opens
        the managed path fail-closed before starting a workload.
        """
        cache_key = self._normalize_platform_key(platform)
        archive = self._session_gate_archive_cache.get(cache_key)
        if archive is None:
            logger.warning(
                f"session workload gate archive not cached for {cache_key} — "
                "gated isolated-session lifecycle will be unavailable"
            )
            return

        try:
            with self._docker_operation("copy session gate to sandbox", sandbox_id):
                container.put_archive(path=OPENSANDBOX_DIR, data=archive)
        except DockerException as exc:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.EXECD_DISTRIBUTION_FAILED,
                    "message": (
                        "Failed to copy session workload gate into sandbox "
                        f"at {SESSION_GATE_INSTALL_PATH}: {str(exc)}"
                    ),
                },
            ) from exc

    def _copy_launcher_to_container(
        self,
        container,
        sandbox_id: str,
        platform: Optional[PlatformSpec] = None,
    ) -> None:
        """Copy the hardening launcher into its managed runtime path.

        Best-effort for backward compatibility with older execd images; when
        it is missing, [hardening] degrades to unavailable at runtime.
        """
        cache_key = self._normalize_platform_key(platform)
        archive = self._launcher_archive_cache.get(cache_key)
        if archive is None:
            logger.warning(
                f"hardening launcher archive not cached for {cache_key} — "
                "[hardening] will be unavailable"
            )
            return

        try:
            with self._docker_operation("copy launcher to sandbox", sandbox_id):
                container.put_archive(path=OPENSANDBOX_DIR, data=archive)
        except DockerException as exc:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.EXECD_DISTRIBUTION_FAILED,
                    "message": (
                        "Failed to copy hardening launcher into sandbox "
                        f"at {LAUNCHER_INSTALL_PATH}: {str(exc)}"
                    ),
                },
            ) from exc

    def _create_env_file_for_non_root_user(self, container, sandbox_id: str) -> None:
        """Create the default EXECD_ENVS file for images that run as a non-root user.

        OPENSANDBOX_DIR must stay writable by root only, so bootstrap.sh cannot create the
        file for them. The image user owns the file, so other users cannot add variables.
        Best-effort, as in bootstrap.sh: only persisted variables depend on it.
        """
        try:
            uid = self._image_uid(container)
            if uid == 0:
                return
            with suppress(DockerNotFound):
                container.get_archive(ENV_FILE_PATH)
                return  # Keep the variables that a snapshot already contains.

            tar_stream = io.BytesIO()
            with tarfile.open(fileobj=tar_stream, mode="w") as tar:
                file_info = tarfile.TarInfo(name=posixpath.basename(ENV_FILE_PATH))
                file_info.uid = uid
                file_info.mode = 0o644
                file_info.mtime = int(time.time())
                tar.addfile(file_info)
            with self._docker_operation("create env file in sandbox", sandbox_id):
                container.put_archive(path=OPENSANDBOX_DIR, data=tar_stream.getvalue())
        except Exception as exc:  # The image can hold any kind of passwd file.
            logger.warning(
                f"Failed to create {ENV_FILE_PATH} in sandbox {sandbox_id}: {exc} "
                "(persisting environment variables will be unavailable)"
            )

    @staticmethod
    def _image_uid(container) -> int:
        """Return the uid the image runs as, looking up a user name in its passwd file."""
        user = ((container.attrs.get("Config") or {}).get("User") or "").split(":", 1)[0]
        if user in ("", "root"):
            return 0
        if user.isdecimal():
            return int(user)

        stream, stat = container.get_archive("/etc/passwd")
        if stat["linkTarget"]:
            stream, _ = container.get_archive(stat["linkTarget"])
        archive = bytearray()
        for chunk in stream:
            archive += chunk
            if len(archive) > PASSWD_MAX_BYTES:
                raise ValueError("/etc/passwd is too large")
        with tarfile.open(fileobj=io.BytesIO(archive)) as tar:
            passwd = tar.extractfile(tar.getmembers()[0])
            lines = passwd.read().decode(errors="replace").splitlines() if passwd else []
        for line in lines:
            fields = line.split(":")
            if fields[0] == user and len(fields) > 2:
                return int(fields[2])
        raise LookupError(f"user {user!r} not found in /etc/passwd")

    def _prepare_sandbox_runtime(
        self,
        container,
        sandbox_id: str,
        platform: Optional[PlatformSpec] = None,
    ) -> None:
        self._copy_execd_to_container(container, sandbox_id, platform)
        self._install_bootstrap_script(container, sandbox_id, platform)
        self._copy_bwrap_to_container(container, sandbox_id, platform)
        self._copy_session_gate_to_container(container, sandbox_id, platform)
        self._copy_launcher_to_container(container, sandbox_id, platform)
        self._create_env_file_for_non_root_user(container, sandbox_id)
